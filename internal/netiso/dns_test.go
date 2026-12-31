//go:build linux

package netiso

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/netiso/netisotest"
)

// zone is a DNS server that knows a few names. It counts the queries.
func zone(t *testing.T, packets net.PacketConn, listener net.Listener) *atomic.Int32 {
	var queries atomic.Int32
	records := map[string][]string{
		"public.example.": {"A " + website},
		"mixed.example.":  {"A " + website, "A 10.1.2.3"},
		"corp.example.":   {"A 10.1.2.3"},
		"six.example.":    {"AAAA 2606:4700::1111", "AAAA fd00::1", "AAAA ::1", "AAAA ::ffff:10.1.2.3"},
		"big.example.":    {"TXT " + strings.Repeat(`"`+strings.Repeat("x", 200)+`" `, 10)},
		"alias.example.":  {"CNAME nothing.example."},
	}
	handler := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		queries.Add(1)
		ask := q.Question[0]
		a := new(dns.Msg).SetReply(q)
		if q.IsEdns0() != nil {
			a.SetEdns0(4096, false)
		}
		if ask.Name == "broken.example." {
			a.Rcode = dns.RcodeServerFailure
		}
		for _, r := range records[strings.ToLower(ask.Name)] {
			rr, err := dns.NewRR(ask.Name + " 300 IN " + r)
			if err != nil {
				t.Error(err)
			}
			if kind := rr.Header().Rrtype; kind == ask.Qtype || kind == dns.TypeCNAME {
				a.Answer = append(a.Answer, rr)
			}
		}
		if a.Rcode == dns.RcodeSuccess && (len(a.Answer) == 0 || a.Answer[0].Header().Rrtype != ask.Qtype) {
			a.Rcode = dns.RcodeNameError
			soa, _ := dns.NewRR("example. 300 IN SOA ns.example. admin.example. 1 2 3 4 20")
			a.Ns = []dns.RR{soa}
		}
		if _, ok := w.RemoteAddr().(*net.UDPAddr); ok {
			a.Truncate(dns.MinMsgSize)
		}
		_ = w.WriteMsg(a)
	})
	for _, s := range []*dns.Server{{PacketConn: packets, Handler: handler}, {Listener: listener, Handler: handler}} {
		if s.PacketConn == nil && s.Listener == nil {
			continue
		}
		started := make(chan struct{})
		s.NotifyStartedFunc = func() { close(started) }
		go func() { _ = s.ActivateAndServe() }()
		<-started
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return &queries
}

// upstream starts a zone on loopback and returns its address.
func upstream(t *testing.T) (string, *atomic.Int32) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	packets, err := net.ListenPacket("udp4", listener.Addr().String())
	must(t, err)
	return listener.Addr().String(), zone(t, packets, listener)
}

func newResolver(t *testing.T, servers ...string) *resolver {
	return &resolver{
		ctx: t.Context(), log: slog.New(slog.DiscardHandler), host: netip.MustParseAddr(hostIP), servers: func() []string { return servers },
		hidden: func(a netip.Addr) bool {
			return a.Unmap().Is4() && a.Unmap().IsPrivate() || a.IsPrivate() || a.IsLoopback()
		},
		busy: map[netip.Addr]int{}, cache: map[question]answer{},
	}
}

func query(name string, kind uint16) *dns.Msg { return new(dns.Msg).SetQuestion(name, kind) }

func answers(a *dns.Msg) string {
	var out []string
	for _, rr := range a.Answer {
		_, data, _ := strings.Cut(rr.String(), "\tIN\t")
		out = append(out, strings.ReplaceAll(data, "\t", " "))
	}
	return strings.Join(out, ", ")
}

