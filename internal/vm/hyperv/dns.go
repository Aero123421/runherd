package hyperv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/time/rate"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

const (
	defaultDNSPort          = 53
	maxDNSQueries           = 256
	maxDNSPacket            = 1232
	upstreamTTL             = 2 * time.Second
	defaultDNSUDPRate       = 100
	defaultDNSUDPBurst      = 200
	defaultMaxDNSTCPConns   = 64
	defaultMaxGuestTCPConns = 16
	defaultMaxDNSTCPQueries = 64
	defaultDNSTCPIdle       = 10 * time.Second
	dnsTCPReadTimeout       = 5 * time.Second
	dnsTCPWriteTimeout      = 5 * time.Second
	maxTrackedDNSGuests     = 1024
	dnsGuestTTL             = 2 * time.Minute
)

type dnsGuestState struct {
	busy int
	lim  *rate.Limiter
	last time.Time
}

// dnsForwarder answers guest DNS queries on the agent's internal switch address
// (host:53) and forwards them to the host's current upstream resolvers. Guests keep
// a fixed DNS address across host network switches and when starting without a
// public internet route.
type dnsForwarder struct {
	log         *slog.Logger
	host        netip.Addr
	port        int
	subnet      netip.Prefix
	unprotected bool
	look        func() (surroundings, error)
	configured  []string
	reach       func() api.Reach
	complain    rate.Sometimes

	// Optional hooks/overrides for tests.
	serverAddrs      func() []string
	retryFn          func(context.Context, func() error) error
	activateFn       func(*dns.Server) error
	udpRate          rate.Limit
	udpBurst         int
	maxTCPConns      int
	maxGuestTCPConns int
	maxTCPQueries    int
	tcpIdleTimeout   time.Duration

	// Guarded by mu.
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	stopCtx func() bool
	udp     *dns.Server
	tcp     *dns.Server
	gen     uint64
	failed  bool
	onExit  func()
	onDone  func(gen uint64)
	closed  bool
	serveWG sync.WaitGroup

	// Guarded by stateMu.
	stateMu      sync.Mutex
	guests       map[netip.Addr]*dnsGuestState
	cachedAt     time.Time
	cachedLook   surroundings
	cachedHave   bool
	cachedUp     []string
	lastUpstream []string
}

func newDNSForwarder(ctx context.Context, b *Backend, port int) *dnsForwarder {
	if port <= 0 {
		port = defaultDNSPort
	}
	fctx, cancel := context.WithCancel(ctx)
	d := &dnsForwarder{
		log:         b.Log,
		host:        b.host,
		port:        port,
		subnet:      b.subnet,
		unprotected: b.Network.Unprotected,
		look:        b.look,
		configured:  slices.Clone(b.Network.DNS),
		reach: func() api.Reach {
			b.mu.Lock()
			defer b.mu.Unlock()
			return cloneReach(b.reach)
		},
		complain:         rate.Sometimes{Interval: time.Minute},
		udpRate:          defaultDNSUDPRate,
		udpBurst:         defaultDNSUDPBurst,
		maxTCPConns:      defaultMaxDNSTCPConns,
		maxGuestTCPConns: defaultMaxGuestTCPConns,
		maxTCPQueries:    defaultMaxDNSTCPQueries,
		tcpIdleTimeout:   defaultDNSTCPIdle,
		ctx:              fctx,
		cancel:           cancel,
		guests:           map[netip.Addr]*dnsGuestState{},
	}
	d.mu.Lock()
	d.onExit = func() {
		b.mu.Lock()
		if b.dns == d {
			b.reopenDNS = true
		}
		b.mu.Unlock()
	}
	d.stopCtx = context.AfterFunc(ctx, func() { _ = d.close() })
	d.mu.Unlock()
	return d
}

func (d *dnsForwarder) needsReopen() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed && d.failed
}

// temporaryError wraps a non-fatal socket error (such as EMSGSIZE/WSAEMSGSIZE)
// so miekg/dns keeps serving subsequent packets instead of exiting its read loop.
type temporaryError struct{ error }

