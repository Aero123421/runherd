//go:build linux

package netiso

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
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

// Bounds for what guests can make the resolver do.
const (
	maxQueries = 256  // of one guest at the same time
	maxCached  = 4096 // answers
	maxAnswer  = 4096 // bytes of a cached answer
	maxPacket  = 1232 // bytes of an answer over UDP, which fits through everything
)

var (
	globalIPv6 = netip.MustParsePrefix("2000::/3")

	// Injectable hooks for unit tests.
	activateDNSServer = func(s *dns.Server) error { return s.ActivateAndServe() }
	dnsRestartBackoff = 250 * time.Millisecond
)

const (
	resolvConfPath        = "/etc/resolv.conf"
	systemdResolvConfPath = "/run/systemd/resolve/resolv.conf"
)

// resolver answers the DNS queries of guests: it asks this machine's servers, and
// knows the name of the cache.
type resolver struct {
	ctx      context.Context
	log      *slog.Logger
	host     netip.Addr
	servers  func() []string         // host and port, in configured order
	fallback func([]string) []string // used only when all systemd-resolved stubs are unreachable
	isStub   func(string) bool       // defaults to isSystemdStub
	stamp    func() string           // detects host resolv.conf changes
	exchange func(context.Context, string, string, *dns.Msg) (*dns.Msg, error)
	hidden   func(netip.Addr) bool // addresses that guests are not told

	complain rate.Sometimes // a guest can make every query fail

	mu        sync.Mutex
	busy      map[netip.Addr]int // queries by guest
	cache     map[question]answer
	cacheGen  uint64
	lastStamp string
}

type question struct {
	dns.Question
	dnssec, unchecked bool
}

type answer struct {
	msg   *dns.Msg
	added time.Time // on the wall clock, the other one stands still while a machine sleeps
	ttl   time.Duration
}

// age returns how old the answer is, and whether it is still good.
func (a answer) age() (time.Duration, bool) {
	age := time.Since(a.added)
	return age, 0 <= age && age < a.ttl
}

// serveDNS answers queries until ctx ends, and returns the ports for UDP and TCP.
// They are not 53, which another DNS server of this machine may have taken for all
// addresses; a firewall rule leads guests to them.
func (n *Network) serveDNS(ctx context.Context) (udp, tcp int, err error) {
	udp, tcp, stop, err := n.serveDNSWithCancel(ctx)
	if err == nil {
		if prev := n.stopDNS.Swap(&stop); prev != nil {
			(*prev)()
		}
	}
	return udp, tcp, err
}

