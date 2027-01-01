//go:build linux

package netiso

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Other firewalls on this machine have tables of their own, and a packet has to
// get through all of them. Accepting it in ours does not help when theirs drops
// it. What guests may do is still decided by our rules alone.

// ours is what tells our rules for iptables from others.
const ours = "-m comment --comment runherd "

func (n *Network) firewalldStatePath() string {
	if n.saved == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(n.saved), "firewalld.owned")
}

func (n *Network) coexist() {
	coexistWithState(n.log, &n.firewalldAdded, n.firewalldStatePath())
}

// coexist lets guests through the firewalls that can be told to: iptables, which
// Docker and ufw use, and firewalld. Both forget it when they are reloaded.
func coexist(log *slog.Logger) {
	coexistWithState(log, nil, "")
}

func coexistWithState(log *slog.Logger, firewalldAdded *atomic.Bool, firewalldState string) {
	const (
		from  = "-i rh+ " + ours + "-j ACCEPT"
		to    = "-o rh+ " + ours + "-j ACCEPT"
		reply = "-o rh+ -m conntrack --ctstate RELATED,ESTABLISHED " + ours + "-j ACCEPT"
	)
	for _, c := range []struct {
		name  string
		rules []string
	}{
		{"INPUT", []string{from}},
		{"OUTPUT", []string{to}},
		{"FORWARD", []string{from, reply}},
		// Docker puts its rules before all others whenever it starts. This chain
		// is the first of them, and it leaves the contents to us.
		{"DOCKER-USER", []string{from, reply}},
	} {
		have, err := run("", "iptables", "-w", "5", "-S", c.name)
		if err != nil || have == "-P "+c.name+" ACCEPT\n" || have == "-N "+c.name+"\n" {
			continue // no iptables, no such chain, or nothing in it that stops anybody
		}
		for _, rule := range c.rules {
			fields := strings.Fields(rule)
			_, cerr := run("", "iptables", append([]string{"-w", "5", "-C", c.name}, fields...)...)
			if cerr == nil {
				continue
			}
			var exitErr *exec.ExitError
			if !errors.As(cerr, &exitErr) || exitErr.ExitCode() != 1 {
				log.Error("could not check the other firewall on this machine", "chain", c.name, "error", cerr)
				continue
			}
			if _, err := run("", "iptables", append([]string{"-w", "5", "-I", c.name}, fields...)...); err != nil {
				log.Error("could not let guests through the other firewall on this machine", "chain", c.name, "error", err)
			}
		}
	}
	// Here rh+ also stands for all interfaces whose names begin with rh.
	if table, err := run("", "nft", "list", "table", "inet", "firewalld"); err == nil {
		_, qerr := run("", "firewall-cmd", "--zone=trusted", "--query-interface=rh+")
		if qerr == nil {
			// Already trusted; leave ownership flag unchanged so Leave does not remove pre-existing config.
			return
		}
		var exitErr *exec.ExitError
		if !errors.As(qerr, &exitErr) || exitErr.ExitCode() != 1 {
			log.Error("could not check firewalld trusted interface", "error", qerr)
			return
		}
		if !strings.Contains(table, `"rh*"`) {
			if _, err := run("", "firewall-cmd", "--zone=trusted", "--add-interface=rh+"); err != nil {
				log.Error("could not let guests through firewalld", "error", err)
			} else if firewalldAdded != nil {
				firewalldAdded.Store(true)
				if firewalldState != "" {
					if _, werr := writeReachFile(firewalldState, []byte("owned\n")); werr != nil {
						log.Error("could not save firewalld ownership state", "path", firewalldState, "error", werr)
					}
				}
			}
		}
	}
}

// leaveOthersWith removes the rules added by coexist.
func leaveOthersWith(removeFirewalld bool) (iptErr, fwErr error) {
	if _, err := exec.LookPath("iptables"); err == nil {
		have, err := run("", "iptables", "-w", "5", "-S")
		if err != nil && !errors.Is(err, exec.ErrNotFound) {
			iptErr = fmt.Errorf("could not list iptables rules: %w", err)
		} else {
			for line := range strings.Lines(have) {
				if rule, ok := strings.CutPrefix(line, "-A "); ok && strings.Contains(rule, ours) {
					_, e := run("", "iptables", append([]string{"-w", "5", "-D"}, strings.Fields(rule)...)...)
					iptErr = errors.Join(iptErr, e)
				}
			}
		}
	} else if !errors.Is(err, exec.ErrNotFound) {
		iptErr = fmt.Errorf("could not locate iptables: %w", err)
	}
	if removeFirewalld {
		if _, e := run("", "nft", "list", "table", "inet", "firewalld"); e == nil {
			_, qerr := run("", "firewall-cmd", "--zone=trusted", "--query-interface=rh+")
			var exitErr *exec.ExitError
			switch {
			case qerr == nil:
				_, fwErr = run("", "firewall-cmd", "--zone=trusted", "--remove-interface=rh+")
			case errors.As(qerr, &exitErr) && exitErr.ExitCode() == 1:
				// Interface is no longer registered in the trusted zone.
			default:
				fwErr = fmt.Errorf("could not query firewalld trusted interface: %w", qerr)
			}
		}
	}
	return iptErr, fwErr
}

