//go:build unix

package tart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// policy is what Softnet lets a guest do, in the language of its options --allow
// and --block. Without a rule, a guest reaches the internet and every port of its
// gateway, which is this Mac, but no private network. The gateway has another
// address in the network of each VM. A rule for a port wins over one for an
// address, a longer prefix over a shorter one, and otherwise a block.
type policy struct {
	Allow []string `json:"allow"`
	Block []string `json:"block"`
}

var privateNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// newPolicy lets guests reach the agent's port and the DNS server of macOS on
// their gateway, the internet and the networks in private. own are the addresses
// of this Mac.
func newPolicy(port int, private []netip.Prefix, own []netip.Addr) policy {
	p := policy{
		Allow: []string{
			fmt.Sprintf("out proto tcp @host port %d", port),
			"out proto udp @host port 53",
			"out proto tcp @host port 53",
			"in proto tcp @host", // the agent connects to guests
		},
		Block: []string{"out @host"},
	}
	for _, n := range private {
		p.Allow = append(p.Allow, "out "+n.String())
	}
	for _, a := range own {
		alone := netip.PrefixFrom(a, a.BitLen())
		reachable := !slices.ContainsFunc(privateNetworks, func(n netip.Prefix) bool { return n.Contains(a) }) ||
			slices.ContainsFunc(private, func(n netip.Prefix) bool { return n.Contains(a) })
		if reachable && !slices.Contains(private, alone) {
			p.Block = append(p.Block, "out "+alone.String())
		}
	}
	// Not from everywhere: Softnet forgets idle connections after some minutes, and
	// only without a rule for them it still passes what the other side sends then.
	for _, n := range privateNetworks {
		p.Block = append(p.Block, "in proto tcp "+n.String(), "in proto udp "+n.String())
	}
	return p
}

func (p policy) equal(q policy) bool {
	return slices.Equal(p.Allow, q.Allow) && slices.Equal(p.Block, q.Block)
}

// flags are the arguments of `tart run` for a VM that starts with this policy and
// gets later ones through the file descriptor fd.
func (p policy) flags(fd int) []string {
	return []string{
		"--net-softnet",
		"--net-softnet-allow=" + strings.Join(p.Allow, ","),
		"--net-softnet-block=" + strings.Join(p.Block, ","),
		fmt.Sprintf("--net-softnet-control-fd=%d", fd),
	}
}

