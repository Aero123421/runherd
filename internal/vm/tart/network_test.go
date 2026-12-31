//go:build unix

package tart

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

func prefixes(s ...string) (all []netip.Prefix) {
	for _, p := range s {
		all = append(all, netip.MustParsePrefix(p))
	}
	return all
}

// decision applies a policy as Softnet does for TCP.
func decision(p policy, address string, port int) bool {
	return decisionProto(p, "tcp", address, port)
}

func decisionProto(p policy, proto, address string, port int) bool {
	a := netip.MustParseAddr(address)
	ok := !vm.Within(netip.PrefixFrom(a, 32), prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "240.0.0.0/4")) || address == gateway
	best := -1
	for _, list := range []struct {
		rules []string
		ok    bool
	}{{p.Allow, true}, {p.Block, false}} { // the block comes last, so that it wins
		for _, rule := range list.rules {
			var network, protocol string
			weight, to := 0, port
			if n, _ := fmt.Sscanf(rule, "out proto %s %s port %d", &protocol, &network, &to); n == 3 {
				if protocol != proto {
					continue
				}
				weight = 100
			} else if n, _ := fmt.Sscanf(rule, "out %s", &network); n < 1 {
				continue
			}
			n := netip.MustParsePrefix(strings.Replace(network, "@host", gateway+"/32", 1))
			if n.Contains(a) && to == port && weight+n.Bits() >= best {
				best, ok = weight+n.Bits(), list.ok
			}
		}
	}
	return ok
}

const gateway = "192.168.64.1"

func TestPolicy(t *testing.T) {
	const everybody = "140.82.121.4:443 " + gateway + ":7470 " + gateway + ":53"
	const nobody = gateway + ":22 10.0.0.1:80 192.168.7.7:80 100.64.0.1:80 169.254.169.254:80 224.0.0.251:5353"
	for name, c := range map[string]struct {
		allow, block, own []string
		yes, no           string // besides the above
	}{
		"nothing is allowed":                     {own: []string{"192.168.1.5/24"}, no: "192.168.1.5:22 192.168.1.1:80"},
		"public addresses in the LAN":            {own: []string{"17.0.0.1/24"}, yes: "17.0.1.1:80", no: "17.0.0.1:22 17.0.0.9:80"},
		"a public neighbour is allowed":          {own: []string{"17.0.0.1/24"}, allow: []string{"17.0.0.9/32"}, yes: "17.0.0.9:80", no: "17.0.0.1:22 17.0.0.8:80"},
		"so is all of that network":              {own: []string{"17.0.0.1/24"}, allow: []string{"17.0.0.0/16"}, yes: "17.0.0.9:80", no: "17.0.0.1:22"},
		"the Mac is in the network":              {own: []string{"192.168.1.5/24"}, allow: []string{"192.168.1.0/24"}, yes: "192.168.1.1:80", no: "192.168.1.5:22"},
		"the Mac is not in the network":          {own: []string{"192.168.1.5/24"}, allow: []string{"10.1.0.0/16"}, yes: "10.1.2.3:80", no: "192.168.1.1:80"},
		"somebody allowed the Mac's own address": {own: []string{"192.168.1.5/24"}, allow: []string{"192.168.1.5/32"}, yes: "192.168.1.5:22", no: "192.168.1.1:80"},
		"a public network is blocked":            {block: []string{"130.92.0.0/16"}, allow: []string{"130.92.7.0/24"}, yes: "130.92.7.1:80 130.93.0.1:80", no: "130.92.8.1:80"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPolicy(7470, api.Reach{Allow: prefixes(c.allow...), Block: prefixes(c.block...)}, prefixes(c.own...))
			for list, want := range map[string]bool{everybody + " " + c.yes: true, nobody + " " + c.no: false} {
				for _, s := range strings.Fields(list) {
					to := netip.MustParseAddrPort(s)
					if got := decision(p, to.Addr().String(), int(to.Port())); got != want {
						t.Errorf("%s: %t with %q", s, got, p)
					}
				}
			}
			in := slices.DeleteFunc(slices.Clone(p.Allow), func(r string) bool { return !strings.HasPrefix(r, "in ") })
			if !slices.Equal(in, []string{"in proto tcp @host"}) {
				t.Errorf("only the agent may connect to guests, but the rules are %q", in)
			}
		})
	}
	all := newPolicy(7470, api.Reach{Allow: prefixes("10.1.2.3/32"), Block: prefixes("0.0.0.0/0")}, nil)
	if decision(all, "140.82.121.4", 443) || !decision(all, "10.1.2.3", 80) || !decision(all, gateway, 7470) {
		t.Errorf("when everything is blocked: %q", all)
	}
	if got := (policy{Allow: []string{"out proto tcp @host port 1", "out 10.0.0.0/8"}, Block: []string{"out @host"}}).flags(3); !slices.Equal(got, []string{
		"--net-softnet", "--net-softnet-allow=out proto tcp @host port 1,out 10.0.0.0/8", "--net-softnet-block=out @host", "--net-softnet-control-fd=3",
	}) {
		t.Errorf("flags: %q", got)
	}
}

