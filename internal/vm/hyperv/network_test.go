package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestPlanNAT(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	for _, c := range []struct {
		name   string
		nats   []nat
		create bool
		err    string
	}{
		{"none", nil, true, ""},
		{"ours", []nat{{"runherd", "10.213.0.0/16"}}, false, ""},
		{"ours next to another", []nat{{"docker", "172.28.0.0/20"}, {"runherd", "10.213.0.0/16"}}, false, ""},
		{"ours before the subnet changed", []nat{{"runherd", "10.99.0.0/16"}}, true, ""},
		{"a larger one of somebody else", []nat{{"lab", "10.0.0.0/8"}}, false, ""},
		{"another", []nat{{"docker", "172.28.0.0/20"}}, false, "`Remove-NetNat -Name \"docker\"`"},
		{"a smaller one", []nat{{"lab", "10.213.7.0/24"}}, false, "lab"},
		{"one that is no network", []nat{{"odd", ""}}, false, "odd"},
	} {
		create, err := planNAT(guests, c.nats)
		if create != c.create || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, %v", c.name, create, err)
		}
	}
}

func TestOverlap(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	with := func(name, address string) []adapter {
		return []adapter{lan, {Name: name, Addresses: []netip.Prefix{netip.MustParsePrefix(address)}}}
	}
	if err := overlap(guests, with("vEthernet (runherd)", "10.213.0.1/16")); err != nil {
		t.Error(err)
	}
	for _, address := range []string{"10.213.4.5/24", "10.1.2.3/8"} {
		if err := overlap(guests, with("Office", address)); err == nil || !strings.Contains(err.Error(), "Office") || !strings.Contains(err.Error(), "network.subnet") {
			t.Errorf("%s: %v", address, err)
		}
	}
}

func TestResolvers(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	list := func(s ...string) (out []netip.Addr) {
		for _, a := range s {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	uplink := &adapter{DNS: list("127.0.0.1", "fe80::1", "192.168.1.1", "10.213.0.1", "169.254.1.1", "192.168.1.1", "::ffff:9.9.9.9")}
	for _, c := range []struct {
		configured []string
		uplink     *adapter
		want       []netip.Addr
	}{
		{nil, uplink, list("192.168.1.1", "9.9.9.9")},
		{[]string{"1.1.1.1"}, uplink, list("1.1.1.1")},
		{nil, nil, nil},
		{[]string{"2606:4700:4700::1111"}, uplink, nil}, // guests cannot reach it, so asking others would be a surprise
	} {
		if got := resolvers(c.configured, c.uplink, guests); !slices.Equal(got, c.want) {
			t.Errorf("%v: %v", c.configured, got)
		}
	}
}

func TestConnect(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	for range 3 {
		if err := b.Configure(t.Context(), api.Reach{}); err != nil {
			t.Fatal(err)
		}
	}
	setup := m.requests(t, "network")
	if len(setup) != 1 || string(setup[0]) != `{"address":"127.77.0.1","bits":16,"name":"runherd","port":7470,"subnet":"127.77.0.0/16"}` {
		t.Fatalf("%s", setup)
	}
	if got := m.requests(t, "nat"); len(got) != 1 || string(got[0]) != `{"name":"runherd","subnet":"127.77.0.0/16"}` {
		t.Fatalf("%s", got)
	}

	// Somebody creates a NAT of his own, which costs us ours.
	m.answer(t, "network", `{"nats":[{"name":"docker","prefix":"172.28.0.0/20"}]}`)
	b.connected = b.connected.Add(-2 * time.Minute)
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Errorf("the rules do not depend on the NAT, but: %v", err)
	}
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("a VM without internet starts: %v", err)
	}
	m.answer(t, "probe", `{"administrator":true,"service":"Running","module":true,"hypervisor":true}`)
	if _, err := b.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("Probe says %v", err)
	}
	m.answer(t, "network", `{"nats":[{"name":"runherd","prefix":"127.77.0.0/16"}]}`)
	b.connected = b.connected.Add(-2 * time.Minute)
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err != nil {
		t.Error(err)
	}
	if n := len(m.requests(t, "nat")); n != 1 {
		t.Errorf("created a NAT %d times", n)
	}

	// A machine can come into a network that uses the same addresses.
	hotel := lan
	hotel.Addresses = []netip.Prefix{netip.MustParsePrefix("127.77.3.4/24")}
	m.setAdapters(hotel, inner)
	n := len(m.requests(t, "network"))
	if err := b.Start(t.Context(), testSpec(t, "vm-2")); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("error is %v", err)
	}
	if len(m.requests(t, "network")) != n {
		t.Error("changed the network of the machine")
	}
}

