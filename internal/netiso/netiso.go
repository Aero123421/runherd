//go:build linux

// Package netiso gives every guest a network of its own: a link to this machine,
// through it the internet, and nothing else. What it has to withstand is listed
// in docs/threat-model.md.
package netiso

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"runherd/internal/api"
	"runherd/internal/config"
)

// Network is the guests' side of this machine.
//
// Guests have numbers from 1 to Max. The number decides on the name of the link,
// the address and the MAC, so it is all that has to be remembered about a guest.
type Network struct {
	log     *slog.Logger
	subnet  netip.Prefix
	host    netip.Addr // this machine's address for all guests
	servers []string   // for DNS, from the configuration
	saved   string     // file with a copy of allowed

	mu      sync.Mutex
	guests  map[int]bool   // numbers that may send
	allowed []netip.Prefix // private networks that guests may reach
	near    []netip.Prefix // networks that this machine is in
	ports   ports
	// listing is how nft prints our rules when they are as they should be. It is
	// empty when they are not in place as far as we know.
	listing string
}

// ports of this machine that guests reach. They are 0 before Listen.
type ports struct{ Guest, DNSUDP, DNSTCP int }

// New changes nothing on the machine. The file keeps what Allow was last told,
// for guests that outlive the agent.
func New(c config.AgentNetwork, file string, log *slog.Logger) (*Network, error) {
	subnet, err := netip.ParsePrefix(c.Subnet)
	if err != nil {
		return nil, fmt.Errorf("network.subnet: %w", err)
	}
	n := &Network{log: log, subnet: subnet, host: subnet.Addr().Next(), saved: file, guests: map[int]bool{}}
	for _, s := range c.DNS {
		n.servers = append(n.servers, net.JoinHostPort(s, "53"))
	}
	b, err := os.ReadFile(file)
	if err == nil {
		n.allowed, err = parseAllowed(strings.Fields(string(b)))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("guests cannot reach private networks until the server says again which ones", "file", file, "error", err)
	}
	return n, nil
}

// Max is the highest number a guest can have.
func (n *Network) Max() int { return 1<<(32-n.subnet.Bits()) - 3 }

// LinkName is the interface of the guest with this number.
func LinkName(number int) string { return "rh" + strconv.Itoa(number) }

func (n *Network) address(number int) netip.Addr {
	b := n.host.As4()
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])+uint32(number))
	return netip.AddrFrom4(b)
}

func (n *Network) mac(number int) net.HardwareAddr {
	b := n.address(number).As4()
	return net.HardwareAddr{0x02, 'r', 'h', b[1], b[2], b[3]}
}

