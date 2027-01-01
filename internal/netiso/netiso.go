//go:build linux

// Package netiso gives every guest a network of its own: a link to this machine,
// through it the internet, and nothing else. What it has to withstand is listed
// in docs/threat-model.md.
package netiso

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
)

var (
	privateIPv4 = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
	allIPv4 = netip.MustParsePrefix("0.0.0.0/0")

	// Injectable netlink hooks for unit tests without root/host networking.
	linkByName       = netlink.LinkByName
	linkAdd          = netlink.LinkAdd
	linkDel          = netlink.LinkDel
	linkSetMTU       = netlink.LinkSetMTU
	conntrackDelete  = netlink.ConntrackDeleteFilters
	connectGuest     = (*Network).connect
	listHostNetworks = hostNetworks
)

type dnsPolicy struct {
	closed []netip.Prefix
	allow  []netip.Prefix
}

// Network is the guests' side of this machine.
//
// Guests have numbers from 1 to Max. The number decides on the name of the link,
// the address and the MAC, so it is all that has to be remembered about a guest.
type Network struct {
	log     *slog.Logger
	subnet  netip.Prefix
	host    netip.Addr // this machine's address for all guests
	servers []string   // for DNS, from the configuration
	saved   string     // file with a copy of reach

	repairMu sync.Mutex // serializes repair with Leave and Listen

	policy         atomic.Pointer[dnsPolicy]
	dnsRes         atomic.Pointer[resolver]
	stopDNS        atomic.Pointer[context.CancelFunc]
	firewalldAdded atomic.Bool

	mu      sync.Mutex
	left    bool         // Leave has been called and Listen has not started again
	leaving int          // Leave calls in progress; prevents Listen from racing ahead of teardown
	gen     uint64       // incremented when guests, policy, near/local, or listing changes
	guests  map[int]bool // numbers that may send
	reach   api.Reach
	kept    bool           // whether reach is in the file as well
	near    []netip.Prefix // networks that this machine is in
	local   []netip.Addr   // IPv4 addresses assigned to this machine
	ports   ports
	// listing is how nft prints our rules when they are as they should be. It is
	// empty when they are not in place as far as we know.
	listing     string
	loadedProxy netip.AddrPort // proxy endpoint present in the loaded nft rules
}

// ports of this machine that guests reach. They are 0 before Listen.
type ports struct{ Guest, DNSUDP, DNSTCP int }