// The port for guests works again after somebody removed the switch.
func TestForwardServers(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	addrs := func(s ...string) (out []netip.Addr) {
		for _, a := range s {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	uplink := adapter{Index: 7, Name: "Wi-Fi", DNS: addrs("192.168.1.1", "::ffff:9.9.9.9", "10.213.0.1", "0.0.0.0", "224.0.0.1", "fe80::1", "192.168.1.1")}
	guestNIC := adapter{Index: 12, Name: "vEthernet (runherd)", Addresses: []netip.Prefix{netip.MustParsePrefix("10.213.0.1/16")}, DNS: addrs("10.213.0.2")}
	corpLAN := adapter{Index: 9, Name: "Corp", Addresses: []netip.Prefix{netip.MustParsePrefix("172.16.1.10/24")}, DNS: addrs("172.16.1.1", "127.0.0.1")}

	// With explicit configured DNS, loopback and IPv6 are allowed because the host sends the query.
	got := forwardServers([]string{"127.0.0.1", "2606:4700:4700::1111", "10.213.0.1", "0.0.0.0", "fe80::1", "::ffff:1.1.1.1"}, surroundings{adapters: []adapter{uplink, corpLAN}, uplink: &uplink}, guests)
	want := []string{"127.0.0.1:53", "[2606:4700:4700::1111]:53", "1.1.1.1:53"}
	if !slices.Equal(got, want) {
		t.Errorf("configured: got %v, want %v", got, want)
	}

	// With an uplink, only the uplink's DNS servers are used.
	got = forwardServers(nil, surroundings{adapters: []adapter{uplink, corpLAN, guestNIC}, uplink: &uplink}, guests)
	want = []string{"192.168.1.1:53", "9.9.9.9:53"}
	if !slices.Equal(got, want) {
		t.Errorf("uplink: got %v, want %v", got, want)
	}

	// Without a public internet route (uplink == nil), non-guest active adapters' DNS servers are used.
	got = forwardServers(nil, surroundings{adapters: []adapter{guestNIC, corpLAN}, uplink: nil}, guests)
	want = []string{"172.16.1.1:53", "127.0.0.1:53"}
	if !slices.Equal(got, want) {
		t.Errorf("no uplink: got %v, want %v", got, want)
	}

	// Completely offline: no DNS servers returned (and local DNS startup still succeeds).
	got = forwardServers(nil, surroundings{adapters: []adapter{guestNIC}, uplink: nil}, guests)
	if len(got) != 0 {
		t.Errorf("offline: got %v, want empty", got)
	}

	// Uplink with empty DNS falls back to active non-guest adapters.
	emptyUplink := adapter{Index: 7, Name: "Wi-Fi"}
	got = forwardServers(nil, surroundings{adapters: []adapter{emptyUplink, guestNIC, corpLAN}, uplink: &emptyUplink}, guests)
	want = []string{"172.16.1.1:53", "127.0.0.1:53"}
	if !slices.Equal(got, want) {
		t.Errorf("empty uplink DNS: got %v, want %v", got, want)
	}

	// Uplink whose DNS entries are all filtered out falls back to active non-guest adapters.
	unusableUplink := adapter{Index: 7, Name: "Wi-Fi", DNS: addrs("0.0.0.0", "fe80::1", "224.0.0.1", "10.213.0.1")}
	got = forwardServers(nil, surroundings{adapters: []adapter{unusableUplink, guestNIC, corpLAN}, uplink: &unusableUplink}, guests)
	if !slices.Equal(got, want) {
		t.Errorf("unusable uplink DNS: got %v, want %v", got, want)
	}

	// Unusable uplink DNS still falls back even when adapters share Index 0.
	zeroUplink := adapter{Name: "Wi-Fi", DNS: addrs("0.0.0.0")}
	zeroOther := adapter{Name: "VPN", DNS: addrs("10.50.0.2")}
	got = forwardServers(nil, surroundings{adapters: []adapter{zeroUplink, zeroOther}, uplink: &zeroUplink}, guests)
	if !slices.Equal(got, []string{"10.50.0.2:53"}) {
		t.Errorf("zero-index fallback: got %v, want [10.50.0.2:53]", got)
	}

	// Unusable uplink DNS with only guest switch available returns empty.
	got = forwardServers(nil, surroundings{adapters: []adapter{unusableUplink, guestNIC}, uplink: &unusableUplink}, guests)
	if len(got) != 0 {
		t.Errorf("unusable uplink with only guest NIC: got %v, want empty", got)
	}

	// Explicit configured DNS that yields no usable addresses must not fall back to adapters.
	got = forwardServers([]string{"0.0.0.0", "fe80::1", "not-an-ip"}, surroundings{adapters: []adapter{uplink, corpLAN}, uplink: &uplink}, guests)
	if len(got) != 0 {
		t.Errorf("unusable configured DNS: got %v, want empty", got)
	}
}

func TestForwardServersFiltersWindowsAutoDNS(t *testing.T) {
	guests := netip.MustParsePrefix("10.213.0.0/16")
	addrs := func(s ...string) (out []netip.Addr) {
		for _, a := range s {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	for _, a := range []string{"fec0:0:0:ffff::1", "fec0:0:0:ffff::2", "fec0:0:0:ffff::3", "FEC0:0000:0000:FFFF::1", "fec0:0:0:ffff::1%12"} {
		if !isWindowsAutoDNS(netip.MustParseAddr(a)) {
			t.Errorf("expected %s to be recognized as Windows auto DNS placeholder", a)
		}
	}
	for _, a := range []string{"2606:4700:4700::1111", "2001:4860:4860::8888", "fd00::1", "::1", "fec0:0:0:ffff::4", "1.1.1.1"} {
		if isWindowsAutoDNS(netip.MustParseAddr(a)) {
			t.Errorf("did not expect %s to be filtered as Windows auto DNS placeholder", a)
		}
	}

	// Placeholders before real IPv6/IPv4 servers are dropped while real IPv6 is retained.
	mixedUplink := adapter{Index: 7, Name: "Wi-Fi", DNS: addrs("fec0:0:0:ffff::1", "fec0:0:0:ffff::2", "fec0:0:0:ffff::3", "2606:4700:4700::1111", "1.1.1.1")}
	corpLAN := adapter{Index: 9, Name: "Corp", DNS: addrs("2001:4860:4860::8888", "172.16.1.1")}
	got := forwardServers(nil, surroundings{adapters: []adapter{mixedUplink, corpLAN}, uplink: &mixedUplink}, guests)
	want := []string{"[2606:4700:4700::1111]:53", "1.1.1.1:53"}
	if !slices.Equal(got, want) {
		t.Errorf("mixed uplink: got %v, want %v", got, want)
	}

	// Uplink with only Windows auto placeholders falls back to active non-guest adapters.
	autoOnlyUplink := adapter{Index: 7, Name: "Wi-Fi", DNS: addrs("fec0:0:0:ffff::1", "fec0:0:0:ffff::2", "fec0:0:0:ffff::3")}
	got = forwardServers(nil, surroundings{adapters: []adapter{autoOnlyUplink, corpLAN}, uplink: &autoOnlyUplink}, guests)
	want = []string{"[2001:4860:4860::8888]:53", "172.16.1.1:53"}
	if !slices.Equal(got, want) {
		t.Errorf("auto-only uplink fallback: got %v, want %v", got, want)
	}

	// Explicit configured list also filters placeholders while retaining real IPv6.
	got = forwardServers([]string{"fec0:0:0:ffff::1", "2606:4700:4700::1111", "fec0:0:0:ffff::3%7"}, surroundings{adapters: []adapter{corpLAN}}, guests)
	want = []string{"[2606:4700:4700::1111]:53"}
	if !slices.Equal(got, want) {
		t.Errorf("configured: got %v, want %v", got, want)
	}
}

func TestPolicyForProxyAndReachAliasing(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})

	const guest = "127.77.0.10"
	lastRules := func() []rule {
		t.Helper()
		reqs := m.requests(t, "protect")
		if len(reqs) == 0 {
			t.Fatal("expected at least one protect request")
		}
		var pr protectRequest
		if err := json.Unmarshal(reqs[len(reqs)-1], &pr); err != nil {
			t.Fatal(err)
		}
		return pr.Rules
	}

	// Private host address not in Allow must never be permitted via AllowProxy.
	ownPrivate := netip.MustParseAddrPort("192.168.1.20:3128")
	allow := []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}
	block := []netip.Prefix{netip.MustParsePrefix("130.92.0.0/16")}
	reach := api.Reach{Allow: allow, Block: block, AllowProxy: &ownPrivate}
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatal(err)
	}
	if verdict(t, lastRules(), packet{outbound, "TCP", guest, "192.168.1.20", 50000, 3128}) {
		t.Fatal("proxy allowed guest to reach host private IP")
	}

	// Mutating caller's Reach slices and pointer after Configure must trigger reload.
	countBeforeMutate := len(m.requests(t, "protect"))
	allow[0] = netip.MustParsePrefix("10.30.0.0/16")
	block[0] = netip.MustParsePrefix("130.93.0.0/16")
	ownPrivate = netip.MustParseAddrPort("192.168.1.25:3128") // LAN neighbor, not host IP
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatal(err)
	}
	if got := len(m.requests(t, "protect")); got != countBeforeMutate+1 {
		t.Fatalf("expected protect reload after caller mutated Reach, got %d calls (want %d)", got, countBeforeMutate+1)
	}
	rules := lastRules()
	if !verdict(t, rules, packet{outbound, "TCP", guest, "192.168.1.25", 50000, 3128}) {
		t.Fatal("neighbor LAN proxy should be allowed")
	}
	if !verdict(t, rules, packet{outbound, "TCP", guest, "10.30.1.1", 50000, 80}) || verdict(t, rules, packet{outbound, "TCP", guest, "10.20.1.1", 50000, 80}) {
		t.Fatal("updated Allow slice was not applied")
	}
	if !verdict(t, rules, packet{outbound, "TCP", guest, "130.92.1.1", 50000, 80}) || verdict(t, rules, packet{outbound, "TCP", guest, "130.93.1.1", 50000, 80}) {
		t.Fatal("updated Block slice was not applied")
	}

	// Host acquires the proxy's private IP: Configure must reload and revoke proxy rule.
	countBeforeAcquire := len(m.requests(t, "protect"))
	acquired := lan
	acquired.Addresses = []netip.Prefix{netip.MustParsePrefix("192.168.1.25/24")}
	m.setAdapters(acquired, inner)
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatal(err)
	}
	if got := len(m.requests(t, "protect")); got != countBeforeAcquire+1 {
		t.Fatalf("expected protect reload when host acquired proxy IP, got %d calls (want %d)", got, countBeforeAcquire+1)
	}
	if verdict(t, lastRules(), packet{outbound, "TCP", guest, "192.168.1.25", 50000, 3128}) {
		t.Fatal("proxy rule remained after host acquired proxy IP")
	}

	// Host gives up the proxy's private IP: Configure must reload and restore proxy rule.
	countBeforeRelease := len(m.requests(t, "protect"))
	m.setAdapters(lan, inner)
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatal(err)
	}
	if got := len(m.requests(t, "protect")); got != countBeforeRelease+1 {
		t.Fatalf("expected protect reload when host released proxy IP, got %d calls (want %d)", got, countBeforeRelease+1)
	}
	if !verdict(t, lastRules(), packet{outbound, "TCP", guest, "192.168.1.25", 50000, 3128}) {
		t.Fatal("proxy rule was not restored after host released proxy IP")
	}

	// Proxy inside VM subnet or IPv4-mapped IPv6 matching local IP / subnet is stripped in policyFor.
	s, err := b.look()
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"127.77.0.1:3128", "127.77.0.5:3128", "192.168.1.20:3128", "[::ffff:192.168.1.20]:3128", "[::ffff:127.77.0.5]:3128"} {
		ap := netip.MustParseAddrPort(raw)
		b.mu.Lock()
		b.reach = api.Reach{AllowProxy: &ap}
		b.mu.Unlock()
		p, err := b.policyFor(s, false)
		if err != nil {
			t.Fatal(err)
		}
		if p.reach.AllowProxy != nil {
			t.Errorf("policyFor kept disallowed proxy %s: %+v", raw, p.reach.AllowProxy)
		}
	}
}