func (e temporaryError) Timeout() bool   { return false }
func (e temporaryError) Temporary() bool { return true }
func (e temporaryError) Unwrap() error   { return e.error }

func isMsgSizeError(err error) bool {
	if errors.Is(err, syscall.EMSGSIZE) {
		return true
	}
	return runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10040)) // WSAEMSGSIZE
}

type dnsReader struct{ dns.Reader }

func (r dnsReader) ReadUDP(conn *net.UDPConn, timeout time.Duration) ([]byte, *dns.SessionUDP, error) {
	m, s, err := r.Reader.ReadUDP(conn, timeout)
	if isMsgSizeError(err) {
		return nil, nil, temporaryError{err}
	}
	return m, s, err
}

func (r dnsReader) ReadPacketConn(conn net.PacketConn, timeout time.Duration) ([]byte, net.Addr, error) {
	pcr, ok := r.Reader.(dns.PacketConnReader)
	if !ok {
		return nil, nil, errors.New("DNS reader does not implement PacketConnReader")
	}
	m, addr, err := pcr.ReadPacketConn(conn, timeout)
	if isMsgSizeError(err) {
		return nil, nil, temporaryError{err}
	}
	return m, addr, err
}

func (d *dnsForwarder) startServer(s *dns.Server, proto, addr string) error {
	return d.startServerGen(s, proto, addr, 0)
}

func (d *dnsForwarder) startServerGen(s *dns.Server, proto, addr string, gen uint64) error {
	started := make(chan struct{})
	startErr := make(chan error, 1)
	var ready atomic.Bool
	s.NotifyStartedFunc = sync.OnceFunc(func() {
		ready.Store(true)
		close(started)
	})
	activate := d.activateFn
	if activate == nil {
		activate = (*dns.Server).ActivateAndServe
	}
	d.serveWG.Add(1)
	go func() {
		defer d.serveWG.Done()
		err := activate(s)
		if !ready.Load() {
			startErr <- err
			return
		}
		var notify func()
		var done func(uint64)
		d.mu.Lock()
		unexpected := !d.closed && d.ctx.Err() == nil && d.gen == gen && (d.udp == s || d.tcp == s)
		if unexpected {
			d.failed = true
			notify = d.onExit
		}
		done = d.onDone
		d.mu.Unlock()
		if unexpected {
			if err != nil {
				d.log.Error("guests get no more answers from DNS", "proto", proto, "error", err)
			} else {
				d.log.Error("guests get no more answers from DNS", "proto", proto, "error", "DNS server exited unexpectedly")
			}
			if notify != nil {
				notify()
			}
		}
		if done != nil {
			done(gen)
		}
	}()
	select {
	case <-started:
		return nil
	case err := <-startErr:
		if err == nil {
			err = errors.New("DNS server stopped before starting")
		}
		return fmt.Errorf("cannot start %s DNS server on %s: %w", proto, addr, err)
	}
}

type limitedTCPListener struct {
	net.Listener
	mu       sync.Mutex
	total    int
	maxTotal int
	perGuest map[netip.Addr]int
	maxGuest int
}

func newLimitedTCPListener(inner net.Listener, maxTotal, maxGuest int) *limitedTCPListener {
	return &limitedTCPListener{
		Listener: inner,
		maxTotal: maxTotal,
		maxGuest: maxGuest,
		perGuest: map[netip.Addr]int{},
	}
}

type limitedConn struct {
	net.Conn
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

func (l *limitedTCPListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		var guest netip.Addr
		if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
			guest = ap.Addr().Unmap()
		}
		l.mu.Lock()
		if (l.maxTotal > 0 && l.total >= l.maxTotal) || (l.maxGuest > 0 && l.perGuest[guest] >= l.maxGuest) {
			l.mu.Unlock()
			_ = c.Close()
			continue
		}
		l.total++
		l.perGuest[guest]++
		l.mu.Unlock()
		release := sync.OnceFunc(func() {
			l.mu.Lock()
			l.total--
			if l.perGuest[guest]--; l.perGuest[guest] == 0 {
				delete(l.perGuest, guest)
			}
			l.mu.Unlock()
		})
		return &limitedConn{Conn: c, release: release}, nil
	}
}