func (n *Network) serveDNSWithCancel(ctx context.Context) (udp, tcp int, stop context.CancelFunc, err error) {
	at := netip.AddrPortFrom(n.host, 0).String()
	packets, err := net.ListenPacket("udp4", at)
	if err != nil {
		return 0, 0, nil, err
	}
	listener, err := net.Listen("tcp4", at)
	if err != nil {
		packets.Close()
		return 0, 0, nil, err
	}
	udp = packets.LocalAddr().(*net.UDPAddr).Port
	tcp = listener.Addr().(*net.TCPAddr).Port
	udpAddr := netip.AddrPortFrom(n.host, uint16(udp)).String()
	tcpAddr := netip.AddrPortFrom(n.host, uint16(tcp)).String()

	dnsCtx, stopDNS := context.WithCancel(ctx)
	r := &resolver{
		ctx: dnsCtx, log: n.log, host: n.host, hidden: n.hidden, complain: rate.Sometimes{Interval: time.Minute},
		busy: map[netip.Addr]int{}, cache: map[question]answer{},
	}
	r.servers = func() []string { return n.servers }
	if len(n.servers) == 0 {
		r.servers = systemServers
		r.fallback = systemdFallback
		r.stamp = resolvFilesStamp
	}

	startServer := func(proto string, initial *dns.Server, rebind func() (*dns.Server, error)) error {
		started := make(chan struct{})
		failed := make(chan error, 1)
		var didStart atomic.Bool
		var curStarted atomic.Bool
		initial.NotifyStartedFunc = sync.OnceFunc(func() {
			didStart.Store(true)
			curStarted.Store(true)
			close(started)
		})
		go func() {
			cur := initial
			startedCur := &curStarted
			backoff := dnsRestartBackoff
			for {
				stopShutdown := context.AfterFunc(dnsCtx, func() { _ = cur.Shutdown() })
				runErr := activateDNSServer(cur)
				stopShutdown()
				if !didStart.Load() {
					if runErr == nil {
						runErr = errors.New("DNS server exited before starting")
					}
					failed <- runErr
					return
				}
				if dnsCtx.Err() != nil {
					return
				}
				if startedCur.Load() {
					backoff = dnsRestartBackoff
				} else {
					backoff = min(backoff*2, 2*time.Second)
				}
				n.log.Error("guest DNS server stopped unexpectedly, restarting", "protocol", proto, "error", runErr)
				for dnsCtx.Err() == nil {
					pause(dnsCtx, backoff)
					if dnsCtx.Err() != nil {
						return
					}
					next, berr := rebind()
					if berr != nil {
						n.log.Error("could not restart guest DNS server", "protocol", proto, "error", berr)
						backoff = min(backoff*2, 2*time.Second)
						continue
					}
					var nextStarted atomic.Bool
					next.NotifyStartedFunc = sync.OnceFunc(func() { nextStarted.Store(true) })
					cur = next
					startedCur = &nextStarted
					break
				}
			}
		}()
		select {
		case <-started:
			return nil
		case err := <-failed:
			return fmt.Errorf("cannot start guest DNS server (%s): %w", proto, err)
		}
	}

	rebindUDP := func() (*dns.Server, error) {
		p, err := net.ListenPacket("udp4", udpAddr)
		if err != nil {
			return nil, err
		}
		return &dns.Server{PacketConn: p, Handler: r, UDPSize: dns.MaxMsgSize}, nil
	}
	rebindTCP := func() (*dns.Server, error) {
		l, err := net.Listen("tcp4", tcpAddr)
		if err != nil {
			return nil, err
		}
		return &dns.Server{Listener: l, Handler: r}, nil
	}

	if err := startServer("udp", &dns.Server{PacketConn: packets, Handler: r, UDPSize: dns.MaxMsgSize}, rebindUDP); err != nil {
		stopDNS()
		_ = packets.Close()
		_ = listener.Close()
		return 0, 0, nil, err
	}
	if err := startServer("tcp", &dns.Server{Listener: listener, Handler: r}, rebindTCP); err != nil {
		stopDNS()
		_ = listener.Close()
		return 0, 0, nil, err
	}
	n.dnsRes.Store(r)
	return udp, tcp, stopDNS, nil
}