func TestConnectRetriesFailedReopen(t *testing.T) {
	b, m := testBackend(t)
	b.dnsPort = freePort(t, b.host)
	l, _, err := b.Listen(t.Context(), 0)
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()

	// Replace listener open hook and DNS retry hook so we can inject single failures
	// and assert exact reopen counts without waiting 15s per retry.
	var listenerCalls, listenerFail, dnsBindCalls, dnsFail atomic.Int32
	origInner := l.(*listener).current()
	port := origInner.Addr().(*net.TCPAddr).Port
	addr := netip.AddrPortFrom(b.host, uint16(port)).String()
	l.(*listener).open = func() (net.Listener, error) {
		listenerCalls.Add(1)
		if listenerFail.CompareAndSwap(1, 0) {
			return nil, errors.New("listener bind failed once")
		}
		return (&net.ListenConfig{}).Listen(t.Context(), "tcp4", addr)
	}
	b.mu.Lock()
	d := b.dns
	b.mu.Unlock()
	d.retryFn = func(_ context.Context, f func() error) error {
		dnsBindCalls.Add(1)
		if dnsFail.CompareAndSwap(1, 0) {
			return errors.New("dns bind failed once")
		}
		return f()
	}

	// Case 1: switch lost, listener.reopen fails once, dnsSrv.reopen succeeds.
	listenerFail.Store(1)
	m.setAdapters(lan)
	time.AfterFunc(100*time.Millisecond, func() { m.setAdapters(lan, inner) })
	if err := b.connect(t.Context()); err == nil || !strings.Contains(err.Error(), "listener bind failed once") {
		t.Fatalf("expected listener reopen error, got %v", err)
	}
	if listenerCalls.Load() != 1 || dnsBindCalls.Load() != 2 { // UDP + TCP
		t.Fatalf("after first failure: listener=%d dns=%d, want 1, 2", listenerCalls.Load(), dnsBindCalls.Load())
	}
	d.mu.Lock()
	udpAfter1, tcpAfter1 := d.udp, d.tcp
	d.mu.Unlock()
	netCalls := len(m.requests(t, "network"))

	// Next connect (switch healthy, within 1 minute) retries only listener.
	if err := b.connect(t.Context()); err != nil {
		t.Fatalf("listener retry failed: %v", err)
	}
	if listenerCalls.Load() != 2 || dnsBindCalls.Load() != 2 {
		t.Fatalf("after listener retry: listener=%d dns=%d, want 2, 2", listenerCalls.Load(), dnsBindCalls.Load())
	}
	if got := len(m.requests(t, "network")); got != netCalls {
		t.Fatalf("healthy switch was re-setup during reopen retry: %d vs %d", got, netCalls)
	}
	d.mu.Lock()
	if d.udp != udpAfter1 || d.tcp != tcpAfter1 {
		t.Fatal("healthy DNS server was reopened unnecessarily")
	}
	d.mu.Unlock()

	// Case 2: switch lost again, listener.reopen succeeds, dnsSrv.reopen fails once.
	dnsFail.Store(1)
	m.setAdapters(lan)
	time.AfterFunc(100*time.Millisecond, func() { m.setAdapters(lan, inner) })
	if err := b.connect(t.Context()); err == nil || !strings.Contains(err.Error(), "dns bind failed once") {
		t.Fatalf("expected DNS reopen error, got %v", err)
	}
	if listenerCalls.Load() != 3 || dnsBindCalls.Load() != 3 {
		t.Fatalf("after DNS failure: listener=%d dns=%d, want 3, 3", listenerCalls.Load(), dnsBindCalls.Load())
	}
	healthyInner := l.(*listener).current()

	// Next connect retries only DNS without replacing healthy listener.
	if err := b.connect(t.Context()); err != nil {
		t.Fatalf("DNS retry failed: %v", err)
	}
	if listenerCalls.Load() != 3 || dnsBindCalls.Load() != 5 { // UDP + TCP
		t.Fatalf("after DNS retry: listener=%d dns=%d, want 3, 5", listenerCalls.Load(), dnsBindCalls.Load())
	}
	if l.(*listener).current() != healthyInner {
		t.Fatal("healthy listener was replaced unnecessarily")
	}

	// Case 3: healthy periodic refresh (>1m elapsed) touches neither listener nor DNS.
	b.connected = b.connected.Add(-2 * time.Minute)
	if err := b.connect(t.Context()); err != nil {
		t.Fatalf("healthy refresh failed: %v", err)
	}
	if listenerCalls.Load() != 3 || dnsBindCalls.Load() != 5 {
		t.Fatalf("healthy refresh reopened sockets: listener=%d dns=%d, want 3, 5", listenerCalls.Load(), dnsBindCalls.Load())
	}

	// Case 4: network setup fails while switch is lost, then switch returns externally;
	// next connect still reopens both listener and DNS.
	m.setAdapters(lan)
	m.answer(t, "network", "")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.connect(canceled); err == nil {
		t.Fatal("expected canceled network setup to fail")
	}
	m.setAdapters(lan, inner)
	if err := b.connect(t.Context()); err != nil {
		t.Fatalf("reopen after external switch recovery failed: %v", err)
	}
	if listenerCalls.Load() != 4 || dnsBindCalls.Load() != 7 {
		t.Fatalf("after external recovery: listener=%d dns=%d, want 4, 7", listenerCalls.Load(), dnsBindCalls.Load())
	}
	if got := queryA(t, "udp", net.JoinHostPort(b.host.String(), strconv.Itoa(b.dnsPort)), api.CacheHost+"."); got != b.host.String() {
		t.Errorf("DNS did not answer after recovery: got %q, want %s", got, b.host)
	}
}