// Listen opens a port that only guests can reach, on the address that is their
// gateway. Until ctx ends it also answers their DNS queries, and puts back what
// others remove from this machine's network settings.
func (n *Network) Listen(ctx context.Context, port int) (net.Listener, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.up(); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp4", netip.AddrPortFrom(n.host, uint16(port)).String())
	if err != nil {
		return nil, fmt.Errorf("cannot open the port for guests; is another agent running on this machine? %w", err)
	}
	n.ports.Guest = l.Addr().(*net.TCPAddr).Port
	n.ports.DNSUDP, n.ports.DNSTCP, err = n.serveDNS(ctx)
	if err == nil {
		err = n.load()
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	coexist(n.log)
	go n.watch(ctx)
	return l, nil
}

// up puts everything in place that does not belong to one guest, as far as it is
// missing. The rules come first, so that nothing is open without them.
func (n *Network) up() error {
	near, err := neighbours()
	if err != nil {
		return fmt.Errorf("cannot find out which networks this machine is in: %w", err)
	}
	moved := !slices.Equal(near, n.near)
	n.near = near
	if n.listing == "" {
		err = n.load()
	} else if moved {
		err = n.change("flush set inet runherd private\n" + addTo("private", slices.Concat(private, near)))
	}
	if err != nil {
		return err
	}
	if sysctl("ip_forward") != "1" {
		if err := os.WriteFile(sysctls+"ip_forward", []byte("1"), 0); err != nil {
			return fmt.Errorf("cannot turn on IP forwarding, which guests need to reach the internet: %w", err)
		}
	}
	if err := n.addHost(); err != nil {
		return fmt.Errorf("cannot give this machine the address %s for guests: %w", n.host, err)
	}
	return nil
}

// neighbours returns the networks that this machine is in. Universities and older
// companies have public addresses even for those, so they need not be in private.
func neighbours() ([]netip.Prefix, error) {
	addresses, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	var out []netip.Prefix
	for _, a := range addresses {
		network := a.IPNet
		if a.Peer != nil { // the other end of a point-to-point link
			network = a.Peer
		}
		ip, _ := netip.AddrFromSlice(network.IP.To4())
		bits, _ := network.Mask.Size()
		out = append(out, netip.PrefixFrom(ip, bits).Masked())
	}
	slices.SortFunc(out, netip.Prefix.Compare)
	return slices.Compact(out), err
}

// hostLabel is how ip(8) shows which address is ours.
const hostLabel = "lo:runherd"

// addHost gives this machine its address. It belongs to the loopback interface,
// the only one that is there before the first guest and after the last.
func (n *Network) addHost() error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	have, err := netlink.AddrList(lo, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, a := range have {
		if a.IP.Equal(n.host.AsSlice()) {
			return nil
		}
	}
	// There is another one if network.subnet has changed.
	if err := removeHost(); err != nil {
		return err
	}
	return netlink.AddrAdd(lo, &netlink.Addr{IPNet: single(n.host), Label: hostLabel})
}

// removeHost takes away any address that addHost has added.
func removeHost() error {
	have, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	for _, a := range have {
		if a.Label == hostLabel {
			err = errors.Join(err, netlink.AddrDel(nil, &a))
		}
	}
	return err
}

func single(a netip.Addr) *net.IPNet {
	return &net.IPNet{IP: a.AsSlice(), Mask: net.CIDRMask(32, 32)}
}

// Allow sets the private networks that guests may reach, also those that run
// already. This machine and other guests stay closed even when their addresses
// are in one of the networks.
func (n *Network) Allow(networks []string) error {
	allowed, err := parseAllowed(networks)
	if err != nil {
		return fmt.Errorf("network.allow_private: %w", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.listing != "" && slices.Equal(allowed, n.allowed) {
		return nil
	}
	n.allowed = allowed
	err = os.WriteFile(n.saved+".new", []byte(joinPrefixes(allowed, "\n")), 0o600)
	if err == nil {
		err = os.Rename(n.saved+".new", n.saved)
	}
	if err != nil {
		return err
	}
	if n.listing == "" {
		return n.up()
	}
	return n.change("flush set inet runherd allowed\n" + addTo("allowed", allowed))
}

// parseAllowed reads addresses and networks. Guests have no IPv6, so there is
// nothing to allow for it.
func parseAllowed(networks []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range networks {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("%q is neither an address nor a network", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Addr().Is4() {
			out = append(out, p.Masked())
		}
	}
	slices.SortFunc(out, netip.Prefix.Compare)
	return slices.Compact(out), nil
}

func joinPrefixes(list []netip.Prefix, separator string) string {
	s := make([]string, len(list))
	for i, p := range list {
		s[i] = p.String()
	}
	return strings.Join(s, separator)
}

// Guest returns what a guest has to know about its network. The host's address is
// not in the same network, so the guest needs to be told that it is on the link.
func (n *Network) Guest(number int) api.GuestNetwork {
	return api.GuestNetwork{
		MAC: n.mac(number).String(), Address: single(n.address(number)).String(),
		Gateway: n.host.String(), DNS: []string{n.host.String()}, MTU: uplinkMTU(),
	}
}

// InUse reports whether there is a link with this number. It may belong to
// somebody else.
func (n *Network) InUse(number int) bool {
	_, err := netlink.LinkByName(LinkName(number))
	return err == nil
}

// Open creates the link of a guest whose hypervisor runs as uid. The number must
// not be in use. The rules are in place when Open returns. The files are the queues
// of the interface; it goes away when nobody has one of them open any more.
func (n *Network) Open(number, uid, queues int) ([]*os.File, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.up(); err != nil {
		return nil, err
	}
	tap := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{Name: LinkName(number)}, Mode: netlink.TUNTAP_MODE_TAP,
		Flags: netlink.TUNTAP_MULTI_QUEUE_DEFAULTS | netlink.TUNTAP_VNET_HDR, Queues: queues, NonPersist: true,
		Owner: uint32(uid), Group: uint32(uid),
	}
	err := netlink.LinkAdd(tap)
	if err == nil {
		n.guests[number] = true
		err = n.change(n.element("add", number))
	}
	if err == nil {
		err = netlink.LinkSetMTU(tap, uplinkMTU())
	}
	if err == nil {
		err = n.connect(tap, number)
	}
	if err != nil {
		for _, f := range tap.Fds {
			f.Close()
		}
		return nil, errors.Join(fmt.Errorf("cannot set up the network interface %s: %w", tap.Name, err), n.remove(number))
	}
	return tap.Fds, nil
}

// connect takes the link of a guest into use, unless that has happened already.
func (n *Network) connect(link netlink.Link, number int) error {
	index, address := link.Attrs().Index, n.address(number)
	if r, err := netlink.RouteGet(address.AsSlice()); err == nil && len(r) == 1 && r[0].LinkIndex == index {
		return nil
	}
	// Without this, the interface gets an IPv6 address by itself. The file is
	// missing on machines without IPv6.
	err := os.WriteFile("/proc/sys/net/ipv6/conf/"+link.Attrs().Name+"/disable_ipv6", []byte("1"), 0)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return err
	}
	// Nobody has to ask the guest for its MAC, so it cannot lie about it.
	err = netlink.NeighSet(&netlink.Neigh{LinkIndex: index, State: netlink.NUD_PERMANENT, IP: address.AsSlice(), HardwareAddr: n.mac(number)})
	if err != nil {
		return err
	}
	return netlink.RouteReplace(&netlink.Route{LinkIndex: index, Scope: netlink.SCOPE_LINK, Dst: single(address), Src: n.host.AsSlice()})
}

// uplinkMTU is the largest packet on the way to the internet. Looking up the route
// sends nothing.
func uplinkMTU() int {
	const usual, largest = 1500, 9000
	r, err := netlink.RouteGet(net.IPv4(1, 1, 1, 1))
	if err != nil || len(r) == 0 {
		return usual
	}
	if r[0].MTU > 0 {
		return min(r[0].MTU, largest)
	}
	link, err := netlink.LinkByIndex(r[0].LinkIndex)
	if err != nil {
		return usual
	}
	return min(link.Attrs().MTU, largest)
}

// Restore admits a guest that has outlived the agent. The next call of another
// method brings the rules up to date.
func (n *Network) Restore(number int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.guests[number] = true
	n.listing = ""
}

// Close removes everything about a guest's link. It does not matter whether the
// link was opened by this process, or whether it is still there.
func (n *Network) Close(number int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.remove(number)
}

func (n *Network) remove(number int) error {
	var gone netlink.LinkNotFoundError
	link, err := netlink.LinkByName(LinkName(number))
	if err == nil {
		err = netlink.LinkDel(link)
	}
	if err != nil && !errors.As(err, &gone) {
		return fmt.Errorf("cannot remove the network interface %s: %w", LinkName(number), err)
	}
	if n.guests[number] {
		delete(n.guests, number)
		if err := n.change(n.element("delete", number)); err != nil {
			return err
		}
	}
	// The kernel remembers open connections for days. Its table would fill up, and
	// stray packets would reach the next guest with this address.
	ip := connectionsOf(n.address(number).AsSlice())
	if _, err := netlink.ConntrackDeleteFilters(netlink.ConntrackTable, unix.AF_INET, ip); err != nil {
		n.log.Warn("could not forget the connections of a guest that is gone", "address", net.IP(ip), "error", err)
	}
	return nil
}

// connectionsOf matches connections from and to one address.
type connectionsOf net.IP

func (c connectionsOf) MatchConntrackFlow(f *netlink.ConntrackFlow) bool {
	return f.Forward.SrcIP.Equal(net.IP(c)) || f.Forward.DstIP.Equal(net.IP(c))
}

// Dial connects to a TCP port of a guest.
func (n *Network) Dial(ctx context.Context, number, port int) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, "tcp4", netip.AddrPortFrom(n.address(number), uint16(port)).String())
}