func TestResolver(t *testing.T) {
	server, queries := upstream(t)
	r := newResolver(t, server)
	for _, c := range []struct {
		q    *dns.Msg
		code int
		want string
	}{
		{query("public.example.", dns.TypeA), dns.RcodeSuccess, "A " + website},
		{query("PUBLIC.example.", dns.TypeA), dns.RcodeSuccess, "A " + website},
		{query("mixed.example.", dns.TypeA), dns.RcodeSuccess, "A " + website},
		{query("corp.example.", dns.TypeA), dns.RcodeSuccess, ""},
		{query("six.example.", dns.TypeAAAA), dns.RcodeSuccess, "AAAA 2606:4700::1111"},
		{query("cache.runherd.internal.", dns.TypeA), dns.RcodeSuccess, "A " + hostIP},
		{query("CACHE.runherd.internal.", dns.TypeAAAA), dns.RcodeSuccess, ""},
		{query("nothing.example.", dns.TypeA), dns.RcodeNameError, ""},
		{query("broken.example.", dns.TypeA), dns.RcodeServerFailure, ""},
		{query("example.", dns.TypeAXFR), dns.RcodeRefused, ""},
		{new(dns.Msg).SetNotify("example."), dns.RcodeRefused, ""},
	} {
		a := r.answer(c.q)
		if a.Rcode != c.code || answers(a) != c.want || a.Id != c.q.Id || !a.Response || a.Question[0] != c.q.Question[0] || a.IsEdns0() != nil {
			t.Errorf("%v: %v", c.q.Question[0], a)
		}
	}
	// What was private a moment ago may be allowed now, also for cached answers.
	r.hidden = func(netip.Addr) bool { return false }
	before := queries.Load()
	if a := r.answer(query("mixed.example.", dns.TypeA)); answers(a) != "A "+website+", A 10.1.2.3" || queries.Load() != before {
		t.Errorf("%v after %d queries", a, queries.Load()-before)
	}
}

func TestResolverCache(t *testing.T) {
	server, queries := upstream(t)
	r := newResolver(t, server)
	asked := func(name string, kind uint16) (*dns.Msg, int32) {
		before := queries.Load()
		a := r.answer(query(name, kind))
		return a, queries.Load() - before
	}
	age := func(d time.Duration) {
		for k, e := range r.cache {
			e.added = e.added.Add(-d)
			r.cache[k] = e
		}
	}
	for _, name := range []string{"public.example.", "nothing.example.", "alias.example."} {
		if _, n := asked(name, dns.TypeA); n != 1 {
			t.Errorf("%s: %d queries at first", name, n)
		}
		if _, n := asked(name, dns.TypeA); n != 0 {
			t.Errorf("%s: %d queries for a known answer", name, n)
		}
	}
	for q, a := range r.cache {
		if a.added != a.added.Round(0) {
			t.Errorf("the answer to %v does not get older while the machine sleeps", q)
		}
	}
	age(19 * time.Second)
	if a, n := asked("nothing.example.", dns.TypeA); n != 0 || a.Ns[0].Header().Ttl != 281 {
		t.Errorf("%d queries, %v", n, a)
	}
	age(2 * time.Second)
	for _, name := range []string{"nothing.example.", "alias.example."} {
		if _, n := asked(name, dns.TypeA); n != 1 {
			t.Errorf("%d queries for %s, which may exist by now", n, name)
		}
	}
	if a, n := asked("public.example.", dns.TypeA); n != 0 || a.Answer[0].Header().Ttl != 279 {
		t.Errorf("%d queries, %v", n, a)
	}
	age(5 * time.Minute)
	if a, n := asked("public.example.", dns.TypeA); n != 1 || a.Answer[0].Header().Ttl != 300 {
		t.Errorf("%d queries, %v", n, a)
	}
	age(-time.Hour) // somebody has set the clock
	if _, n := asked("public.example.", dns.TypeA); n != 1 {
		t.Errorf("%d queries for an answer from the future", n)
	}
	for range 2 {
		if _, n := asked("broken.example.", dns.TypeA); n != 1 {
			t.Errorf("%d queries after a failure", n)
		}
	}
	for i := range maxCached + 100 {
		q := query(fmt.Sprintf("%d.example.", i), dns.TypeA)
		r.keep(question{Question: q.Question[0]}, answerTo(q))
	}
	if len(r.cache) > maxCached {
		t.Errorf("%d answers are kept", len(r.cache))
	}
}

func answerTo(q *dns.Msg) *dns.Msg {
	a := new(dns.Msg).SetReply(q)
	a.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(1, 2, 3, 4)}}
	return a
}