func TestListen(t *testing.T) {
	b, m := testBackend(t)
	b.dnsPort = freePort(t, b.host)
	l, address, err := b.Listen(t.Context(), 7470)
	if err != nil {
		t.Skip(err) // Macs only have 127.0.0.1
	}
	defer l.Close()
	if address != "http://127.77.0.1:7470" || l.Addr().String() != "127.77.0.1:7470" {
		t.Errorf("%s, %s", address, l.Addr())
	}
	accepted := make(chan error, 1)
	accept := func() {
		c, err := l.Accept()
		if err == nil {
			c.Close()
		}
		accepted <- err
	}
	go accept()
	m.setAdapters(lan)
	time.AfterFunc(100*time.Millisecond, func() { m.setAdapters(lan, inner) })
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	if n := len(m.requests(t, "network")); n != 2 {
		t.Errorf("the network was set up %d times", n)
	}
	c, err := net.Dial("tcp4", "127.77.0.1:7470")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := <-accepted; err != nil {
		t.Error(err)
	}
	// The DNS forwarder reopened as well and still answers cache.runherd.internal.
	if got := queryA(t, "udp", net.JoinHostPort(b.host.String(), strconv.Itoa(b.dnsPort)), api.CacheHost+"."); got != b.host.String() {
		t.Errorf("after switch reopen, cache host resolved to %q, want %s", got, b.host)
	}
	go accept()
	l.Close()
	if err := <-accepted; err == nil {
		t.Error("accepts connections after the end")
	}
	if err := l.(*listener).reopen(); err != nil {
		t.Error(err)
	}
	if c, err := net.Dial("tcp4", "127.77.0.1:7470"); err == nil {
		c.Close()
		t.Error("came back after it was closed")
	}
	b.mu.Lock()
	hasDNS := b.dns != nil
	b.mu.Unlock()
	if hasDNS {
		t.Error("local DNS forwarder remained registered after Close")
	}
}

