package hyperv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/Aero123421/runherd/internal/api"
)

func freePort(t *testing.T, addr netip.Addr) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", netip.AddrPortFrom(addr, 0).String())
	if err != nil {
		t.Skip(err)
	}
	defer pc.Close()
	port := pc.LocalAddr().(*net.UDPAddr).Port
	l, err := net.Listen("tcp4", netip.AddrPortFrom(addr, uint16(port)).String())
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	return port
}

func startFakeDNS(t *testing.T, records map[string][]string) string {
	t.Helper()
	var (
		pc   net.PacketConn
		l    net.Listener
		addr string
	)
	for range 16 {
		var err error
		pc, err = net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = pc.LocalAddr().String()
		l, err = net.Listen("tcp4", addr)
		if err == nil {
			break
		}
		_ = pc.Close()
		pc = nil
	}
	if pc == nil || l == nil {
		t.Fatal("could not find matching free UDP/TCP port for fake DNS server")
	}
	handler := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		a := new(dns.Msg).SetReply(q)
		if q.IsEdns0() != nil {
			a.SetEdns0(4096, false)
		}
		for _, ask := range q.Question {
			for _, rec := range records[strings.ToLower(ask.Name)] {
				rr, err := dns.NewRR(ask.Name + " 60 IN " + rec)
				if err != nil {
					continue
				}
				if rr.Header().Rrtype == ask.Qtype || rr.Header().Rrtype == dns.TypeCNAME {
					a.Answer = append(a.Answer, rr)
				}
			}
			if ask.Qtype == dns.TypeTXT && strings.ToLower(ask.Name) == "big.example." {
				if _, ok := w.RemoteAddr().(*net.UDPAddr); ok {
					a.Truncate(dns.MinMsgSize)
				}
			}
		}
		_ = w.WriteMsg(a)
	})
	for _, s := range []*dns.Server{{PacketConn: pc, Handler: handler}, {Listener: l, Handler: handler}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = sync.OnceFunc(func() { close(started) })
		go func() {
			defer s.NotifyStartedFunc()
			_ = s.ActivateAndServe()
		}()
		<-started
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return addr
}

func queryA(t *testing.T, network, server, name string) string {
	t.Helper()
	a, _, err := (&dns.Client{Net: network}).Exchange(new(dns.Msg).SetQuestion(name, dns.TypeA), server)
	if err != nil {
		t.Fatalf("DNS query %s via %s to %s failed: %v", name, network, server, err)
	}
	var out []string
	for _, rr := range a.Answer {
		if ar, ok := rr.(*dns.A); ok {
			out = append(out, ar.A.String())
		}
	}
	return strings.Join(out, ",")
}