// startDNS serves handler on an ephemeral loopback UDP+TCP pair and returns its address.
func startDNS(t *testing.T, handler dns.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	packets, err := net.ListenPacket("udp4", listener.Addr().String())
	must(t, err)
	for _, s := range []*dns.Server{{PacketConn: packets, Handler: handler}, {Listener: listener, Handler: handler}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = func() { close(started) }
		go func() { _ = s.ActivateAndServe() }()
		<-started
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return listener.Addr().String()
}

func TestResolverTriesAllServers(t *testing.T) {
	server, queries := upstream(t)
	dead, err := net.ListenPacket("udp4", "127.0.0.1:0") // nobody reads from it
	must(t, err)
	defer dead.Close()
	r := newResolver(t, dead.LocalAddr().String(), server)
	for _, name := range []string{"public.example.", "corp.example."} {
		start := time.Now()
		a := r.answer(query(name, dns.TypeA))
		if a.Rcode != dns.RcodeSuccess {
			t.Errorf("%s: %v", name, a)
		}
		// Primary is still tried first on every query (never permanently demoted).
		if took := time.Since(start); took < time.Second || took > 3*time.Second {
			t.Errorf("%s took %s, expected primary timeout before fallback", name, took)
		}
	}
	if queries.Load() != 2 {
		t.Errorf("%d queries", queries.Load())
	}
	r.servers = func() []string { return nil }
	if a := r.answer(query("other.example.", dns.TypeA)); a.Rcode != dns.RcodeServerFailure {
		t.Error(a)
	}
}

func TestResolverPreservesOrderSplitDNSAndNXDOMAIN(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int32
	var primaryFail atomic.Bool
	primary := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		primaryCalls.Add(1)
		ask := q.Question[0]
		a := new(dns.Msg).SetReply(q)
		if primaryFail.Load() {
			a.Rcode = dns.RcodeServerFailure
			_ = w.WriteMsg(a)
			return
		}
		switch strings.ToLower(ask.Name) {
		case "split.internal.":
			a.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: ask.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.ParseIP(website),
			}}
		case "mixed.internal.":
			a.Answer = []dns.RR{
				&dns.A{Hdr: dns.RR_Header{Name: ask.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP(website)},
				&dns.A{Hdr: dns.RR_Header{Name: ask.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(10, 1, 2, 3)},
			}
		default:
			a.Rcode = dns.RcodeNameError
			soa, _ := dns.NewRR("internal. 300 IN SOA ns.internal. admin.internal. 1 2 3 4 20")
			a.Ns = []dns.RR{soa}
		}
		_ = w.WriteMsg(a)
	}))
	fallback := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		fallbackCalls.Add(1)
		ask := q.Question[0]
		a := new(dns.Msg).SetReply(q)
		if strings.ToLower(ask.Name) == "public-only.example." {
			a.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: ask.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.ParseIP(website),
			}}
		} else {
			a.Rcode = dns.RcodeNameError
			soa, _ := dns.NewRR("internal. 300 IN SOA ns.internal. admin.internal. 1 2 3 4 20")
			a.Ns = []dns.RR{soa}
		}
		_ = w.WriteMsg(a)
	}))
	r := newResolver(t, primary, fallback)

	// Transient SERVFAIL on primary falls back to secondary and returns valid NXDOMAIN,
	// without caching the fallback NXDOMAIN, promoting the fallback, or letting a guest
	// cache the fallback answer.
	primaryFail.Store(true)
	if a := r.answer(query("split.internal.", dns.TypeA)); a.Rcode != dns.RcodeNameError || len(a.Ns) != 1 || a.Ns[0].Header().Ttl != 0 {
		t.Fatalf("during primary failure: got %v, want NXDOMAIN with TTL 0", a)
	}
	if a := r.answer(query("public-only.example.", dns.TypeA)); answers(a) != "A "+website || a.Answer[0].Header().Ttl != 0 {
		t.Fatalf("during primary failure: got %v, want %s with TTL 0", a, website)
	}
	if primaryCalls.Load() != 2 || fallbackCalls.Load() != 2 {
		t.Fatalf("calls during primary failure: primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}

	// Once primary recovers, configured order wins immediately and split.internal.
	// resolves with its normal TTL instead of sticking on fallback's NXDOMAIN.
	primaryFail.Store(false)
	if a := r.answer(query("split.internal.", dns.TypeA)); a.Rcode != dns.RcodeSuccess || answers(a) != "A "+website || a.Answer[0].Header().Ttl != 60 {
		t.Fatalf("after primary recovery: got %v, want A %s with TTL 60", a, website)
	}
	if primaryCalls.Load() != 3 || fallbackCalls.Load() != 2 {
		t.Fatalf("calls after recovery: primary=%d fallback=%d (fallback must not be promoted)", primaryCalls.Load(), fallbackCalls.Load())
	}

	// Valid NXDOMAIN from primary is returned without touching fallback and is cached.
	if a := r.answer(query("absent.internal.", dns.TypeA)); a.Rcode != dns.RcodeNameError {
		t.Fatalf("primary NXDOMAIN: %v", a)
	}
	if a := r.answer(query("absent.internal.", dns.TypeA)); a.Rcode != dns.RcodeNameError {
		t.Fatalf("cached primary NXDOMAIN: %v", a)
	}
	if primaryCalls.Load() != 4 || fallbackCalls.Load() != 2 {
		t.Fatalf("calls after primary NXDOMAIN: primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}

	// Address filtering remains intact.
	if a := r.answer(query("mixed.internal.", dns.TypeA)); answers(a) != "A "+website {
		t.Fatalf("private address leaked: %v", a)
	}
}

func TestResolverSystemdStubFallback(t *testing.T) {
	var stubCalls, upstreamCalls atomic.Int32
	var stubRcode atomic.Int32
	stubRcode.Store(dns.RcodeSuccess)
	stub := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		stubCalls.Add(1)
		ask := q.Question[0]
		a := new(dns.Msg).SetReply(q)
		a.Rcode = int(stubRcode.Load())
		if a.Rcode == dns.RcodeSuccess {
			a.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: ask.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.ParseIP(website),
			}}
		}
		_ = w.WriteMsg(a)
	}))
	upstreamSrv := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		upstreamCalls.Add(1)
		ask := q.Question[0]
		a := new(dns.Msg).SetReply(q)
		a.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: ask.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.ParseIP(website),
		}}
		_ = w.WriteMsg(a)
	}))
	const (
		deadStub1   = "127.0.0.53:53"
		deadStub2   = "127.0.0.54:53"
		timeoutStub = "127.0.0.55:53"
		truncStub   = "127.0.0.56:53"
		nonStubDown = "192.0.2.53:53"
	)

	r := newResolver(t, stub)
	r.isStub = func(s string) bool {
		return s == stub || s == deadStub1 || s == deadStub2 || s == timeoutStub || s == truncStub
	}
	r.fallback = func([]string) []string { return []string{upstreamSrv} }
	r.exchange = func(ctx context.Context, network, server string, q *dns.Msg) (*dns.Msg, error) {
		switch server {
		case deadStub1, deadStub2, nonStubDown:
			return nil, syscall.ECONNREFUSED
		case timeoutStub:
			return nil, context.DeadlineExceeded
		case truncStub:
			if network == "udp" {
				a := new(dns.Msg).SetReply(q)
				a.Truncated = true
				return a, nil
			}
			return nil, syscall.ECONNREFUSED
		default:
			return exchange(ctx, network, server, q)
		}
	}

	// Live stub returning SERVFAIL must NOT bypass split DNS to systemd's flat resolv.conf.
	stubRcode.Store(dns.RcodeServerFailure)
	if a := r.answer(query("split.internal.", dns.TypeA)); a.Rcode != dns.RcodeServerFailure {
		t.Fatalf("live stub SERVFAIL: got %v, want SERVFAIL", a)
	}
	if stubCalls.Load() != 1 || upstreamCalls.Load() != 0 {
		t.Fatalf("live stub SERVFAIL bypassed stub: stub=%d upstream=%d", stubCalls.Load(), upstreamCalls.Load())
	}

	// One unreachable stub + another reachable stub returning SERVFAIL/REFUSED must NOT fall through.
	for _, tc := range []struct {
		name    string
		servers []string
		rcode   int
	}{
		{"dead+servfail", []string{deadStub1, stub}, dns.RcodeServerFailure},
		{"dead+refused", []string{deadStub1, stub}, dns.RcodeRefused},
		{"dead+timeout", []string{deadStub1, timeoutStub}, dns.RcodeServerFailure},
		{"dead+truncated-tcp-refused", []string{deadStub1, truncStub}, dns.RcodeServerFailure},
		{"dead+nonstub-down", []string{deadStub1, nonStubDown}, dns.RcodeServerFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeUpstream := upstreamCalls.Load()
			stubRcode.Store(int32(tc.rcode))
			r.servers = func() []string { return tc.servers }
			if a := r.answer(query("split.internal.", dns.TypeA)); a.Rcode != dns.RcodeServerFailure {
				t.Fatalf("got %v, want SERVFAIL without fallback", a)
			}
			if upstreamCalls.Load() != beforeUpstream {
				t.Fatalf("partially reachable config bypassed split DNS: upstream %d -> %d", beforeUpstream, upstreamCalls.Load())
			}
		})
	}

	// All configured stubs unreachable (ECONNREFUSED) falls back with TTL 0, without
	// caching or promoting the fallback.
	r.servers = func() []string { return []string{deadStub1, deadStub2} }
	beforeUpstream := upstreamCalls.Load()
	if a := r.answer(query("public.example.", dns.TypeA)); answers(a) != "A "+website || a.Answer[0].Header().Ttl != 0 {
		t.Fatalf("dead stubs fallback: %v", a)
	}
	if upstreamCalls.Load() != beforeUpstream+1 {
		t.Fatalf("expected 1 upstream call, got %d", upstreamCalls.Load()-beforeUpstream)
	}
	beforeStub := stubCalls.Load()
	stubRcode.Store(dns.RcodeSuccess)
	r.servers = func() []string { return []string{stub} }
	if a := r.answer(query("public.example.", dns.TypeA)); answers(a) != "A "+website || a.Answer[0].Header().Ttl != 60 {
		t.Fatalf("recovered stub: %v", a)
	}
	if stubCalls.Load() != beforeStub+1 || upstreamCalls.Load() != beforeUpstream+1 {
		t.Fatalf("expected stub to be used again: stub=%d upstream=%d", stubCalls.Load(), upstreamCalls.Load())
	}
}