// reopen starts (or restarts after switch loss) the UDP and TCP DNS listeners.
func (d *dnsForwarder) reopen() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.gen++
	gen := d.gen
	oldUDP, oldTCP := d.udp, d.tcp
	d.udp, d.tcp = nil, nil
	if oldUDP != nil {
		_ = oldUDP.Shutdown()
	}
	if oldTCP != nil {
		_ = oldTCP.Shutdown()
	}
	d.failed = true
	retryFn := d.retryFn
	if retryFn == nil {
		retryFn = retry
	}
	addr := net.JoinHostPort(d.host.String(), strconv.Itoa(d.port))
	var packets net.PacketConn
	var bindErr error
	if err := retryFn(d.ctx, func() error {
		packets, bindErr = (&net.ListenConfig{}).ListenPacket(d.ctx, "udp4", addr)
		if runtime.GOOS != "windows" && errors.Is(bindErr, os.ErrPermission) {
			return nil
		}
		return bindErr
	}); err != nil {
		return fmt.Errorf("cannot open UDP DNS port %s for guests: %w", addr, err)
	}
	if bindErr != nil {
		return fmt.Errorf("cannot open UDP DNS port %s for guests: %w", addr, bindErr)
	}
	var tcpListener net.Listener
	if err := retryFn(d.ctx, func() error {
		tcpListener, bindErr = (&net.ListenConfig{}).Listen(d.ctx, "tcp4", addr)
		if runtime.GOOS != "windows" && errors.Is(bindErr, os.ErrPermission) {
			return nil
		}
		return bindErr
	}); err != nil {
		_ = packets.Close()
		return fmt.Errorf("cannot open TCP DNS port %s for guests: %w", addr, err)
	}
	if bindErr != nil {
		_ = packets.Close()
		return fmt.Errorf("cannot open TCP DNS port %s for guests: %w", addr, bindErr)
	}
	udpSrv := &dns.Server{
		PacketConn:     packets,
		Handler:        d,
		UDPSize:        dns.MaxMsgSize,
		DecorateReader: func(r dns.Reader) dns.Reader { return dnsReader{r} },
	}
	maxTotal := d.maxTCPConns
	if maxTotal <= 0 {
		maxTotal = defaultMaxDNSTCPConns
	}
	maxGuest := d.maxGuestTCPConns
	if maxGuest <= 0 {
		maxGuest = defaultMaxGuestTCPConns
	}
	maxQueries := d.maxTCPQueries
	if maxQueries <= 0 {
		maxQueries = defaultMaxDNSTCPQueries
	}
	idleTimeout := d.tcpIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultDNSTCPIdle
	}
	limitedListener := newLimitedTCPListener(tcpListener, maxTotal, maxGuest)
	tcpSrv := &dns.Server{
		Listener:      limitedListener,
		Handler:       d,
		MaxTCPQueries: maxQueries,
		ReadTimeout:   dnsTCPReadTimeout,
		WriteTimeout:  dnsTCPWriteTimeout,
		IdleTimeout:   func() time.Duration { return idleTimeout },
	}
	if err := d.startServerGen(udpSrv, "UDP", addr, gen); err != nil {
		_ = packets.Close()
		_ = tcpListener.Close()
		return err
	}
	d.udp = udpSrv
	if err := d.startServerGen(tcpSrv, "TCP", addr, gen); err != nil {
		d.gen++
		d.udp = nil
		_ = udpSrv.Shutdown()
		_ = tcpListener.Close()
		return err
	}
	d.tcp = tcpSrv
	d.failed = false
	return nil
}

func (d *dnsForwarder) close() error {
	d.cancel()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.failed = false
	d.gen++
	stopCtx := d.stopCtx
	udpSrv, tcpSrv := d.udp, d.tcp
	d.udp, d.tcp = nil, nil
	d.mu.Unlock()
	if stopCtx != nil {
		stopCtx()
	}
	var err error
	if udpSrv != nil {
		err = errors.Join(err, udpSrv.Shutdown())
	}
	if tcpSrv != nil {
		err = errors.Join(err, tcpSrv.Shutdown())
	}
	return err
}

