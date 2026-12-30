//go:build linux

package netiso

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"text/template"
	"time"
)

// private lists every IPv4 network whose addresses are not somebody's on the
// internet: IANA's special-purpose registry, and one address that only looks
// public.
var private = []netip.Prefix{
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
// services of this machine announce to all its neighbours.
var rules = template.Must(template.New("").Parse(noRules + `
table inet runherd {
	set guests {
		type ifname . ether_addr . ipv4_addr
	}
	set private {
		type ipv4_addr
		flags interval
		auto-merge
	}
	set allowed {
		type ipv4_addr
		flags interval
		auto-merge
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
	chain checked_guest {
		ip daddr {{.Host}} accept
		fib daddr type != unicast reject with icmp type admin-prohibited
		ip daddr @private ip daddr != @allowed reject with icmp type admin-prohibited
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
		ip daddr @private ip daddr != @allowed reject with icmp type admin-prohibited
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

// script is what nft has to do to set all rules.
func (n *Network) script() (string, error) {
	var s strings.Builder
	err := rules.Execute(&s, map[string]any{
		"Subnet": n.subnet, "Host": n.host, "Ports": n.ports,
	})
	s.WriteString(addTo("private", slices.Concat(private, n.near)))
	s.WriteString(addTo("allowed", n.allowed))
	for number := range n.guests {
		s.WriteString(n.element("add", number))
	}
	return s.String(), err
}

// load replaces all rules at once; nothing gets through in between.
func (n *Network) load() error {
	n.listing = ""
	script, err := n.script()
	if err != nil {
		return err
	}
	if _, err := run(script, "nft", "-f", "-"); err != nil {
		return fmt.Errorf("cannot set the firewall rules for guests: %w", err)
	}
	if n.listing = list(); n.listing == "" {
		return errors.New("cannot read the firewall rules for guests, although nft has just set them")
	}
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

func addTo(set string, networks []netip.Prefix) string {
	if len(networks) == 0 {
		return ""
	}
	return "add element inet runherd " + set + " { " + joinPrefixes(networks, ", ") + " }\n"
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
