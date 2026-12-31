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