// New changes nothing on the machine. The file keeps what Set was last told, for
// guests that outlive the agent.
func New(c config.AgentNetwork, file string, log *slog.Logger) (*Network, error) {
	subnet, err := netip.ParsePrefix(c.Subnet)
	if err != nil {
		return nil, fmt.Errorf("network.subnet: %w", err)
	}
	if !subnet.Addr().Is4() || subnet != subnet.Masked() || subnet.Bits() > 24 || !vm.Within(subnet, privateIPv4) {
		return nil, fmt.Errorf("network.subnet: %q must be a private IPv4 network within RFC 1918 space of at least /24, such as 10.213.0.0/16", c.Subnet)
	}
	n := &Network{log: log, subnet: subnet, host: subnet.Addr().Next(), saved: file, guests: map[int]bool{}}
	for _, s := range c.DNS {
		n.servers = append(n.servers, net.JoinHostPort(s, "53"))
	}
	b, _, err := readRegularFile(file)
	if err == nil {
		if trimmed := bytes.TrimSpace(b); len(trimmed) == 0 || trimmed[0] != '{' {
			err = errors.New("reach file must contain a JSON object")
		} else {
			err = json.Unmarshal(trimmed, &n.reach)
		}
		if err == nil {
			n.kept = true
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("cannot read which networks guests may reach; blocking guest egress until the server sends the policy again", "error", err)
		// Fail closed: a corrupt or unreadable policy file may have contained Block rules.
		n.reach = api.Reach{Block: []netip.Prefix{allIPv4}}
	}
	if statePath := n.firewalldStatePath(); statePath != "" {
		if _, _, ferr := readRegularFile(statePath); ferr == nil {
			n.firewalldAdded.Store(true)
		} else if !errors.Is(ferr, os.ErrNotExist) {
			log.Warn("cannot read firewalld ownership state", "path", statePath, "error", ferr)
		}
	}
	n.publishPolicy()
	return n, nil
}

// publishPolicy atomically swaps the DNS filter snapshot. Callers hold n.mu (or run in New).
func (n *Network) publishPolicy() {
	n.policy.Store(&dnsPolicy{
		closed: n.closed(),
		allow:  slices.Clone(n.reach.Allow),
	})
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
	n.repairMu.Lock()
	defer n.repairMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.leaving > 0 {
		return nil, errNetworkLeft
	}
	wasLeft := n.left
	n.left = false
	if err := n.up(); err != nil {
		n.left = wasLeft
		return nil, err
	}
	l, err := net.Listen("tcp4", netip.AddrPortFrom(n.host, uint16(port)).String())
	if err != nil {
		n.left = wasLeft
		return nil, fmt.Errorf("cannot open the port for guests; is another agent running on this machine? %w", err)
	}
	n.ports.Guest = l.Addr().(*net.TCPAddr).Port
	var stopDNS context.CancelFunc
	n.ports.DNSUDP, n.ports.DNSTCP, stopDNS, err = n.serveDNSWithCancel(ctx)
	if err == nil {
		err = n.load()
	}
	if err != nil {
		if stopDNS != nil {
			stopDNS()
		}
		l.Close()
		n.ports = ports{}
		n.left = wasLeft
		return nil, err
	}
	if prev := n.stopDNS.Swap(&stopDNS); prev != nil {
		(*prev)()
	}
	n.coexist()
	go n.watch(ctx)
	return l, nil
}

var errNetworkLeft = errors.New("the network for guests has already been closed")

func (n *Network) refreshHostNetworksLocked() (nearMoved bool, err error) {
	near, local, err := listHostNetworks()
	if err != nil {
		return false, fmt.Errorf("cannot find out which networks this machine is in: %w", err)
	}
	nearMoved = !slices.Equal(near, n.near)
	netMoved := nearMoved || !slices.Equal(local, n.local)
	n.near, n.local = near, local
	if netMoved {
		n.gen++
		n.publishPolicy()
		if r := n.dnsRes.Load(); r != nil {
			r.clearCache()
		}
	}
	return nearMoved, nil
}

// up puts everything in place that does not belong to one guest, as far as it is
// missing. The rules come first, so that nothing is open without them.
func (n *Network) up() error {
	if n.left {
		return errNetworkLeft
	}
	nearMoved, err := n.refreshHostNetworksLocked()
	if err != nil {
		return err
	}
	proxyChanged := n.allowedProxy() != n.loadedProxy
	if n.listing == "" {
		err = n.load()
	} else if nearMoved || proxyChanged {
		err = n.updateSets()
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

// hostNetworks returns the networks and local IPv4 addresses of this machine.
// Universities and older companies have public addresses even for those, so
// they need not be reserved.
func hostNetworks() ([]netip.Prefix, []netip.Addr, error) {
	addresses, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	var near []netip.Prefix
	var local []netip.Addr
	for _, a := range addresses {
		if a.IPNet == nil {
			continue
		}
		if ip, ok := netip.AddrFromSlice(a.IPNet.IP.To4()); ok {
			local = append(local, ip)
		}
		network := a.IPNet
		if a.Peer != nil { // the other end of a point-to-point link
			network = a.Peer
		}
		ip, _ := netip.AddrFromSlice(network.IP.To4())
		bits, _ := network.Mask.Size()
		near = append(near, netip.PrefixFrom(ip, bits).Masked())
	}
	slices.SortFunc(near, netip.Prefix.Compare)
	slices.SortFunc(local, netip.Addr.Compare)
	return slices.Compact(near), slices.Compact(local), err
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

func sameAddrPort(a, b *netip.AddrPort) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneReach(r api.Reach) api.Reach {
	r.Allow = slices.Clone(r.Allow)
	r.Block = slices.Clone(r.Block)
	if r.AllowProxy != nil {
		ap := *r.AllowProxy
		r.AllowProxy = &ap
	}
	return r
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if errors.Is(syncErr, syscall.EINVAL) {
		syncErr = nil
	}
	return errors.Join(syncErr, closeErr)
}

func writeReachFile(path string, data []byte) (renamed bool, err error) {
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return false, err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, syncDir(filepath.Dir(path))
}

func mayHaveStaleSaved(kept bool, prev, next api.Reach) bool {
	if !kept {
		return true
	}
	if prev.AllowProxy != nil && !sameAddrPort(prev.AllowProxy, next.AllowProxy) {
		return true
	}
	if len(prev.Allow) > 0 && !slices.Equal(prev.Allow, next.Allow) {
		return true
	}
	return !slices.Equal(prev.Block, next.Block)
}

var failClosedReachJSON = []byte(`{"block":["0.0.0.0/0"]}`)

func unionPrefixes(a, b []netip.Prefix) []netip.Prefix {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(a)+len(b))
	for _, p := range a {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range b {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func failCloseReachInPlace(path string, expected os.FileInfo) error {
	f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if !finfo.Mode().IsRegular() || (expected != nil && !os.SameFile(expected, finfo)) {
		_ = f.Close()
		return fmt.Errorf("%s changed while failing closed reach file", path)
	}
	var writeErr error
	if _, err = f.Write(failClosedReachJSON); err == nil {
		err = f.Truncate(int64(len(failClosedReachJSON)))
	} else {
		// Disk may be full; truncate to 0 bytes so New() still fails closed.
		writeErr = err
		if _, serr := f.Seek(0, io.SeekStart); serr != nil {
			writeErr = errors.Join(writeErr, serr)
		}
		if terr := f.Truncate(0); terr != nil {
			writeErr = errors.Join(writeErr, terr)
		}
		err = nil
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if writeErr != nil {
		return errors.Join(writeErr, err)
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func readRegularFile(path string) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !finfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, (16<<20)+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > 16<<20 {
		return nil, nil, fmt.Errorf("%s is too large", path)
	}
	return data, finfo, nil
}

func writeReachInPlace(path string, expected os.FileInfo, data []byte) (writeErr, syncErr error) {
	f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err, nil
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err, nil
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(expected, finfo) {
		_ = f.Close()
		return fmt.Errorf("%s changed while sanitizing stale reach file", path), nil
	}
	if _, err = f.Write(data); err == nil {
		err = f.Truncate(int64(len(data)))
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err, nil
	}
	return nil, syncDir(filepath.Dir(path))
}

func failCloseCreateReach(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	var writeErr error
	if _, err := f.Write(data); err != nil {
		// Disk may be full; try the minimal fail-closed payload, or leave a
		// 0-byte file so New() still fails closed on restart.
		writeErr = err
		if _, serr := f.Seek(0, io.SeekStart); serr == nil {
			if terr := f.Truncate(0); terr == nil {
				if _, ferr := f.Write(failClosedReachJSON); ferr != nil {
					_, _ = f.Seek(0, io.SeekStart)
					_ = f.Truncate(0)
				}
			}
		}
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil {
		return errors.Join(writeErr, syncErr, closeErr)
	}
	if err := errors.Join(syncErr, closeErr); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func sanitizeStaleReach(path string, next api.Reach) error {
	for attempt := range 2 {
		raw, info, err := readRegularFile(path)
		if errors.Is(err, os.ErrNotExist) {
			// Nothing on disk; write fail-closed if next has Block rules so a restart
			// does not treat a missing file as open internet.
			if len(next.Block) == 0 {
				return nil
			}
			data, merr := json.Marshal(api.Reach{Block: next.Block})
			if merr != nil {
				return merr
			}
			if _, werr := writeReachFile(path, data); werr != nil {
				cerr := failCloseCreateReach(path, data)
				if errors.Is(cerr, os.ErrExist) && attempt == 0 {
					continue
				}
				if cerr != nil {
					return fmt.Errorf("cannot sanitize stale reach file: %w", errors.Join(werr, cerr))
				}
			}
			return nil
		}
		if err != nil {
			// Keep non-regular files (symlinks, directories) in place so New() keeps failing closed.
			return fmt.Errorf("cannot sanitize stale reach file: %w", err)
		}
		var onDisk api.Reach
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &onDisk) != nil {
			if ferr := failCloseReachInPlace(path, info); ferr != nil {
				return fmt.Errorf("cannot sanitize stale reach file: %w", ferr)
			}
			return nil
		}
		mergedBlock := unionPrefixes(onDisk.Block, next.Block)
		staleBlock := !slices.Equal(onDisk.Block, mergedBlock)
		staleAllow := len(onDisk.Allow) > 0 && (!slices.Equal(onDisk.Allow, next.Allow) || !slices.Equal(onDisk.Block, next.Block))
		staleProxy := onDisk.AllowProxy != nil && (!sameAddrPort(onDisk.AllowProxy, next.AllowProxy) || !vm.ProxyEndpoint(onDisk.AllowProxy, mergedBlock))
		if !staleAllow && !staleProxy && !staleBlock {
			return nil
		}
		safe := api.Reach{Block: mergedBlock}
		if !staleAllow {
			safe.Allow = onDisk.Allow
		}
		if !staleProxy {
			safe.AllowProxy = onDisk.AllowProxy
		}
		data, err := json.Marshal(safe)
		if err != nil {
			if ferr := failCloseReachInPlace(path, info); ferr != nil {
				return fmt.Errorf("cannot sanitize stale reach file: %w", ferr)
			}
			return nil
		}
		writeErr, syncErr := writeReachInPlace(path, info, data)
		if writeErr != nil {
			wrapped := fmt.Errorf("cannot sanitize stale reach file: %w", writeErr)
			if ferr := failCloseReachInPlace(path, info); ferr != nil {
				return errors.Join(wrapped, fmt.Errorf("cannot fail-close stale reach file: %w", ferr))
			}
			return wrapped
		}
		return syncErr
	}
	return fmt.Errorf("cannot sanitize stale reach file: %s changed concurrently", path)
}

// Set says what guests may reach, also those that run already. This machine and
// other guests stay closed even when their addresses are in a network to allow.
func (n *Network) Set(r api.Reach) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.left {
		return errNetworkLeft
	}
	var nearMoved bool
	var netErr error
	if n.listing != "" {
		nearMoved, netErr = n.refreshHostNetworksLocked()
	}
	reachSame := slices.Equal(r.Allow, n.reach.Allow) && slices.Equal(r.Block, n.reach.Block) && sameAddrPort(r.AllowProxy, n.reach.AllowProxy)
	if n.kept && reachSame {
		if n.listing != "" {
			if netErr != nil {
				return netErr
			}
			if !nearMoved && n.allowedProxy() == n.loadedProxy {
				return nil
			}
			return n.updateSets()
		}
		return n.up()
	}
	prev, wasKept := n.reach, n.kept
	n.reach = cloneReach(r)
	n.gen++
	n.publishPolicy()
	b, err := json.Marshal(n.reach)
	var renamed bool
	if err == nil {
		renamed, err = writeReachFile(n.saved, b)
	}
	if err != nil && !renamed && mayHaveStaleSaved(wasKept, prev, n.reach) {
		err = errors.Join(err, sanitizeStaleReach(n.saved, n.reach))
	}
	if n.kept = err == nil; err != nil { // a full disk must not leave open what is closed now
		err = fmt.Errorf("cannot write down which networks guests may reach: %w", err)
	}
	if n.listing == "" {
		return errors.Join(err, n.up())
	}
	return errors.Join(err, netErr, n.updateSets())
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
	if n.left {
		n.mu.Unlock()
		return nil, errNetworkLeft
	}
	if err := n.up(); err != nil {
		n.mu.Unlock()
		return nil, err
	}
	name := LinkName(number)
	if _, err := linkByName(name); err == nil {
		n.mu.Unlock()
		return nil, fmt.Errorf("cannot set up the network interface %s: interface already exists", name)
	}
	tap := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{Name: name}, Mode: netlink.TUNTAP_MODE_TAP,
		Flags: netlink.TUNTAP_MULTI_QUEUE_DEFAULTS | netlink.TUNTAP_VNET_HDR, Queues: queues, NonPersist: true,
		Owner: uint32(uid), Group: uint32(uid),
	}
	err := linkAdd(tap)
	if err != nil {
		n.mu.Unlock()
		for _, f := range tap.Fds {
			f.Close()
		}
		return nil, fmt.Errorf("cannot set up the network interface %s: %w", tap.Name, err)
	}
	createdIndex := tap.Attrs().Index
	n.guests[number] = true
	n.gen++
	err = n.change(n.element("add", number))
	if err == nil {
		err = linkSetMTU(tap, uplinkMTU())
	}
	if err == nil {
		err = connectGuest(n, tap, number)
	}
	if err != nil {
		for _, f := range tap.Fds {
			f.Close()
		}
		addr, flush, rbErr := n.rollbackTapLocked(number, createdIndex)
		n.mu.Unlock()
		if flush {
			n.flushConntrack(addr)
		}
		return nil, errors.Join(fmt.Errorf("cannot set up the network interface %s: %w", tap.Name, err), rbErr)
	}
	n.mu.Unlock()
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
	if number < 1 || number > n.Max() {
		n.log.Warn("ignoring out-of-range guest number during restore", "number", number, "max", n.Max(), "subnet", n.subnet)
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.left {
		return
	}
	n.guests[number] = true
	n.listing = ""
	n.gen++
}

// Close removes everything about a guest's link. It does not matter whether the
// link was opened by this process, or whether it is still there.
func (n *Network) Close(number int) error {
	if number < 1 || number > n.Max() {
		return fmt.Errorf("guest number %d is outside subnet %s (1..%d)", number, n.subnet, n.Max())
	}
	n.mu.Lock()
	addr, linkRemoved, err := n.removeLocked(number)
	n.mu.Unlock()
	if linkRemoved {
		n.flushConntrack(addr)
	}
	return err
}

func (n *Network) removeLocked(number int) (addr netip.Addr, linkRemoved bool, err error) {
	if number < 1 || number > n.Max() {
		return netip.Addr{}, false, fmt.Errorf("guest number %d is outside subnet %s (1..%d)", number, n.subnet, n.Max())
	}
	var gone netlink.LinkNotFoundError
	link, lerr := linkByName(LinkName(number))
	if lerr == nil {
		lerr = linkDel(link)
	}
	if lerr != nil && !errors.As(lerr, &gone) && !errors.Is(lerr, syscall.ENODEV) {
		return netip.Addr{}, false, fmt.Errorf("cannot remove the network interface %s: %w", LinkName(number), lerr)
	}
	if n.guests[number] {
		delete(n.guests, number)
		n.gen++
		if !n.left {
			if cerr := n.change(n.element("delete", number)); cerr != nil {
				return n.address(number), true, cerr
			}
		}
	}
	return n.address(number), true, nil
}

// rollbackTapLocked rolls back only the TAP created by Open, matching its ifindex
// so a concurrent or pre-existing interface with the same name is never deleted.
func (n *Network) rollbackTapLocked(number, createdIndex int) (addr netip.Addr, flush bool, err error) {
	var gone netlink.LinkNotFoundError
	if createdIndex > 0 {
		lerr := linkDel(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: createdIndex}})
		if lerr != nil && !errors.As(lerr, &gone) && !errors.Is(lerr, syscall.ENODEV) {
			err = fmt.Errorf("cannot remove the network interface %s: %w", LinkName(number), lerr)
		} else {
			flush = true
		}
	}
	if n.guests[number] {
		delete(n.guests, number)
		n.gen++
		err = errors.Join(err, n.change(n.element("delete", number)))
	}
	return n.address(number), flush, err
}

// flushConntrack removes stale kernel connection tracking entries for addr.
// Callers must not hold n.mu so slow conntrack dumps never block DNS or other guests.
func (n *Network) flushConntrack(addr netip.Addr) {
	if !addr.Is4() || !n.subnet.Contains(addr) || addr == n.host {
		return
	}
	// The kernel remembers open connections for days. Its table would fill up, and
	// stray packets would reach the next guest with this address.
	ip := connectionsOf(addr.AsSlice())
	if _, err := conntrackDelete(netlink.ConntrackTable, unix.AF_INET, ip); err != nil {
		n.log.Warn("could not forget the connections of a guest that is gone", "address", net.IP(ip), "error", err)
	}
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
	n.left = true
	n.leaving++
	n.gen++
	n.mu.Unlock()
	if stop := n.stopDNS.Swap(nil); stop != nil {
		(*stop)()
	}
	n.repairMu.Lock()
	defer n.repairMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.leaving--
	n.left = true
	n.listing = ""
	n.loadedProxy = netip.AddrPort{}
	n.ports = ports{}
	n.gen++
	_, err := run(noRules, "nft", "-f", "-")
	iptErr, fwErr := leaveOthersWith(n.firewalldAdded.Load())
	var stateErr error
	if fwErr == nil {
		n.firewalldAdded.Store(false)
		if statePath := n.firewalldStatePath(); statePath != "" {
			if rmErr := os.Remove(statePath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				stateErr = fmt.Errorf("cannot remove firewalld ownership state: %w", rmErr)
			} else if rmErr == nil {
				stateErr = syncDir(filepath.Dir(statePath))
			}
		}
	}
	return errors.Join(err, removeHost(), iptErr, fwErr, stateErr)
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
		n.repairWith(ctx)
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
	n.repairWith(context.Background())
}

func (n *Network) repairWith(ctx context.Context) {
	n.repairMu.Lock()
	defer n.repairMu.Unlock()
	n.mu.Lock()
	left := n.left
	n.mu.Unlock()
	if left || ctx.Err() != nil {
		return
	}
	n.coexist()
	n.mu.Lock()
	left = n.left
	want := n.listing
	wantGen := n.gen
	wantSets := n.policySets()
	n.mu.Unlock()
	if left || ctx.Err() != nil {
		return
	}
	have := list() // it takes a while, and new guests should not have to wait
	var haveSets policySets
	var setsErr error
	if have == want && want != "" {
		haveSets, setsErr = listPolicySets()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.left || ctx.Err() != nil {
		return
	}
	if have != want && want == n.listing {
		n.log.Warn("somebody has changed the firewall rules for guests, restoring them")
		n.listing = ""
		n.gen++
	} else if have == want && want != "" && wantGen == n.gen {
		if setsErr != nil {
			n.log.Warn("somebody has changed the firewall rules for guests, restoring them", "error", setsErr)
			n.listing = ""
			n.gen++
		} else if drift := comparePolicySets(wantSets, haveSets); drift != nil {
			n.log.Warn("somebody has changed the firewall rules for guests, restoring them", "sets", strings.Join(drift, ","))
			if err := n.reconcileSets(drift); err != nil {
				n.log.Error("could not restore firewall sets for guests, reloading all rules", "error", err)
				n.listing = ""
				n.gen++
			}
		}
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