// refresh forces the next DNS lookup to re-read the host's network adapters.
func (d *dnsForwarder) refresh() {
	d.stateMu.Lock()
	d.cachedAt = time.Time{}
	d.stateMu.Unlock()
}

var windowsAutoDNS = [3]netip.Addr{
	netip.MustParseAddr("fec0:0:0:ffff::1"),
	netip.MustParseAddr("fec0:0:0:ffff::2"),
	netip.MustParseAddr("fec0:0:0:ffff::3"),
}

// isWindowsAutoDNS reports whether a is one of the deprecated site-local DNS
// placeholder addresses Windows returns from GetAdaptersAddresses(AF_UNSPEC).
func isWindowsAutoDNS(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	for _, p := range windowsAutoDNS {
		if a == p {
			return true
		}
	}
	return false
}

// forwardServers returns upstream host DNS servers formatted as host:port.
// Because the host agent sends the query (not the guest), loopback and IPv6
// resolvers are allowed. When no public internet route exists (uplink == nil) or
// the uplink has no usable DNS servers after filtering, DNS servers on active
// non-guest adapters are used so startup succeeds and switches cleanly once a
// usable uplink appears.
func forwardServers(configured []string, s surroundings, guests netip.Prefix) []string {
	var out []string
	var seen []netip.Addr
	add := func(raw []netip.Addr) {
		for _, a := range raw {
			a = a.Unmap()
			if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() || isWindowsAutoDNS(a) || guests.Contains(a) {
				continue
			}
			if a.Is6() && a.IsLinkLocalUnicast() && a.Zone() == "" {
				continue
			}
			if slices.Contains(seen, a) || len(out) >= 8 {
				continue
			}
			seen = append(seen, a)
			out = append(out, net.JoinHostPort(a.String(), "53"))
		}
	}
	if len(configured) > 0 {
		var raw []netip.Addr
		for _, text := range configured {
			if a, err := netip.ParseAddr(text); err == nil {
				raw = append(raw, a)
			}
		}
		add(raw)
		return out
	}
	if s.uplink != nil {
		add(s.uplink.DNS)
	}
	if len(out) == 0 {
		for _, a := range s.adapters {
			if isGuestSwitch(a, guests) {
				continue
			}
			add(a.DNS)
		}
	}
	return out
}