func TestZeroTTLPreservesOPT(t *testing.T) {
	a := new(dns.Msg).SetReply(query("example.", dns.TypeA))
	a.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.ParseIP(website)}}
	soa, err := dns.NewRR("example. 300 IN SOA ns.example. admin.example. 1 2 3 4 20")
	must(t, err)
	a.Ns = []dns.RR{soa}
	a.Extra = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "ns.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 120}, A: net.ParseIP(website)}}
	a.SetEdns0(maxPacket, true)
	optTTL := a.IsEdns0().Hdr.Ttl
	zeroTTL(a)
	if a.Answer[0].Header().Ttl != 0 || a.Ns[0].Header().Ttl != 0 || a.Extra[0].Header().Ttl != 0 {
		t.Fatalf("expected non-OPT TTLs zeroed: %v", a)
	}
	if got := a.IsEdns0().Hdr.Ttl; got != optTTL {
		t.Fatalf("OPT TTL mutated: got %x want %x", got, optTTL)
	}
}

func TestSystemServersFromAndFallback(t *testing.T) {
	dir := t.TempDir()
	resolv := filepath.Join(dir, "resolv.conf")
	systemd := filepath.Join(dir, "systemd-resolv.conf")
	must(t, os.WriteFile(resolv, []byte("nameserver 127.0.0.53\nnameserver 192.0.2.53\nnameserver fd00::53\n"), 0o644))
	got := systemServersFrom(resolv)
	if fmt.Sprint(got) != "[127.0.0.53:53 192.0.2.53:53 [fd00::53]:53]" {
		t.Fatalf("got %v", got)
	}
	must(t, os.WriteFile(systemd, []byte("nameserver 127.0.0.53\nnameserver 10.0.0.2\nnameserver 10.0.0.2\nnameserver fd00::54\n"), 0o644))
	fb := systemdFallbackFrom(systemd, got)
	if fmt.Sprint(fb) != "[10.0.0.2:53 [fd00::54]:53]" {
		t.Fatalf("fallback got %v", fb)
	}
	if !isSystemdStub("127.0.0.53:53") || !isSystemdStub("127.0.0.54:53") || isSystemdStub("127.0.0.1:53") {
		t.Fatal("unexpected isSystemdStub classification")
	}
}