func TestPolicyAllowProxy(t *testing.T) {
	ap := netip.MustParseAddrPort("10.0.5.20:3128")
	p := newPolicy(7470, api.Reach{AllowProxy: &ap}, prefixes("10.0.5.10/24"))
	if !decisionProto(p, "tcp", "10.0.5.20", 3128) {
		t.Fatalf("proxy TCP port denied: %+v", p)
	}
	for _, denied := range []struct {
		proto, addr string
		port        int
	}{
		{"tcp", "10.0.5.20", 22},
		{"udp", "10.0.5.20", 3128},
		{"icmp", "10.0.5.20", 0},
		{"tcp", "10.0.5.21", 3128},
		{"tcp", "10.0.5.10", 3128},
		{"tcp", gateway, 3128},
	} {
		if decisionProto(p, denied.proto, denied.addr, denied.port) {
			t.Errorf("%s %s:%d unexpectedly allowed: %+v", denied.proto, denied.addr, denied.port, p)
		}
	}
	in := slices.DeleteFunc(slices.Clone(p.Allow), func(r string) bool { return !strings.HasPrefix(r, "in ") })
	if !slices.Equal(in, []string{"in proto tcp @host"}) {
		t.Errorf("unexpected inbound rules: %q", in)
	}

	// Dynamic @host matching proxy IP must still be blocked on the proxy port.
	gwProxy := netip.MustParseAddrPort(gateway + ":3128")
	pgw := newPolicy(7470, api.Reach{AllowProxy: &gwProxy}, nil)
	if decisionProto(pgw, "tcp", gateway, 3128) || !decisionProto(pgw, "tcp", gateway, 7470) || !decisionProto(pgw, "udp", gateway, 53) {
		t.Errorf("gateway proxy guard failed: %+v", pgw)
	}
	// Proxy port matching agent port must not block the agent port on @host.
	agentPortProxy := netip.MustParseAddrPort("10.0.5.20:7470")
	pap := newPolicy(7470, api.Reach{AllowProxy: &agentPortProxy}, nil)
	if !decisionProto(pap, "tcp", "10.0.5.20", 7470) || !decisionProto(pap, "tcp", gateway, 7470) {
		t.Errorf("agent-port proxy broke agent port: %+v", pap)
	}

	// Rejected, blocked, host-own, and malformed destinations must not emit a proxy rule.
	for name, tc := range map[string]struct {
		ap    netip.AddrPort
		block []string
		own   []string
	}{
		"blocked exact":       {ap: ap, block: []string{"10.0.5.20/32"}},
		"blocked subnet":      {ap: ap, block: []string{"10.0.5.0/24"}},
		"blocked all":         {ap: ap, block: []string{"0.0.0.0/0"}},
		"own address":         {ap: netip.MustParseAddrPort("10.0.5.10:3128"), own: []string{"10.0.5.10/24"}},
		"unspecified":         {ap: netip.MustParseAddrPort("0.0.0.0:3128")},
		"loopback":            {ap: netip.MustParseAddrPort("127.0.0.1:3128")},
		"link-local metadata": {ap: netip.MustParseAddrPort("169.254.169.254:80")},
		"azure metadata":      {ap: netip.MustParseAddrPort("168.63.129.16:80")},
		"alibaba metadata":    {ap: netip.MustParseAddrPort("100.100.100.200:80")},
		"multicast":           {ap: netip.MustParseAddrPort("224.0.0.1:3128")},
		"reserved":            {ap: netip.MustParseAddrPort("240.0.0.1:3128")},
		"broadcast":           {ap: netip.MustParseAddrPort("255.255.255.255:3128")},
		"ipv6":                {ap: netip.MustParseAddrPort("[fd00::9]:3128")},
		"ipv4 mapped ipv6":    {ap: netip.MustParseAddrPort("[::ffff:10.0.5.20]:3128")},
		"port zero":           {ap: netip.MustParseAddrPort("10.0.5.20:0")},
		"zero addrport":       {},
	} {
		t.Run(name, func(t *testing.T) {
			p := tc.ap
			pol := newPolicy(7470, api.Reach{AllowProxy: &p, Block: prefixes(tc.block...)}, prefixes(tc.own...))
			for _, rule := range pol.Allow {
				if !strings.Contains(rule, "@host") {
					t.Errorf("unexpected allow rule %q in %+v", rule, pol)
				}
			}
		})
	}
}

