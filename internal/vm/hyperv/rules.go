package hyperv

import (
	"net"
	"net/netip"
	"strconv"
)

// rule is an extended port ACL on the network adapter of a VM. The names are those
// of Msvm_EthernetSwitchPortExtendedAclSettingData, what is left out keeps its
// default there: ANY. Local is always the guest's side. The first rule of a list
// that matches a packet decides, and one that is stateful also lets the answers
// through.
type rule struct {
	Direction          int
	Action             int
	LocalIPAddress     string `json:",omitempty"`
	RemoteIPAddress    string `json:",omitempty"`
	LocalPort          string `json:",omitempty"`
	RemotePort         string `json:",omitempty"`
	Protocol           string `json:",omitempty"`
	Stateful           bool   `json:",omitempty"`
	IdleSessionTimeout int    `json:",omitempty"`
}

const (
	inbound, outbound = 1, 2
	allow, deny       = 1, 2
)

// icmp is given as a number, the switch only knows names for TCP and UDP.
const icmp = "1"

// reserved is what a guest must not reach although it is no address of this
// machine: private networks, shared ones of internet providers (CGNAT), link-local
// addresses with the metadata services of clouds, multicast and everything else
// that is not on the internet.
var reserved = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "224.0.0.0/3")

// neighbours are the reserved networks that machines nearby may send from.
var neighbours = prefixes("10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16")

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// policy is what all guests may reach.
type policy struct {
	subnet  netip.Prefix // of the guests and the host
	host    netip.Addr
	port    int // the guest port of the host
	dns     []netip.Addr
	private []netip.Prefix // from Configure
	own     []netip.Addr   // addresses of this machine that look like the internet
}

// rules returns the port ACLs of the guest with the given address. A guest whose
// image is being built also asks for its address by DHCP.
//
// Nothing here depends on the switch remembering connections, except that the host
// may connect to guests: a rule that forgets a quiet connection would break it.
func (p policy) rules(guest netip.Addr, dhcp bool) []rule {
	var list []rule
	add := func(r rule) { list = append(list, r) }
	self, host := guest.String(), p.host.String()

	add(rule{Direction: outbound, Action: allow, Protocol: "TCP", LocalIPAddress: self, RemoteIPAddress: host, RemotePort: strconv.Itoa(p.port)})
	// Go's connections send a sign of life every 15 seconds, so an hour is ample.
	add(rule{Direction: inbound, Action: allow, Protocol: "TCP", LocalIPAddress: self, RemoteIPAddress: host, Stateful: true, IdleSessionTimeout: 3600})
	// Routers on the way say that a packet is too large. Without that, connections
	// hang where the internet has a smaller MTU than this machine.
	add(rule{Direction: inbound, Action: allow, Protocol: icmp, LocalIPAddress: self})
	if dhcp {
		add(rule{Direction: outbound, Action: allow, Protocol: "UDP", LocalPort: "68", RemoteIPAddress: "255.255.255.255", RemotePort: "67"})
		add(rule{Direction: outbound, Action: allow, Protocol: "UDP", LocalPort: "68", RemoteIPAddress: host, RemotePort: "67"})
		add(rule{Direction: inbound, Action: allow, Protocol: "UDP", LocalPort: "68", RemoteIPAddress: host, RemotePort: "67"})
	}
	for _, server := range p.dns {
		for _, protocol := range []string{"UDP", "TCP"} {
			for _, direction := range []int{outbound, inbound} {
				add(rule{Direction: direction, Action: allow, Protocol: protocol, LocalIPAddress: self, RemoteIPAddress: server.String(), RemotePort: "53"})
			}
		}
	}
	// A private network may be larger than that of the guests, such as 10.0.0.0/8.
	for _, direction := range []int{outbound, inbound} {
		add(rule{Direction: direction, Action: deny, RemoteIPAddress: text(p.subnet)})
	}
	for _, network := range p.private {
		for _, direction := range []int{outbound, inbound} {
			add(rule{Direction: direction, Action: allow, LocalIPAddress: self, RemoteIPAddress: text(network)})
		}
	}
	for _, network := range reserved {
		add(rule{Direction: outbound, Action: deny, RemoteIPAddress: text(network)})
	}
	for _, a := range p.own {
		add(rule{Direction: outbound, Action: deny, RemoteIPAddress: a.String()})
	}
	for _, network := range neighbours {
		add(rule{Direction: inbound, Action: deny, RemoteIPAddress: text(network)})
	}
	for _, direction := range []int{outbound, inbound} {
		add(rule{Direction: direction, Action: allow, LocalIPAddress: self, RemoteIPAddress: "0.0.0.0/0"})
	}
	// What is left has a forged address or is IPv6.
	for _, direction := range []int{outbound, inbound} {
		add(rule{Direction: direction, Action: deny, RemoteIPAddress: "0.0.0.0/0"})
		add(rule{Direction: direction, Action: deny, RemoteIPAddress: "::/0"})
	}
	return list
}

func text(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

// hardware is the MAC address of a guest. It follows from the IP address, so what a
// crash leaves behind for an address is never wrong for its next guest.
func hardware(guest netip.Addr) net.HardwareAddr {
	b := guest.As4()
	return net.HardwareAddr{0x02, 0x52, b[0], b[1], b[2], b[3]} // 02: given by an administrator, not a vendor
}