// hidden reports whether a guest may not reach an address anyway. Telling it
// would only show what this network looks like, and open a door should a guest
// ever find a way around the firewall.
func (n *Network) hidden(a netip.Addr) bool {
	a = a.Unmap()
	if !a.Is4() {
		return !globalIPv6.Contains(a)
	}
	p := netip.PrefixFrom(a, a.BitLen())
	if pol := n.policy.Load(); pol != nil {
		return vm.Within(p, pol.closed) && !vm.Within(p, pol.allow)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return vm.Within(p, n.closed()) && !vm.Within(p, n.reach.Allow)
}

func resolvFilesStamp() string {
	var b strings.Builder
	for _, p := range []string{resolvConfPath, systemdResolvConfPath} {
		fi, err := os.Stat(p)
		if err != nil {
			fmt.Fprintf(&b, "%s:err=%t;", p, errors.Is(err, os.ErrNotExist))
			continue
		}
		var dev, ino uint64
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			dev, ino = uint64(st.Dev), uint64(st.Ino)
		}
		fmt.Fprintf(&b, "%s:%d:%d:%d:%d:%d;", p, dev, ino, fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String()
}

// systemServers are those of this machine. They are read again for every query,
// because they change when it moves to another network.
func systemServers() []string {
	return systemServersFrom(resolvConfPath)
}

func systemServersFrom(path string) []string {
	c, err := dns.ClientConfigFromFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range c.Servers {
		out = append(out, net.JoinHostPort(s, "53"))
	}
	return out
}

func systemdFallback(configured []string) []string {
	return systemdFallbackFrom(systemdResolvConfPath, configured)
}

func systemdFallbackFrom(path string, configured []string) []string {
	c, err := dns.ClientConfigFromFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range c.Servers {
		addr := net.JoinHostPort(s, "53")
		if !slices.Contains(configured, addr) && !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	return out
}

func isSystemdStub(server string) bool {
	host, _, err := net.SplitHostPort(server)
	return err == nil && (host == "127.0.0.53" || host == "127.0.0.54")
}

func stubUnavailable(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EADDRNOTAVAIL)
}

// ServeDNS implements dns.Handler. The server has made sure that a query has
// exactly one question.
func (r *resolver) ServeDNS(w dns.ResponseWriter, q *dns.Msg) {
	from, _ := netip.ParseAddrPort(w.RemoteAddr().String())
	guest := from.Addr()
	r.mu.Lock()
	if r.busy[guest] >= maxQueries {
		r.mu.Unlock()
		return // it asks again, or is up to no good
	}
	r.busy[guest]++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.busy[guest]--; r.busy[guest] == 0 {
			delete(r.busy, guest)
		}
	}()
	a := r.answer(q)
	a.Compress = true
	size := dns.MinMsgSize
	if o := q.IsEdns0(); o != nil {
		size = min(max(size, int(o.UDPSize())), maxPacket)
		a.SetEdns0(maxPacket, o.Do())
	}
	if _, ok := w.RemoteAddr().(*net.UDPAddr); ok {
		a.Truncate(size)
	}
	_ = w.WriteMsg(a) // the guest may be gone
}

func (r *resolver) answer(q *dns.Msg) *dns.Msg {
	ask := q.Question[0]
	ask.Name = strings.ToLower(ask.Name)
	key := question{Question: ask, unchecked: q.CheckingDisabled}
	o := q.IsEdns0()
	if o != nil {
		key.dnssec = o.Do()
	}
	switch {
	case q.Opcode != dns.OpcodeQuery || ask.Qclass != dns.ClassINET || ask.Qtype == dns.TypeAXFR || ask.Qtype == dns.TypeIXFR:
		return new(dns.Msg).SetRcode(q, dns.RcodeRefused)
	case ask.Name == api.CacheHost+".":
		a := new(dns.Msg).SetReply(q)
		a.RecursionAvailable = true
		if ask.Qtype == dns.TypeA {
			a.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: r.host.AsSlice()}}
		}
		return a
	}
	r.syncCacheStamp()
	a := r.cached(key)
	if a == nil {
		gen := r.cacheGeneration()
		var err error
		var fromFallback bool
		if a, fromFallback, err = r.forward(key, o != nil); err != nil {
			r.complain.Do(func() { r.log.Warn("could not answer a DNS query of a guest", "name", ask.Name, "error", err) })
			return new(dns.Msg).SetRcode(q, dns.RcodeServerFailure)
		}
		if fromFallback {
			zeroTTL(a)
		} else {
			r.keepGen(key, a, gen)
		}
	}
	a.Id, a.Question = q.Id, q.Question
	hide := func(rr dns.RR) bool {
		switch rr := rr.(type) {
		case *dns.A:
			return r.hiddenIP(rr.A)
		case *dns.AAAA:
			return r.hiddenIP(rr.AAAA)
		case *dns.SVCB:
			rr.Value = r.filterSVCBHints(rr.Value)
		case *dns.HTTPS:
			rr.Value = r.filterSVCBHints(rr.Value)
		}
		return false
	}
	a.Answer = slices.DeleteFunc(a.Answer, hide)
	a.Ns = slices.DeleteFunc(a.Ns, hide)
	a.Extra = slices.DeleteFunc(a.Extra, hide)
	return a
}

func (r *resolver) hiddenIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	return !ok || r.hidden(addr)
}

func (r *resolver) filterSVCBHints(kv []dns.SVCBKeyValue) []dns.SVCBKeyValue {
	return slices.DeleteFunc(kv, func(opt dns.SVCBKeyValue) bool {
		switch h := opt.(type) {
		case *dns.SVCBIPv4Hint:
			h.Hint = slices.DeleteFunc(h.Hint, r.hiddenIP)
			return len(h.Hint) == 0
		case *dns.SVCBIPv6Hint:
			h.Hint = slices.DeleteFunc(h.Hint, r.hiddenIP)
			return len(h.Hint) == 0
		default:
			return false
		}
	})
}

func (r *resolver) clearCache() {
	r.mu.Lock()
	r.cacheGen++
	clear(r.cache)
	r.mu.Unlock()
}

func (r *resolver) cacheGeneration() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cacheGen
}

func (r *resolver) syncCacheStamp() {
	if r.stamp == nil {
		return
	}
	cur := r.stamp()
	r.mu.Lock()
	if r.lastStamp != "" && cur != r.lastStamp {
		r.cacheGen++
		clear(r.cache)
	}
	r.lastStamp = cur
	r.mu.Unlock()
}

// zeroTTL prevents guest resolvers from caching fallback responses (such as
// NXDOMAIN for split-DNS names) past the transient failure. OPT pseudo-records
// encode EDNS flags in their TTL field and must be left untouched.
func zeroTTL(a *dns.Msg) {
	for _, rr := range slices.Concat(a.Answer, a.Ns, a.Extra) {
		if rr.Header().Rrtype != dns.TypeOPT {
			rr.Header().Ttl = 0
		}
	}
}