// TestServeDNS talks to the real servers, on an address of loopback.
func TestServeDNS(t *testing.T) {
	server, _ := upstream(t)
	n := &Network{log: slog.New(slog.DiscardHandler), host: netip.MustParseAddr("127.0.0.1"), servers: []string{server}}
	ctx, stop := context.WithCancel(t.Context())
	udp, tcp, err := n.serveDNS(ctx)
	must(t, err)
	at := func(port int) string { return fmt.Sprintf("127.0.0.1:%d", port) }

	exchange := func(c dns.Client, q *dns.Msg) *dns.Msg {
		t.Helper()
		port := udp
		if c.Net == "tcp" {
			port = tcp
		}
		a, _, err := c.Exchange(q, at(port))
		must(t, err)
		return a
	}
	if a := exchange(dns.Client{}, query("big.example.", dns.TypeTXT)); !a.Truncated || a.Len() > dns.MinMsgSize || a.IsEdns0() != nil {
		t.Error(a)
	}
	if a := exchange(dns.Client{Net: "tcp"}, query("big.example.", dns.TypeTXT)); a.Truncated || a.Len() < 2000 {
		t.Error(a)
	}
	for range 2 {
		a := exchange(dns.Client{}, query("public.example.", dns.TypeA).SetEdns0(4096, true))
		if o := a.IsEdns0(); answers(a) != "A "+website || len(a.Extra) != 1 || o == nil || !o.Do() {
			t.Error(a)
		}
		if a := exchange(dns.Client{}, query("public.example.", dns.TypeA)); answers(a) != "A "+website || len(a.Extra) != 0 {
			t.Error(a)
		}
	}
	stop()
	allEnded(t)
}