func TestListenDNSBindError(t *testing.T) {
	b, _ := testBackend(t)
	busy, err := net.ListenPacket("udp4", netip.AddrPortFrom(b.host, 0).String())
	if err != nil {
		t.Skip(err)
	}
	defer busy.Close()
	b.dnsPort = busy.LocalAddr().(*net.UDPAddr).Port
	// The fake switch is already up. Keep the short retry deadline for
	// binding DNS, independent of how long the helper process takes to start.
	b.connected = time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if l, _, err := b.Listen(ctx, 0); err == nil {
		l.Close()
		t.Fatal("expected Listen to fail when DNS port is occupied")
	} else if !strings.Contains(err.Error(), "DNS port") {
		t.Errorf("unexpected error: %v", err)
	}
	if b.dns != nil || b.listener != nil {
		t.Error("Listen leaked state after DNS bind failure")
	}
}

func TestListenerAcceptSurvivesFailedReopen(t *testing.T) {
	openOn := func() (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	}
	var fail atomic.Bool
	reopened := make(chan struct{}, 4)
	l := &listener{
		open: func() (net.Listener, error) {
			if fail.Load() {
				return nil, errors.New("bind failed")
			}
			n, err := openOn()
			if err == nil {
				reopened <- struct{}{}
			}
			return n, err
		},
	}
	if err := l.reopen(); err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	<-reopened
	origAddr := l.Addr()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		c, err := l.Accept()
		accepted <- acceptResult{c, err}
	}()
	// Give Accept a moment to enter inner.Accept().
	time.Sleep(20 * time.Millisecond)

	// Rebind fails: old listener is closed, but Accept must wait instead of failing permanently.
	fail.Store(true)
	if err := l.reopen(); err == nil || !strings.Contains(err.Error(), "bind failed") {
		t.Fatalf("expected bind failed, got %v", err)
	}
	if l.current() != nil {
		t.Fatal("failed reopen left closed inner listener installed")
	}
	if got := l.Addr(); got == nil || got.String() != origAddr.String() {
		t.Fatalf("Addr() during failed reopen = %v, want %v", got, origAddr)
	}
	select {
	case res := <-accepted:
		if res.conn != nil {
			res.conn.Close()
		}
		t.Fatalf("Accept returned prematurely after failed reopen: %v", res.err)
	case <-time.After(50 * time.Millisecond):
	}

	// Rebind succeeds: waiting Accept resumes and receives the connection on the new listener.
	fail.Store(false)
	if err := l.reopen(); err != nil {
		t.Fatalf("recovery reopen failed: %v", err)
	}
	<-reopened
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatalf("dial recovered listener: %v", err)
	}
	defer c.Close()
	select {
	case res := <-accepted:
		if res.err != nil {
			t.Fatalf("Accept failed after recovery: %v", res.err)
		}
		res.conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not resume after recovery")
	}

	// Close while waiting after a failed reopen unblocks Accept with net.ErrClosed.
	fail.Store(true)
	if err := l.reopen(); err == nil {
		t.Fatal("expected second bind failure")
	}
	waiting := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if c != nil {
			c.Close()
		}
		waiting <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := l.Close(); err != nil {
		t.Fatalf("Close after failed reopen: %v", err)
	}
	select {
	case err := <-waiting:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close returned %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept remained blocked after Close")
	}
}