func TestDNSForwarderLiveSwitchAndFiltering(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	srvA := startFakeDNS(t, map[string][]string{
		"split.example.": {"A 140.82.121.4"},
		"mixed.example.": {"A 140.82.121.4", "A 192.168.1.20", "A 192.168.1.50", "A 10.20.1.5", "A 127.77.0.9", "A 130.92.1.1", "AAAA 2606:4700::1111"},
		"big.example.":   {`TXT "` + strings.Repeat("a", 200) + `" "` + strings.Repeat("b", 200) + `" "` + strings.Repeat("c", 200) + `" "` + strings.Repeat("d", 200) + `"`},
	})
	srvB := startFakeDNS(t, map[string][]string{
		"split.example.": {"A 140.82.121.99"},
	})
	var mu sync.Mutex
	active := srvA
	d := newDNSForwarder(t.Context(), b, port)
	d.serverAddrs = func() []string {
		mu.Lock()
		defer mu.Unlock()
		return []string{active}
	}
	if err := d.reopen(); err != nil {
		t.Fatal(err)
	}
	defer d.close()

	listenAddr := net.JoinHostPort(b.host.String(), strconv.Itoa(port))

	// Guest queries fixed host address before network switch.
	if got := queryA(t, "udp", listenAddr, "split.example."); got != "140.82.121.4" {
		t.Fatalf("before switch: got %q", got)
	}
	if got := queryA(t, "udp", listenAddr, api.CacheHost+"."); got != b.host.String() {
		t.Fatalf("cache host: got %q, want %s", got, b.host)
	}
	// Truncated UDP response falls back to TCP automatically when the client asks over TCP.
	if a, _, err := (&dns.Client{Net: "udp"}).Exchange(new(dns.Msg).SetQuestion("big.example.", dns.TypeTXT), listenAddr); err != nil || !a.Truncated || a.Len() > dns.MinMsgSize {
		t.Fatalf("expected truncated UDP TXT answer, got %v (err=%v)", a, err)
	}
	if a, _, err := (&dns.Client{Net: "tcp"}).Exchange(new(dns.Msg).SetQuestion("big.example.", dns.TypeTXT), listenAddr); err != nil || a.Truncated || len(a.Answer) == 0 {
		t.Fatalf("TCP TXT fallback failed: %v, answers=%v", err, a)
	}
	// AXFR is refused.
	if a, _, err := (&dns.Client{Net: "tcp"}).Exchange(new(dns.Msg).SetQuestion("example.", dns.TypeAXFR), listenAddr); err != nil || a.Rcode != dns.RcodeRefused {
		t.Fatalf("AXFR should be refused: rcode=%v err=%v", a, err)
	}

	// Policy filtering matches port ACL rules: hides private/host-own/guest-subnet/blocked/IPv6, keeps allowed private.
	b.mu.Lock()
	b.reach = api.Reach{Allow: prefixes("10.20.0.0/16", "192.168.1.0/24"), Block: prefixes("130.92.0.0/16")}
	b.mu.Unlock()
	if got := queryA(t, "udp", listenAddr, "mixed.example."); got != "140.82.121.4,192.168.1.50,10.20.1.5" {
		t.Fatalf("filtered A records: got %q", got)
	}
	if a, _, err := (&dns.Client{Net: "udp"}).Exchange(new(dns.Msg).SetQuestion("mixed.example.", dns.TypeAAAA), listenAddr); err != nil || len(a.Answer) != 0 {
		t.Fatalf("expected IPv6 AAAA records hidden, got %v (err=%v)", a, err)
	}

	// Simulate host network switch from srvA to srvB; same guest keeps querying listenAddr.
	mu.Lock()
	active = srvB
	mu.Unlock()
	d.refresh()
	if got := queryA(t, "udp", listenAddr, "split.example."); got != "140.82.121.99" {
		t.Fatalf("after switch: got %q, want 140.82.121.99", got)
	}
	if got := queryA(t, "tcp", listenAddr, "split.example."); got != "140.82.121.99" {
		t.Fatalf("after switch (TCP): got %q, want 140.82.121.99", got)
	}

	// Unprotected mode returns unfiltered answers.
	mu.Lock()
	active = srvA
	mu.Unlock()
	d.unprotected = true
	if got := queryA(t, "udp", listenAddr, "mixed.example."); !strings.Contains(got, "192.168.1.20") || !strings.Contains(got, "130.92.1.1") {
		t.Fatalf("unprotected should not filter: got %q", got)
	}
}

