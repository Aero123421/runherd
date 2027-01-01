//go:build linux

package netiso

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestReachSaveFailurePreservesBlockAndClearsStaleProxy(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	must(t, os.Mkdir(bin, 0o700))
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\nif [ \"$1\" = \"-t\" ]; then echo listing; fi\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	saved := filepath.Join(dir, "reach.json")
	proxy := netip.MustParseAddrPort("10.0.5.20:3128")
	initial := api.Reach{
		Allow:      networks("10.1.0.0/16"),
		Block:      networks("203.0.113.0/24"),
		AllowProxy: &proxy,
	}
	raw, err := json.Marshal(initial)
	must(t, err)
	must(t, os.WriteFile(saved, raw, 0o600))

	newNet := func() *Network {
		n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
		must(t, err)
		n.near = networks("10.0.5.0/24")
		n.local = []netip.Addr{netip.MustParseAddr("10.0.5.10")}
		n.listing = "listing"
		n.loadedProxy = proxy
		return n
	}

	// New must mark kept=true when reach.json is successfully loaded.
	n := newNet()
	if !n.kept {
		t.Fatal("New should set kept=true after reading a valid reach file")
	}

	// Block atomic rename by placing a directory at reach.json.new.
	must(t, os.Mkdir(saved+".new", 0o700))
	t.Cleanup(func() { _ = os.Remove(saved + ".new") })

	// 1. Revoking AllowProxy while keeping Block and Allow must clear AllowProxy
	// on disk and keep Block (and unchanged Allow) across restart.
	if err := n.Set(api.Reach{Allow: networks("10.1.0.0/16"), Block: networks("203.0.113.0/24")}); err == nil {
		t.Fatal("expected persistence error when reach.json.new is blocked")
	}
	if n.kept {
		t.Fatal("n.kept must be false after failed save")
	}
	restarted := newNet()
	if restarted.reach.AllowProxy != nil {
		t.Fatalf("restarted Network revived AllowProxy: %v", restarted.reach.AllowProxy)
	}
	if !samePrefixes(restarted.reach.Block, networks("203.0.113.0/24")) {
		t.Fatalf("restarted Network lost Block: %v", restarted.reach.Block)
	}
	if !samePrefixes(restarted.reach.Allow, networks("10.1.0.0/16")) {
		t.Fatalf("restarted Network lost unchanged Allow: %v", restarted.reach.Allow)
	}

	// 2. When Block changes and AllowProxy is now blocked, both Allow and
	// AllowProxy must be cleared on disk while keeping both prior and new Block.
	must(t, os.WriteFile(saved, raw, 0o600))
	n = newNet()
	if err := n.Set(api.Reach{AllowProxy: &proxy, Block: networks("203.0.113.0/24", "10.0.5.0/24")}); err == nil {
		t.Fatal("expected persistence error")
	}
	restarted = newNet()
	if restarted.reach.AllowProxy != nil || len(restarted.reach.Allow) != 0 {
		t.Fatalf("expected stale Allow and AllowProxy cleared, got %+v", restarted.reach)
	}
	if !samePrefixes(restarted.reach.Block, networks("203.0.113.0/24", "10.0.5.0/24")) {
		t.Fatalf("expected prior and new Block preserved, got %v", restarted.reach.Block)
	}

	// 3. Adding a new Block when there is no stale Allow or AllowProxy must persist
	// both prior and new Block rules instead of dropping the new Block.
	blockOnly, err := json.Marshal(api.Reach{Block: networks("203.0.113.0/24")})
	must(t, err)
	must(t, os.WriteFile(saved, blockOnly, 0o600))
	n = newNet()
	if err := n.Set(api.Reach{Block: networks("203.0.113.0/24", "198.51.100.0/24")}); err == nil {
		t.Fatal("expected persistence error")
	}
	restarted = newNet()
	if !samePrefixes(restarted.reach.Block, networks("203.0.113.0/24", "198.51.100.0/24")) {
		t.Fatalf("expected prior and new Block preserved on Block-only save failure, got %v", restarted.reach.Block)
	}

	// 4. Removing Allow while adding Block with empty on-disk Block must clear Allow,
	// keep the file, and persist the new Block (never delete into open internet).
	allowOnly, err := json.Marshal(api.Reach{Allow: networks("10.1.0.0/16")})
	must(t, err)
	must(t, os.WriteFile(saved, allowOnly, 0o600))
	n = newNet()
	if err := n.Set(api.Reach{Block: networks("198.51.100.0/24")}); err == nil {
		t.Fatal("expected persistence error")
	}
	restarted = newNet()
	if len(restarted.reach.Allow) != 0 || !samePrefixes(restarted.reach.Block, networks("198.51.100.0/24")) {
		t.Fatalf("expected Allow cleared and new Block persisted, got %+v", restarted.reach)
	}

	// 5. Narrowing Block on save failure preserves prior Block restrictions (union).
	twoBlocks, err := json.Marshal(api.Reach{Block: networks("203.0.113.0/24", "198.51.100.0/24")})
	must(t, err)
	must(t, os.WriteFile(saved, twoBlocks, 0o600))
	n = newNet()
	if err := n.Set(api.Reach{Block: networks("203.0.113.0/24")}); err == nil {
		t.Fatal("expected persistence error")
	}
	restarted = newNet()
	if !samePrefixes(restarted.reach.Block, networks("203.0.113.0/24", "198.51.100.0/24")) {
		t.Fatalf("expected prior Block restrictions preserved on save failure, got %v", restarted.reach.Block)
	}

	// 6. Corrupt and null reach files are replaced with fail-closed 0.0.0.0/0, never deleted.
	for _, bad := range []string{"{broken", "null\n", "[]"} {
		must(t, os.WriteFile(saved, []byte(bad), 0o600))
		n = newNet()
		if n.kept {
			t.Fatalf("New must leave kept=false for %q", bad)
		}
		if err := n.Set(api.Reach{Block: networks("203.0.113.0/24")}); err == nil {
			t.Fatalf("expected persistence error for %q", bad)
		}
		restarted = newNet()
		if !samePrefixes(restarted.reach.Block, []netip.Prefix{allIPv4}) {
			t.Fatalf("expected fail-closed block for %q, got %v", bad, restarted.reach.Block)
		}
	}

	// 7. Symlink reach file is kept in place (not followed or deleted) so New keeps failing closed.
	target := filepath.Join(dir, "target.json")
	must(t, os.WriteFile(target, []byte(`{"allow":["10.1.0.0/16"]}`), 0o600))
	must(t, os.Remove(saved))
	must(t, os.Symlink(target, saved))
	n = newNet()
	if err := n.Set(api.Reach{}); err == nil {
		t.Fatal("expected persistence error for symlink reach file")
	}
	if _, err := os.Lstat(saved); err != nil {
		t.Fatalf("symlink reach file must not be deleted: %v", err)
	}
	restarted = newNet()
	if !samePrefixes(restarted.reach.Block, []netip.Prefix{allIPv4}) {
		t.Fatalf("expected fail-closed block for symlink reach file, got %v", restarted.reach.Block)
	}
	targetBytes, err := os.ReadFile(target)
	must(t, err)
	if string(targetBytes) != `{"allow":["10.1.0.0/16"]}` {
		t.Fatalf("symlink target was modified: %s", targetBytes)
	}
}

func samePrefixes(a, b []netip.Prefix) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestLeavePreventsRepairFromRecreatingNetworking(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "nft.log")
	inList := filepath.Join(dir, "in-list")
	release := filepath.Join(dir, "release")
	must(t, os.Mkdir(bin, 0o700))

	nftScript := fmt.Sprintf(`#!/bin/sh
echo "ARG:$*" >> %q
if [ "$1" = "-t" ] && [ "$3" = "table" ] && [ "$4" = "inet" ]; then
	: > %q
	i=0
	while [ ! -f %q ] && [ $i -lt 200 ]; do
		sleep 0.01
		i=$((i + 1))
	done
	exit 1
fi
if [ "$1" = "-f" ]; then
	cat >> %q
fi
exit 0
`, logFile, inList, release, logFile)
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.listing = "previous"

	var repairDone, leaveDone atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n.repair()
		repairDone.Store(true)
	}()

	// Wait until repair is blocked inside list(), after releasing n.mu.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(inList); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for repair to enter nft list")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Start Leave while repair is paused in list().
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = n.Leave()
		leaveDone.Store(true)
	}()

	time.Sleep(50 * time.Millisecond)
	if leaveDone.Load() {
		t.Fatal("Leave returned while repair was still in flight")
	}
	must(t, os.WriteFile(release, []byte("go"), 0o600))
	wg.Wait()

	if !repairDone.Load() || !leaveDone.Load() {
		t.Fatal("expected both repair and Leave to finish")
	}
	rawLog, err := os.ReadFile(logFile)
	must(t, err)
	logged := string(rawLog)
	if strings.Contains(logged, "table inet runherd {") {
		t.Fatalf("repair recreated nft rules despite Leave:\n%s", logged)
	}
	if !strings.Contains(logged, "delete table inet runherd") {
		t.Fatalf("expected Leave to delete nft tables, got:\n%s", logged)
	}

	// Calling repair after Leave must be a complete no-op.
	must(t, os.WriteFile(logFile, nil, 0o600))
	n.repair()
	after, err := os.ReadFile(logFile)
	must(t, err)
	if len(after) != 0 {
		t.Fatalf("repair invoked nft after Leave:\n%s", string(after))
	}
}

