package hyperv

import (
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

// packet is one that passes the port of a guest. local is the guest's side.
type packet struct {
	direction             int
	protocol              string
	local, remote         string
	localPort, remotePort int
}

// verdict applies rules as the switch is documented to: the first one that matches
// decides.
func verdict(t *testing.T, rules []rule, p packet) bool {
	t.Helper()
	address := func(rule, ip string) bool {
		if rule == "" {
			return true
		}
		a := netip.MustParseAddr(ip)
		if strings.Contains(rule, "/") {
			return netip.MustParsePrefix(rule).Contains(a)
		}
		return netip.MustParseAddr(rule) == a
	}
	port := func(rule string, n int) bool { return rule == "" || rule == strconv.Itoa(n) }
	for _, r := range rules {
		if r.Direction == p.direction && (r.Protocol == "" || r.Protocol == p.protocol) &&
			address(r.LocalIPAddress, p.local) && address(r.RemoteIPAddress, p.remote) &&
			port(r.LocalPort, p.localPort) && port(r.RemotePort, p.remotePort) {
			return r.Action == allow
		}
	}
	t.Errorf("no rule for %+v", p) // the switch would let it through
	return true
}

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func testPolicy() policy {
	return policy{
		subnet: netip.MustParsePrefix("10.213.0.0/16"), host: netip.MustParseAddr("10.213.0.1"), port: 7470,
		dns: []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("9.9.9.9")},
		own: prefixes("192.168.1.20/24", "8.8.4.4/24"),
	}
}

func TestProxyPort(t *testing.T) {
	p := testPolicy()
	const self = "10.213.0.7"
	ap := netip.MustParseAddrPort("10.0.5.20:3128")
	p.reach.AllowProxy = &ap
	for _, building := range []bool{false, true} {
		rules := p.rules(netip.MustParseAddr(self), building)
		q := packet{outbound, "TCP", self, "10.0.5.20", 50000, 3128}
		if !verdict(t, rules, q) {
			t.Fatal("proxy port is unreachable")
		}
		for _, other := range []packet{
			{outbound, "UDP", self, q.remote, 50000, 3128},
			{outbound, "TCP", self, q.remote, 50000, 3129},
			{outbound, "TCP", self, "10.0.5.21", 50000, 3128},
			{inbound, "TCP", self, q.remote, 50000, 3128},
		} {
			if verdict(t, rules, other) {
				t.Errorf("unexpected proxy permission for %+v", other)
			}
		}
	}
}

func TestRules(t *testing.T) {
	const self = "10.213.0.7"
	plain := testPolicy().rules(netip.MustParseAddr(self), false)
	open := testPolicy()
	open.reach = api.Reach{Allow: prefixes("10.0.0.0/8", "172.16.5.9/32", "192.168.1.0/24", "8.8.4.7/32"), Block: prefixes("130.92.0.0/16")}
	private := open.rules(netip.MustParseAddr(self), false)
	building := testPolicy().rules(netip.MustParseAddr(self), true)

	out := func(protocol, remote string, port int) packet {
		return packet{outbound, protocol, self, remote, 50000, port}
	}
	in := func(protocol, remote string, port int) packet {
		return packet{inbound, protocol, self, remote, 50000, port}
	}
	for _, c := range []struct {
		name  string
		rules []rule
		packet
		want bool
	}{
		{"the internet", plain, out("TCP", "140.82.121.4", 443), true},
		{"answers from the internet", plain, in("TCP", "140.82.121.4", 443), true},
		{"UDP to the internet", plain, out("UDP", "1.1.1.1", 443), true},
		{"the guest port", plain, out("TCP", "10.213.0.1", 7470), true},
		{"another port of the host", plain, out("TCP", "10.213.0.1", 445), false},
		{"UDP to the guest port", plain, out("UDP", "10.213.0.1", 7470), false},
		{"another guest", plain, out("TCP", "10.213.0.8", 22), false},
		{"from another guest", plain, in("TCP", "10.213.0.8", 22), false},
		{"the host connects", plain, in("TCP", "10.213.0.1", 50001), true},
		{"private DNS server", plain, out("UDP", "192.168.1.1", 53), true},
		{"its answer", plain, in("UDP", "192.168.1.1", 53), true},
		{"private DNS server over TCP", plain, out("TCP", "192.168.1.1", 53), true},
		{"other port of the DNS server", plain, out("TCP", "192.168.1.1", 80), false},
		{"private network", plain, out("TCP", "192.168.1.2", 443), false},
		{"from a private network", plain, in("TCP", "192.168.1.2", 443), false},
		{"CGNAT", plain, out("TCP", "100.64.0.1", 80), false},
		{"metadata service", plain, out("TCP", "169.254.169.254", 80), false},
		{"multicast", plain, out("UDP", "224.0.0.251", 5353), false},
		{"broadcast", plain, out("UDP", "255.255.255.255", 67), false},
		{"loopback", plain, out("TCP", "127.0.0.1", 80), false},
		{"Azure's service for the machine", plain, out("TCP", "168.63.129.16", 80), false},
		{"public address of this machine", plain, out("TCP", "8.8.4.4", 445), false},
		{"public neighbour of this machine", plain, out("TCP", "8.8.4.5", 445), false},
		{"from a public neighbour", plain, in("TCP", "8.8.4.5", 445), false},
		{"a public address farther away", plain, out("TCP", "8.8.5.5", 445), true},
		{"IPv6", plain, packet{outbound, "TCP", "fe80::1", "2606:4700::1111", 50000, 443}, false},
		{"IPv6 inbound", plain, packet{inbound, "TCP", "fe80::1", "fe80::2", 50000, 443}, false},
		{"forged source", plain, packet{outbound, "TCP", "10.213.0.8", "140.82.121.4", 50000, 443}, false},
		{"forged source to the host", plain, packet{outbound, "TCP", "10.213.0.8", "10.213.0.1", 50000, 7470}, false},
		{"another guest's traffic", plain, packet{inbound, "TCP", "140.82.121.4", "10.213.0.8", 443, 50000}, false},
		{"packet too large, says the router", plain, in(icmp, "192.168.1.1", 0), true},
		{"ping into the private network", plain, out(icmp, "192.168.1.1", 0), false},

		{"allowed network", private, out("TCP", "10.20.30.40", 5432), true},
		{"answers from it", private, in("TCP", "10.20.30.40", 5432), true},
		{"allowed address", private, out("TCP", "172.16.5.9", 80), true},
		{"its neighbour", private, out("TCP", "172.16.5.10", 80), false},
		{"another guest inside of an allowed network", private, out("TCP", "10.213.0.8", 22), false},
		{"from another guest inside of an allowed network", private, in("TCP", "10.213.0.8", 22), false},
		{"the host inside of an allowed network", private, out("TCP", "10.213.0.1", 445), false},
		{"the guest port inside of an allowed network", private, out("TCP", "10.213.0.1", 7470), true},
		{"other private network", private, out("TCP", "192.168.2.2", 80), false},
		{"neighbour in the allowed network of this machine", private, out("TCP", "192.168.1.2", 80), true},
		{"this machine in an allowed network", private, out("TCP", "192.168.1.20", 445), false},
		{"allowed public neighbour", private, out("TCP", "8.8.4.7", 443), true},
		{"blocked network", private, out("TCP", "130.92.1.1", 443), false},
		{"from a blocked network", private, in("TCP", "130.92.1.1", 443), false},

		{"DHCP is for builds only", plain, packet{outbound, "UDP", "0.0.0.0", "255.255.255.255", 68, 67}, false},
		{"DHCP request", building, packet{outbound, "UDP", "0.0.0.0", "255.255.255.255", 68, 67}, true},
		{"DHCP answer", building, packet{inbound, "UDP", "255.255.255.255", "10.213.0.1", 68, 67}, true},
		{"DHCP renewal", building, packet{outbound, "UDP", self, "10.213.0.1", 68, 67}, true},
		{"DHCP from another guest", building, packet{inbound, "UDP", "255.255.255.255", "10.213.0.8", 68, 67}, false},
	} {
		if got := verdict(t, c.rules, c.packet); got != c.want {
			t.Errorf("%s: allowed is %v", c.name, got)
		}
	}
}