func TestListenerCloseWhileReopenBlocked(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var first atomic.Bool
	first.Store(true)
	l := &listener{
		open: func() (net.Listener, error) {
			if first.CompareAndSwap(true, false) {
				return (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
			}
			close(started)
			<-release
			return (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		},
	}
	if err := l.reopen(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = l.reopen()
	})
	<-started
	closed := make(chan struct{})
	go func() {
		_ = l.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("Close blocked waiting for in-flight reopen")
	}
	close(release)
	wg.Wait()
	if l.current() != nil {
		t.Fatal("in-flight reopen installed a listener after Close")
	}
}

func TestWithoutNATErrorAndConfigureSurfacesReopenFailure(t *testing.T) {
	natErr := natError{errors.New("other NAT exists")}
	reopenErr := errors.New("listener reopen failed")
	if got := withoutNATError(nil); got != nil {
		t.Fatalf("nil: got %v", got)
	}
	if got := withoutNATError(natErr); got != nil {
		t.Fatalf("natErr: got %v", got)
	}
	if got := withoutNATError(reopenErr); !errors.Is(got, reopenErr) {
		t.Fatalf("reopenErr: got %v", got)
	}
	joined := errors.Join(natErr, reopenErr)
	got := withoutNATError(joined)
	if got == nil || !errors.Is(got, reopenErr) || errors.Is(got, natErr) {
		t.Fatalf("joined: got %v, want only reopenErr", got)
	}

	b, m := testBackend(t)
	m.answer(t, "probe", `{"administrator":true,"service":"Running","module":true,"hypervisor":true}`)
	b.dnsPort = freePort(t, b.host)
	l, _, err := b.Listen(t.Context(), 0)
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	l.(*listener).open = func() (net.Listener, error) {
		return nil, reopenErr
	}
	b.mu.Lock()
	b.noNAT = natErr
	b.reopenListener = true
	b.mu.Unlock()
	if err := b.Configure(t.Context(), api.Reach{}); !errors.Is(err, reopenErr) {
		t.Fatalf("Configure swallowed reopen failure alongside natError: got %v", err)
	}
	// Listen must also surface reopen failures joined with natError.
	b.mu.Lock()
	b.reopenListener = true
	b.mu.Unlock()
	if l2, _, err := b.Listen(t.Context(), 0); !errors.Is(err, reopenErr) {
		if l2 != nil {
			l2.Close()
		}
		t.Fatalf("Listen swallowed reopen failure alongside natError: got %v", err)
	}
}

func TestListenCanceledContextFails(t *testing.T) {
	b, _ := testBackend(t)
	withBase(t, b)
	b.dnsPort = freePort(t, b.host)
	b.connected = time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if l, _, err := b.Listen(ctx, 0); err == nil {
		l.Close()
		t.Fatal("expected Listen with canceled context to fail")
	}
}

func TestProbe(t *testing.T) {
	good := facts{Administrator: true, Service: "Running", Module: true, Hypervisor: true}
	for _, c := range []struct {
		name   string
		change func(*facts)
		want   string // part of the message, empty when there is no problem
	}{
		{"fine", func(*facts) {}, ""},
		{"no rights", func(f *facts) { *f = facts{Server: true} }, "administrator rights"},
		{"client without Hyper-V", func(f *facts) { *f = facts{Administrator: true, Firmware: true, Feature: "Disabled"} }, "Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All"},
		{"server without Hyper-V", func(f *facts) { *f = facts{Administrator: true, Server: true, Firmware: true, Feature: "Disabled"} }, "Install-WindowsFeature -Name Hyper-V -IncludeManagementTools"},
		{"Windows Home", func(f *facts) { *f = facts{Administrator: true, Home: true, Firmware: true} }, "Windows Home has no Hyper-V"},
		{"before the restart", func(f *facts) { *f = facts{Administrator: true, Feature: "EnablePending"} }, "restart this machine"},
		{"without the cmdlets", func(f *facts) { f.Module = false }, "not completely installed"},
		{"firmware", func(f *facts) { f.Hypervisor = false }, "firmware settings"},
		{"hypervisor turned off", func(f *facts) { f.Hypervisor, f.Firmware = false, true }, "hypervisorlaunchtype auto"},
		{"service", func(f *facts) { f.Service = "Stopped" }, "Start-Service vmms"},
	} {
		f := good
		c.change(&f)
		if err := f.problem(); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	b, m := testBackend(t)
	m.answer(t, "probe", asJSON(t, good))
	for range 3 {
		got, err := b.Probe(t.Context())
		if want := (api.BackendFacts{Name: "hyperv", Guests: []api.Platform{{OS: api.Windows, Arch: api.X64}, linux}}); err != nil || asJSON(t, got) != asJSON(t, want) {
			t.Fatalf("%+v, %v", got, err)
		}
	}
	if n := len(m.requests(t, "probe")); n != 1 {
		t.Errorf("asked Windows %d times", n)
	}
	var in json.RawMessage
	if in = m.requests(t, "probe")[0]; string(in) != "null" {
		t.Errorf("%s", in)
	}
}
