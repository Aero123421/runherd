package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/Aero123421/runherd/internal/api"
)

// setAddress gives the interface its address and the way out.
func setAddress(ctx context.Context, n api.GuestNetwork) error {
	addr, err := netlink.ParseAddr(n.Address)
	if err != nil {
		return err
	}
	gateway := net.ParseIP(n.Gateway)
	if gateway == nil {
		return fmt.Errorf("the gateway %q is not an address", n.Gateway)
	}
	link, err := waitForLink(ctx, n.MAC)
	if err != nil {
		return err
	}
	if n.MTU > 0 {
		if err := netlink.LinkSetMTU(link, n.MTU); err != nil {
			return fmt.Errorf("set the MTU: %w", err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("switch %s on: %w", link.Attrs().Name, err)
	}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("set the address %s: %w", n.Address, err)
	}
	// The gateway need not be in the address's own subnet. Both routes name the source,
	// because the card may have other addresses that are about to go.
	for _, r := range []netlink.Route{
		{Dst: netlink.NewIPNet(gateway), Scope: netlink.SCOPE_LINK},
		{Gw: gateway, Flags: int(netlink.FLAG_ONLINK)},
	} {
		r.LinkIndex, r.Src = link.Attrs().Index, addr.IP
		if err := netlink.RouteReplace(&r); err != nil {
			return fmt.Errorf("set the route via %s: %w", n.Gateway, err)
		}
	}
	return nil
}

// waitForLink finds a network card. Early in the boot, its driver may still be
// on the way.
func waitForLink(ctx context.Context, address string) (netlink.Link, error) {
	mac, err := net.ParseMAC(address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		links, err := netlink.LinkList()
		if err != nil {
			return nil, fmt.Errorf("list the network cards: %w", err)
		}
		for _, l := range links {
			if l.Attrs().HardwareAddr.String() == mac.String() {
				return l, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("there is no network card with the address %s", mac)
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func defaultGateway() (string, error) {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return "", err
	}
	for _, r := range routes {
		if (r.Dst == nil || r.Dst.String() == "0.0.0.0/0") && r.Gw != nil {
			return r.Gw.String(), nil
		}
	}
	return "", errors.New("there is no default route yet")
}

// finishNetwork does what may still happen while the agent already knows of this VM.
func finishNetwork(ctx context.Context, n api.GuestNetwork) error {
	return errors.Join(claimCard(ctx, n), setDNS(ctx, n))
}

// claimCard makes systemd-networkd leave the card alone. Images have it for hosts
// with DHCP, so it starts at about the same time as this program. When it takes
// care of a card, it first removes all addresses that are not from itself.
func claimCard(ctx context.Context, n api.GuestNetwork) error {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return nil // there is no systemd
	}
	const dir = "/run/systemd/network"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file := fmt.Appendf(nil, "[Match]\nMACAddress=%s\n[Link]\nUnmanaged=yes\n", n.MAC)
	if err := replaceFile(filepath.Join(dir, "00-runherd.network"), file, 0o644); err != nil {
		return err
	}
	// It reads the file when it starts. If it has started before, it has to be told,
	// which only works once it is on the bus.
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		err := command(wait, "networkctl", "reload")
		if err == nil {
			break
		}
		state, _ := exec.CommandContext(wait, "systemctl", "is-active", "systemd-networkd.service").Output()
		if runs := bytes.HasPrefix(state, []byte("active")) || bytes.HasPrefix(state, []byte("activating")); !runs && wait.Err() == nil {
			break
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("systemd-networkd may take the address away again: %w", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	return setAddress(ctx, n) // it may have been faster
}

// setDNS names the servers that resolve names.
func setDNS(ctx context.Context, n api.GuestNetwork) error {
	const file = "/etc/resolv.conf"
	// If this is a link to a file of systemd-resolved, that is in charge and stays so:
	// programs ask it, Docker takes the servers for containers from the list it
	// writes, and actions that set up a VPN talk to it. Otherwise it reads this file
	// itself.
	if to, _ := os.Readlink(file); strings.Contains(to, "/systemd/") && tellResolved(ctx, n) == nil {
		return nil
	}
	var b strings.Builder
	for _, s := range n.DNS {
		fmt.Fprintf(&b, "nameserver %s\n", s)
	}
	return replaceFile(file, []byte(b.String()), 0o644)
}

func tellResolved(ctx context.Context, n api.GuestNetwork) error {
	link, err := waitForLink(ctx, n.MAC)
	if err != nil {
		return err
	}
	if command(ctx, "resolvectl", append([]string{"dns", link.Attrs().Name}, n.DNS...)...) == nil {
		return nil
	}
	// It may not be on the bus yet. A restart takes longer, but always works.
	const dir = "/run/systemd/resolved.conf.d"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := replaceFile(filepath.Join(dir, "runherd.conf"), fmt.Appendf(nil, "[Resolve]\nDNS=%s\n", strings.Join(n.DNS, " ")), 0o644); err != nil {
		return err
	}
	return command(ctx, "systemctl", "reload-or-restart", "systemd-resolved.service")
}