func TestQueriesAreLimited(t *testing.T) {
	r := newResolver(t)
	ctx, stop := context.WithCancel(t.Context())
	r.servers = func() []string { <-ctx.Done(); return nil } // nobody gets an answer before that
	guest, other := &recorder{from: "10.213.0.6:1"}, &recorder{from: "10.213.0.7:1"}
	for range maxQueries {
		go r.ServeDNS(guest, query("slow.example.", dns.TypeA))
	}
	for busy := 0; busy < maxQueries; time.Sleep(time.Millisecond) {
		r.mu.Lock()
		busy = r.busy[netip.MustParseAddr("10.213.0.6")]
		r.mu.Unlock()
	}
	r.ServeDNS(guest, query(api.CacheHost+".", dns.TypeA))
	r.ServeDNS(other, query(api.CacheHost+".", dns.TypeA))
	if guest.answers.Load() != 0 || other.answers.Load() != 1 {
		t.Errorf("%d answers for the greedy guest, %d for the other one", guest.answers.Load(), other.answers.Load())
	}
	stop()
	allEnded(t)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.busy) != 0 {
		t.Errorf("still busy: %v", r.busy)
	}
}

// recorder is a client that counts answers.
type recorder struct {
	dns.ResponseWriter
	from    string
	answers atomic.Int32
}

func (r *recorder) RemoteAddr() net.Addr {
	return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(r.from))
}

func (r *recorder) WriteMsg(*dns.Msg) error {
	r.answers.Add(1)
	return nil
}

func TestSystemServers(t *testing.T) {
	if why := netisotest.Root(); why != "" {
		t.Skip(why)
	}
	file := func(path, text string) {
		t.Helper()
		f := t.TempDir() + "/f"
		must(t, os.WriteFile(f, []byte(text), 0o644))
		if _, err := os.Stat(path); err != nil {
			t.Skip("cannot put a file into the place of", path)
		}
		must(t, unix.Mount(f, path, "", unix.MS_BIND, ""))
		t.Cleanup(func() { must(t, unix.Unmount(path, unix.MNT_DETACH)) })
	}
	file("/etc/resolv.conf", "nameserver 192.0.2.53\nnameserver fd00::53\noptions edns0\n")
	if got := fmt.Sprint(systemServers()); got != "[192.0.2.53:53 [fd00::53]:53]" {
		t.Error(got)
	}
	must(t, unix.Mount("none", "/run", "tmpfs", 0, ""))
	t.Cleanup(func() { must(t, unix.Unmount("/run", unix.MNT_DETACH)) })
	file("/etc/resolv.conf", "nameserver 127.0.0.53\n")
	if got := fmt.Sprint(systemServers()); got != "[127.0.0.53:53]" {
		t.Error(got)
	}
	must(t, os.MkdirAll("/run/systemd/resolve", 0o755))
	must(t, os.WriteFile("/run/systemd/resolve/resolv.conf", []byte("nameserver 10.0.0.2\n"), 0o644))
	if got := fmt.Sprint(systemServers()); got != "[127.0.0.53:53]" {
		t.Error(got)
	}
	if got := fmt.Sprint(systemdFallback(systemServers())); got != "[10.0.0.2:53]" {
		t.Error(got)
	}
}
