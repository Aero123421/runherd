package vm

import "net/netip"

// Reserved lists every IPv4 network whose addresses are not somebody's on the
// internet: IANA's special-purpose registry, and one address that only looks
// public.
var Reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT; overlay networks use it, too
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure's service for its own VMs
	netip.MustParsePrefix("169.254.0.0/16"),   // link-local, and the metadata services of clouds
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// Within reports whether one of the networks contains all of p.
func Within(p netip.Prefix, networks []netip.Prefix) bool {
	for _, n := range networks {
		if n.Bits() <= p.Bits() && n.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

var proxyDenied = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.100.100.200/32"), // Alibaba Cloud metadata
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform / metadata
	netip.MustParsePrefix("169.254.0.0/16"),   // link-local and cloud metadata
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// ProxyAddress reports whether an address can be a TCP-only proxy exception.
func ProxyAddress(addr netip.Addr) bool {
	if !addr.Is4() || !addr.IsGlobalUnicast() || addr.Zone() != "" {
		return false
	}
	return !Within(netip.PrefixFrom(addr, addr.BitLen()), proxyDenied)
}

// ProxyEndpoint validates the optional port exception again on the host.
// Each backend also excludes addresses of its own interfaces and guests.
func ProxyEndpoint(ap *netip.AddrPort, block []netip.Prefix) bool {
	return ap != nil && ap.Port() != 0 && ProxyAddress(ap.Addr()) &&
		!Within(netip.PrefixFrom(ap.Addr(), 32), block)
}
