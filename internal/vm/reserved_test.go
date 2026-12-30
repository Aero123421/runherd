package vm

import (
	"net/netip"
	"strings"
	"testing"
)

// TestReserved checks both sides of every border between the internet and what IANA
// has reserved, see https://www.iana.org/assignments/iana-ipv4-special-registry.
func TestReserved(t *testing.T) {
	check := func(want bool, addresses string) {
		for _, a := range strings.Fields(addresses) {
			if got := Within(netip.MustParsePrefix(a+"/32"), Reserved); got != want {
				t.Errorf("%s is reserved: %t", a, got)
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
	if p := netip.MustParsePrefix("192.0.0.0/8"); Within(p, Reserved) {
		t.Errorf("only a part of %s is reserved", p)
	}
}