// softnet answers like Softnet does and keeps the requests.
func softnet(t *testing.T, conn net.Conn, answers ...string) <-chan policy {
	got := make(chan policy, len(answers))
	go func() {
		defer conn.Close()
		in := bufio.NewScanner(conn)
		for _, answer := range answers {
			if !in.Scan() {
				return
			}
			var request struct {
				Method string
				Params policy
			}
			if err := json.Unmarshal(in.Bytes(), &request); err != nil || request.Method != "softnet.policy.set" {
				t.Errorf("request %s: %v", in.Bytes(), err)
			}
			got <- request.Params
			if _, err := io.WriteString(conn, answer+"\n"); err != nil {
				t.Error(err)
			}
		}
	}()
	return got
}

func currentPolicy(t *testing.T, b *Backend) policy {
	t.Helper()
	p, err := b.policy()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func recvPolicy(t *testing.T, ch <-chan policy) policy {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for softnet.policy.set")
		return policy{}
	}
}

func testBackend() *Backend {
	return &Backend{
		o:           Options{Log: slog.New(slog.DiscardHandler)},
		port:        7470,
		controls:    map[string]*control{},
		listOwn:     func() ([]netip.Prefix, error) { return prefixes("198.51.100.10/24"), nil },
		listBridges: func() ([]netip.Prefix, error) { return nil, nil },
	}
}

func TestConfigureReachesRunningVMs(t *testing.T) {
	b := testBackend()
	first := currentPolicy(t, b)
	add := func(name string, answers ...string) <-chan policy {
		ours, theirs := net.Pipe()
		b.controls[name] = &control{conn: ours, sent: first}
		return softnet(t, theirs, answers...)
	}
	const answer = `{"jsonrpc":"2.0","id":"1","result":{"allow":["out 10.1.0.0/16"],"block":["out @host"],"ruleCount":2}}`
	good := add("good", answer, answer)
	add("gone")
	ctx := context.Background()
	if err := b.Configure(ctx, api.Reach{}); err != nil || len(b.controls) != 2 {
		t.Fatalf("nothing has changed, but: %v", err)
	}
	err := b.Configure(ctx, api.Reach{Allow: prefixes("10.1.0.0/16", "192.168.7.7/32")})
	if err == nil || !strings.Contains(err.Error(), "the VM gone keeps its network rules") || strings.Contains(err.Error(), "good") {
		t.Errorf("got %v", err)
	}
	if p := recvPolicy(t, good); !slices.Contains(p.Allow, "out 10.1.0.0/16") || !slices.Contains(p.Allow, "out 192.168.7.7/32") {
		t.Errorf("Softnet got %q", p)
	}
	for range 2 { // the second time without a request
		if err := b.Configure(ctx, api.Reach{}); err != nil {
			t.Error(err)
		}
	}
	if p := recvPolicy(t, good); !p.equal(first) {
		t.Errorf("Softnet got %q", p)
	}
}

