//go:build linux

package netiso

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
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

func TestResolverTriesAllServers(t *testing.T) {
	server, queries := upstream(t)
	dead, err := net.ListenPacket("udp4", "127.0.0.1:0") // nobody reads from it
	must(t, err)
	defer dead.Close()
	r := newResolver(t, dead.LocalAddr().String(), server)
	start := time.Now()
	if a := r.answer(query("public.example.", dns.TypeA)); answers(a) != "A "+website {
		t.Error(a)
	}
	if took := time.Since(start); took < time.Second || took > 3*time.Second {
		t.Errorf("the first answer took %s", took)
	}
	start = time.Now()
	if a := r.answer(query("corp.example.", dns.TypeA)); a.Rcode != dns.RcodeSuccess || time.Since(start) > time.Second {
		t.Errorf("%v after %s", a, time.Since(start))
	}
	if queries.Load() != 2 {
		t.Errorf("%d queries", queries.Load())
	}
	r.servers = func() []string { return nil }
	if a := r.answer(query("other.example.", dns.TypeA)); a.Rcode != dns.RcodeServerFailure {
		t.Error(a)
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
	if got := fmt.Sprint(systemServers()); got != "[10.0.0.2:53]" {
		t.Error(got)
	}
}