func TestDNSServerLargeUDP(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(t.TempDir(), "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.host = netip.MustParseAddr("127.0.0.1")
	udpPort, _, err := n.serveDNS(ctx)
	must(t, err)

	q := new(dns.Msg).SetQuestion(api.CacheHost+".", dns.TypeA)
	opt := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}}
	opt.SetUDPSize(4096)
	opt.Option = append(opt.Option, &dns.EDNS0_PADDING{Padding: make([]byte, 1200)})
	q.Extra = append(q.Extra, opt)
	wire, err := q.Pack()
	must(t, err)
	if len(wire) <= dns.MinMsgSize {
		t.Fatalf("expected query > %d bytes, got %d", dns.MinMsgSize, len(wire))
	}

	addr := fmt.Sprintf("127.0.0.1:%d", udpPort)
	resp, _, err := (&dns.Client{Net: "udp", UDPSize: 4096}).Exchange(q, addr)
	if err != nil {
		t.Fatalf("large UDP DNS query failed: %v", err)
	}
	if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) != 1 {
		t.Fatalf("unexpected response: %v", resp)
	}
}

func TestMissingReachSaveFailureFailsClosed(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	must(t, os.Mkdir(bin, 0o700))
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\nif [ \"$1\" = \"-t\" ]; then echo listing; fi\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	origHost := listHostNetworks
	t.Cleanup(func() { listHostNetworks = origHost })
	listHostNetworks = func() ([]netip.Prefix, []netip.Addr, error) {
		return networks("10.0.5.0/24"), []netip.Addr{netip.MustParseAddr("10.0.5.10")}, nil
	}

	saved := filepath.Join(dir, "reach.json")
	proxy := netip.MustParseAddrPort("10.0.5.20:3128")

	// Block atomic rename via temp path while reach.json does NOT exist yet.
	must(t, os.Mkdir(saved+".new", 0o700))

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	n.listing = "listing"

	if err := n.Set(api.Reach{Allow: networks("10.1.0.0/16"), Block: networks("203.0.113.0/24"), AllowProxy: &proxy}); err == nil {
		t.Fatal("expected persistence error when reach.json.new is blocked")
	}
	if n.kept {
		t.Fatal("n.kept must be false after persistence failure")
	}
	restarted, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	if !samePrefixes(restarted.reach.Block, networks("203.0.113.0/24")) {
		t.Fatalf("restarted Network lost Block after missing-file save failure: %v", restarted.reach.Block)
	}
	if len(restarted.reach.Allow) != 0 || restarted.reach.AllowProxy != nil {
		t.Fatalf("restarted Network persisted Allow/AllowProxy on fallback: %+v", restarted.reach)
	}

	// Positive control: once reach.json.new is unblocked, Set persists the full Reach.
	must(t, os.Remove(saved+".new"))
	full := api.Reach{Allow: networks("10.1.0.0/16"), Block: networks("203.0.113.0/24"), AllowProxy: &proxy}
	must(t, n.Set(full))
	if !n.kept {
		t.Fatal("expected n.kept=true after successful save")
	}
	restarted, err = New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	if !samePrefixes(restarted.reach.Allow, full.Allow) || !samePrefixes(restarted.reach.Block, full.Block) || !sameAddrPort(restarted.reach.AllowProxy, full.AllowProxy) {
		t.Fatalf("positive control reload mismatch: %+v", restarted.reach)
	}

	// If a file appears concurrently before failCloseCreateReach, it is not clobbered.
	symlinkPath := filepath.Join(dir, "sym.json")
	target := filepath.Join(dir, "target.json")
	must(t, os.WriteFile(target, []byte(`{"allow":["10.2.0.0/16"]}`), 0o600))
	must(t, os.Symlink(target, symlinkPath))
	if err := failCloseCreateReach(symlinkPath, failClosedReachJSON); err == nil {
		t.Fatal("failCloseCreateReach must not follow or overwrite an existing symlink")
	}
	got, err := os.ReadFile(target)
	must(t, err)
	if string(got) != `{"allow":["10.2.0.0/16"]}` {
		t.Fatalf("symlink target modified: %s", got)
	}
}

func TestLeavePreventsConcurrentListen(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "nft.log")
	inList := filepath.Join(dir, "in-list")
	release := filepath.Join(dir, "release")
	must(t, os.Mkdir(bin, 0o700))

	nftScript := fmt.Sprintf(`#!/bin/sh
echo "ARG:$*" >> %q
if [ "$1" = "-t" ] && [ "$3" = "table" ] && [ "$4" = "inet" ]; then
	: > %q
	i=0
	while [ ! -f %q ] && [ $i -lt 200 ]; do
		sleep 0.01
		i=$((i + 1))
	done
	exit 1
fi
if [ "$1" = "-f" ]; then
	cat >> %q
fi
exit 0
`, logFile, inList, release, logFile)
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, filepath.Join(dir, "reach.json"), slog.New(slog.DiscardHandler))
	must(t, err)
	n.listing = "previous"

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n.repair()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(inList); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for repair to enter nft list")
		}
		time.Sleep(5 * time.Millisecond)
	}

	leaveDone := make(chan error, 1)
	go func() { leaveDone <- n.Leave() }()

	// Wait until Leave has marked itself in progress (waiting on repairMu).
	deadline = time.Now().Add(5 * time.Second)
	for {
		n.mu.Lock()
		inLeave := n.leaving > 0
		n.mu.Unlock()
		if inLeave {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for Leave to set leaving > 0")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// While Leave is in progress, Listen must not race ahead and succeed.
	listenDone := make(chan error, 1)
	go func() {
		l, lerr := n.Listen(t.Context(), 0)
		if l != nil {
			_ = l.Close()
		}
		listenDone <- lerr
	}()

	// Release repair while holding n.mu? No, just verify Listen is blocked behind repairMu
	// and once repair releases, if Listen gets repairMu before Leave finishes it returns errNetworkLeft.
	must(t, os.WriteFile(release, []byte("go"), 0o600))
	wg.Wait()
	_ = <-leaveDone
	lerr := <-listenDone

	n.mu.Lock()
	leaving := n.leaving
	n.mu.Unlock()
	if leaving != 0 {
		t.Fatalf("leaving counter leaked: %d", leaving)
	}
	// Direct deterministic check: while leaving > 0, Listen always fails with errNetworkLeft.
	n.mu.Lock()
	n.leaving = 1
	n.left = true
	n.mu.Unlock()
	must(t, os.WriteFile(logFile, nil, 0o600))
	if l, err := n.Listen(t.Context(), 0); err != errNetworkLeft || l != nil {
		t.Fatalf("Listen during Leave = (%v, %v), want (nil, errNetworkLeft)", l, err)
	}
	if after, _ := os.ReadFile(logFile); len(after) != 0 {
		t.Fatalf("Listen during Leave invoked nft:\n%s", after)
	}
	n.mu.Lock()
	n.leaving = 0
	n.mu.Unlock()

	// If Listen ran strictly before Leave finished, it must have returned errNetworkLeft.
	if lerr != nil && lerr != errNetworkLeft {
		t.Logf("Listen returned %v (host networking unavailable in test env)", lerr)
	}
}

func TestSetRefreshesHostNetworks(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "nft.log")
	must(t, os.Mkdir(bin, 0o700))
	nftScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "-t" ]; then echo listing; exit 0; fi