func isGuestSwitch(a adapter, guests netip.Prefix) bool {
	if strings.HasPrefix(a.Name, "vEthernet ("+network+")") {
		return true
	}
	for _, p := range a.Addresses {
		if guests.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

func (d *dnsForwarder) snapshot(force bool) ([]string, surroundings, bool) {
	if d.serverAddrs != nil {
		servers := slices.Clone(d.serverAddrs())
		d.stateMu.Lock()
		d.lastUpstream = slices.Clone(servers)
		s := d.cachedLook
		have := d.cachedHave
		d.stateMu.Unlock()
		return servers, s, have
	}
	d.stateMu.Lock()
	if !force && d.cachedHave && time.Since(d.cachedAt) < upstreamTTL {
		up := slices.Clone(d.cachedUp)
		s := d.cachedLook
		d.stateMu.Unlock()
		return up, s, true
	}
	d.stateMu.Unlock()

	s, err := d.look()
	if err != nil {
		d.stateMu.Lock()
		up := slices.Clone(d.cachedUp)
		prev := d.cachedLook
		have := d.cachedHave
		d.stateMu.Unlock()
		return up, prev, have
	}
	up := forwardServers(d.configured, s, d.subnet)
	d.stateMu.Lock()
	if !slices.Equal(d.lastUpstream, up) {
		if len(d.lastUpstream) > 0 || len(up) > 0 {
			d.log.Info("guest DNS upstream servers changed", "servers", up)
		}
		d.lastUpstream = slices.Clone(up)
	}
	d.cachedUp = slices.Clone(up)
	d.cachedLook = s
	d.cachedHave = true
	d.cachedAt = time.Now()
	d.stateMu.Unlock()
	return up, s, true
}

func (d *dnsForwarder) ServeDNS(w dns.ResponseWriter, q *dns.Msg) {
	from, _ := netip.ParseAddrPort(w.RemoteAddr().String())
	guest := from.Addr().Unmap()
	_, isUDP := w.RemoteAddr().(*net.UDPAddr)
	now := time.Now()
	d.stateMu.Lock()
	gs := d.guests[guest]
	if gs == nil {
		if len(d.guests) >= maxTrackedDNSGuests {
			for addr, s := range d.guests {
				if s.busy == 0 && now.Sub(s.last) > dnsGuestTTL {
					delete(d.guests, addr)
				}
			}
		}
		if len(d.guests) >= maxTrackedDNSGuests {
			d.stateMu.Unlock()
			return
		}
		r := d.udpRate
		if r <= 0 {
			r = defaultDNSUDPRate
		}
		burst := d.udpBurst
		if burst <= 0 {
			burst = defaultDNSUDPBurst
		}
		gs = &dnsGuestState{lim: rate.NewLimiter(r, burst), last: now}
		d.guests[guest] = gs
	}
	gs.last = now
	if isUDP && !gs.lim.AllowN(now, 1) {
		d.stateMu.Unlock()
		return
	}
	if gs.busy >= maxDNSQueries {
		d.stateMu.Unlock()
		return
	}
	gs.busy++
	d.stateMu.Unlock()
	defer func() {
		d.stateMu.Lock()
		gs.busy--
		gs.last = time.Now()
		d.stateMu.Unlock()
	}()
	if len(q.Question) != 1 {
		a := new(dns.Msg).SetRcode(q, dns.RcodeFormatError)
		_ = w.WriteMsg(a)
		return
	}
	a := d.answer(q)
	a.Compress = true
	size := dns.MinMsgSize
	if o := q.IsEdns0(); o != nil {
		size = min(max(size, int(o.UDPSize())), maxDNSPacket)
		a.SetEdns0(maxDNSPacket, o.Do())
	}
	if isUDP {
		a.Truncate(size)
	}
	_ = w.WriteMsg(a)
}

func (d *dnsForwarder) answer(q *dns.Msg) *dns.Msg {
	ask := q.Question[0]
	ask.Name = strings.ToLower(ask.Name)
	switch {
	case q.Opcode != dns.OpcodeQuery || ask.Qclass != dns.ClassINET || ask.Qtype == dns.TypeAXFR || ask.Qtype == dns.TypeIXFR:
		return new(dns.Msg).SetRcode(q, dns.RcodeRefused)
	case ask.Name == api.CacheHost+".":
		a := new(dns.Msg).SetReply(q)
		a.RecursionAvailable = true
		if ask.Qtype == dns.TypeA {
			a.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   d.host.AsSlice(),
			}}
		}
		return a
	}
	a, s, haveLook, err := d.forward(q)
	if err != nil {
		d.complain.Do(func() { d.log.Warn("could not answer a DNS query of a guest", "name", ask.Name, "error", err) })
		return new(dns.Msg).SetRcode(q, dns.RcodeServerFailure)
	}
	a.Id, a.Question = q.Id, q.Question
	if d.unprotected {
		return a
	}
	if !haveLook {
		// Without adapter information we cannot confirm whether returned addresses overlap host own networks.
		if s2, lookErr := d.look(); lookErr == nil {
			s = s2
			haveLook = true
		} else {
			return new(dns.Msg).SetRcode(q, dns.RcodeServerFailure)
		}
	}
	reach := d.reach()
	filterHints := func(kv *[]dns.SVCBKeyValue) {
		*kv = slices.DeleteFunc(*kv, func(entry dns.SVCBKeyValue) bool {
			switch h := entry.(type) {
			case *dns.SVCBIPv4Hint:
				h.Hint = slices.DeleteFunc(h.Hint, func(ip net.IP) bool {
					addr, ok := netip.AddrFromSlice(ip)
					return !ok || d.hidden(addr, s, reach)
				})
				return len(h.Hint) == 0
			case *dns.SVCBIPv6Hint:
				h.Hint = slices.DeleteFunc(h.Hint, func(ip net.IP) bool {
					addr, ok := netip.AddrFromSlice(ip)
					return !ok || d.hidden(addr, s, reach)
				})
				return len(h.Hint) == 0
			default:
				return false
			}
		})
	}
	hide := func(rr dns.RR) bool {
		var ip net.IP
		switch rr := rr.(type) {
		case *dns.A:
			ip = rr.A
		case *dns.AAAA:
			ip = rr.AAAA
		case *dns.SVCB:
			filterHints(&rr.Value)
			return false
		case *dns.HTTPS:
			filterHints(&rr.Value)
			return false
		default:
			return false
		}
		addr, ok := netip.AddrFromSlice(ip)
		return !ok || d.hidden(addr, s, reach)
	}
	a.Answer = slices.DeleteFunc(a.Answer, hide)
	a.Ns = slices.DeleteFunc(a.Ns, hide)
	a.Extra = slices.DeleteFunc(a.Extra, hide)
	return a
}

