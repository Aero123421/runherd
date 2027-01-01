//go:build linux

package netiso

import (
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func networks(list ...string) (out []netip.Prefix) {
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// plain returns a network that nothing has been done with yet.
func plain(t *testing.T, subnet, file string) (*Network, *logs) {
	t.Helper()
	var l logs
	n, err := New(config.AgentNetwork{Subnet: subnet}, file, slog.New(slog.NewTextHandler(&l, nil)))
	must(t, err)
	return n, &l
}

func TestScript(t *testing.T) {
	n, _ := plain(t, "10.213.0.0/16", filepath.Join(t.TempDir(), "none"))
	n.guests[5] = true
	n.near = networks("130.92.10.0/24")
	n.reach = api.Reach{Allow: networks("10.1.0.0/16", "192.168.1.5/32"), Block: networks("130.92.0.0/16")}
	open := []string{
		"iifname \"rh*\" ip daddr 10.213.0.1 udp dport 53 dnat ip to 10.213.0.1:1053\n",
		"iifname \"rh*\" ip daddr 10.213.0.1 tcp dport 53 dnat ip to 10.213.0.1:1054\n",
		"ip daddr 10.213.0.1 udp dport 1053 accept\n",
		"ip daddr 10.213.0.1 tcp dport { 1054, 7470 } accept\n",
	}
	before, err := n.script()
	must(t, err)
	n.ports = ports{Guest: 7470, DNSUDP: 1053, DNSTCP: 1054}
	after, err := n.script()
	must(t, err)
	for _, s := range open {
		if strings.Contains(before, s) || !strings.Contains(after, s) {
			t.Errorf("a port must open with Listen: %s", s)
		}
	}
	withoutProxyRule := strings.ReplaceAll(before, "meta l4proto tcp ip daddr . tcp dport @proxy return", "")
	if strings.Contains(before, "dnat ip") || strings.Contains(withoutProxyRule, " dport ") {
		t.Errorf("there are open ports before Listen:\n%s", before)
	}
	for _, s := range []string{
		"\ndelete table inet runherd\n", "\ndelete table arp runherd\n",
		"add element inet runherd closed { 0.0.0.0/8, 10.0.0.0/8, ", ", 240.0.0.0/4, 130.92.10.0/24, 130.92.0.0/16 }\n",
		"ip saddr 10.213.0.0/16 drop\n", "ip daddr 10.213.0.0/16 drop\n",
		"ip saddr 10.213.0.1 ip daddr 10.213.0.0/16 oifname != \"lo\" oifname != \"rh*\" drop\n",
		"add element inet runherd allowed { 10.1.0.0/16, 192.168.1.5/32 }\n",
		"add element inet runherd guests { \"rh5\" . 02:72:68:d5:00:06 . 10.213.0.6 }\n",
		"add element arp runherd guests { \"rh5\" . 02:72:68:d5:00:06 . 10.213.0.6 }\n",
	} {
		if !strings.Contains(before, s) || !strings.Contains(after, s) {
			t.Errorf("missing in the rules: %s", s)
		}
	}
}

func TestNumbers(t *testing.T) {
	for _, c := range []struct {
		subnet             string
		number, most       int
		address, mac, link string
	}{
		{"10.213.0.0/16", 1, 65533, "10.213.0.2/32", "02:72:68:d5:00:02", "rh1"},
		{"10.213.0.0/16", 255, 65533, "10.213.1.0/32", "02:72:68:d5:01:00", "rh255"},
		{"10.213.0.0/16", 65533, 65533, "10.213.255.254/32", "02:72:68:d5:ff:fe", "rh65533"},
		{"192.168.7.0/24", 253, 253, "192.168.7.254/32", "02:72:68:a8:07:fe", "rh253"},
		{"10.0.0.0/8", 16777213, 16777213, "10.255.255.254/32", "02:72:68:ff:ff:fe", "rh16777213"},
	} {
		n, _ := plain(t, c.subnet, filepath.Join(t.TempDir(), "none"))
		g := n.Guest(c.number)
		if g.Address != c.address || g.MAC != c.mac || LinkName(c.number) != c.link || n.Max() != c.most {
			t.Errorf("%s, guest %d: %+v, %s, at most %d", c.subnet, c.number, g, LinkName(c.number), n.Max())
		}
		host := netip.MustParsePrefix(c.subnet).Addr().Next().String()
		if g.Gateway != host || strings.Join(g.DNS, " ") != host || g.MTU < 576 || g.MTU > 9000 {
			t.Errorf("%s, guest %d: %+v", c.subnet, c.number, g)
		}
	}
}

func TestNew(t *testing.T) {
	file := filepath.Join(t.TempDir(), "reach.json")
	for text, want := range map[string]int{
		`{"allow":["10.1.0.0/16","192.168.1.5/32"]}`:  2,
		`{"allow":["10.1.0.0/16","192.168.1.5/320"]}`: 0, // better nothing than something wrong
	} {
		must(t, os.WriteFile(file, []byte(text), 0o600))
		n, log := plain(t, "10.213.0.0/16", file)
		if got := n.reach.Allow; len(got) != want || strings.Contains(log.String(), "WARN") != (want == 0) {
			t.Errorf("%s: %v, %s", text, got, log)
		}
	}
	must(t, os.WriteFile(file, []byte(`{"allow_proxy":"10.0.5.20:3128"}`), 0o600))
	n, log := plain(t, "10.213.0.0/16", file)
	if n.reach.AllowProxy == nil || n.reach.AllowProxy.String() != "10.0.5.20:3128" || log.String() != "" {
		t.Errorf("allow_proxy from disk: %v, log=%s", n.reach.AllowProxy, log)
	}
	must(t, os.WriteFile(file, []byte(`{"allow_proxy":"bad"}`), 0o600))
	n, log = plain(t, "10.213.0.0/16", file)
	if n.reach.AllowProxy != nil || !strings.Contains(log.String(), "WARN") {
		t.Errorf("malformed allow_proxy from disk: %v, log=%s", n.reach.AllowProxy, log)
	}
	if _, err := New(config.AgentNetwork{Subnet: "10.213.0.0"}, file, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a single address is no subnet")
	}
}

func TestAllowProxyScript(t *testing.T) {
	ap := netip.MustParseAddrPort("10.0.5.20:3128")
	n, _ := plain(t, "10.213.0.0/16", filepath.Join(t.TempDir(), "none"))
	n.near = networks("10.0.5.0/24")
	n.local = []netip.Addr{netip.MustParseAddr("10.0.5.10")}
	n.ports = ports{Guest: 7470, DNSUDP: 1053, DNSTCP: 1054}
	n.reach = api.Reach{AllowProxy: &ap}

	s, err := n.script()
	must(t, err)
	for _, want := range []string{
		"set proxy {\n\t\ttype ipv4_addr . inet_service\n\t}\n",
		"chain allow_closed {\n\t\tip daddr @allowed return\n\t\tmeta l4proto tcp ip daddr . tcp dport @proxy return\n\t\treject with icmp type admin-prohibited\n\t}\n",
		"fib daddr type != unicast reject with icmp type admin-prohibited\n\t\tip daddr @closed jump allow_closed\n",
		"oifname \"rh*\" reject with icmp type admin-prohibited\n\t\tip daddr @closed jump allow_closed\n",
		"flush set inet runherd proxy\nadd element inet runherd proxy { 10.0.5.20 . 3128 }\n",
		"ct state invalid drop\n",
		"ct state new add @to_internet { ip saddr ct count over 8192 } reject with icmp type admin-prohibited\n",
		"tcp flags syn tcp option maxseg size set rt mtu\n",
		"ip daddr 10.213.0.1 tcp dport { 1054, 7470 } accept\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "add element inet runherd allowed ") {
		t.Errorf("proxy host must not be added to allowed set:\n%s", s)
	}
	if strings.Contains(s, "ip daddr 10.0.5.20 accept") {
		t.Errorf("proxy rule must not permit whole host:\n%s", s)
	}

	// Ensure rejected, blocked, local, subnet, and malformed destinations leave the proxy set empty.
	for name, tc := range map[string]struct {
		ap    netip.AddrPort
		block []netip.Prefix
	}{
		"blocked exact":       {ap: ap, block: networks("10.0.5.20/32")},
		"blocked subnet":      {ap: ap, block: networks("10.0.5.0/24")},
		"blocked all":         {ap: ap, block: networks("0.0.0.0/0")},
		"host local addr":     {ap: netip.MustParseAddrPort("10.0.5.10:3128")},
		"guest gateway":       {ap: netip.MustParseAddrPort("10.213.0.1:3128")},
		"guest subnet":        {ap: netip.MustParseAddrPort("10.213.0.5:3128")},
		"unspecified":         {ap: netip.MustParseAddrPort("0.0.0.0:3128")},
		"this network":        {ap: netip.MustParseAddrPort("0.1.2.3:3128")},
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
			n.reach = api.Reach{AllowProxy: &p, Block: tc.block}
			got, err := n.script()
			must(t, err)
			if strings.Contains(got, "add element inet runherd proxy") || strings.Contains(got, ". 3128") || strings.Contains(got, ". 80") {
				t.Errorf("unexpected proxy element generated:\n%s", got)
			}
			if !strings.Contains(got, "flush set inet runherd proxy\n") || !strings.Contains(got, "ip daddr @closed jump allow_closed\n") {
				t.Errorf("missing empty proxy set flush or allow_closed jump:\n%s", got)
			}
		})
	}
}