func TestConfigureAllowProxyReload(t *testing.T) {
	b := testBackend()
	first := currentPolicy(t, b)
	const answer = `{"jsonrpc":"2.0","id":"1","result":{"ruleCount":2}}`
	ours, theirs := net.Pipe()
	b.controls["vm"] = &control{conn: ours, sent: first}
	got := softnet(t, theirs, answer, answer, answer)
	ctx := context.Background()

	ap1 := netip.MustParseAddrPort("10.0.5.20:3128")
	if err := b.Configure(ctx, api.Reach{AllowProxy: &ap1}); err != nil {
		t.Fatal(err)
	}
	if p := recvPolicy(t, got); !slices.Contains(p.Allow, "out proto tcp 10.0.5.20/32 port 3128") || !slices.Contains(p.Block, "out proto tcp @host port 3128") {
		t.Fatalf("enable got %+v", p)
	}
	ap2 := netip.MustParseAddrPort("10.0.5.21:8080")
	if err := b.Configure(ctx, api.Reach{AllowProxy: &ap2}); err != nil {
		t.Fatal(err)
	}
	if p := recvPolicy(t, got); !slices.Contains(p.Allow, "out proto tcp 10.0.5.21/32 port 8080") || slices.Contains(p.Allow, "out proto tcp 10.0.5.20/32 port 3128") {
		t.Fatalf("change got %+v", p)
	}
	if err := b.Configure(ctx, api.Reach{}); err != nil {
		t.Fatal(err)
	}
	if p := recvPolicy(t, got); !p.equal(first) {
		t.Fatalf("disable got %+v, want %+v", p, first)
	}
}

func TestPolicyBridgePrefixProxyExclusion(t *testing.T) {
	bridges := prefixes("192.168.64.1/24")
	for _, tc := range []struct {
		name string
		addr string
		want bool
	}{
		{"bridge host IP", "192.168.64.1:3128", false},
		{"sibling guest on bridge subnet", "192.168.64.7:3128", false},
		{"ipv4-mapped guest on bridge subnet", "[::ffff:192.168.64.7]:3128", false},
		{"other subnet", "192.168.65.10:3128", true},
		{"private LAN proxy", "10.0.5.20:3128", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ap := netip.MustParseAddrPort(tc.addr)
			r := withoutBridgeProxy(api.Reach{AllowProxy: &ap}, bridges)
			if (r.AllowProxy != nil) != tc.want {
				t.Fatalf("withoutBridgeProxy(%s): got %v, want kept=%v", tc.addr, r.AllowProxy, tc.want)
			}
			pol := newPolicy(7470, r, nil)
			hasProxy := slices.ContainsFunc(pol.Allow, func(rule string) bool { return !strings.Contains(rule, "@host") })
			if hasProxy != tc.want {
				t.Fatalf("newPolicy(%s): hasProxy=%v, want %v (allow=%v)", tc.addr, hasProxy, tc.want, pol.Allow)
			}
		})
	}

	// Verify Backend.policy and Backend.Configure react when bridge100+ prefix appears or disappears.
	var currentBridges []netip.Prefix
	b := testBackend()
	b.listBridges = func() ([]netip.Prefix, error) {
		return slices.Clone(currentBridges), nil
	}
	base := currentPolicy(t, b)
	const answer = `{"jsonrpc":"2.0","id":"1","result":{"ruleCount":2}}`
	ours, theirs := net.Pipe()
	b.controls["vm"] = &control{conn: ours, sent: base}
	got := softnet(t, theirs, answer, answer, answer)

	guestSubnetProxy := netip.MustParseAddrPort("192.168.64.7:3128")
	if err := b.Configure(context.Background(), api.Reach{AllowProxy: &guestSubnetProxy}); err != nil {
		t.Fatal(err)
	}
	if p := recvPolicy(t, got); !slices.Contains(p.Allow, "out proto tcp 192.168.64.7/32 port 3128") {
		t.Fatalf("expected proxy allowed before bridge prefix exists, got %+v", p)
	}

	// Once bridge100 holds 192.168.64.1/24, sibling IP 192.168.64.7 must be stripped and reloaded.
	currentBridges = prefixes("192.168.64.1/24")
	if err := b.Configure(context.Background(), api.Reach{AllowProxy: &guestSubnetProxy}); err != nil {
		t.Fatal(err)
	}
	if p := recvPolicy(t, got); !p.equal(base) {
		t.Fatalf("expected bridge prefix proxy stripped, got %+v want %+v", p, base)
	}

	// A proxy on a different subnet remains allowed with bridge100 active.
	otherProxy := netip.MustParseAddrPort("192.168.65.10:3128")
	if err := b.Configure(context.Background(), api.Reach{AllowProxy: &otherProxy}); err != nil {
		t.Fatal(err)
	}
	if p := recvPolicy(t, got); !slices.Contains(p.Allow, "out proto tcp 192.168.65.10/32 port 3128") {
		t.Fatalf("expected non-bridge proxy allowed, got %+v", p)
	}
}

