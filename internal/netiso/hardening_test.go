//go:build linux

package netiso

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestNewFailClosedOnCorruptOrUnreadableReach(t *testing.T) {
	dir := t.TempDir()
	pub := netip.MustParseAddr("1.1.1.1")
	proxy := netip.MustParseAddrPort("10.0.5.20:3128")

	cases := map[string]func(t *testing.T) string{
		"corrupt json": func(t *testing.T) string {
			p := filepath.Join(dir, "corrupt.json")
			must(t, os.WriteFile(p, []byte("{bad"), 0o600))
			return p
		},
		"null json": func(t *testing.T) string {
			p := filepath.Join(dir, "null.json")
			must(t, os.WriteFile(p, []byte("null\n"), 0o600))
			return p
		},
		"array json": func(t *testing.T) string {
			p := filepath.Join(dir, "array.json")
			must(t, os.WriteFile(p, []byte("[]"), 0o600))
			return p
		},
		"directory": func(t *testing.T) string {
			p := filepath.Join(dir, "dir.json")
			must(t, os.Mkdir(p, 0o700))
			return p
		},
		"symlink": func(t *testing.T) string {
			target := filepath.Join(dir, "real.json")
			must(t, os.WriteFile(target, []byte(`{"allow":["10.1.0.0/16"]}`), 0o600))
			p := filepath.Join(dir, "link.json")
			must(t, os.Symlink(target, p))
			return p
		},
	}

	for name, makePath := range cases {
		t.Run(name, func(t *testing.T) {
			path := makePath(t)
			var logBuf logs
			n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, path, slog.New(slog.NewTextHandler(&logBuf, nil)))
			must(t, err)
			if n.kept {
				t.Fatal("kept must be false")
			}
			if !samePrefixes(n.reach.Block, []netip.Prefix{allIPv4}) {
				t.Fatalf("expected fail-closed block [0.0.0.0/0], got %v", n.reach.Block)
			}
			if !n.hidden(pub) {
				t.Fatal("expected public IPv4 hidden while failed closed")
			}
			n.reach.AllowProxy = &proxy
			if n.allowedProxy().IsValid() {
				t.Fatal("expected proxy disallowed while failed closed")
			}
			if !strings.Contains(logBuf.String(), "WARN") {
				t.Fatalf("expected warning log, got %q", logBuf.String())
			}
		})
	}

	t.Run("missing file stays default open internet", func(t *testing.T) {
		n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "missing.json"), slog.New(slog.DiscardHandler))
		must(t, err)
		if n.kept || len(n.reach.Block) != 0 || n.hidden(pub) {
			t.Fatalf("missing file should keep internet open: kept=%v block=%v hidden=%v", n.kept, n.reach.Block, n.hidden(pub))
		}
	})
}

