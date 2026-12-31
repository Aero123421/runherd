//go:build linux

package netiso

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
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

var globalIPv6 = netip.MustParsePrefix("2000::/3")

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
	exchange func(context.Context, string, string, *dns.Msg) (*dns.Msg, error)
	hidden   func(netip.Addr) bool // addresses that guests are not told

	complain rate.Sometimes // a guest can make every query fail

	mu    sync.Mutex
	busy  map[netip.Addr]int // queries by guest
	cache map[question]answer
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
	at := netip.AddrPortFrom(n.host, 0).String()
	packets, err := net.ListenPacket("udp4", at)
	if err != nil {
		return 0, 0, err
	}
	listener, err := net.Listen("tcp4", at)
	if err != nil {
		packets.Close()
		return 0, 0, err
	}
	r := &resolver{
		ctx: ctx, log: n.log, host: n.host, hidden: n.hidden, complain: rate.Sometimes{Interval: time.Minute},
		busy: map[netip.Addr]int{}, cache: map[question]answer{},
	}
	r.servers = func() []string { return n.servers }
	if len(n.servers) == 0 {
		r.servers = systemServers
		r.fallback = systemdFallback
	}
	for _, s := range []*dns.Server{{PacketConn: packets, Handler: r, UDPSize: dns.MaxMsgSize}, {Listener: listener, Handler: r}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = sync.OnceFunc(func() { close(started) })
		go func() {
			defer s.NotifyStartedFunc() // it may fail before it says so
			if err := s.ActivateAndServe(); err != nil && ctx.Err() == nil {
				n.log.Error("guests get no more answers from DNS", "error", err)
			}
		}()
		<-started
		context.AfterFunc(ctx, func() { _ = s.Shutdown() })
	}
	return packets.LocalAddr().(*net.UDPAddr).Port, listener.Addr().(*net.TCPAddr).Port, nil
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
	n.mu.Lock()
	defer n.mu.Unlock()
	return vm.Within(p, n.closed()) && !vm.Within(p, n.reach.Allow)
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
	a := r.cached(key)
	if a == nil {
		var err error
		var fromFallback bool
		if a, fromFallback, err = r.forward(key, o != nil); err != nil {
			r.complain.Do(func() { r.log.Warn("could not answer a DNS query of a guest", "name", ask.Name, "error", err) })
			return new(dns.Msg).SetRcode(q, dns.RcodeServerFailure)
		}
		if fromFallback {
			zeroTTL(a)
		} else {
			r.keep(key, a)
		}
	}
	a.Id, a.Question = q.Id, q.Question
	tell := func(rr dns.RR) bool {
		var ip net.IP
		switch rr := rr.(type) {
		case *dns.A:
			ip = rr.A
		case *dns.AAAA:
			ip = rr.AAAA
		default:
			return true
		}
		addr, ok := netip.AddrFromSlice(ip)
		return ok && !r.hidden(addr)
	}
	hide := func(rr dns.RR) bool { return !tell(rr) }
	a.Answer, a.Extra = slices.DeleteFunc(a.Answer, hide), slices.DeleteFunc(a.Extra, hide)
	return a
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
	ttl := lifetime(q.Qtype, a)
	if ttl == 0 || a.Len() > maxAnswer {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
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