// hidden reports whether a guest is denied access to addr under the Hyper-V port ACLs.
func (d *dnsForwarder) hidden(addr netip.Addr, s surroundings, reach api.Reach) bool {
	if len(reach.Allow)+len(reach.Block) > 200 {
		return true
	}
	addr = addr.Unmap()
	if !addr.Is4() {
		return true
	}
	if d.subnet.Contains(addr) {
		return true
	}
	p := netip.PrefixFrom(addr, 32)
	closed := slices.Concat(vm.Reserved, reach.Block)
	for _, own := range s.own {
		closed = append(closed, own.Masked())
		if alone := netip.PrefixFrom(own.Addr(), 32); alone == p && !slices.Contains(reach.Allow, alone) {
			return true
		}
	}
	if vm.Within(p, reach.Allow) {
		return false
	}
	return vm.Within(p, closed)
}

func (d *dnsForwarder) forward(q *dns.Msg) (*dns.Msg, surroundings, bool, error) {
	ctx, stop := context.WithTimeout(d.ctx, 5*time.Second)
	defer stop()
	orig := q.Question[0]
	ask := new(dns.Msg).SetQuestion(strings.ToLower(orig.Name), orig.Qtype)
	ask.CheckingDisabled = q.CheckingDisabled
	if o := q.IsEdns0(); o != nil {
		ask.SetEdns0(maxDNSPacket, o.Do())
	}
	servers, s, have := d.snapshot(false)
	a, err := tryServers(ctx, servers, ask)
	if err == nil {
		return a, s, have, nil
	}
	// On a host network switch the cached upstream list may be stale; refresh once and retry.
	if d.serverAddrs == nil && ctx.Err() == nil {
		freshServers, freshLook, freshHave := d.snapshot(true)
		if !slices.Equal(freshServers, servers) {
			if a2, err2 := tryServers(ctx, freshServers, ask); err2 == nil {
				return a2, freshLook, freshHave, nil
			} else {
				err = err2
				s, have = freshLook, freshHave
			}
		} else {
			s, have = freshLook, freshHave
		}
	}
	return nil, s, have, err
}

func tryServers(ctx context.Context, servers []string, ask *dns.Msg) (*dns.Msg, error) {
	err := errors.New("this machine has no DNS servers; set network.dns")
	for _, s := range servers {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var a *dns.Msg
		a, err = exchangeDNS(ctx, "udp", s, ask)
		if err == nil && a.Truncated {
			a, err = exchangeDNS(ctx, "tcp", s, ask)
		}
		if err == nil && (a.Rcode == dns.RcodeServerFailure || a.Rcode == dns.RcodeRefused) {
			err = fmt.Errorf("the DNS server %s answers %s", s, dns.RcodeToString[a.Rcode])
		}
		if err == nil {
			a.Extra = slices.DeleteFunc(a.Extra, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeOPT })
			return a, nil
		}
	}
	return nil, err
}

func exchangeDNS(ctx context.Context, network, server string, q *dns.Msg) (*dns.Msg, error) {
	c := dns.Client{Net: network, Timeout: 1500 * time.Millisecond}
	conn, err := c.DialContext(ctx, server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	a, _, err := c.ExchangeWithConnContext(ctx, q, conn)
	return a, err
}