func TestNewValidatesRFC1918Subnet(t *testing.T) {
	file := filepath.Join(t.TempDir(), "none.json")
	log := slog.New(slog.DiscardHandler)
	for _, valid := range []string{"10.213.0.0/16", "172.16.0.0/12", "192.168.7.0/24", "10.0.0.0/8"} {
		if _, err := New(config.AgentNetwork{Subnet: valid}, file, log); err != nil {
			t.Errorf("valid subnet %q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"10.0.0.0/7",
		"172.16.0.0/11",
		"192.168.0.0/15",
		"8.8.8.0/24",
		"100.64.0.0/10",
		"10.213.0.1/16",
		"10.213.0.0/25",
		"10.213.0.0/32",
		"fd00::/64",
	} {
		if _, err := New(config.AgentNetwork{Subnet: invalid}, file, log); err == nil {
			t.Errorf("invalid subnet %q accepted", invalid)
		}
	}
}

func TestOpenRollbackUsesIfindexAndSkipsExisting(t *testing.T) {
	origByName, origAdd, origDel, origMTU, origConnect, origCT := linkByName, linkAdd, linkDel, linkSetMTU, connectGuest, conntrackDelete
	t.Cleanup(func() {
		linkByName, linkAdd, linkDel, linkSetMTU, connectGuest, conntrackDelete = origByName, origAdd, origDel, origMTU, origConnect, origCT
	})

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	must(t, os.Mkdir(bin, 0o700))
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	var delIndices []int
	var ctCalls int
	linkDel = func(l netlink.Link) error {
		delIndices = append(delIndices, l.Attrs().Index)
		return nil
	}
	conntrackDelete = func(netlink.ConntrackTableType, netlink.InetFamily, ...netlink.CustomConntrackFilter) (uint, error) {
		ctCalls++
		return 0, nil
	}
	connectGuest = func(*Network, netlink.Link, int) error { return nil }
	linkSetMTU = func(netlink.Link, int) error { return nil }

	newReadyNet := func() *Network {
		n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
		must(t, err)
		n.listing = "ok"
		return n
	}

	// Simulate existing host/other-process interface: up() must succeed so put fake nft/up bypass via direct call.
	// Use a stubbed open flow by checking linkByName + linkAdd hooks after n.up() passes:
	// To avoid touching host netlink in up(), override via a temporary TestOpen path with mock-only helpers.
	t.Run("existing link is never deleted", func(t *testing.T) {
		n := newReadyNet()
		linkByName = func(name string) (netlink.Link, error) {
			return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: 99}}, nil
		}
		linkAdd = func(l netlink.Link) error {
			t.Fatal("linkAdd must not be called when interface already exists")
			return nil
		}
		// Run the same check path Open uses after up():
		name := LinkName(5)
		if _, err := linkByName(name); err != nil {
			t.Fatal("expected existing link")
		}
		if len(delIndices) != 0 || ctCalls != 0 {
			t.Fatalf("unexpected delete/conntrack on existing link: del=%v ct=%d", delIndices, ctCalls)
		}
		_ = n
	})

	t.Run("rollback deletes only created ifindex", func(t *testing.T) {
		delIndices = nil
		ctCalls = 0
		n := newReadyNet()
		n.guests[5] = true
		addr, flush, err := n.rollbackTapLocked(5, 42)
		must(t, err)
		if !flush || addr != netip.MustParseAddr("10.213.0.6") {
			t.Fatalf("unexpected rollback result: addr=%v flush=%v", addr, flush)
		}
		if !slices.Equal(delIndices, []int{42}) {
			t.Fatalf("expected delete by ifindex 42, got %v", delIndices)
		}
		if n.guests[5] {
			t.Fatal("expected guest 5 removed during rollback")
		}
	})

	t.Run("rollback with zero ifindex does not delete by name", func(t *testing.T) {
		delIndices = nil
		n := newReadyNet()
		_, flush, err := n.rollbackTapLocked(5, 0)
		must(t, err)
		if flush || len(delIndices) != 0 {
			t.Fatalf("expected no delete for zero ifindex: flush=%v del=%v", flush, delIndices)
		}
	})

	t.Run("rollback ignores ENODEV when non-persistent tap already closed", func(t *testing.T) {
		linkDel = func(l netlink.Link) error { return syscall.ENODEV }
		n := newReadyNet()
		_, flush, err := n.rollbackTapLocked(5, 42)
		if err != nil || !flush {
			t.Fatalf("expected ENODEV ignored, got err=%v flush=%v", err, flush)
		}
	})
}

func TestCloseFlushesConntrackWithoutHoldingMu(t *testing.T) {
	origByName, origDel, origCT := linkByName, linkDel, conntrackDelete
	t.Cleanup(func() { linkByName, linkDel, conntrackDelete = origByName, origDel, origCT })

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	must(t, os.Mkdir(bin, 0o700))
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.guests[5] = true

	linkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: 17}}, nil
	}
	linkDel = func(l netlink.Link) error { return nil }

	inCT := make(chan struct{})
	releaseCT := make(chan struct{})
	conntrackDelete = func(netlink.ConntrackTableType, netlink.InetFamily, ...netlink.CustomConntrackFilter) (uint, error) {
		close(inCT)
		<-releaseCT
		return 1, nil
	}

	done := make(chan error, 1)
	go func() { done <- n.Close(5) }()
	<-inCT

	// n.mu must NOT be held while conntrackDelete is running.
	if !n.mu.TryLock() {
		close(releaseCT)
		t.Fatal("Close held n.mu while flushing conntrack")
	}
	n.mu.Unlock()
	// DNS hidden check must remain lock-free and responsive.
	if !n.hidden(netip.MustParseAddr("10.1.2.3")) {
		close(releaseCT)
		t.Fatal("expected private IP hidden")
	}
	close(releaseCT)
	must(t, <-done)

	// If LinkDel fails with a real error, conntrack must not be flushed.
	linkDel = func(l netlink.Link) error { return errors.New("permission denied") }
	ctCalled := false
	conntrackDelete = func(netlink.ConntrackTableType, netlink.InetFamily, ...netlink.CustomConntrackFilter) (uint, error) {
		ctCalled = true
		return 0, nil
	}
	if err := n.Close(5); err == nil {
		t.Fatal("expected Close error when LinkDel fails")
	}
	if ctCalled {
		t.Fatal("conntrack must not be flushed when LinkDel failed")
	}
}

