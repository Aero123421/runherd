//go:build linux

package netiso

import (
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"runherd/internal/config"
)

// TestPrivate checks both sides of every border between the internet and what IANA
// has reserved, see https://www.iana.org/assignments/iana-ipv4-special-registry.
func TestPrivate(t *testing.T) {
	check := func(want bool, addresses string) {
		for _, a := range strings.Fields(addresses) {
			got := slices.ContainsFunc(private, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(a)) })
			if got != want {
				t.Errorf("%s is private: %t", a, got)
			}
		}
	}
	check(true, `0.0.0.0 0.255.255.255 10.0.0.0 10.255.255.255 100.64.0.0 100.127.255.255 127.0.0.0 127.255.255.255
		168.63.129.16 169.254.0.0 169.254.169.254 169.254.255.255 172.16.0.0 172.31.255.255 192.0.0.0 192.0.0.255
		192.0.2.0 192.0.2.255 192.88.99.0 192.88.99.255 192.168.0.0 192.168.255.255 198.18.0.0 198.19.255.255
		198.51.100.0 198.51.100.255 203.0.113.0 203.0.113.255 224.0.0.0 239.255.255.255 240.0.0.0 255.255.255.255`)
	check(false, `1.0.0.0 9.255.255.255 11.0.0.0 100.63.255.255 100.128.0.0 126.255.255.255 128.0.0.0 168.63.129.15
		168.63.129.17 169.253.255.255 169.255.0.0 172.15.255.255 172.32.0.0 191.255.255.255 192.0.1.0 192.0.3.0
		192.88.98.255 192.88.100.0 192.167.255.255 192.169.0.0 198.17.255.255 198.20.0.0 198.51.99.255 198.51.101.0
		203.0.112.255 203.0.114.0 223.255.255.255`)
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
	n.near = []netip.Prefix{netip.MustParsePrefix("130.92.10.0/24")}
	n.allowed = []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("192.168.1.5/32")}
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
	if strings.Contains(before, "dnat ip") || strings.Contains(before, " dport ") {
		t.Errorf("there are open ports before Listen:\n%s", before)
	}
	for _, s := range []string{
		"\ndelete table inet runherd\n", "\ndelete table arp runherd\n",
		"add element inet runherd private { 0.0.0.0/8, 10.0.0.0/8, ", ", 240.0.0.0/4, 130.92.10.0/24 }\n",
		"ip saddr 10.213.0.0/16 drop\n", "ip daddr 10.213.0.0/16 drop\n",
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

func TestParseAllowed(t *testing.T) {
	got, err := parseAllowed([]string{"192.168.1.5", "10.1.2.3/16", "10.1.0.0/16", "fd00::/8", "fd00::1"})
	if err != nil || joinPrefixes(got, " ") != "10.1.0.0/16 192.168.1.5/32" {
		t.Errorf("%v, %v", got, err)
	}
	for _, wrong := range []string{"", "intranet", "10.0.0.0/33", "10.0.0.1-10.0.0.9", "10.0.0.0/8 }; flush ruleset"} {
		if got, err := parseAllowed([]string{"10.1.0.0/16", wrong}); err == nil || !strings.Contains(err.Error(), "neither an address nor a network") {
			t.Errorf("%q: %v, %v", wrong, got, err)
		}
	}
}

func TestNew(t *testing.T) {
	file := filepath.Join(t.TempDir(), "allow_private")
	for text, want := range map[string]string{
		"":                             "",
		"10.1.0.0/16\n192.168.1.5/32":  "10.1.0.0/16 192.168.1.5/32",
		"10.1.0.0/16\n192.168.1.5/320": "", // better nothing than something wrong
	} {
		must(t, os.WriteFile(file, []byte(text), 0o600))
		n, log := plain(t, "10.213.0.0/16", file)
		if got := joinPrefixes(n.allowed, " "); got != want || strings.Contains(log.String(), "WARN") != (text != "" && want == "") {
			t.Errorf("%q: %q, %s", text, got, log)
		}
	}
	if _, err := New(config.AgentNetwork{Subnet: "10.213.0.0"}, file, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a single address is no subnet")
	}
}