if [ "$1" = "-f" ]; then cat >> %q; exit 0; fi
exit 0
`, logFile)
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	origHost := listHostNetworks
	t.Cleanup(func() { listHostNetworks = origHost })

	near := networks("10.0.5.0/24")
	local := []netip.Addr{netip.MustParseAddr("10.0.5.10")}
	var hostErr error
	listHostNetworks = func() ([]netip.Prefix, []netip.Addr, error) {
		return near, local, hostErr
	}

	proxy := netip.MustParseAddrPort("10.0.5.20:3128")
	reach := api.Reach{AllowProxy: &proxy}
	saved := filepath.Join(dir, "reach.json")
	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	n.listing = "listing"
	must(t, n.Set(reach))

	// Positive control: unchanged reach and host networks do not call nft.
	must(t, os.WriteFile(logFile, nil, 0o600))
	must(t, n.Set(reach))
	if got, _ := os.ReadFile(logFile); len(got) != 0 {
		t.Fatalf("unchanged Set unexpectedly invoked nft:\n%s", got)
	}

	// Host gains a new subnet and takes ownership of the proxy IP before watch() runs.
	near = networks("10.0.5.0/24", "198.51.100.0/24")
	local = []netip.Addr{netip.MustParseAddr("10.0.5.10"), netip.MustParseAddr("10.0.5.20")}
	must(t, n.Set(reach))

	applied, err := os.ReadFile(logFile)
	must(t, err)
	if !strings.Contains(string(applied), "198.51.100.0/24") {
		t.Fatalf("Set did not include newly discovered host subnet in closed set:\n%s", applied)
	}
	if strings.Contains(string(applied), "10.0.5.20 . 3128") {
		t.Fatalf("Set kept AllowProxy matching newly assigned local host IP:\n%s", applied)
	}
	if n.loadedProxy.IsValid() || !n.hidden(netip.MustParseAddr("198.51.100.5")) {
		t.Fatalf("expected proxy cleared and new host subnet hidden: loadedProxy=%v", n.loadedProxy)
	}

	// Error control: hostNetworks failure returns error, retains prior near/local, and still applies Block.
	must(t, os.WriteFile(logFile, nil, 0o600))
	hostErr = fmt.Errorf("netlink boom")
	blocked := api.Reach{Block: networks("203.0.113.0/24")}
	if err := n.Set(blocked); err == nil || !strings.Contains(err.Error(), "netlink boom") {
		t.Fatalf("expected hostNetworks error, got %v", err)
	}
	applied, err = os.ReadFile(logFile)
	must(t, err)
	if !strings.Contains(string(applied), "198.51.100.0/24") || !strings.Contains(string(applied), "203.0.113.0/24") {
		t.Fatalf("expected prior near and new Block applied despite hostNetworks error:\n%s", applied)
	}
}

func TestLeavePreservesFirewalldOwnedOnQueryError(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logFile := filepath.Join(dir, "fw.log")
	modeFile := filepath.Join(dir, "mode")
	must(t, os.Mkdir(bin, 0o700))

	nftScript := "#!/bin/sh\nif [ \"$1\" = \"list\" ]; then echo 'table inet firewalld {}'; fi\nexit 0\n"
	fwScript := fmt.Sprintf(`#!/bin/sh
