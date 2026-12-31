//go:build unix

package tart

import (
	"bytes"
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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

// policy is what Softnet lets a guest do, in the language of its options --allow
// and --block. Without a rule, a guest reaches the internet and every port of its
// gateway, which is this Mac. The gateway has another address in the network of each
// VM. A rule for a port wins over one for an address, a longer prefix over a shorter
// one, and otherwise a block.
type policy struct {
	Allow []string `json:"allow"`
	Block []string `json:"block"`
}

func allowedProxy(r api.Reach, own []netip.Prefix) (netip.AddrPort, bool) {
	if vm.ProxyEndpoint(r.AllowProxy, r.Block) {
		for _, a := range own {
			if a.Addr() == r.AllowProxy.Addr() {
				return netip.AddrPort{}, false
			}
		}
		return *r.AllowProxy, true
	}
	return netip.AddrPort{}, false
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

// newPolicy lets guests reach the agent's port and the DNS server of macOS on
// their gateway, the internet and what is allowed. own are the addresses of this
// Mac with their networks.
func newPolicy(port int, r api.Reach, own []netip.Prefix) policy {
	p := policy{
		Allow: []string{
			fmt.Sprintf("out proto tcp @host port %d", port),
			"out proto udp @host port 53",
			"out proto tcp @host port 53",
			"in proto tcp @host", // the agent connects to guests
		},
		Block: []string{"out @host"},
	}
	if ap, ok := allowedProxy(r, own); ok {
		p.Allow = append(p.Allow, fmt.Sprintf("out proto tcp %s/32 port %d", ap.Addr(), ap.Port()))
		if int(ap.Port()) != port && ap.Port() != 53 {
			// Guard against a future VM's dynamic @host address matching the proxy IP.
			p.Block = append(p.Block, fmt.Sprintf("out proto tcp @host port %d", ap.Port()))
		}
	}
	for _, n := range r.Allow {
		p.Allow = append(p.Allow, "out "+n.String())
	}
	// Softnet knows most of the reserved networks, but not multicast. Those of this
	// Mac need not be reserved: universities and older companies have public addresses.
	closed := slices.Concat(vm.Reserved, r.Block)
	for _, a := range own {
		closed = append(closed, a.Masked())
		if alone := netip.PrefixFrom(a.Addr(), a.Addr().BitLen()); vm.Within(alone, r.Allow) && !slices.Contains(r.Allow, alone) {
			p.Block = append(p.Block, "out "+alone.String())
		}
	}
	for i, n := range closed {
		if !vm.Within(n, r.Allow) && !vm.Within(n, closed[:i]) {
			p.Block = append(p.Block, "out "+n.String())
		}
	}
	// Not from everywhere: Softnet forgets idle connections after some minutes, and
	// only without a rule for them it still passes what the other side sends then.
	// Keep RFC1918 blocked unconditionally; also block non-RFC1918 local/CGNAT/
	// blocked networks unless they overlap an allowed network or allowed proxy.
	rfc1918 := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
	inBlocked := slices.Clone(rfc1918)
	for _, n := range rfc1918 {
		p.Block = append(p.Block, "in proto tcp "+n.String(), "in proto udp "+n.String())
	}
	proxy, hasProxy := allowedProxy(r, own)
	extraIn := []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}
	for _, a := range own {
		extraIn = append(extraIn, a.Masked())
	}
	extraIn = append(extraIn, r.Block...)
	for _, n := range extraIn {
		n = n.Masked()
		if !n.Addr().Is4() || n.Bits() == 0 || vm.Within(n, inBlocked) {
			continue
		}
		if hasProxy && n.Contains(proxy.Addr()) {
			continue
		}
		if slices.ContainsFunc(r.Allow, func(a netip.Prefix) bool { return n.Overlaps(a.Masked()) }) {
			continue
		}
		inBlocked = append(inBlocked, n)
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

func withoutBridgeProxy(r api.Reach, bridges []netip.Prefix) api.Reach {
	if r.AllowProxy == nil {
		return r
	}
	addr := r.AllowProxy.Addr().Unmap()
	for _, p := range bridges {
		if p.Contains(addr) {
			r.AllowProxy = nil
			return r
		}
	}
	return r
}

func (b *Backend) policy() (policy, error) {
	p, _, err := b.policyWithGen()
	return p, err
}

func (b *Backend) policyWithGen() (policy, uint64, error) {
	b.mu.Lock()
	port, gen, reach, listOwn, listBridges := b.port, b.configGen, cloneReach(b.reach), b.listOwn, b.listBridges
	b.mu.Unlock()
	if listOwn == nil {
		listOwn = ownAddresses
	}
	own, err := listOwn()
	if err != nil {
		return policy{}, gen, fmt.Errorf("cannot tell which addresses this Mac has: %w", err)
	}
	if reach.AllowProxy != nil {
		if listBridges == nil {
			listBridges = bridgePrefixes
		}
		bridges, err := listBridges()
		if err != nil {
			return policy{}, gen, fmt.Errorf("cannot tell which bridge addresses this Mac has: %w", err)
		}
		reach = withoutBridgeProxy(reach, bridges)
	}
	return newPolicy(port, reach, own), gen, nil
}

func bridgePrefixes() ([]netip.Prefix, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, i := range interfaces {
		if !vmBridge.MatchString(i.Name) {
			continue
		}
		all, err := addresses(i)
		if err != nil {
			return nil, err
		}
		for _, p := range all {
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// ownAddresses returns the IPv4 addresses of this Mac with their networks, except
// in the networks of its VMs.
func ownAddresses() ([]netip.Prefix, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var own []netip.Prefix
	for _, i := range interfaces {
		if i.Flags&net.FlagLoopback != 0 || vmBridge.MatchString(i.Name) {
			continue
		}
		all, err := addresses(i)
		if err != nil {
			return nil, err
		}
		own = append(own, all...)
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

const (
	defaultControlTimeout  = 5 * time.Second
	defaultControlSyncWait = 30 * time.Second
	maxControlResponse     = 64 << 10
)

// configLock is a zero-value-usable mutex supporting context-aware waiting.
type configLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *configLock) init() {
	l.once.Do(func() { l.ch = make(chan struct{}, 1) })
}

func (l *configLock) Lock() {
	l.init()
	l.ch <- struct{}{}
}

func (l *configLock) Unlock() {
	<-l.ch
}

func (l *configLock) LockContext(ctx context.Context) error {
	l.init()
	select {
	case l.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type rpcResponse struct {
	ID    json.RawMessage           `json:"id"`
	Error *struct{ Message string } `json:"error"`
}

func normalizeRPCID(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if unq, err := strconv.Unquote(s); err == nil {
		return unq
	}
	return s
}

func isControlTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// control is the agent's end of the channel on which Softnet takes a new policy
// for a running VM. It ends with the agent; Softnet then keeps the policy it has.
type control struct {
	conn    net.Conn
	timeout time.Duration // 0 uses defaultControlTimeout

	mu      sync.Mutex
	sent    policy
	gen     uint64 // configGen corresponding to the last confirmed policy
	nextID  uint64
	stale   int    // timed-out requests whose replies may still arrive
	pending []byte // unread/partial JSON bytes preserved across timeouts
}

// newControl also returns the end that Tart hands on to Softnet.
func (b *Backend) newControl() (*control, *os.File, error) {
	p, gen, err := b.policyWithGen()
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
	return &control{conn: conn, sent: p, gen: gen}, theirs, nil
}

func (c *control) needsSync(gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stale > 0 || c.gen < gen
}

func (c *control) readResponse() (resp rpcResponse, fatal bool, err error) {
	for {
		if len(c.pending) > 0 {
			dec := json.NewDecoder(bytes.NewReader(c.pending))
			var out rpcResponse
			derr := dec.Decode(&out)
			if derr == nil {
				consumed := int(dec.InputOffset())
				remaining := c.pending[consumed:]
				if len(remaining) == 0 {
					c.pending = nil
				} else {
					c.pending = append(c.pending[:0], remaining...)
				}
				return out, false, nil
			}
			if derr != io.EOF && !errors.Is(derr, io.ErrUnexpectedEOF) {
				return rpcResponse{}, true, derr
			}
		}
		if len(c.pending) >= maxControlResponse {
			return rpcResponse{}, true, errors.New("softnet control response exceeds limit")
		}
		var tmp [4096]byte
		limit := min(len(tmp), maxControlResponse-len(c.pending))
		n, rerr := c.conn.Read(tmp[:limit])
		if n > 0 {
			c.pending = append(c.pending, tmp[:n]...)
		}
		if rerr != nil {
			if isControlTimeout(rerr) {
				return rpcResponse{}, false, rerr
			}
			return rpcResponse{}, true, rerr
		}
	}
}

// set sends a policy unless Softnet has it already: a new one makes it forget all
// connections, and those from the guest to the agent would break.
func (c *control) set(p policy) error {
	_, err := c.setPolicy(p, 0)
	return err
}

// setPolicy sends p to Softnet and reports whether any error is fatal to the
// control socket. Timeouts and JSON-RPC application errors keep the socket live
// so subsequent Configure calls can retry and drain stale replies.
func (c *control) setPolicy(p policy, gen uint64) (fatal bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.equal(c.sent) && c.stale == 0 {
		if gen > c.gen {
			c.gen = gen
		}
		return false, nil
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = defaultControlTimeout
	}
	_ = c.conn.SetDeadline(time.Now().Add(timeout))
	reqID := "1"
	if c.stale > 0 {
		if c.nextID == 0 {
			c.nextID = 1
		}
		c.nextID++
		reqID = strconv.FormatUint(c.nextID, 10)
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": reqID, "method": "softnet.policy.set", "params": p,
	})
	if err != nil {
		return true, err
	}
	payload = append(payload, '\n')
	if n, err := c.conn.Write(payload); err != nil {
		return !(n == 0 && isControlTimeout(err)), err
	}
	for {
		answer, readFatal, rerr := c.readResponse()
		if rerr != nil {
			if !readFatal && isControlTimeout(rerr) {
				c.stale++
				return false, rerr
			}
			return true, rerr
		}
		if c.stale > 0 {
			if normalizeRPCID(answer.ID) != reqID {
				// Late reply to an earlier timed-out request; keep reading for reqID.
				continue
			}
			c.stale = 0
		}
		if answer.Error != nil {
			return false, errors.New(answer.Error.Message)
		}
		c.sent = p
		if gen > c.gen {
			c.gen = gen
		}
		c.stale = 0
		return false, nil
	}
}

func (b *Backend) dropControl(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.controls[name]; c != nil {
		c.conn.Close()
		delete(b.controls, name)
	}
}

func (b *Backend) dropControlIf(name string, target *control) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.controls[name]; c == target {
		c.conn.Close()
		delete(b.controls, name)
	}
}

func (b *Backend) syncBootedControl(name string, c *control) error {
	return b.syncBootedControlContext(context.Background(), name, c)
}

func (b *Backend) syncBootedControlContext(ctx context.Context, name string, c *control) error {
	waitCtx, cancel := context.WithTimeout(ctx, defaultControlSyncWait)
	defer cancel()
	if err := b.configMu.LockContext(waitCtx); err != nil {
		return fmt.Errorf("could not wait to sync network rules for booted VM %s: %w", name, err)
	}
	defer b.configMu.Unlock()
	b.mu.Lock()
	live := b.controls[name] == c
	gen := b.configGen
	hasProxy := b.reach.AllowProxy != nil
	b.mu.Unlock()
	if !live {
		return fmt.Errorf("lost network control of %s during boot", name)
	}
	if !c.needsSync(gen) && !hasProxy {
		return nil
	}
	p, pgen, err := b.policyWithGen()
	if err != nil {
		if b.o.Log != nil {
			b.o.Log.Warn("could not compute network rules for booted VM", "vm", name, "error", err)
		}
		return fmt.Errorf("could not compute network rules for booted VM %s: %w", name, err)
	}
	fatal, err := c.setPolicy(p, pgen)
	if fatal {
		b.dropControlIf(name, c)
	}
	if err != nil {
		if b.o.Log != nil {
			b.o.Log.Warn("could not sync network rules after VM boot", "vm", name, "fatal", fatal, "error", err)
		}
		return fmt.Errorf("could not sync network rules for booted VM %s: %w", name, err)
	}
	return nil
}

// Configure sets which networks guests may reach. The agent calls it all the time,
// so this also notices when the Mac gets another address. A VM that an earlier agent
// started keeps the policy of that time until its job ends.
func (b *Backend) Configure(_ context.Context, r api.Reach) error {
	b.configMu.Lock()
	defer b.configMu.Unlock()
	b.mu.Lock()
	b.reach = cloneReach(r)
	b.configGen++
	controls := map[string]*control{}
	for name, c := range b.controls {
		controls[name] = c
	}
	b.mu.Unlock()
	p, gen, err := b.policyWithGen()
	if err != nil {
		return err // the VMs keep the rules they have
	}
	var errs []error
	for name, c := range controls {
		fatal, err := c.setPolicy(p, gen)
		if err != nil {
			if fatal {
				b.dropControlIf(name, c)
				errs = append(errs, fmt.Errorf("the VM %s keeps its network rules until it ends: %w", name, err))
			} else {
				errs = append(errs, fmt.Errorf("could not update network rules of VM %s (will retry): %w", name, err))
			}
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