// Leave takes back what guests have needed on this machine. IP forwarding stays
// on, since others may rely on it by now.
func (n *Network) Leave() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.listing = ""
	_, err := run(noRules, "nft", "-f", "-")
	return errors.Join(err, removeHost(), leaveOthers())
}

// watch calls repair when a rule or an address of this machine has changed, and
// every minute.
func (n *Network) watch(ctx context.Context) {
	changed := make(chan struct{}, 1)
	for protocol, group := range map[int]uint{unix.NETLINK_NETFILTER: unix.NFNLGRP_NFTABLES, unix.NETLINK_ROUTE: unix.RTNLGRP_IPV4_IFADDR} {
		events, err := nl.Subscribe(protocol, group)
		if err != nil {
			n.log.Warn("cannot watch the network settings of this machine, checking them every minute", "error", err)
			continue
		}
		defer events.Close()
		go func() {
			for ctx.Err() == nil {
				_, _, err := events.Receive() // what has changed does not matter
				select {
				case changed <- struct{}{}:
				default:
				}
				if err != nil { // such as too many events at once
					pause(ctx, time.Second)
				}
			}
		}()
	}
	for tick := time.NewTicker(time.Minute); ; {
		select {
		case <-ctx.Done():
			tick.Stop()
			return
		case <-tick.C:
		case <-changed:
		}
		n.repair()
		pause(ctx, time.Second) // somebody who changes rules all the time must not keep us busy
	}
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// repair puts back what others have removed. Reloading a firewall often throws
// away all rules, not only its own, and applying network settings may do the same
// to addresses and routes.
func (n *Network) repair() {
	coexist(n.log)
	n.mu.Lock()
	want := n.listing
	n.mu.Unlock()
	have := list() // it takes a while, and new guests should not have to wait
	n.mu.Lock()
	defer n.mu.Unlock()
	if have != want && want == n.listing {
		n.log.Warn("somebody has changed the firewall rules for guests, restoring them")
		n.listing = ""
	}
	if err := n.up(); err != nil {
		n.log.Error("could not repair the network of guests, trying again", "error", err)
	}
	for number := range n.guests {
		link, err := netlink.LinkByName(LinkName(number))
		if err != nil {
			continue // its hypervisor has ended
		}
		if n.listing == "" {
			// No network is better than one without rules.
			err = netlink.LinkSetDown(link)
		} else {
			err = n.connect(link, number)
		}
		if err != nil {
			n.log.Error("could not repair the network of a guest", "interface", link.Attrs().Name, "error", err)
		}
	}
}