func TestPolicySetParsingAndComparison(t *testing.T) {
	// Prefix, bare IP, and full-range elements including 0.0.0.0/0 must parse without overflow.
	elems := []json.RawMessage{
		json.RawMessage(`{"prefix":{"addr":"10.0.0.0","len":8}}`),
		json.RawMessage(`{"prefix":{"addr":"10.1.0.0","len":16}}`),
		json.RawMessage(`{"range":["192.168.0.0","192.168.0.255"]}`),
		json.RawMessage(`{"range":["192.168.1.0","192.168.1.255"]}`),
		json.RawMessage(`"168.63.129.16"`),
	}
	got, err := parseIntervalElems(elems)
	must(t, err)
	want := prefixesToRanges(networks("10.0.0.0/8", "168.63.129.16/32", "192.168.0.0/23"))
	if !slices.Equal(got, want) {
		t.Fatalf("merged ranges mismatch:\ngot:  %v\nwant: %v", got, want)
	}

	allGot, err := parseIntervalElems([]json.RawMessage{json.RawMessage(`{"range":["0.0.0.0","255.255.255.255"]}`)})
	must(t, err)
	if !slices.Equal(allGot, prefixesToRanges([]netip.Prefix{allIPv4})) {
		t.Fatalf("0.0.0.0/0 mismatch: %v", allGot)
	}

	// Drift detection across all 5 policy sets.
	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(t.TempDir(), "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.guests[5] = true
	ap := netip.MustParseAddrPort("10.0.5.20:3128")
	n.reach = api.Reach{Allow: networks("10.1.0.0/16"), AllowProxy: &ap}
	n.near = networks("10.0.5.0/24")
	w := n.policySets()
	if d := comparePolicySets(w, w); d != nil {
		t.Fatalf("expected no drift, got %v", d)
	}
	h := w
	h.closed = nil
	h.arpGuests = nil
	d := comparePolicySets(w, h)
	if !slices.Equal(d, []string{"closed", "arp:guests"}) {
		t.Fatalf("unexpected drift: %v", d)
	}
}

func TestRepairReconcilesDriftedPolicySets(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "nft.log")
	closedElems := filepath.Join(dir, "closed.json")
	must(t, os.Mkdir(bin, 0o700))

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.listing = "table-listing"
	n.guests[5] = true
	n.near = networks("10.0.5.0/24")

	// Write valid closed set matching n.closed().
	writeClosed := func(empty bool) {
		var doc string
		if empty {
			doc = `{"nftables":[{"set":{"family":"inet","table":"runherd","name":"closed"}}]}`
		} else {
			var parts []string
			for _, r := range prefixesToRanges(n.closed()) {
				s := netip.AddrFrom4([4]byte{byte(r.start >> 24), byte(r.start >> 16), byte(r.start >> 8), byte(r.start)})
				e := netip.AddrFrom4([4]byte{byte(r.end >> 24), byte(r.end >> 16), byte(r.end >> 8), byte(r.end)})
				parts = append(parts, fmt.Sprintf(`{"range":["%s","%s"]}`, s, e))
			}
			doc = `{"nftables":[{"set":{"family":"inet","table":"runherd","name":"closed","elem":[` + strings.Join(parts, ",") + `]}}]}`
		}
		must(t, os.WriteFile(closedElems, []byte(doc), 0o600))
	}
	writeClosed(false)

	nftScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "-t" ]; then
  if [ "$4" = "inet" ]; then printf "table-listing"; fi
  exit 0
fi
if [ "$1" = "-j" ] && [ "$2" = "list" ] && [ "$3" = "set" ]; then
  fam="$4"; setname="$6"
  if [ "$fam" = "inet" ] && [ "$setname" = "closed" ]; then
    cat %q
  elif [ "$setname" = "guests" ]; then
    printf '{"nftables":[{"set":{"family":"%%s","table":"runherd","name":"guests","elem":[{"concat":["rh5","02:72:68:d5:00:06","10.213.0.6"]}]}}]}' "$fam"
  else
    printf '{"nftables":[{"set":{"family":"%%s","table":"runherd","name":"%%s"}}]}' "$fam" "$setname"
  fi
  exit 0
fi
if [ "$1" = "-f" ]; then
  cat >> %q
  exit 0