func TestStartupWithoutInternetRouteAndLocalDNS(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	// No public internet route (uplink == 0) and no configured network.dns.
	m.setAdapters(inner)
	m.setUplink(0)
	b.dnsPort = freePort(t, b.host)

	l, _, err := b.Listen(t.Context(), 0)
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()

	if err := errors.Join(b.Configure(t.Context(), api.Reach{}), b.Start(t.Context(), testSpec(t, "vm-offline"))); err != nil {
		t.Fatalf("startup without public internet route failed: %v", err)
	}
	r, ok := b.record("vm-offline")
	if !ok || !r.LocalDNS {
		t.Fatalf("expected LocalDNS record, got %+v (ok=%v)", r, ok)
	}
	var started machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &started); err != nil {
		t.Fatal(err)
	}
	medium, err := os.ReadFile(started.Medium)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(medium, []byte(`"dns":["`+b.host.String()+`"]`)) {
		t.Errorf("bootstrap medium did not configure host DNS proxy %s", b.host)
	}
	// Guest port ACL allows host:53 and denies direct private DNS.
	if !verdict(t, started.Rules, packet{outbound, "UDP", started.Address, b.host.String(), 50000, 53}) {
		t.Error("guest cannot reach local DNS proxy")
	}
	if verdict(t, started.Rules, packet{outbound, "UDP", started.Address, "192.168.1.1", 50000, 53}) {
		t.Error("guest should not reach upstream DNS directly")
	}

	// While completely offline, cache.runherd.internal resolves and external queries return SERVFAIL cleanly.
	listenAddr := net.JoinHostPort(b.host.String(), strconv.Itoa(b.dnsPort))
	if got := queryA(t, "udp", listenAddr, api.CacheHost+"."); got != b.host.String() {
		t.Errorf("offline cache host resolved to %q, want %s", got, b.host)
	}
	if a, _, err := (&dns.Client{Net: "udp"}).Exchange(new(dns.Msg).SetQuestion("example.com.", dns.TypeA), listenAddr); err != nil || a.Rcode != dns.RcodeServerFailure {
		t.Errorf("expected SERVFAIL while offline, got %v (err=%v)", a, err)
	}

	// Host later connects to Wi-Fi with different DNS server: local-DNS VM needs zero protect ACL churn.
	wifi := lan
	wifi.DNS = []netip.Addr{netip.MustParseAddr("172.20.0.1")}
	m.setAdapters(wifi, inner)
	m.setUplink(7)
	beforeProtect := len(m.requests(t, "protect"))
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	if got := len(m.requests(t, "protect")); got != beforeProtect {
		t.Errorf("local-DNS VM had %d unnecessary protect rewrites on host DNS switch", got-beforeProtect)
	}
}

