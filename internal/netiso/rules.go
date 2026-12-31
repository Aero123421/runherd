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
	return nil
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