// Check says what keeps this machine from giving guests a network, one sentence
// for each problem. It changes nothing.
func (n *Network) Check() error {
	if os.Geteuid() != 0 {
		return errors.New("the agent must run as root to set up a network for guests; run it as a system service")
	}
	var problems []error
	bad := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }

	if _, err := run("", "nft", "--version"); err != nil {
		bad("nft is missing, install the package nftables")
	} else if chains, err := run("", "nft", "-j", "list", "chains"); err != nil {
		bad("nft does not work, so this machine cannot protect its network from guests: %w", err)
	} else {
		problems = append(problems, obstacles(chains)...)
	}
	if unix.Access("/dev/net/tun", unix.R_OK|unix.W_OK) != nil {
		bad("/dev/net/tun is missing, load the kernel module with: modprobe tun")
	}
	if sysctl("ip_forward") != "1" && unix.Access(sysctls+"ip_forward", unix.W_OK) != nil {
		bad("this machine does not forward the traffic of guests and the agent may not change that, run: sysctl -w net.ipv4.ip_forward=1")
	}
	if sysctl("conf/all/arp_ignore") != "0" {
		bad("this machine does not answer guests that look for it, run: sysctl -w net.ipv4.conf.all.arp_ignore=0")
	}
	addresses, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		bad("cannot list the addresses of this machine: %w", err)
	}
	for _, a := range addresses {
		ip, _ := netip.AddrFromSlice(a.IP.To4())
		bits, _ := a.Mask.Size()
		if p := netip.PrefixFrom(ip, bits).Masked(); a.Label != hostLabel && p.Overlaps(n.subnet) {
			bad("this machine has the address %s, and guests use %s: set network.subnet in agent.yaml to a private network that is not in use here, such as 192.168.213.0/24", a.IPNet, n.subnet)
		}
	}
	return errors.Join(problems...)
}

const sysctls = "/proc/sys/net/ipv4/"

func sysctl(name string) string {
	b, _ := os.ReadFile(sysctls + name)
	return strings.TrimSpace(string(b))
}

// chain is part of what nft prints as JSON.
type chain struct {
	Family, Table, Name, Type, Hook, Policy string
}

// lastDrop matches a rule that stops everything that has come so far.
var lastDrop = regexp.MustCompile(`^(counter .*|log .*)?\b(drop|reject\b.*)$`)

// obstacles looks for rules of other tables that stop guests. nft prints its
// chains as JSON.
func obstacles(chains string) (problems []error) {
	var all struct {
		Nftables []struct{ Chain *chain }
	}
	if err := json.Unmarshal([]byte(chains), &all); err != nil {
		return []error{fmt.Errorf("cannot read the list of firewall rules: %w", err)}
	}
	for _, e := range all.Nftables {
		c := e.Chain
		if c == nil || c.Type != "filter" || !slices.Contains([]string{"input", "forward", "output"}, c.Hook) || !slices.Contains([]string{"ip", "inet"}, c.Family) {
			continue
		}
		// coexist takes care of iptables and firewalld.
		if c.Table == "runherd" || c.Table == "firewalld" || c.Family == "ip" && c.Table == "filter" && c.Name == strings.ToUpper(c.Hook) {
			continue
		}
		text, err := run("", "nft", "list", "chain", c.Family, c.Table, c.Name)
		if err != nil || strings.Contains(text, `"rh`) {
			continue // it has just gone, or somebody has thought of guests
		}
		lines := strings.Split(strings.TrimSpace(text), "\n")
		if last := strings.TrimSpace(lines[max(0, len(lines)-3)]); c.Policy != "drop" && !lastDrop.MatchString(last) {
			continue
		}
		add := map[string]string{
			"input": `iifname "rh*" accept`, "output": `oifname "rh*" accept`,
			"forward": `iifname "rh*" accept; oifname "rh*" ct state established,related accept`,
		}[c.Hook]
		problems = append(problems, fmt.Errorf("the firewall of this machine stops guests: put these rules at the top of chain %s in the nftables table %s %s: %s", c.Name, c.Family, c.Table, add))
	}
	return problems
}