func (b *Backend) policy() (policy, error) {
	own, err := ownAddresses()
	if err != nil {
		return policy{}, fmt.Errorf("cannot tell which addresses this Mac has: %w", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return newPolicy(b.port, b.private, own), nil
}

// ownAddresses returns the IPv4 addresses of this Mac, except in the networks of
// its VMs.
func ownAddresses() ([]netip.Addr, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var own []netip.Addr
	for _, i := range interfaces {
		if i.Flags&net.FlagLoopback != 0 || vmBridge.MatchString(i.Name) {
			continue
		}
		all, err := addresses(i)
		if err != nil {
			return nil, err
		}
		for _, p := range all {
			own = append(own, p.Addr())
		}
	}
	return own, nil
}

// addresses returns the IPv4 addresses of an interface with their networks.
func addresses(i net.Interface) ([]netip.Prefix, error) {
	all, err := i.Addrs()
	var found []netip.Prefix
	for _, a := range all {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && p.Addr().IsGlobalUnicast() {
			found = append(found, p)
		}
	}
	return found, err
}

// control is the agent's end of the channel on which Softnet takes a new policy
// for a running VM. It ends with the agent; Softnet then keeps the policy it has.
type control struct {
	conn net.Conn

	mu   sync.Mutex
	sent policy
}

// newControl also returns the end that Tart hands on to Softnet.
func (b *Backend) newControl() (*control, *os.File, error) {
	p, err := b.policy()
	if err != nil {
		return nil, nil, err
	}
	ours, theirs, err := socketPair()
	if err != nil {
		return nil, nil, err
	}
	defer ours.Close() // FileConn makes a copy
	conn, err := net.FileConn(ours)
	if err != nil {
		theirs.Close()
		return nil, nil, err
	}
	return &control{conn: conn, sent: p}, theirs, nil
}

// set sends a policy unless Softnet has it already: a new one makes it forget all
// connections, and those from the guest to the agent would break.
func (c *control) set(p policy) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.equal(c.sent) {
		return nil
	}
	_ = c.conn.SetDeadline(time.Now().Add(5 * time.Second)) // writing fails, too, if this does
	err := json.NewEncoder(c.conn).Encode(map[string]any{
		"jsonrpc": "2.0", "id": "1", "method": "softnet.policy.set", "params": p,
	})
	if err != nil {
		return err
	}
	var answer struct{ Error *struct{ Message string } }
	if err := json.NewDecoder(io.LimitReader(c.conn, 64<<10)).Decode(&answer); err != nil {
		return err
	}
	if answer.Error != nil {
		return errors.New(answer.Error.Message)
	}
	c.sent = p
	return nil
}

func (b *Backend) dropControl(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.controls[name]; c != nil {
		c.conn.Close()
		delete(b.controls, name)
	}
}

// Configure sets which private networks guests may reach. The agent calls it all
// the time, so this also notices when the Mac gets another address. A VM that an
// earlier agent started keeps the policy of that time until its job ends.
func (b *Backend) Configure(_ context.Context, allowPrivate []string) error {
	var private []netip.Prefix
	var errs []error
	for _, s := range allowPrivate {
		n, err := netip.ParsePrefix(s)
		if a, err2 := netip.ParseAddr(s); err != nil && err2 == nil {
			n, err = a.Prefix(a.BitLen())
		}
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("network.allow_private: %w", err))
		case n.Addr().Is4(): // guests have no IPv6
			private = append(private, n.Masked())
		}
	}
	b.mu.Lock()
	b.private = private
	controls := map[string]*control{}
	for name, c := range b.controls {
		controls[name] = c
	}
	b.mu.Unlock()
	p, err := b.policy()
	if err != nil {
		return errors.Join(append(errs, err)...) // the VMs keep the rules they have
	}
	for name, c := range controls {
		if err := c.set(p); err != nil {
			b.dropControl(name)
			errs = append(errs, fmt.Errorf("the VM %s keeps its network rules until it ends: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// Listen opens the port for guests on all interfaces, because the ones of VMs come
// and go with the VMs. Accept closes the connections of everybody else.
func (b *Backend) Listen(ctx context.Context, port int) (net.Listener, string, error) {
	if err := b.prepare(); err != nil {
		return nil, "", err
	}
	l, err := new(net.ListenConfig).Listen(ctx, "tcp4", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, "", err
	}
	port = l.Addr().(*net.TCPAddr).Port
	b.mu.Lock()
	b.port = port
	b.mu.Unlock()
	// The guest program puts the address of its gateway in place of _gateway.
	return &listener{Listener: l, bridges: map[string]bridge{}}, fmt.Sprintf("http://_gateway:%d", port), nil
}

// macOS gives the networks of VMs interfaces called bridge100 and up. Internet
// Sharing gets such an interface as well. Only its members tell them apart: VMs are
// attached through vmenet0 and up.
var (
	vmBridge = regexp.MustCompile(`^bridge[1-9][0-9]{2,}$`)
	member   = regexp.MustCompile(`(?m)^\s+member: (\S+)`)
	vmMember = regexp.MustCompile(`^vmenet[0-9]+$`)
)

type listener struct {
	net.Listener
	bridges map[string]bridge // by name of the interface; only Accept uses it
}

type bridge struct {
	forVMs  bool
	checked time.Time
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.fromVM(c) {
			return c, nil
		}
		c.Close()
	}
}

func (l *listener) fromVM(c net.Conn) bool {
	local, err1 := netip.ParseAddrPort(c.LocalAddr().String())
	remote, err2 := netip.ParseAddrPort(c.RemoteAddr().String())
	interfaces, err3 := net.Interfaces()
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	for _, i := range interfaces {
		if !vmBridge.MatchString(i.Name) {
			continue
		}
		all, _ := addresses(i)
		for _, p := range all {
			if p.Addr() == local.Addr() {
				return sameNetwork(p, remote.Addr()) && l.forVMs(i.Name)
			}
		}
	}
	return false
}

// sameNetwork says whether a guest can have the address remote behind an interface
// with the address own. macOS would take a packet for own from every interface, but
// the answer to such an address only goes to a VM.
func sameNetwork(own netip.Prefix, remote netip.Addr) bool {
	return own.Contains(remote) && remote != own.Addr()
}

func (l *listener) forVMs(name string) bool {
	b := l.bridges[name]
	if b.checked.IsZero() || time.Since(b.checked) > 5*time.Second {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, "ifconfig", name).Output()
		b = bridge{forVMs: onlyVMs(string(out)), checked: time.Now()}
		l.bridges[name] = b
	}
	return b.forVMs
}

// onlyVMs reads what ifconfig prints about a bridge.
func onlyVMs(output string) bool {
	members := member.FindAllStringSubmatch(output, -1)
	for _, m := range members {
		if !vmMember.MatchString(m[1]) {
			return false
		}
	}
	return len(members) > 0
}