// forward asks the servers in configured order so a transient failure never
// permanently promotes a fallback resolver or breaks split DNS. Only when every
// configured server is a systemd-resolved local stub and all of them are
// unreachable does it fall back to systemd's upstream resolv.conf. Servers get
// to see nothing of the guest's message but the question, because they may
// trust this machine more than others.
func (r *resolver) forward(q question, extended bool) (*dns.Msg, bool, error) {
	ctx, stop := context.WithTimeout(r.ctx, 5*time.Second) // guests ask again after that
	defer stop()
	ask := new(dns.Msg).SetQuestion(q.Name, q.Qtype)
	ask.CheckingDisabled = q.unchecked
	if extended {
		ask.SetEdns0(maxPacket, q.dnssec)
	}
	isStub := r.isStub
	if isStub == nil {
		isStub = isSystemdStub
	}
	exch := r.exchange
	if exch == nil {
		exch = exchange
	}
	servers := slices.Clone(r.servers())
	err := errors.New("this machine has no DNS servers; set network.dns in agent.yaml")
	allStubsDown := len(servers) > 0
	askList := func(list []string, fallbackList bool) (*dns.Msg, bool, bool) {
		for i, s := range list {
			if ctx.Err() != nil {
				err = ctx.Err()
				return nil, false, false
			}
			var a *dns.Msg
			a, err = exch(ctx, "udp", s, ask)
			if !fallbackList && (err == nil || !isStub(s) || !stubUnavailable(err)) {
				allStubsDown = false
			}
			if err == nil && a.Truncated {
				a, err = exch(ctx, "tcp", s, ask)
			}
			if err == nil && (a.Rcode == dns.RcodeServerFailure || a.Rcode == dns.RcodeRefused) {
				err = fmt.Errorf("the DNS server %s answers %s", s, dns.RcodeToString[a.Rcode])
			}
			if err == nil {
				// This is between two neighbours, ServeDNS adds its own.
				a.Extra = slices.DeleteFunc(a.Extra, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeOPT })
				return a, fallbackList || i > 0, true
			}
		}
		return nil, false, false
	}
	if a, fromFallback, ok := askList(servers, false); ok {
		return a, fromFallback, nil
	}
	if allStubsDown && r.fallback != nil && ctx.Err() == nil {
		if a, fromFallback, ok := askList(r.fallback(servers), true); ok {
			return a, fromFallback, nil
		}
	}
	return nil, false, err
}

func exchange(ctx context.Context, network, server string, q *dns.Msg) (*dns.Msg, error) {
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

// cached returns a copy with the time that has passed taken off.
func (r *resolver) cached(q question) *dns.Msg {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.cache[q]
	age, ok := e.age()
	if !ok {
		return nil
	}
	a := e.msg.Copy()
	for _, rr := range slices.Concat(a.Answer, a.Ns, a.Extra) {
		h := rr.Header()
		h.Ttl -= min(h.Ttl, uint32(age/time.Second))
	}
	return a
}

func (r *resolver) keep(q question, a *dns.Msg) {
	r.keepGen(q, a, r.cacheGeneration())
}

func (r *resolver) keepGen(q question, a *dns.Msg, gen uint64) {
	ttl := lifetime(q.Qtype, a)
	if ttl == 0 || a.Len() > maxAnswer {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cacheGen != gen {
		return
	}
	if len(r.cache) >= maxCached {
		for k, e := range r.cache {
			if _, ok := e.age(); !ok {
				delete(r.cache, k)
			}
		}
		for k := range r.cache {
			if len(r.cache) < maxCached {
				break
			}
			delete(r.cache, k)
		}
	}
	r.cache[q] = answer{msg: a.Copy(), added: time.Now().Round(0), ttl: ttl}
}

// lifetime is how long an answer to a question of this type may be kept.
func lifetime(kind uint16, a *dns.Msg) time.Duration {
	if a.Rcode != dns.RcodeSuccess && a.Rcode != dns.RcodeNameError {
		return 0
	}
	seconds := uint32(3600)
	for _, rr := range a.Answer {
		seconds = min(seconds, rr.Header().Ttl)
	}
	if !slices.ContainsFunc(a.Answer, func(rr dns.RR) bool { return rr.Header().Rrtype == kind }) {
		// There is nothing, or only an alias of something that does not exist. The
		// record of the zone says for how long.
		i := slices.IndexFunc(a.Ns, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeSOA })
		if i < 0 {
			return 0
		}
		seconds = min(seconds, 60, a.Ns[i].Header().Ttl, a.Ns[i].(*dns.SOA).Minttl)
	}
	return time.Duration(seconds) * time.Second
}