func TestConfigureMixedLegacyAndLocalDNS(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	// Legacy direct-DNS VM (LocalDNS=false).
	writeRecord(t, b, "legacy-vm", record{Address: netip.MustParseAddr("127.77.0.30"), VMID: testGUID1, Owner: "tok-l", LocalDNS: false})
	// New local-DNS VM (LocalDNS=true).
	writeRecord(t, b, "local-vm", record{Address: netip.MustParseAddr("127.77.0.31"), VMID: testGUID2, Owner: "tok-n", LocalDNS: true})

	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	initial := len(m.requests(t, "protect"))
	if initial != 2 {
		t.Fatalf("expected 2 initial protect calls, got %d", initial)
	}

	// Switch host DNS: only the legacy direct-DNS VM should get rewritten rules.
	wifi := lan
	wifi.DNS = []netip.Addr{netip.MustParseAddr("172.20.0.1")}
	m.setAdapters(wifi, inner)
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	reqs := m.requests(t, "protect")
	if len(reqs) != initial+1 {
		t.Fatalf("expected exactly 1 protect call (legacy VM only), got %d", len(reqs)-initial)
	}
	var pr protectRequest
	if err := json.Unmarshal(reqs[len(reqs)-1], &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Name != "runherd-legacy-vm" || pr.ID != testGUID1 {
		t.Errorf("expected legacy-vm to be updated, got %+v", pr.vmTarget)
	}
	if !verdict(t, pr.Rules, packet{outbound, "UDP", "127.77.0.30", "172.20.0.1", 50000, 53}) {
		t.Error("legacy-vm did not get updated direct DNS rule")
	}

	// Verify local-vm's earlier rules still allow host:53 and block direct upstream DNS.
	var localRules []rule
	for _, raw := range reqs[:initial] {
		var p protectRequest
		if err := json.Unmarshal(raw, &p); err == nil && p.Name == "runherd-local-vm" {
			localRules = p.Rules
		}
	}
	if !slices.ContainsFunc(localRules, func(r rule) bool { return r.RemoteIPAddress == b.host.String() && r.RemotePort == "53" }) {
		t.Error("local-vm rules missing host:53 allow rule")
	}
	if verdict(t, localRules, packet{outbound, "UDP", "127.77.0.31", "192.168.1.1", 50000, 53}) {
		t.Error("local-vm rules erroneously allowed direct upstream DNS")
	}
}

type emsgsizePacketConn struct {
	net.PacketConn
	inject atomic.Int32
}

func (c *emsgsizePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	if c.inject.Add(-1) >= 0 {
		return 0, nil, syscall.EMSGSIZE
	}
	return c.PacketConn.ReadFrom(p)
}

func TestDNSForwarderLargeUDPAndEMSGSIZE(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	srv := startFakeDNS(t, map[string][]string{
		"ok.example.": {"A 140.82.121.4"},
	})
	d := newDNSForwarder(t.Context(), b, port)
	d.serverAddrs = func() []string { return []string{srv} }
	if err := d.reopen(); err != nil {
		t.Fatal(err)
	}
	defer d.close()

	d.mu.Lock()
	udpSize := d.udp.UDPSize
	d.mu.Unlock()
	if udpSize != dns.MaxMsgSize {
		t.Fatalf("udp.UDPSize = %d, want %d", udpSize, dns.MaxMsgSize)
	}

	listenAddr := net.JoinHostPort(b.host.String(), strconv.Itoa(port))

	// Send a large (>1232B) EDNS0 UDP request with RFC 7830 padding and verify the
	// server answers it and stays healthy for subsequent requests.
	q := new(dns.Msg).SetQuestion("ok.example.", dns.TypeA)
	opt := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}}
	opt.SetUDPSize(4096)
	opt.Option = append(opt.Option, &dns.EDNS0_PADDING{Padding: make([]byte, 2000)})
	q.Extra = append(q.Extra, opt)
	if wire, err := q.Pack(); err != nil || len(wire) <= maxDNSPacket {
		t.Fatalf("expected large query >%d bytes, got %d (err=%v)", maxDNSPacket, len(wire), err)
	}
	a, _, err := (&dns.Client{Net: "udp", UDPSize: 4096}).Exchange(q, listenAddr)
	if err != nil {
		t.Fatalf("large UDP query failed: %v", err)
	}
	if a.Rcode != dns.RcodeSuccess || len(a.Answer) != 1 {
		t.Fatalf("unexpected large UDP response: %v", a)
	}
	if got := queryA(t, "udp", listenAddr, "ok.example."); got != "140.82.121.4" {
		t.Fatalf("follow-up query after large UDP failed: got %q", got)
	}

	// Verify dnsReader converts EMSGSIZE into a temporary net.Error so miekg/dns's
	// PacketConn read loop survives instead of exiting permanently.
	rawPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc := &emsgsizePacketConn{PacketConn: rawPC}
	pc.inject.Store(2)
	testSrv := &dns.Server{
		PacketConn:     pc,
		Handler:        d,
		UDPSize:        dns.MaxMsgSize,
		DecorateReader: func(r dns.Reader) dns.Reader { return dnsReader{r} },
	}
	if err := d.startServer(testSrv, "UDP", rawPC.LocalAddr().String()); err != nil {
		_ = rawPC.Close()
		t.Fatal(err)
	}
	defer func() { _ = testSrv.Shutdown() }()

	if got := queryA(t, "udp", rawPC.LocalAddr().String(), api.CacheHost+"."); got != b.host.String() {
		t.Fatalf("DNS server did not survive EMSGSIZE: got %q, want %s", got, b.host)
	}
}

func TestDNSForwarderReopenReportsStartupFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failTCP   bool
		returnErr error
	}{
		{name: "udp_error", failTCP: false, returnErr: errors.New("udp activate boom")},
		{name: "udp_nil_exit", failTCP: false, returnErr: nil},
		{name: "tcp_error", failTCP: true, returnErr: errors.New("tcp activate boom")},
		{name: "tcp_nil_exit", failTCP: true, returnErr: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := testBackend(t)
			port := freePort(t, b.host)
			d := newDNSForwarder(t.Context(), b, port)
			defer d.close()
			var calls atomic.Int32
			d.activateFn = func(s *dns.Server) error {
				n := calls.Add(1)
				if (!tc.failTCP && n == 1) || (tc.failTCP && n == 2) {
					return tc.returnErr
				}
				return s.ActivateAndServe()
			}
			err := d.reopen()
			if err == nil {
				t.Fatal("expected reopen to fail when ActivateAndServe returned before NotifyStartedFunc")
			}
			if tc.returnErr != nil && !errors.Is(err, tc.returnErr) {
				t.Fatalf("expected wrapped error %v, got %v", tc.returnErr, err)
			}
			d.mu.Lock()
			hasUDP, hasTCP := d.udp != nil, d.tcp != nil
			d.mu.Unlock()
			if hasUDP || hasTCP {
				t.Fatalf("reopen leaked server state after startup failure: udp=%v tcp=%v", hasUDP, hasTCP)
			}
			// Port must be released after failure so a subsequent reopen succeeds cleanly.
			d.activateFn = nil
			if err := d.reopen(); err != nil {
				t.Fatalf("subsequent reopen failed (socket leak?): %v", err)
			}
		})
	}
}

