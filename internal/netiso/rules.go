//go:build linux

package netiso

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/Aero123421/runherd/internal/vm"
)

// noRules deletes both tables, whether they are there or not. A table of the family
// inet does not see ARP, so that needs one of its own.
const noRules = `table inet runherd
delete table inet runherd
table arp runherd
delete table arp runherd
`

// rules replaces both tables in one transaction.
//
// Traffic from guests is checked twice, before anything else has seen it and again
// when it is forwarded: a port forwarding of somebody else may lead from a private
// address to a public one, or the other way round. The chain output keeps back what
// services of this machine announce to all its neighbours. A reply can outlive
// the guest route, in which case it must not follow the default route.
var rules = template.Must(template.New("").Parse(noRules + `
table inet runherd {
	set guests {
		type ifname . ether_addr . ipv4_addr
	}
	set closed {
		type ipv4_addr
		flags interval
		auto-merge
	}
	set allowed {
		type ipv4_addr
		flags interval
		auto-merge
	}
	set proxy {
		type ipv4_addr . inet_service
	}
	set dns {
		type ipv4_addr
		size 65535
		flags dynamic,timeout
		timeout 1m
	}
	set to_host {
		type ipv4_addr
		size 65535
		flags dynamic
	}
	set to_internet {
		type ipv4_addr
		size 65535
		flags dynamic
	}

	chain prerouting {
		type filter hook prerouting priority raw; policy accept;
		iifname "rh*" goto from_guest
		iifname "lo" accept
		ip saddr {{.Subnet}} drop
		ip daddr {{.Subnet}} drop
	}
	chain from_guest {
		meta nfproto != ipv4 drop
		iifname . ether saddr . ip saddr @guests goto checked_guest
		drop
	}
	chain allow_closed {
		ip daddr @allowed return
		meta l4proto tcp ip daddr . tcp dport @proxy return
		reject with icmp type admin-prohibited
	}
	chain checked_guest {
		ip daddr {{.Host}} accept
		fib daddr type != unicast reject with icmp type admin-prohibited
		ip daddr @closed jump allow_closed
	}
	chain dstnat {
		type nat hook prerouting priority dstnat - 10; policy accept;
{{- if .Ports.Guest}}
		iifname "rh*" ip daddr {{.Host}} udp dport 53 dnat ip to {{.Host}}:{{.Ports.DNSUDP}}
		iifname "rh*" ip daddr {{.Host}} tcp dport 53 dnat ip to {{.Host}}:{{.Ports.DNSTCP}}
{{- end}}
	}
	chain input {
		type filter hook input priority filter; policy accept;
		iifname != "rh*" accept
{{- if .Ports.Guest}}
		ip daddr {{.Host}} udp dport {{.Ports.DNSUDP}} add @dns { ip saddr limit rate over 1000/second burst 200 packets } drop
		ip daddr {{.Host}} udp dport {{.Ports.DNSUDP}} accept
{{- end}}
		ct state established accept
{{- if .Ports.Guest}}
		meta l4proto tcp ct state new add @to_host { ip saddr ct count over 512 } reject with tcp reset
		ip daddr {{.Host}} tcp dport { {{.Ports.DNSTCP}}, {{.Ports.Guest}} } accept
{{- end}}
		reject with icmp type admin-prohibited
	}
	chain output {
		type filter hook output priority filter; policy accept;
		oifname "rh*" fib daddr type != unicast drop
		ip saddr {{.Host}} ip daddr {{.Subnet}} oifname != "lo" oifname != "rh*" drop
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		iifname "rh*" goto outbound
		oifname "rh*" ct state established accept
		oifname "rh*" ct state related meta l4proto icmp accept
		oifname "rh*" drop
	}
	chain outbound {
		oifname "rh*" reject with icmp type admin-prohibited
		ip daddr @closed jump allow_closed
		ct state invalid drop
		ct state new add @to_internet { ip saddr ct count over 8192 } reject with icmp type admin-prohibited
		tcp flags syn tcp option maxseg size set rt mtu
	}
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr {{.Subnet}} ip saddr != {{.Host}} oifname != "rh*" masquerade
	}
}
table arp runherd {
	set guests {
		type ifname . ether_addr . ipv4_addr
	}
	chain input {
		type filter hook input priority filter; policy accept;
		iifname != "rh*" accept
		arp daddr ip {{.Host}} iifname . arp saddr ether . arp saddr ip @guests accept
		drop
	}
}
`))