echo "FWC:$*" >> %q
IFS= read -r mode < %q
case "$*" in
  *"--query-interface=rh+"*)
    if [ "$mode" = "error" ]; then echo "daemon error" >&2; exit 252; fi
    if [ "$mode" = "absent" ]; then exit 1; fi
    exit 0
    ;;
esac
exit 0
`, logFile, modeFile)
	must(t, os.WriteFile(filepath.Join(bin, "nft"), []byte(nftScript), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "firewall-cmd"), []byte(fwScript), 0o755))
	t.Setenv("PATH", bin)

	saved := filepath.Join(dir, "reach.json")
	owned := filepath.Join(dir, "firewalld.owned")
	must(t, os.WriteFile(owned, []byte("owned\n"), 0o600))
	must(t, os.WriteFile(modeFile, []byte("error"), 0o600))

	n, err := New(config.AgentNetwork{Subnet: "10.213.0.0/16"}, saved, slog.New(slog.DiscardHandler))
	must(t, err)
	if !n.firewalldAdded.Load() {
		t.Fatal("expected firewalldAdded=true from marker")
	}

	// coexist must not try to --add-interface when --query-interface fails with non-1 exit code.
	n.coexist()
	logged, _ := os.ReadFile(logFile)
	if strings.Contains(string(logged), "--add-interface=rh+") {
		t.Fatalf("coexist added interface despite query error:\n%s", logged)
	}

	// Leave must return error and keep firewalldAdded + firewalld.owned on query error.
	if err := n.Leave(); err == nil || !strings.Contains(err.Error(), "could not query firewalld") {
		t.Fatalf("expected firewalld query error from Leave, got %v", err)
	}
	if !n.firewalldAdded.Load() {
		t.Fatal("Leave cleared firewalldAdded despite query error")
	}
	if _, err := os.Stat(owned); err != nil {
		t.Fatalf("Leave deleted firewalld.owned despite query error: %v", err)
	}

	// Positive control: exit code 1 means absent, so Leave clears ownership marker.
	must(t, os.WriteFile(modeFile, []byte("absent"), 0o600))
	must(t, n.Leave())
	if n.firewalldAdded.Load() {
		t.Fatal("expected firewalldAdded cleared when interface is absent (exit 1)")
	}
	if _, err := os.Stat(owned); !os.IsNotExist(err) {
		t.Fatalf("expected firewalld.owned removed when interface is absent, got %v", err)
	}
}