func TestAllowProxySetReload(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "nft.log")
	failFile := filepath.Join(dir, "nft.fail")
	nftPath := filepath.Join(dir, "nft")
	fakeNFT := "#!/bin/sh\n" +
		"echo \"ARGS:$*\" >> " + logFile + "\n" +
		"if [ \"$1\" = \"-f\" ]; then\n" +
		"  if [ -e " + failFile + " ]; then echo boom >&2; exit 1; fi\n" +
		"  cat >> " + logFile + "\n" +
		"  echo \"---END---\" >> " + logFile + "\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo \"table $3 $4 {}\"\n"
	must(t, os.WriteFile(nftPath, []byte(fakeNFT), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	readRuns := func() string {
		b, _ := os.ReadFile(logFile)
		return string(b)
	}
	clearRuns := func() { _ = os.Remove(logFile) }

	origHost := listHostNetworks
	t.Cleanup(func() { listHostNetworks = origHost })
	listHostNetworks = func() ([]netip.Prefix, []netip.Addr, error) {
		return networks("10.0.5.0/24"), []netip.Addr{netip.MustParseAddr("10.0.5.10")}, nil
	}

	saved := filepath.Join(dir, "reach.json")
	n, _ := plain(t, "10.213.0.0/16", saved)
	n.near = networks("10.0.5.0/24")
	n.local = []netip.Addr{netip.MustParseAddr("10.0.5.10")}
	n.listing = "initial"
	n.kept = true

	// Unchanged opt-out is a no-op.
	must(t, n.Set(api.Reach{}))
	if got := readRuns(); got != "" {
		t.Fatalf("unexpected nft call for unchanged reach:\n%s", got)
	}

	// Enabling AllowProxy updates only sets so dynamic accounting sets are preserved.
	ap1 := netip.MustParseAddrPort("10.0.5.20:3128")
	must(t, n.Set(api.Reach{AllowProxy: &ap1}))
	runs := readRuns()
	if !strings.Contains(runs, "ARGS:-f -") || strings.Contains(runs, "delete table inet runherd") ||
		!strings.Contains(runs, "flush set inet runherd proxy\nadd element inet runherd proxy { 10.0.5.20 . 3128 }\n") || n.loadedProxy != ap1 {
		t.Fatalf("enable set update mismatch: loadedProxy=%v\n%s", n.loadedProxy, runs)
	}
	clearRuns()

	// Mutating caller's pointer after Set must not mutate stored reach.
	ap1Copy := ap1
	ap1 = netip.MustParseAddrPort("10.0.5.99:9999")
	if n.reach.AllowProxy == nil || *n.reach.AllowProxy != ap1Copy {
		t.Fatalf("stored AllowProxy was mutated: %v", n.reach.AllowProxy)
	}

	// Changing AllowProxy updates the proxy set in place without recreating the table.
	ap2 := netip.MustParseAddrPort("10.0.5.21:8080")
	must(t, n.Set(api.Reach{AllowProxy: &ap2}))
	runs = readRuns()
	if strings.Contains(runs, "delete table inet runherd") ||
		!strings.Contains(runs, "add element inet runherd proxy { 10.0.5.21 . 8080 }") ||
		strings.Contains(runs, "10.0.5.20 . 3128") || n.loadedProxy != ap2 {
		t.Fatalf("change set update mismatch: loadedProxy=%v\n%s", n.loadedProxy, runs)
	}
	clearRuns()

	// Same AllowProxy skips nft update.
	ap2Same := netip.MustParseAddrPort("10.0.5.21:8080")
	must(t, n.Set(api.Reach{AllowProxy: &ap2Same}))
	if got := readRuns(); got != "" {
		t.Fatalf("unexpected nft call for unchanged AllowProxy:\n%s", got)
	}

	// Revoking AllowProxy when reach.json cannot be written still clears the stale
	// allow_proxy in place (never deleting the file) and flushes the proxy set.
	must(t, os.Mkdir(saved+".new", 0o700))
	if err := n.Set(api.Reach{}); err == nil {
		t.Fatal("expected persistence error when reach.json.new is blocked")
	}
	rawSaved, err := os.ReadFile(saved)
	must(t, err)
	if strings.TrimSpace(string(rawSaved)) != "{}" {
		t.Fatalf("expected sanitized empty reach object {}, got %q", string(rawSaved))
	}
	restarted, _ := plain(t, "10.213.0.0/16", saved)
	if restarted.reach.AllowProxy != nil {
		t.Fatalf("restarted Network revived AllowProxy: %v", restarted.reach.AllowProxy)
	}
	runs = readRuns()
	if strings.Contains(runs, "delete table inet runherd") || !strings.Contains(runs, "flush set inet runherd proxy\n") ||
		strings.Contains(runs, "add element inet runherd proxy") || n.loadedProxy.IsValid() || n.kept {
		t.Fatalf("revoke update mismatch: loadedProxy=%v kept=%v\n%s", n.loadedProxy, n.kept, runs)
	}
	must(t, os.Remove(saved+".new"))
	clearRuns()

	// Blocking AllowProxy via Block keeps proxy set empty without table recreation.
	must(t, n.Set(api.Reach{AllowProxy: &ap2Same, Block: networks("10.0.5.0/24")}))
	runs = readRuns()
	if strings.Contains(runs, "delete table inet runherd") || strings.Contains(runs, "add element inet runherd proxy") || n.loadedProxy.IsValid() {
		t.Fatalf("blocked AllowProxy should keep proxy set empty: loadedProxy=%v\n%s", n.loadedProxy, runs)
	}
	clearRuns()

	// Failed atomic reload clears listing and loadedProxy so the next refresh retries.
	must(t, os.WriteFile(failFile, []byte("x"), 0o600))
	if err := n.Set(api.Reach{AllowProxy: &ap2Same}); err == nil {
		t.Fatal("expected nft failure")
	}
	if n.listing != "" || n.loadedProxy.IsValid() {
		t.Fatalf("failed load must clear state: listing=%q loadedProxy=%v", n.listing, n.loadedProxy)
	}
	must(t, os.Remove(failFile))

	// If reach.json cannot be sanitized either (non-empty directory), Set reports the
	// sanitization failure while keeping kept=false and still updating nft rules.
	unremovable := filepath.Join(dir, "reach-dir")
	must(t, os.Mkdir(unremovable, 0o700))
	must(t, os.WriteFile(filepath.Join(unremovable, "keep"), []byte("x"), 0o600))
	n2, _ := plain(t, "10.213.0.0/16", unremovable)
	n2.near = networks("10.0.5.0/24")
	n2.local = []netip.Addr{netip.MustParseAddr("10.0.5.10")}
	n2.listing = "initial"
	err = n2.Set(api.Reach{})
	if err == nil || !strings.Contains(err.Error(), "cannot sanitize stale reach file") {
		t.Fatalf("expected stale reach sanitize error, got %v", err)
	}
	if n2.kept {
		t.Fatal("n2.kept must remain false when stale reach sanitization fails")
	}
}