// The switch refuses stateful rules that deny.
func TestOnlyAllowingRulesAreStateful(t *testing.T) {
	p := testPolicy()
	for _, localDNS := range []bool{false, true} {
		p.localDNS = localDNS
		for _, r := range p.rules(netip.MustParseAddr("10.213.0.7"), true) {
			if r.Stateful && r.Action != allow {
				t.Errorf("localDNS=%v rule %+v", localDNS, r)
			}
		}
	}
}

func TestRulesLocalDNS(t *testing.T) {
	const self = "10.213.0.7"
	p := testPolicy()
	p.localDNS = true
	p.reach = api.Reach{Allow: prefixes("10.20.0.0/16"), Block: prefixes("130.92.0.0/16")}
	rules := p.rules(netip.MustParseAddr(self), false)
	out := func(protocol, remote string, port int) packet {
		return packet{outbound, protocol, self, remote, 50000, port}
	}
	in := func(protocol, remote string, port int) packet {
		return packet{inbound, protocol, self, remote, 50000, port}
	}
	for _, c := range []struct {
		name string
		packet
		want bool
	}{
		{"host DNS UDP out", out("UDP", "10.213.0.1", 53), true},
		{"host DNS UDP in", in("UDP", "10.213.0.1", 53), true},
		{"host DNS TCP out", out("TCP", "10.213.0.1", 53), true},
		{"host DNS TCP in", in("TCP", "10.213.0.1", 53), true},
		{"agent guest port", out("TCP", "10.213.0.1", 7470), true},
		{"other host port", out("TCP", "10.213.0.1", 445), false},
		{"other guest DNS", out("UDP", "10.213.0.8", 53), false},
		{"forged source to host DNS", packet{outbound, "UDP", "10.213.0.8", "10.213.0.1", 50000, 53}, false},
		{"direct upstream private DNS blocked", out("UDP", "192.168.1.1", 53), false},
		{"direct upstream private DNS TCP blocked", out("TCP", "192.168.1.1", 53), false},
		{"private network still blocked", out("TCP", "192.168.1.2", 443), false},
		{"host own public subnet still blocked", out("TCP", "8.8.4.5", 443), false},
		{"allowed private network still works", out("TCP", "10.20.1.2", 5432), true},
		{"blocked public network still blocked", out("TCP", "130.92.1.1", 443), false},
		{"metadata still blocked", out("TCP", "169.254.169.254", 80), false},
		{"IPv6 still blocked", packet{outbound, "TCP", "fe80::1", "2606:4700::1111", 50000, 443}, false},
		{"public internet still allowed", out("TCP", "140.82.121.4", 443), true},
	} {
		if got := verdict(t, rules, c.packet); got != c.want {
			t.Errorf("%s: allowed is %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHardware(t *testing.T) {
	if mac := hardware(netip.MustParseAddr("10.213.4.200")).String(); mac != "02:52:0a:d5:04:c8" {
		t.Error(mac)
	}
}