func TestDNSForwarderCanceledContextRace(t *testing.T) {
	b, _ := testBackend(t)
	for range 50 {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		d := newDNSForwarder(ctx, b, freePort(t, b.host))
		// Wait briefly for AfterFunc callback to run concurrently, then close too.
		time.Sleep(time.Millisecond)
		if err := d.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDNSMalformedQuestionCountRateLimited(t *testing.T) {
	b, _ := testBackend(t)
	d := newDNSForwarder(t.Context(), b, 0)
	defer d.close()
	d.udpRate = 0.001 // effectively no refill during test
	d.udpBurst = 2

	udpAddr := &net.UDPAddr{IP: net.IPv4(127, 77, 0, 10), Port: 53000}
	send := func(q *dns.Msg) *dns.Msg {
		w := &captureDNSWriter{remote: udpAddr}
		d.ServeDNS(w, q)
		return w.msg
	}

	// Zero-question query consumes token 1 and gets FORMERR.
	q0 := new(dns.Msg)
	if resp := send(q0); resp == nil || resp.Rcode != dns.RcodeFormatError {
		t.Fatalf("0-question query #1: got %v, want FORMERR", resp)
	}
	// Two-question query consumes token 2 and gets FORMERR.
	q2 := new(dns.Msg)
	q2.Question = []dns.Question{
		{Name: "a.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET},
		{Name: "b.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET},
	}
	if resp := send(q2); resp == nil || resp.Rcode != dns.RcodeFormatError {
		t.Fatalf("2-question query #2: got %v, want FORMERR", resp)
	}
	// Third malformed query exceeds burst and must be dropped without response.
	if resp := send(q0); resp != nil {
		t.Fatalf("0-question query #3: expected rate-limited drop, got %v", resp)
	}
	// Subsequent valid query from the same guest must also be rate-limited.
	qValid := new(dns.Msg).SetQuestion(api.CacheHost+".", dns.TypeA)
	if resp := send(qValid); resp != nil {
		t.Fatalf("valid query after malformed burst: expected rate-limited drop, got %v", resp)
	}

	// A different guest with an exhausted busy slot also drops malformed queries.
	other := netip.MustParseAddr("127.77.0.11")
	d.stateMu.Lock()
	d.guests[other] = &dnsGuestState{busy: maxDNSQueries, last: time.Now(), lim: d.guests[netip.MustParseAddr("127.77.0.10")].lim}
	d.stateMu.Unlock()
	w := &captureDNSWriter{remote: &net.TCPAddr{IP: net.IPv4(127, 77, 0, 11), Port: 53001}}
	d.ServeDNS(w, q0)
	if w.msg != nil {
		t.Fatalf("malformed TCP query over busy limit should be dropped, got %v", w.msg)
	}
}

type captureDNSWriter struct {
	remote net.Addr
	msg    *dns.Msg
}

func (w *captureDNSWriter) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 77, 0, 1), Port: 53}
}
func (w *captureDNSWriter) RemoteAddr() net.Addr        { return w.remote }
func (w *captureDNSWriter) WriteMsg(m *dns.Msg) error   { w.msg = m; return nil }
func (w *captureDNSWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *captureDNSWriter) Close() error                { return nil }
func (w *captureDNSWriter) TsigStatus() error           { return nil }
func (w *captureDNSWriter) TsigTimersOnly(bool)         {}
func (w *captureDNSWriter) Hijack()                     {}