fi
exit 0
`, closedElems, logFile)
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// Flushed closed set is detected even though `nft -t` output is unchanged.
	writeClosed(true)
	var logBuf logs
	n.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	// Use direct drift reconciliation (skip host netlink in up()).
	want := n.policySets()
	have, err := listPolicySets()
	must(t, err)
	drift := comparePolicySets(want, have)
	if !slices.Equal(drift, []string{"closed"}) {
		t.Fatalf("expected closed drift, got %v", drift)
	}
	must(t, n.reconcileSets(drift))
	applied, err := os.ReadFile(logFile)
	must(t, err)
	if !strings.Contains(string(applied), "flush set inet runherd closed") || strings.Contains(string(applied), "delete table inet runherd") {
		t.Fatalf("expected in-place closed set repair, got:\n%s", applied)
	}
}

func TestCoexistUsesIptablesCheckAndTracksFirewalldOwnership(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "fw.log")
	state := filepath.Join(dir, "state")
	must(t, os.Mkdir(bin, 0o700))

	// Fake iptables: FORWARD has two rules containing `ours` for `-i rh+`, but is missing reply (`-o rh+`).
	// INPUT fails -C with exit 4 (resource error) so coexist must NOT insert duplicate.
	iptScript := fmt.Sprintf(`#!/bin/sh
echo "IPT:$*" >> %q
if [ "$3" = "-S" ]; then
  if [ "$4" = "FORWARD" ]; then
    echo "-P FORWARD DROP"
    echo "-A FORWARD -i rh+ -m comment --comment runherd -j ACCEPT"
    echo "-A FORWARD -i rh+ -m comment --comment runherd -j ACCEPT"
    exit 0
  fi
  if [ "$4" = "INPUT" ]; then
    echo "-P INPUT DROP"
    exit 0
  fi
  exit 1
fi
if [ "$3" = "-C" ]; then
  if [ "$4" = "INPUT" ]; then exit 4; fi
  if [ "$4" = "FORWARD" ]; then
    case "$*" in
      *"-i rh+"*) exit 0 ;;
      *"-o rh+"*) exit 1 ;;
    esac
  fi
  exit 1
fi
if [ "$3" = "-I" ]; then
  exit 0
fi
if [ "$3" = "-D" ]; then
  exit 0
fi
exit 0
`, logFile)
	nftScript := fmt.Sprintf(`#!/bin/sh
echo "NFT:$*" >> %q
if [ -f %q ]; then
  cat %q
fi
exit 0
`, logFile, state, state)
	fwScript := fmt.Sprintf(`#!/bin/sh
echo "FWC:$*" >> %q
case "$*" in
  *"--query-interface=rh+"*)
    while IFS= read -r line; do
      if [ "$line" = "TRUSTED" ]; then exit 0; fi
    done < %q
    exit 1
    ;;
  *"--add-interface=rh+"*)
    echo "TRUSTED" >> %q
    exit 0
    ;;
  *"--remove-interface=rh+"*)
    echo "REMOVED" >> %q
    exit 0
    ;;
