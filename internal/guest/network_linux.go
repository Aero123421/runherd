package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	// which only works once it is on the bus. Reloading returns before it finishes
	// releasing the card, so wait until the card is unmanaged too.
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reloaded := false
	for {
		state, stateErr := networkdState(wait)
		running, known := parseNetworkdState(state)
		if known && !running && wait.Err() == nil {
			break
		}
		var err error
		if !reloaded {
			if !running {
				err = stateErr
				if err == nil {
					err = fmt.Errorf("systemd-networkd is %q", state)
				}
			} else {
				err = command(wait, "networkctl", "reload")
				reloaded = err == nil
			}
		}
		if reloaded {
			var link netlink.Link
			if link, err = waitForLink(wait, n.MAC); err == nil {
				var linkState string
				if linkState, err = linkSetupState(wait, link.Attrs().Name); err == nil && linkState == "unmanaged" {
					break
				}
				if err == nil {
					err = fmt.Errorf("%s is still %q", link.Attrs().Name, linkState)
				}
			}
		}
		select {
		case <-wait.Done():
			err = fmt.Errorf("systemd-networkd may take the address away again: %w", err)
			if ctx.Err() == nil {
				return errors.Join(err, setAddress(ctx, n))
			}
			return err
		case <-time.After(20 * time.Millisecond):
		}
	}
	return setAddress(ctx, n) // it may have been faster
}

func networkdState(ctx context.Context) (string, error) {
	bin, ok := systemBinaryPath("systemctl")
	if !ok {
		return "", errors.New("systemctl not found in standard system directories")
	}
	cmd := exec.CommandContext(ctx, bin, "is-active", "systemd-networkd.service")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	state := strings.TrimSpace(string(out))
	if err != nil {
		return state, fmt.Errorf("systemctl is-active systemd-networkd.service: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return state, nil
}

func parseNetworkdState(state string) (running, known bool) {
	switch strings.TrimSpace(state) {
	case "active", "activating", "reloading":
		return true, true
	case "inactive", "failed":
		return false, true
	default:
		return false, false
	}
}

func linkSetupState(ctx context.Context, name string) (string, error) {
	bin, ok := systemBinaryPath("networkctl")
	if !ok {
		return "", errors.New("networkctl not found in standard system directories")
	}
	out, err := exec.CommandContext(ctx, bin, "list", "--no-legend", "--full", name).Output()
	if err != nil {
		return "", fmt.Errorf("networkctl list %s: %w", name, err)
	}
	return parseLinkSetupState(string(out), name)
}

func parseLinkSetupState(out, name string) (string, error) {
	var state string
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[1] != name {
			continue
		}
		if len(fields) != 5 {
			return "", fmt.Errorf("networkctl list %s returned unexpected row %q", name, strings.TrimSpace(line))
		}
		if state != "" {
			return "", fmt.Errorf("networkctl list %s returned multiple rows", name)
		}
		state = fields[4]
	}
	if state == "" {
		return "", fmt.Errorf("networkctl list %s returned no link state", name)
	}
	return state, nil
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

func resolvedDropIn(dns []string) []byte {
	// An empty DNS= resets servers from resolved.conf or earlier drop-ins.
	if len(dns) == 0 {
		return []byte("[Resolve]\nDNS=\n")
	}
	return fmt.Appendf(nil, "[Resolve]\nDNS=\nDNS=%s\n", strings.Join(dns, " "))
}

func tellResolved(ctx context.Context, n api.GuestNetwork) error {
	link, err := waitForLink(ctx, n.MAC)
	if err != nil {
		return err
	}
	const dropIn = "/run/systemd/resolved.conf.d/runherd.conf"
	wantConf := resolvedDropIn(n.DNS)
	name := link.Attrs().Name
	if command(ctx, "resolvectl", append([]string{"dns", name}, n.DNS...)...) == nil && hasResolvedDNS(ctx, name, n.DNS) {
		old, err := os.ReadFile(dropIn)
		if errors.Is(err, os.ErrNotExist) || (err == nil && bytes.Equal(old, wantConf)) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	// It may not be on the bus yet, or it may still treat the card as managed so
	// resolvectl hands the call to systemd-networkd and exits 0 while dropping it.
	// A restart takes longer, but always works.
	if err := os.MkdirAll(filepath.Dir(dropIn), 0o755); err != nil {
		return err
	}
	if err := replaceFile(dropIn, wantConf, 0o644); err != nil {
		return err
	}
	return command(ctx, "systemctl", "reload-or-restart", "systemd-resolved.service")
}

func hasResolvedDNS(ctx context.Context, name string, want []string) bool {
	bin, ok := systemBinaryPath("resolvectl")
	if !ok {
		return false
	}
	out, err := exec.CommandContext(ctx, bin, "dns", name).Output()
	if err != nil {
		return false
	}
	return resolvedDNSMatches(string(out), name, want)
}

func resolvedDNSMatches(out, name string, want []string) bool {
	wantAddrs := make([]netip.Addr, 0, len(want))
	for _, s := range want {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			return false
		}
		wantAddrs = append(wantAddrs, ip)
	}
	have, ok := parseResolvedDNS(out, name)
	return ok && slices.Equal(have, wantAddrs)
}

func parseResolvedDNS(out, name string) ([]netip.Addr, bool) {
	suffix := "(" + name + ")"
	var addrs []netip.Addr
	found := false
	for line := range strings.Lines(out) {
		head, list, ok := strings.Cut(line, ":")
		if !ok || !strings.HasSuffix(strings.TrimSpace(head), suffix) {
			continue
		}
		if found {
			return nil, false
		}
		found = true
		for _, field := range strings.Fields(list) {
			s, _, _ := strings.Cut(field, "#")
			ip, err := netip.ParseAddr(s)
			if err != nil {
				return nil, false
			}
			addrs = append(addrs, ip)
		}
	}
	return addrs, found
}
