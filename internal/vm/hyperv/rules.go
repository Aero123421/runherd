package hyperv

import (
	"net"
	"net/netip"
	"slices"
	"strconv"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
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

// policy is what all guests may reach.
type policy struct {
	subnet     netip.Prefix // of the guests and the host
	host       netip.Addr
	port       int // the guest port of the host
	localDNS   bool
	failClosed bool
	hostMAC    string
	dns        []netip.Addr
	reach      api.Reach
	own        []netip.Prefix // addresses of this machine that are public or allowed, with their networks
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
	if p.failClosed {
		for _, direction := range []int{outbound, inbound} {
			add(rule{Direction: direction, Action: deny, RemoteIPAddress: "0.0.0.0/0"})
			add(rule{Direction: direction, Action: deny, RemoteIPAddress: "::/0"})
		}
		return list
	}
	// Routers on the way say that a packet is too large. Without that, connections
	// hang where the internet has a smaller MTU than this machine.
	add(rule{Direction: inbound, Action: allow, Protocol: icmp, LocalIPAddress: self})
	if dhcp {
		add(rule{Direction: outbound, Action: allow, Protocol: "UDP", LocalPort: "68", RemoteIPAddress: "255.255.255.255", RemotePort: "67"})
		add(rule{Direction: outbound, Action: allow, Protocol: "UDP", LocalPort: "68", RemoteIPAddress: host, RemotePort: "67"})
		add(rule{Direction: inbound, Action: allow, Protocol: "UDP", LocalPort: "68", RemoteIPAddress: host, RemotePort: "67"})
	}
	if p.localDNS {
		for _, protocol := range []string{"UDP", "TCP"} {
			for _, direction := range []int{outbound, inbound} {
				add(rule{Direction: direction, Action: allow, Protocol: protocol, LocalIPAddress: self, RemoteIPAddress: host, RemotePort: "53"})
			}
		}
	} else {
		for _, server := range p.dns {
			for _, protocol := range []string{"UDP", "TCP"} {
				for _, direction := range []int{outbound, inbound} {
					add(rule{Direction: direction, Action: allow, Protocol: protocol, LocalIPAddress: self, RemoteIPAddress: server.String(), RemotePort: "53"})
				}
			}
		}
	}
	// What is allowed may contain the guests, such as 10.0.0.0/8, or this machine.
	for _, direction := range []int{outbound, inbound} {
		add(rule{Direction: direction, Action: deny, RemoteIPAddress: text(p.subnet)})
	}
	closed := slices.Concat(vm.Reserved, p.reach.Block)
	for _, a := range p.own {
		// Universities and older companies have public addresses even in their networks.
		closed = append(closed, a.Masked())
		if alone := netip.PrefixFrom(a.Addr(), a.Addr().BitLen()); !slices.Contains(p.reach.Allow, alone) {
			add(rule{Direction: outbound, Action: deny, RemoteIPAddress: text(alone)})
		}
	}
	// The host and guest subnet denials above take precedence. The switch
	// admits replies only for connections opened by this guest.
	if ap := p.reach.AllowProxy; vm.ProxyEndpoint(ap, p.reach.Block) {
		add(rule{Direction: outbound, Action: allow, Protocol: "TCP", LocalIPAddress: self,
			RemoteIPAddress: ap.Addr().String(), RemotePort: strconv.Itoa(int(ap.Port())),
			Stateful: true, IdleSessionTimeout: 3600})
	}
	for _, network := range p.reach.Allow {
		for _, direction := range []int{outbound, inbound} {
			add(rule{Direction: direction, Action: allow, LocalIPAddress: self, RemoteIPAddress: text(network)})
		}
	}
	for i, network := range closed {
		if !vm.Within(network, closed[:i]) {
			for _, direction := range []int{outbound, inbound} {
				add(rule{Direction: direction, Action: deny, RemoteIPAddress: text(network)})
			}
		}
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