func (n *Network) allowedProxy() netip.AddrPort {
	ap := n.reach.AllowProxy
	if !vm.ProxyEndpoint(ap, n.reach.Block) || ap.Addr() == n.host || n.subnet.Contains(ap.Addr()) || slices.Contains(n.local, ap.Addr()) {
		return netip.AddrPort{}
	}
	return *ap
}

// script is what nft has to do to set all rules.
func (n *Network) script() (string, error) {
	script, _, err := n.scriptWithProxy()
	return script, err
}

func (n *Network) scriptWithProxy() (string, netip.AddrPort, error) {
	proxy := n.allowedProxy()
	var s strings.Builder
	err := rules.Execute(&s, map[string]any{
		"Subnet": n.subnet, "Host": n.host, "Ports": n.ports,
	})
	s.WriteString(n.sets())
	for number := range n.guests {
		s.WriteString(n.element("add", number))
	}
	return s.String(), proxy, err
}

// load replaces all rules at once; nothing gets through in between.
func (n *Network) load() error {
	n.listing = ""
	n.loadedProxy = netip.AddrPort{}
	n.gen++
	script, proxy, err := n.scriptWithProxy()
	if err != nil {
		return err
	}
	if _, err := run(script, "nft", "-f", "-"); err != nil {
		return fmt.Errorf("cannot set the firewall rules for guests: %w", err)
	}
	if n.listing = list(); n.listing == "" {
		return errors.New("cannot read the firewall rules for guests, although nft has just set them")
	}
	n.loadedProxy = proxy
	n.gen++
	return nil
}

// change makes a small change to the rules. When that is not possible they are
// not what they should be, and all of them are replaced.
func (n *Network) change(script string) error {
	if _, err := run(script, "nft", "-f", "-"); err == nil {
		return nil
	}
	return n.load()
}

// updateSets replaces the dynamic-free policy sets without recreating the table,
// preserving dynamic rate-limit and connection-count sets.
func (n *Network) updateSets() error {
	proxy := n.allowedProxy()
	if err := n.change(n.sets()); err != nil {
		return err
	}
	n.loadedProxy = proxy
	n.gen++
	return nil
}

// guestElements rebuilds both inet and arp guests sets in place.
func (n *Network) guestElements() string {
	var s strings.Builder
	s.WriteString("flush set inet runherd guests\nflush set arp runherd guests\n")
	for number := range n.guests {
		s.WriteString(n.element("add", number))
	}
	return s.String()
}

func (n *Network) reconcileSets(drift []string) error {
	needPolicy := slices.ContainsFunc(drift, func(s string) bool {
		return s == "closed" || s == "allowed" || s == "proxy"
	})
	needGuests := slices.ContainsFunc(drift, func(s string) bool {
		return s == "inet:guests" || s == "arp:guests"
	})
	if needPolicy {
		if err := n.updateSets(); err != nil {
			return err
		}
	}
	if needGuests {
		if err := n.change(n.guestElements()); err != nil {
			return err
		}
	}
	return nil
}

type ipv4Range struct{ start, end uint32 }

type guestElem struct {
	iface, mac, ip string
}

func compareGuestElem(a, b guestElem) int {
	if c := strings.Compare(a.iface, b.iface); c != 0 {
		return c
	}
	if c := strings.Compare(a.mac, b.mac); c != 0 {
		return c
	}
	return strings.Compare(a.ip, b.ip)
}

type policySets struct {
	closed     []ipv4Range
	allowed    []ipv4Range
	proxy      []netip.AddrPort
	inetGuests []guestElem
	arpGuests  []guestElem
}

func (n *Network) policySets() policySets {
	var proxy []netip.AddrPort
	if ap := n.allowedProxy(); ap.IsValid() {
		proxy = []netip.AddrPort{ap}
	}
	guests := make([]guestElem, 0, len(n.guests))
	for number := range n.guests {
		guests = append(guests, guestElem{
			iface: LinkName(number),
			mac:   strings.ToLower(n.mac(number).String()),
			ip:    n.address(number).String(),
		})
	}
	slices.SortFunc(guests, compareGuestElem)
	return policySets{
		closed:     prefixesToRanges(n.closed()),
		allowed:    prefixesToRanges(n.reach.Allow),
		proxy:      proxy,
		inetGuests: guests,
		arpGuests:  slices.Clone(guests),
	}
}

