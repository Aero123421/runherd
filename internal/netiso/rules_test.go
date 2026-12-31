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
	if strings.Contains(before, "dnat ip") || strings.Contains(before, " dport ") {
		t.Errorf("there are open ports before Listen:\n%s", before)
	}
	for _, s := range []string{
		"\ndelete table inet runherd\n", "\ndelete table arp runherd\n",
		"add element inet runherd closed { 0.0.0.0/8, 10.0.0.0/8, ", ", 240.0.0.0/4, 130.92.10.0/24, 130.92.0.0/16 }\n",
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
	if _, err := New(config.AgentNetwork{Subnet: "10.213.0.0"}, file, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a single address is no subnet")
	}
}