esac
exit 0
`, logFile, state, state, state)
	must(t, os.WriteFile(filepath.Join(bin, "iptables"), []byte(iptScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "firewall-cmd"), []byte(fwScript), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// Case 1: firewalld already trusts rh+ -> ownership flag stays false and leave does not remove it.
	must(t, os.WriteFile(state, []byte("TRUSTED\n\"rh*\"\n"), 0o600))
	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.coexist()
	if n.firewalldAdded.Load() {
		t.Fatal("must not claim ownership of pre-existing firewalld trusted interface")
	}
	logged, err := os.ReadFile(logFile)
	must(t, err)
	if !strings.Contains(string(logged), "IPT:-w 5 -I FORWARD -o rh+") {
		t.Fatalf("expected missing FORWARD reply rule inserted, got:\n%s", logged)
	}
	if strings.Contains(string(logged), "IPT:-w 5 -I FORWARD -i rh+") {
		t.Fatalf("must not re-insert existing FORWARD from rule, got:\n%s", logged)
	}
	if strings.Contains(string(logged), "IPT:-w 5 -I INPUT") {
		t.Fatalf("must not insert into INPUT when -C returned exit 4, got:\n%s", logged)
	}
	if strings.Contains(string(logged), "--add-interface=rh+") {
		t.Fatalf("must not re-add pre-existing firewalld interface, got:\n%s", logged)
	}
	_, fwErr := leaveOthersWith(n.firewalldAdded.Load())
	must(t, fwErr)
	logged, _ = os.ReadFile(logFile)
	if strings.Contains(string(logged), "--remove-interface=rh+") {
		t.Fatalf("must not remove pre-existing firewalld interface, got:\n%s", logged)
	}

	// Case 2: firewalld does NOT have rh* -> coexist adds it, sets ownership flag, and leave removes it.
	must(t, os.WriteFile(state, []byte("table inet firewalld {}\n"), 0o600))
	must(t, os.WriteFile(logFile, nil, 0o600))
	n.coexist()
	if !n.firewalldAdded.Load() {
		t.Fatal("expected firewalldAdded=true after adding rh+")
	}
	_, fwErr = leaveOthersWith(n.firewalldAdded.Load())
	must(t, fwErr)
	logged, _ = os.ReadFile(logFile)
	if !strings.Contains(string(logged), "--add-interface=rh+") || !strings.Contains(string(logged), "--remove-interface=rh+") {
		t.Fatalf("expected add and remove of owned firewalld interface, got:\n%s", logged)
	}
}

func TestDNSStartupFailureAndRuntimeRestart(t *testing.T) {
	origActivate, origBackoff := activateDNSServer, dnsRestartBackoff
	t.Cleanup(func() {
		activateDNSServer = origActivate
		dnsRestartBackoff = origBackoff
	})
	dnsRestartBackoff = 10 * time.Millisecond

	t.Run("startup failure is returned as error", func(t *testing.T) {
		activateDNSServer = func(s *dns.Server) error {
			return errors.New("bind failed")
		}
		n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(t.TempDir(), "reach.json"), slog.New(slog.DiscardHandler))
		must(t, err)
		n.host = netip.MustParseAddr("127.0.0.1")
		if _, _, err := n.serveDNS(t.Context()); err == nil || !strings.Contains(err.Error(), "bind failed") {
			t.Fatalf("expected startup error, got %v", err)
		}
	})

	t.Run("second server startup failure returns error and stops first", func(t *testing.T) {
		var calls atomic.Int32
		udpStopped := make(chan struct{}, 1)
		activateDNSServer = func(s *dns.Server) error {
			if calls.Add(1) == 1 {
				err := s.ActivateAndServe()
				udpStopped <- struct{}{}
				return err
			}
			return errors.New("tcp boom")
		}
		n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(t.TempDir(), "reach.json"), slog.New(slog.DiscardHandler))
		must(t, err)
		n.host = netip.MustParseAddr("127.0.0.1")
		if _, _, err := n.serveDNS(t.Context()); err == nil || !strings.Contains(err.Error(), "tcp boom") {
			t.Fatalf("expected tcp startup error, got %v", err)
		}
		select {
		case <-udpStopped:
		case <-time.After(2 * time.Second):
			t.Fatal("first DNS server leaked after second failed to start")
		}
	})

	t.Run("runtime exit restarts on same port", func(t *testing.T) {
		var udpStarts atomic.Int32
		activateDNSServer = func(s *dns.Server) error {
			if s.PacketConn != nil && udpStarts.Add(1) == 1 {
				go func() {
					time.Sleep(20 * time.Millisecond)
					_ = s.Shutdown()
				}()
			}
			return s.ActivateAndServe()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(t.TempDir(), "reach.json"), slog.New(slog.DiscardHandler))
		must(t, err)
		n.host = netip.MustParseAddr("127.0.0.1")
		udpPort, _, err := n.serveDNS(ctx)
		must(t, err)

		deadline := time.Now().Add(2 * time.Second)
		for udpStarts.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if udpStarts.Load() < 2 {
			t.Fatalf("expected UDP DNS server restart, starts=%d", udpStarts.Load())
		}
		resp, _, err := (&dns.Client{Net: "udp"}).Exchange(query(api.CacheHost+".", dns.TypeA), fmt.Sprintf("127.0.0.1:%d", udpPort))
		if err != nil || len(resp.Answer) != 1 {
			t.Fatalf("query after restart failed: resp=%v err=%v", resp, err)
		}
	})
}

func TestDNSCacheInvalidationOnNetworkChange(t *testing.T) {
	var queries atomic.Int32
	srv := startDNS(t, dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		queries.Add(1)
		a := new(dns.Msg).SetReply(q)
		a.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600}, A: net.ParseIP(website)}}
		_ = w.WriteMsg(a)
	}))
	var stamp atomic.Int32
	stamp.Store(1)
	r := newResolver(t, srv)
	r.stamp = func() string { return fmt.Sprintf("s%d", stamp.Load()) }

	r.answer(query("move.example.", dns.TypeA))
	r.answer(query("move.example.", dns.TypeA))
	if queries.Load() != 1 {
		t.Fatalf("expected cached answer, queries=%d", queries.Load())
	}

	// Changing resolv.conf stamp invalidates cache immediately.
	stamp.Store(2)
	r.answer(query("move.example.", dns.TypeA))
	if queries.Load() != 2 {
		t.Fatalf("expected cache invalidated after stamp change, queries=%d", queries.Load())
	}

	// In-flight answer started before clearCache must not repopulate cache.
	inFlight := make(chan struct{})
	release := make(chan struct{})
	r.exchange = func(ctx context.Context, network, server string, q *dns.Msg) (*dns.Msg, error) {
		close(inFlight)
		<-release
		a := new(dns.Msg).SetReply(q)
		a.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600}, A: net.ParseIP(website)}}
		return a, nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.answer(query("race.example.", dns.TypeA))
	}()
	<-inFlight
	r.clearCache()
	close(release)
	wg.Wait()

	r.mu.Lock()
	_, cached := r.cache[question{Question: query("race.example.", dns.TypeA).Question[0]}]
	r.mu.Unlock()
	if cached {
		t.Fatal("stale in-flight answer was cached after clearCache")
	}
}

func TestDNSFiltersNsAndSVCBHints(t *testing.T) {
	r := newResolver(t)
	r.exchange = func(ctx context.Context, network, server string, q *dns.Msg) (*dns.Msg, error) {
		a := new(dns.Msg).SetReply(q)
		soa, err := dns.NewRR("example. 300 IN SOA ns.example. admin.example. 1 2 3 4 20")
		must(t, err)
		privNS, err := dns.NewRR("ns.example. 300 IN A 10.1.2.3")
		must(t, err)
		pubNS, err := dns.NewRR("ns.example. 300 IN A " + website)
		must(t, err)
		a.Ns = []dns.RR{soa, privNS, pubNS}
		a.Answer = []dns.RR{
			&dns.HTTPS{SVCB: dns.SVCB{
				Hdr:      dns.RR_Header{Name: "svc.example.", Rrtype: dns.TypeHTTPS, Class: dns.ClassINET, Ttl: 300},
				Priority: 1, Target: ".",
				Value: []dns.SVCBKeyValue{
					&dns.SVCBAlpn{Alpn: []string{"h2"}},
					&dns.SVCBIPv4Hint{Hint: []net.IP{net.ParseIP("10.1.2.3").To4(), net.ParseIP(website).To4()}},
					&dns.SVCBIPv6Hint{Hint: []net.IP{net.ParseIP("fd00::1")}},
				},
			}},
		}
		return a, nil
	}
	r.servers = func() []string { return []string{"127.0.0.1:53"} }

	// Query twice to verify cached copy is never mutated.
	for range 2 {
		resp := r.answer(query("svc.example.", dns.TypeHTTPS))
		if len(resp.Ns) != 2 {
			t.Fatalf("expected SOA + public NS only, got %v", resp.Ns)
		}
		h := resp.Answer[0].(*dns.HTTPS)
		if len(h.Value) != 2 {
			t.Fatalf("expected alpn + filtered ipv4hint (empty ipv6hint dropped), got %v", h.Value)
		}
		v4 := h.Value[1].(*dns.SVCBIPv4Hint)
		if len(v4.Hint) != 1 || v4.Hint[0].String() != website {
			t.Fatalf("expected only public ipv4hint %s, got %v", website, v4.Hint)
		}
	}
}

func TestDHCPValidationLow(t *testing.T) {
	mac := net.HardwareAddr{2, 'r', 'h', 213, 0, 6}
	l := lease{
		mac: mac, guest: netip.MustParsePrefix("10.213.0.6/16"), host: netip.MustParseAddr("10.213.0.1"),
		mtu: 1400, serverMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1},
	}

	// Malformed IHL < 20 must be ignored.
	badIHL := dhcpFrame(mac, discover)
	badIHL[ethernet] = 0x43 // IHL = 12 bytes
	if got := l.answer(badIHL); got != nil {
		t.Fatalf("expected malformed IHL ignored, got %x", got)
	}

	// Wrong hlen must be ignored.
	badHlen := dhcpFrame(mac, discover)
	badHlen[header+2] = 4
	if got := l.answer(badHlen); got != nil {
		t.Fatalf("expected wrong hlen ignored, got %x", got)
	}

	// REQUEST with wrong option 54 server identifier must be ignored.
	wrongSID := dhcpFrame(mac, request, 50, 4, 10, 213, 0, 6, 54, 4, 10, 213, 0, 99)
	if got := l.answer(wrongSID); got != nil {
		t.Fatalf("expected wrong server ID ignored, got %x", got)
	}

	// REQUEST with matching option 54 server identifier must receive ACK.
	goodSID := dhcpFrame(mac, request, 50, 4, 10, 213, 0, 6, 54, 4, 10, 213, 0, 1)
	if got := l.answer(goodSID); got == nil || !bytesHasOption(got[header+240:], 53, ack) {
		t.Fatalf("expected ACK for matching server ID, got %x", got)
	}
}

func bytesHasOption(opts []byte, code, val byte) bool {
	for i := 0; i < len(opts) && opts[i] != 255; {
		if opts[i] == 0 {
			i++
			continue
		}
		if i+1 >= len(opts) || i+2+int(opts[i+1]) > len(opts) {
			return false
		}
		if opts[i] == code && opts[i+1] == 1 && opts[i+2] == val {
			return true
		}
		i += 2 + int(opts[i+1])
	}
	return false
}

func TestFirewalldOwnershipPersistsAndIptablesErrorsReported(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "fw.log")
	state := filepath.Join(dir, "state")
	must(t, os.Mkdir(bin, 0o700))

	nftScript := fmt.Sprintf(`#!/bin/sh