func comparePolicySets(want, have policySets) []string {
	var drift []string
	if !slices.Equal(want.closed, have.closed) {
		drift = append(drift, "closed")
	}
	if !slices.Equal(want.allowed, have.allowed) {
		drift = append(drift, "allowed")
	}
	if !slices.Equal(want.proxy, have.proxy) {
		drift = append(drift, "proxy")
	}
	if !slices.Equal(want.inetGuests, have.inetGuests) {
		drift = append(drift, "inet:guests")
	}
	if !slices.Equal(want.arpGuests, have.arpGuests) {
		drift = append(drift, "arp:guests")
	}
	return drift
}

func addrToUint32(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

func prefixesToRanges(prefixes []netip.Prefix) []ipv4Range {
	if len(prefixes) == 0 {
		return nil
	}
	ranges := make([]ipv4Range, 0, len(prefixes))
	for _, p := range prefixes {
		p = p.Masked()
		if !p.IsValid() || !p.Addr().Is4() {
			continue
		}
		mask := ^uint32(0) << (32 - p.Bits())
		start := addrToUint32(p.Addr()) & mask
		end := start | ^mask
		ranges = append(ranges, ipv4Range{start: start, end: end})
	}
	return mergeRanges(ranges)
}

func mergeRanges(ranges []ipv4Range) []ipv4Range {
	if len(ranges) == 0 {
		return nil
	}
	slices.SortFunc(ranges, func(a, b ipv4Range) int {
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		if a.end != b.end {
			if a.end < b.end {
				return -1
			}
			return 1
		}
		return 0
	})
	out := ranges[:1]
	for _, r := range ranges[1:] {
		last := &out[len(out)-1]
		if last.end == math.MaxUint32 || r.start <= last.end+1 {
			if r.end > last.end {
				last.end = r.end
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func listPolicySets() (policySets, error) {
	var ps policySets
	var err error
	if ps.closed, err = readIntervalSet("inet", "closed"); err != nil {
		return policySets{}, err
	}
	if ps.allowed, err = readIntervalSet("inet", "allowed"); err != nil {
		return policySets{}, err
	}
	if ps.proxy, err = readProxySet(); err != nil {
		return policySets{}, err
	}
	if ps.inetGuests, err = readGuestSet("inet"); err != nil {
		return policySets{}, err
	}
	if ps.arpGuests, err = readGuestSet("arp"); err != nil {
		return policySets{}, err
	}
	return ps, nil
}

func readSetElems(family, set string) ([]json.RawMessage, error) {
	out, err := run("", "nft", "-j", "list", "set", family, "runherd", set)
	if err != nil {
		return nil, fmt.Errorf("list set %s %s: %w", family, set, err)
	}
	return parseSetElems(out, family, set)
}

func parseSetElems(out, family, set string) ([]json.RawMessage, error) {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Family string            `json:"family"`
				Table  string            `json:"table"`
				Name   string            `json:"name"`
				Elem   []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("parse set %s %s: %w", family, set, err)
	}
	for _, entry := range doc.Nftables {
		if s := entry.Set; s != nil && s.Family == family && s.Table == "runherd" && s.Name == set {
			return s.Elem, nil
		}
	}
	return nil, fmt.Errorf("set %s %s missing from nft output", family, set)
}

func readIntervalSet(family, set string) ([]ipv4Range, error) {
	elems, err := readSetElems(family, set)
	if err != nil {
		return nil, err
	}
	return parseIntervalElems(elems)
}

func parseIntervalElems(elems []json.RawMessage) ([]ipv4Range, error) {
	var ranges []ipv4Range
	for _, raw := range elems {
		var addrStr string
		if json.Unmarshal(raw, &addrStr) == nil {
			a, err := netip.ParseAddr(addrStr)
			if err != nil || !a.Is4() {
				return nil, fmt.Errorf("invalid IPv4 set element %q", addrStr)
			}
			v := addrToUint32(a)
			ranges = append(ranges, ipv4Range{start: v, end: v})
			continue
		}
		var obj struct {
			Prefix *struct {
				Addr string `json:"addr"`
				Len  int    `json:"len"`
			} `json:"prefix"`
			Range []string `json:"range"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, fmt.Errorf("invalid interval set element %s: %w", raw, err)
		}
		switch {
		case obj.Prefix != nil:
			a, err := netip.ParseAddr(obj.Prefix.Addr)
			if err != nil || !a.Is4() || obj.Prefix.Len < 0 || obj.Prefix.Len > 32 {
				return nil, fmt.Errorf("invalid prefix set element %s", raw)
			}
			mask := ^uint32(0) << (32 - obj.Prefix.Len)
			start := addrToUint32(a) & mask
			ranges = append(ranges, ipv4Range{start: start, end: start | ^mask})
		case len(obj.Range) == 2:
			startA, err1 := netip.ParseAddr(obj.Range[0])
			endA, err2 := netip.ParseAddr(obj.Range[1])
			if err1 != nil || err2 != nil || !startA.Is4() || !endA.Is4() {
				return nil, fmt.Errorf("invalid range set element %s", raw)
			}
			start, end := addrToUint32(startA), addrToUint32(endA)
			if start > end {
				return nil, fmt.Errorf("inverted range set element %s", raw)
			}
			ranges = append(ranges, ipv4Range{start: start, end: end})
		default:
			return nil, fmt.Errorf("unsupported interval set element %s", raw)
		}
	}
	return mergeRanges(ranges), nil
}

func readProxySet() ([]netip.AddrPort, error) {
	elems, err := readSetElems("inet", "proxy")
	if err != nil {
		return nil, err
	}
	return parseProxyElems(elems)
}

func parseProxyElems(elems []json.RawMessage) ([]netip.AddrPort, error) {
	var out []netip.AddrPort
	for _, raw := range elems {
		var obj struct {
			Concat []json.RawMessage `json:"concat"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil || len(obj.Concat) != 2 {
			return nil, fmt.Errorf("invalid proxy set element %s", raw)
		}
		var addrStr string
		var port uint16
		if err := json.Unmarshal(obj.Concat[0], &addrStr); err != nil {
			return nil, fmt.Errorf("invalid proxy address %s", raw)
		}
		if err := json.Unmarshal(obj.Concat[1], &port); err != nil {
			return nil, fmt.Errorf("invalid proxy port %s", raw)
		}
		a, err := netip.ParseAddr(addrStr)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("invalid proxy IPv4 address %q", addrStr)
		}
		out = append(out, netip.AddrPortFrom(a, port))
	}
	slices.SortFunc(out, func(a, b netip.AddrPort) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		if a.Port() < b.Port() {
			return -1
		}
		if a.Port() > b.Port() {
			return 1
		}
		return 0
	})
	return out, nil
}

func readGuestSet(family string) ([]guestElem, error) {
	elems, err := readSetElems(family, "guests")
	if err != nil {
		return nil, err
	}
	return parseGuestElems(elems)
}

func parseGuestElems(elems []json.RawMessage) ([]guestElem, error) {
	var out []guestElem
	for _, raw := range elems {
		var obj struct {
			Concat []string `json:"concat"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil || len(obj.Concat) != 3 {
			return nil, fmt.Errorf("invalid guest set element %s", raw)
		}
		out = append(out, guestElem{
			iface: obj.Concat[0],
			mac:   strings.ToLower(obj.Concat[1]),
			ip:    obj.Concat[2],
		})
	}
	slices.SortFunc(out, compareGuestElem)
	return out, nil
}

// sets fills the sets of networks and proxy anew.
func (n *Network) sets() string {
	fill := func(set string, networks []netip.Prefix) string {
		script := "flush set inet runherd " + set + "\n"
		if len(networks) == 0 {
			return script
		}
		list := make([]string, len(networks))
		for i, p := range networks {
			list[i] = p.String()
		}
		return script + "add element inet runherd " + set + " { " + strings.Join(list, ", ") + " }\n"
	}
	proxy := "flush set inet runherd proxy\n"
	if ap := n.allowedProxy(); ap.IsValid() {
		proxy += fmt.Sprintf("add element inet runherd proxy { %s . %d }\n", ap.Addr(), ap.Port())
	}
	return fill("closed", n.closed()) + fill("allowed", n.reach.Allow) + proxy
}

// closed returns the networks that guests cannot reach unless they are allowed.
func (n *Network) closed() []netip.Prefix {
	return slices.Concat(vm.Reserved, n.near, n.reach.Block)
}

// element adds or deletes what a guest may send as.
func (n *Network) element(verb string, number int) string {
	e := fmt.Sprintf("guests { %q . %s . %s }\n", LinkName(number), n.mac(number), n.address(number))
	return verb + " element inet runherd " + e + verb + " element arp runherd " + e
}

// list returns our tables as nft prints them, without the contents of the sets,
// and "" when one is missing.
func list() string {
	inet, err := run("", "nft", "-t", "list", "table", "inet", "runherd")
	if err != nil {
		return ""
	}
	arp, err := run("", "nft", "-t", "list", "table", "arp", "runherd")
	if err != nil {
		return ""
	}
	return inet + arp
}

// run executes a command of the system and returns what it prints.
func run(input, name string, args ...string) (string, error) {
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