func TestSyncBootedControlRecomputesProxyAfterBridgeAppears(t *testing.T) {
	b := testBackend()
	var currentBridges []netip.Prefix
	b.listBridges = func() ([]netip.Prefix, error) {
		return slices.Clone(currentBridges), nil
	}
	guestSubnetProxy := netip.MustParseAddrPort("192.168.64.7:3128")
	b.reach = api.Reach{AllowProxy: &guestSubnetProxy}

	// Simulate newControl() before bridge100 exists: proxy is initially allowed.
	initial, gen, err := b.policyWithGen()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(initial.Allow, "out proto tcp 192.168.64.7/32 port 3128") {
		t.Fatalf("expected proxy allowed before bridge100 exists, got %+v", initial)
	}
	ours, theirs := controlPair(t)
	c := &control{conn: ours, sent: initial, gen: gen, timeout: 500 * time.Millisecond}
	b.controls["vm"] = c

	applied := make(chan policy, 1)
	go func() {
		in := bufio.NewScanner(theirs)
		for in.Scan() {
			var r struct {
				ID     string `json:"id"`
				Params policy `json:"params"`
			}
			if err := json.Unmarshal(in.Bytes(), &r); err != nil {
				return
			}
			applied <- r.Params
			_, _ = io.WriteString(theirs, `{"jsonrpc":"2.0","id":"`+r.ID+`","result":{}}`+"\n")
		}
	}()

	// bridge100 now exists, without any Configure call or configGen bump.
	currentBridges = prefixes("192.168.64.1/24")
	if err := b.syncBootedControlContext(t.Context(), "vm", c); err != nil {
		t.Fatalf("syncBootedControlContext failed: %v", err)
	}
	select {
	case got := <-applied:
		if slices.Contains(got.Allow, "out proto tcp 192.168.64.7/32 port 3128") {
			t.Fatalf("post-boot sync failed to strip bridge100 proxy: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-boot policy update")
	}
	_ = ours.Close()
}

func TestBootSerializedWithConfigure(t *testing.T) {
	dir := t.TempDir()
	b := fakeMac(t, dir)
	b.listOwn = func() ([]netip.Prefix, error) { return prefixes("198.51.100.10/24"), nil }
	b.listBridges = func() ([]netip.Prefix, error) { return nil, nil }
	// Enable Softnet in probe check without invoking host macOS tooling.
	b.checking.Lock()
	b.checked, b.softnet, b.problem = time.Now(), true, nil
	b.checking.Unlock()

	ap := netip.MustParseAddrPort("10.0.5.20:3128")
	mustConfigure := func(r api.Reach) {
		if err := b.Configure(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	mustConfigure(api.Reach{AllowProxy: &ap})

	const name = guestPrefix + "race"
	if err := newVM(b.vmDir(name), []byte(`{"os":"darwin"}`), nil); err != nil {
		t.Fatal(err)
	}
	inPolicy := make(chan struct{})
	releasePolicy := make(chan struct{})
	b.listOwn = func() ([]netip.Prefix, error) {
		select {
		case <-inPolicy:
		default:
			close(inPolicy)
			<-releasePolicy
		}
		return prefixes("198.51.100.10/24"), nil
	}

	// Start boot; it reads the initial policy (with AllowProxy) and pauses before launching.
	bootErr := make(chan error, 1)
	go func() {
		_, err := b.boot(context.Background(), name)
		bootErr <- err
	}()
	<-inPolicy

	// Concurrently revoke AllowProxy. Because boot and Configure share configMu,
	// Configure must block until boot has launched and registered the VM's control.
	cfgDone := make(chan error, 1)
	go func() {
		cfgDone <- b.Configure(context.Background(), api.Reach{})
	}()
	select {
	case err := <-cfgDone:
		t.Fatalf("Configure returned while boot held policy snapshot: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releasePolicy)
	// Fake tart does not speak the Softnet control protocol, so Configure must see
	// the newly registered control (and either fail trying to update it or drop it).
	select {
	case err := <-cfgDone:
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("expected Configure to target booted VM %s, got %v", name, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Configure")
	}
	// If Configure acquired configMu before post-boot sync and timed out (leaving
	// the control dirty), post-boot sync must retry instead of skipping and report
	// the failure (stopping the VM) rather than silently returning nil.
	if err := <-bootErr; err != nil && !strings.Contains(err.Error(), "could not sync network rules") {
		t.Fatalf("boot failed unexpectedly: %v", err)
	}

	// Also verify a failed cmd.Start does not leak a dead control entry.
	if err := b.remove(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	t.Run("failed start does not leak control", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := b.boot(context.Background(), name); err == nil {
			t.Fatal("expected boot failure when tart is missing from PATH")
		}
		b.mu.Lock()
		_, leaked := b.controls[name]
		b.mu.Unlock()
		if leaked {
			t.Fatalf("failed boot leaked control entry for %s", name)
		}
	})
}

func TestSoftnetRefuses(t *testing.T) {
	ours, theirs := net.Pipe()
	softnet(t, theirs, `{"jsonrpc":"2.0","id":"1","error":{"code":-32602,"message":"bad rule"}}`)
	c := &control{conn: ours}
	if err := c.set(newPolicy(7470, api.Reach{}, nil)); err == nil || err.Error() != "bad rule" {
		t.Errorf("got %v", err)
	}
}

func TestListenerClosesStrangers(t *testing.T) {
	b := &Backend{o: Options{Dir: t.TempDir()}}
	l, address, err := b.Listen(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		accepted <- err
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if address != "http://_gateway:"+port {
		t.Errorf("guests are told %s", address)
	}
	c, err := net.Dial("tcp4", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the connection stays open: %v", err)
	}
	l.Close()
	if err := <-accepted; err == nil {
		t.Error("a connection was accepted that did not come from a VM")
	}
}

func TestSameNetwork(t *testing.T) {
	own := netip.MustParsePrefix("192.168.64.1/24")
	for remote, want := range map[string]bool{
		"192.168.64.7": true, "192.168.64.1": false, "192.168.65.7": false, "127.0.0.1": false, "10.0.0.2": false,
	} {
		if got := sameNetwork(own, netip.MustParseAddr(remote)); got != want {
			t.Errorf("%s: %v", remote, got)
		}
	}
}

func TestOnlyVMs(t *testing.T) {
	const head = `bridge100: flags=8a63<UP,BROADCAST,SMART,RUNNING,ALLMULTI,SIMPLEX,MULTICAST> mtu 1500
	options=3<RXCSUM,TXCSUM>
	ether 5e:52:30:c4:7d:64
	inet 192.168.64.1 netmask 0xffffff00 broadcast 192.168.64.255
	Configuration:
		id 0:0:0:0:0:0 priority 0 hellotime 0 fwddelay 0
		maxage 0 holdcnt 0 proto stp maxaddr 100 timeout 1200
		root id 0:0:0:0:0:0 priority 0 ifcost 0 port 0
		ipfilter disabled flags 0x0
`
	const vmenet0 = "\tmember: vmenet0 flags=3<LEARNING,DISCOVER>\n\t        ifmaxaddr 0 port 18 priority 0 path cost 0\n"
	const wifi = "\tmember: ap1 flags=3<LEARNING,DISCOVER>\n\t        ifmaxaddr 0 port 12 priority 0 path cost 0\n"
	const tail = "\tnd6 options=201<PERFORMNUD,DAD>\n\tmedia: autoselect\n\tstatus: active\n"
	for name, c := range map[string]struct {
		output string
		want   bool
	}{
		"VMs":              {head + vmenet0 + strings.ReplaceAll(vmenet0, "vmenet0", "vmenet11") + tail, true},
		"Internet Sharing": {head + wifi + tail, false},
		"both":             {head + vmenet0 + wifi + tail, false},
		"nobody":           {head + tail, false},
		"gone":             {"", false},
	} {
		if got := onlyVMs(c.output); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	for name, want := range map[string]bool{"bridge100": true, "bridge1002": true, "bridge0": false, "bridge99": false, "en0": false} {
		if vmBridge.MatchString(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}