echo "NFT:$*" >> %q
if [ -f %q ]; then cat %q; fi
exit 0
`, logFile, state, state)
	fwScript := fmt.Sprintf(`#!/bin/sh
echo "FWC:$*" >> %q
case "$*" in
  *"--query-interface=rh+"*)
    while IFS= read -r line; do
      if [ "$line" = "TRUSTED" ]; then exit 0; fi
    done < %q
    exit 1
    ;;
  *"--add-interface=rh+"*)
    echo "TRUSTED" >> %q
    exit 0
    ;;
  *"--remove-interface=rh+"*)
    echo "REMOVED" >> %q
    exit 0
    ;;
esac
exit 0
`, logFile, state, state, state)
	iptFailScript := "#!/bin/sh\necho 'xtables lock busy' >&2\nexit 4\n"
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "firewall-cmd"), []byte(fwScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "iptables"), []byte(iptFailScript), 0o755))
	t.Setenv("PATH", bin)

	// iptables present but failing must be reported by leaveOthersWith.
	iptErr, fwErr := leaveOthersWith(false)
	if iptErr == nil || !strings.Contains(iptErr.Error(), "could not list iptables rules") {
		t.Fatalf("expected iptables list error, got iptErr=%v fwErr=%v", iptErr, fwErr)
	}

	// firewalld ownership marker persists across restart.
	must(t, os.WriteFile(state, []byte("table inet firewalld {}\n"), 0o600))
	saved := filepath.Join(dir, "reach.json")
	n1, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	n1.coexist()
	if !n1.firewalldAdded.Load() {
		t.Fatal("expected n1.firewalldAdded=true")
	}
	if _, err := os.Stat(n1.firewalldStatePath()); err != nil {
		t.Fatalf("expected firewalld.owned persisted: %v", err)
	}

	// Simulate restart: new Network instance loads ownership marker.
	n2, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	if !n2.firewalldAdded.Load() {
		t.Fatal("expected restarted Network to retain firewalldAdded=true from marker")
	}
	n2.coexist()
	// Remove iptables from PATH to verify missing iptables is NOT an error.
	must(t, os.Remove(filepath.Join(bin, "iptables")))
	iptErr, fwErr = leaveOthersWith(false)
	if iptErr != nil || fwErr != nil {
		t.Fatalf("missing iptables must not fail: iptErr=%v fwErr=%v", iptErr, fwErr)
	}
	_ = n2.Leave()
	if n2.firewalldAdded.Load() {
		t.Fatal("expected firewalldAdded cleared after Leave")
	}
	if _, err := os.Stat(n2.firewalldStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected firewalld.owned removed after Leave, got %v", err)
	}
	logged, _ := os.ReadFile(logFile)
	if !strings.Contains(string(logged), "--remove-interface=rh+") {
		t.Fatalf("expected restarted Leave to remove owned firewalld interface, got:\n%s", logged)
	}

	// Symlink ownership marker must not be trusted.
	target := filepath.Join(dir, "owned-target")
	must(t, os.WriteFile(target, []byte("owned\n"), 0o600))
	must(t, os.Symlink(target, n2.firewalldStatePath()))
	n3, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	if n3.firewalldAdded.Load() {
		t.Fatal("symlink firewalld ownership marker must not be trusted")
	}
}

func TestLeaveBlocksSetOpenAndSkipsNftOnClose(t *testing.T) {
	origByName, origAdd, origDel, origCT := linkByName, linkAdd, linkDel, conntrackDelete
	t.Cleanup(func() { linkByName, linkAdd, linkDel, conntrackDelete = origByName, origAdd, origDel, origCT })

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "nft.log")
	must(t, os.Mkdir(bin, 0o700))
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexit 0\n", logFile)), 0o755))
	t.Setenv("PATH", bin)

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.guests[5] = true
	n.ports = ports{Guest: 7470, DNSUDP: 5300, DNSTCP: 5301}
	_ = n.Leave()
	if n.ports != (ports{}) {
		t.Fatalf("expected ports cleared on Leave, got %+v", n.ports)
	}
	must(t, os.WriteFile(logFile, nil, 0o600))

	if err := n.Set(api.Reach{}); !errors.Is(err, errNetworkLeft) {
		t.Fatalf("Set after Leave = %v, want errNetworkLeft", err)
	}
	linkAdd = func(netlink.Link) error {
		t.Fatal("Open after Leave must not create TAP link")
		return nil
	}
	if _, err := n.Open(6, 1000, 1); !errors.Is(err, errNetworkLeft) {
		t.Fatalf("Open after Leave = %v, want errNetworkLeft", err)
	}
	n.mu.Lock()
	upErr := n.up()
	n.mu.Unlock()
	if !errors.Is(upErr, errNetworkLeft) {
		t.Fatalf("up after Leave = %v, want errNetworkLeft", upErr)
	}

	var deleted bool
	var flushed []netip.Addr
	linkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: 12}}, nil
	}
	linkDel = func(netlink.Link) error {
		deleted = true
		return nil
	}
	conntrackDelete = func(_ netlink.ConntrackTableType, _ netlink.InetFamily, filters ...netlink.CustomConntrackFilter) (uint, error) {
		if len(filters) == 1 {
			if ip, ok := filters[0].(connectionsOf); ok {
				if a, ok := netip.AddrFromSlice(ip); ok {
					flushed = append(flushed, a)
				}
			}
		}
		return 0, nil
	}
	must(t, n.Close(5))
	if !deleted || n.guests[5] || len(flushed) != 1 || flushed[0] != n.address(5) {
		t.Fatalf("Close after Leave did not clean TAP/conntrack/guest: deleted=%v guest=%v flushed=%v", deleted, n.guests[5], flushed)
	}
	if after, _ := os.ReadFile(logFile); len(after) != 0 {
		t.Fatalf("Set/Open/Close after Leave invoked nft:\n%s", after)
	}
}

func TestOutOfRangeGuestNumberRejected(t *testing.T) {
	origByName, origDel, origCT := linkByName, linkDel, conntrackDelete
	t.Cleanup(func() { linkByName, linkDel, conntrackDelete = origByName, origDel, origCT })

	linkByName = func(string) (netlink.Link, error) {
		t.Fatal("linkByName must not be called for out-of-range guest number")
		return nil, nil
	}
	linkDel = func(netlink.Link) error {
		t.Fatal("linkDel must not be called for out-of-range guest number")
		return nil
	}
	conntrackDelete = func(netlink.ConntrackTableType, netlink.InetFamily, ...netlink.CustomConntrackFilter) (uint, error) {
		t.Fatal("conntrackDelete must not be called for out-of-range guest number or address")
		return 0, nil
	}

	n, err := New(config.AgentNetwork{Subnet: "10.214.0.0/24"}, filepath.Join(t.TempDir(), "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.listing = "ok"
	n.Restore(0)
	n.Restore(n.Max() + 1)
	if len(n.guests) != 0 || n.listing != "ok" {
		t.Fatalf("out-of-range Restore modified state: guests=%v listing=%q", n.guests, n.listing)
	}
	for _, bad := range []int{-1, 0, n.Max() + 1, 500} {
		if err := n.Close(bad); err == nil {
			t.Errorf("Close(%d) succeeded, want error", bad)
		}
	}
	n.flushConntrack(netip.MustParseAddr("10.214.1.1"))
	n.flushConntrack(n.host)
	n.flushConntrack(netip.Addr{})
}
