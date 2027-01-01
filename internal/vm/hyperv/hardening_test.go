package hyperv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/Aero123421/runherd/internal/api"
)

func TestScriptSetPortRuleContracts(t *testing.T) {
	if strings.Contains(script, "1..64 | Where-Object { $used -notcontains $_ } | Select-Object -First 1") {
		t.Error("script.ps1 still selects lowest unused port rule slot instead of highest+1")
	}
	for _, want := range []string{
		"function Get-PortRuleKey($rule)",
		"function Test-EmptyAclFilter($value)",
		"[string]$value -ieq 'ANY'",
		"function Test-DenyAllGuardRule($rule)",
		"function Test-GuardCoverage($guards, [int]$minWeight)",
		"function Select-GuardWeights($existingRules, [int]$minWeight)",
		"function New-GuardRuleInstances($class, $weights)",
		"function New-PortRuleInstances($class, $ruleList, [int]$startWeight)",
		"function Get-NewPortRules($rules, $oldKeys, [int]$minWeight, [int]$maxWeight)",
		"function Invoke-RollbackPortRules($service, $port, $addedRules)",
		"function Remove-PortRuleWithRetry($service, $port, $targets, [int]$maxAttempts = 3)",
		"$slot = $maxUsed + 1",
		"if ((-not $hasHigh) -and ($maxUsed -lt 64))",
		"Remove-PortRuleWithRetry $service $port $old",
		"Remove-PortRuleWithRetry $service $port $oldNonGuard",
		"Remove-PortRuleWithRetry $service $port $activeGuards",
		"Hyper-V did not install all temporary deny-all guard rules",
		"keeping deny-all guard rules",
		"failed to remove $($stillThere.Count) Hyper-V port rule(s) after $maxAttempts attempts",
		"failed to roll back partial rules",
		"failed to roll back $partialCount partial rule(s)",
		"keeping previous rules",
		"function Assert-NoReferencingVMFor($a, [string]$verb)",
		"Assert-NoReferencingVMFor $a 'update network rules for'",
		"$a -and $a.name -and $info.name -ieq [string]$a.name",
		"matches VM name",
		"function Set-VMNetworkProtection([string]$vmId, [string]$hostMac, $rules)",
		"Set-VMNetworkProtection $vmId $a.hostMac $a.rules",
		"Set-VMNetworkProtection $found.id $a.hostMac $a.rules",
		"Set-VMNetworkAdapter -VM $vm -MacAddressSpoofing Off -DhcpGuard On -RouterGuard On -ErrorAction Stop",
		"Get-VMNetworkAdapterAcl -VM $vm -ErrorAction Stop",
		"function Get-ManagedRemoteMac($entry)",
		"Get-ObjProp $entry 'IsMacAddress'",
		"Get-ObjProp $entry 'IsRemote'",
		"Get-ObjProp $entry 'RemoteAddress'",
		"Get-ObjProp $entry 'LocalAddress'",
		"Get-ObjProp $entry 'AclType'",
		"Get-ObjProp $entry 'Applicability'",
		"function Add-MissingMacAcls($vm, $entries, $specs)",
		"function Assert-RequiredMacAcls($entries, $specs, [string]$guid)",
		"Remove-VMNetworkAdapterAcl -InputObject $entry -Confirm:$false -ErrorAction Stop",
		"Hyper-V did not apply required MAC ACL for VM $guid",
		"unexpected MAC ACL(s) for VM $guid",
		"$wantGuid -and $info.id -eq $wantGuid",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script.ps1 missing Set-PortRule contract: %s", want)
		}
	}
	for _, guardSpec := range []string{
		"@{ Direction = 1; Action = 2; RemoteIPAddress = '0.0.0.0/0'; Weight = $weights[0] }",
		"@{ Direction = 2; Action = 2; RemoteIPAddress = '0.0.0.0/0'; Weight = $weights[1] }",
		"@{ Direction = 1; Action = 2; RemoteIPAddress = '::/0'; Weight = $weights[2] }",
		"@{ Direction = 2; Action = 2; RemoteIPAddress = '::/0'; Weight = $weights[3] }",
	} {
		if !strings.Contains(script, guardSpec) {
			t.Errorf("script.ps1 missing deny-all guard rule spec: %s", guardSpec)
		}
	}
	// Basic delimiter balance check ignoring comments and quoted strings.
	var braces, parens int
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		var quote byte
		for j := 0; j < len(line); j++ {
			ch := line[j]
			if quote != 0 {
				if quote == '"' && ch == '`' && j+1 < len(line) {
					j++
					continue
				}
				if quote == '\'' && ch == '\'' && j+1 < len(line) && line[j+1] == '\'' {
					j++
					continue
				}
				if ch == quote {
					quote = 0
				}
				continue
			}
			switch ch {
			case '#':
				j = len(line)
			case '\'', '"':
				quote = ch
			case '{':
				braces++
			case '}':
				braces--
			case '(':
				parens++
			case ')':
				parens--
			}
			if braces < 0 || parens < 0 {
				t.Fatalf("script.ps1 unbalanced delimiter at line %d col %d", i+1, j+1)
			}
		}
	}
	if braces != 0 || parens != 0 {
		t.Fatalf("script.ps1 unbalanced delimiters at EOF: braces=%d parens=%d", braces, parens)
	}
}

// TestPortRuleSlotModel verifies the weight monotonicity and fail-closed guard
// swap invariants implemented by Set-PortRule in script.ps1.
func TestPortRuleSlotModel(t *testing.T) {
	type simRule struct {
		key      string
		weight   int
		action   int
		dir      int
		remoteIP string
		stateful bool
		guard    bool
	}
	isGuard := func(r simRule) bool {
		return r.weight >= 65000 && r.action == 2 && (r.dir == 1 || r.dir == 2) &&
			(r.remoteIP == "0.0.0.0/0" || r.remoteIP == "::/0") && !r.stateful && r.guard
	}
	hasFullGuard := func(rules []simRule, minWeight int) bool {
		seen := map[string]bool{}
		for _, r := range rules {
			if isGuard(r) && r.weight > minWeight {
				seen[fmt.Sprintf("%d|%s", r.dir, r.remoteIP)] = true
			}
		}
		return seen["1|0.0.0.0/0"] && seen["2|0.0.0.0/0"] && seen["1|::/0"] && seen["2|::/0"]
	}
	topAction := func(rules []simRule, dir int, remoteIP string) int {
		bestW, bestA := -1, 1 // default allow on empty port
		for _, r := range rules {
			if r.dir == dir && r.remoteIP == remoteIP && r.weight > bestW {
				bestW, bestA = r.weight, r.action
			}
		}
		return bestA
	}
	nextID := 0
	apply := func(cur []simRule, newCount int, failRemoveAfter int) ([]simRule, error) {
		var hasHigh bool
		maxUsed := 0
		for _, r := range cur {
			if r.weight >= 65000 {
				hasHigh = true
			} else if slot := r.weight / 1000; slot > maxUsed {
				maxUsed = slot
			}
		}
		removeBatch := func(state []simRule, targets map[string]bool) ([]simRule, error) {
			attempts := 0
			for attempts < 3 {
				attempts++
				if failRemoveAfter > 0 && attempts <= failRemoveAfter {
					continue
				}
				return slices.DeleteFunc(slices.Clone(state), func(r simRule) bool { return targets[r.key] }), nil
			}
			return state, errors.New("remove failed")
		}
		addBatch := func(startWeight int, count int) []simRule {
			var out []simRule
			for i := range count {
				nextID++
				out = append(out, simRule{
					key: fmt.Sprintf("r-%d", nextID), weight: startWeight - i,
					action: 2, dir: 1, remoteIP: "0.0.0.0/0",
				})
			}
			return out
		}
		if !hasHigh && maxUsed < 64 {
			slot := maxUsed + 1
			added := addBatch(slot*1000+999, newCount)
			for _, nr := range added {
				for _, or := range cur {
					if nr.weight <= or.weight {
						return cur, fmt.Errorf("weight inversion: new %d <= old %d", nr.weight, or.weight)
					}
				}
			}
			state := append(slices.Clone(cur), added...)
			oldKeys := map[string]bool{}
			for _, r := range cur {
				oldKeys[r.key] = true
			}
			return removeBatch(state, oldKeys)
		}
		var guards, nonGuards []simRule
		maxNonGuard := 0
		usedW := map[int]bool{}
		for _, r := range cur {
			usedW[r.weight] = true
			if isGuard(r) {
				guards = append(guards, r)
			} else {
				nonGuards = append(nonGuards, r)
				if r.weight > maxNonGuard {
					maxNonGuard = r.weight
				}
			}
		}
		state := slices.Clone(cur)
		if !hasFullGuard(guards, maxNonGuard) {
			var weights []int
			for w := 65535; w >= max(65000, maxNonGuard+1) && len(weights) < 4; w-- {
				if !usedW[w] {
					weights = append(weights, w)
				}
			}
			if len(weights) < 4 {
				return state, errors.New("no guard weights")
			}
			specs := []struct {
				dir int
				ip  string
			}{{1, "0.0.0.0/0"}, {2, "0.0.0.0/0"}, {1, "::/0"}, {2, "::/0"}}
			for i, sp := range specs {
				nextID++
				g := simRule{key: fmt.Sprintf("g-%d", nextID), weight: weights[i], action: 2, dir: sp.dir, remoteIP: sp.ip, guard: true}
				state = append(state, g)
				guards = append(guards, g)
			}
		}
		oldKeys := map[string]bool{}
		for _, r := range nonGuards {
			oldKeys[r.key] = true
		}
		var err error
		if state, err = removeBatch(state, oldKeys); err != nil {
			return state, err // guards remain fail-closed
		}
		state = append(state, addBatch(1999, newCount)...)
		guardKeys := map[string]bool{}
		for _, g := range guards {
			guardKeys[g.key] = true
		}
		return removeBatch(state, guardKeys)
	}

	// Slot 2 must advance to slot 3 (never back to slot 1).
	rules := []simRule{{key: "old-2", weight: 2999, action: 1, dir: 1, remoteIP: "0.0.0.0/0"}}
	rules, err := apply(rules, 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 3 || rules[0].weight != 3999 {
		t.Fatalf("expected slot 3 (3999), got %+v", rules)
	}

	// Transient removal failure (succeeds on attempt 2) clears old rules.
	rules, err = apply(rules, 2, 1)
	if err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	if len(rules) != 2 || rules[0].weight != 4999 {
		t.Fatalf("expected slot 4 (4999), got %+v", rules)
	}

	// Advance up to slot 64, then trigger guard swap back to slot 1.
	for range 60 {
		rules, err = apply(rules, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if rules[0].weight != 64999 {
		t.Fatalf("expected slot 64, got %d", rules[0].weight)
	}
	// If removal fails permanently at capacity, guards stay installed (fail-closed).
	failed, err := apply(rules, 2, 5)
	if err == nil {
		t.Fatal("expected capacity removal failure")
	}
	if topAction(failed, 1, "0.0.0.0/0") != 2 || topAction(failed, 2, "::/0") != 2 {
		t.Fatalf("expected fail-closed guards after capacity failure, got %+v", failed)
	}
	// Next update reuses existing complete guards and completes cleanly at slot 1.
	recovered, err := apply(failed, 4, 0)
	if err != nil {
		t.Fatalf("expected recovery from leftover guards: %v", err)
	}
	if len(recovered) != 4 || recovered[0].weight != 1999 {
		t.Fatalf("expected clean slot 1 after recovery, got %+v", recovered)
	}
}

func TestOver200NetworksEnforcesFailClosed(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "local-vm", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-l", LocalDNS: true})
	writeRecord(t, b, "direct-vm", record{Address: netip.MustParseAddr("127.77.0.11"), VMID: testGUID2, Owner: "tok-d", LocalDNS: false})

	if err := b.Configure(t.Context(), api.Reach{Allow: prefixes("10.20.0.0/16")}); err != nil {
		t.Fatal(err)
	}
	before := len(m.requests(t, "protect"))
	if before != 2 {
		t.Fatalf("expected 2 initial protect calls, got %d", before)
	}

	var tooMany []netip.Prefix
	for i := range 201 {
		tooMany = append(tooMany, netip.MustParsePrefix(fmt.Sprintf("198.51.%d.%d/32", i/256, i%256)))
	}
	err := b.Configure(t.Context(), api.Reach{Allow: tooMany})
	if !errors.Is(err, errTooManyNetworks) {
		t.Fatalf("expected errTooManyNetworks, got %v", err)
	}
	reqs := m.requests(t, "protect")
	if len(reqs) != before+2 {
		t.Fatalf("expected fail-closed protect for both VMs, got %d new calls", len(reqs)-before)
	}
	for _, raw := range reqs[before:] {
		var p protectRequest
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if len(p.Rules) != 6 {
			t.Fatalf("expected 6 fail-closed rules, got %d: %+v", len(p.Rules), p.Rules)
		}
		if !verdict(t, p.Rules, packet{outbound, "TCP", "127.77.0.10", b.host.String(), 50000, b.port}) && p.Name == "runherd-local-vm" {
			t.Error("fail-closed policy blocked guest->agent control port")
		}
		for _, r := range p.Rules {
			if r.Stateful && r.Action != allow {
				t.Errorf("stateful deny rule in fail-closed policy: %+v", r)
			}
		}
		self := "127.77.0.10"
		if p.Name == "runherd-direct-vm" {
			self = "127.77.0.11"
		}
		for _, blocked := range []packet{
			{outbound, "TCP", self, "1.1.1.1", 50000, 443},
			{outbound, "UDP", self, b.host.String(), 50000, 53},
			{outbound, "TCP", self, "10.20.0.5", 50000, 80},
			{outbound, "TCP", self, "2606:4700::1111", 50000, 443},
		} {
			if verdict(t, p.Rules, blocked) {
				t.Errorf("fail-closed policy unexpectedly allowed %+v", blocked)
			}
		}
	}

	// Repeated Configure with the same >200 config does not churn protect slots.
	if err := b.Configure(t.Context(), api.Reach{Allow: tooMany}); !errors.Is(err, errTooManyNetworks) {
		t.Fatalf("expected errTooManyNetworks on repeat, got %v", err)
	}
	if got := len(m.requests(t, "protect")); got != before+2 {
		t.Fatalf("repeated fail-closed Configure churned protect: got %d, want %d", got, before+2)
	}

	// Reducing back to <=200 networks automatically restores normal rules.
	if err := b.Configure(t.Context(), api.Reach{Allow: prefixes("10.20.0.0/16")}); err != nil {
		t.Fatalf("recovery Configure failed: %v", err)
	}
	if got := len(m.requests(t, "protect")); got != before+4 {
		t.Fatalf("expected normal rules restored on both VMs, got %d total calls", got)
	}
}

func TestOver200NetworksRetriesAfterProtectFailure(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "local-vm", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-l", LocalDNS: true})
	var tooMany []netip.Prefix
	for i := range 201 {
		tooMany = append(tooMany, netip.MustParsePrefix(fmt.Sprintf("198.51.0.%d/32", i)))
	}
	m.answer(t, "protect", "!transient Hyper-V error")
	err := b.Configure(t.Context(), api.Reach{Allow: tooMany})
	if !errors.Is(err, errTooManyNetworks) || !strings.Contains(err.Error(), "transient") {
		t.Fatalf("expected joined policy and protect errors, got %v", err)
	}
	m.answer(t, "protect", "{}")
	err = b.Configure(t.Context(), api.Reach{Allow: tooMany})
	if !errors.Is(err, errTooManyNetworks) {
		t.Fatalf("expected errTooManyNetworks, got %v", err)
	}
	if got := len(m.requests(t, "protect")); got != 2 {
		t.Fatalf("expected retry of fail-closed protect, got %d calls", got)
	}
}

func TestDNSFailClosedAndAuthoritySVCBFiltering(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upAddr := pc.LocalAddr().String()
	srv := &dns.Server{
		PacketConn: pc,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
			a := new(dns.Msg).SetReply(q)
			if q.Question[0].Name == "hints.example." {
				httpsRR, _ := dns.NewRR(`hints.example. 60 IN HTTPS 1 . alpn=h2 ipv4hint=140.82.121.4,192.168.1.20,10.0.0.5,127.77.0.9,130.92.1.1 ipv6hint=2606:4700::1111`)
				svcbPrivate, _ := dns.NewRR(`hints.example. 60 IN SVCB 2 svc.example. alpn=h3 ipv4hint=192.168.1.50 ipv6hint=2606:4700::1`)
				nsPrivate, _ := dns.NewRR(`ns1.example. 60 IN A 192.168.1.20`)
				nsPublic, _ := dns.NewRR(`ns2.example. 60 IN A 140.82.121.9`)
				nsV6, _ := dns.NewRR(`ns2.example. 60 IN AAAA 2606:4700::1111`)
				extraSVCB, _ := dns.NewRR(`extra.example. 60 IN HTTPS 1 . ipv4hint=140.82.121.5,192.168.1.99`)
				a.Answer = []dns.RR{httpsRR, svcbPrivate}
				a.Ns = []dns.RR{nsPrivate, nsPublic, nsV6}
				a.Extra = []dns.RR{extraSVCB}
			}
			_ = w.WriteMsg(a)
		}),
	}
	started := make(chan struct{})
	srv.NotifyStartedFunc = sync.OnceFunc(func() { close(started) })
	go func() {
		defer srv.NotifyStartedFunc()
		_ = srv.ActivateAndServe()
	}()
	<-started
	defer srv.Shutdown()

	b.mu.Lock()
	b.reach = api.Reach{Block: prefixes("130.92.0.0/16")}
	b.mu.Unlock()
	d := newDNSForwarder(t.Context(), b, port)
	d.serverAddrs = func() []string { return []string{upAddr} }
	if err := d.reopen(); err != nil {
		t.Fatal(err)
	}
	defer d.close()

	listenAddr := net.JoinHostPort(b.host.String(), strconv.Itoa(port))
	ans, _, err := (&dns.Client{Net: "udp"}).Exchange(new(dns.Msg).SetQuestion("hints.example.", dns.TypeHTTPS), listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	// Check Answer HTTPS keeps only 140.82.121.4 and drops IPv6 hint.
	httpsRR := ans.Answer[0].(*dns.HTTPS)
	var v4Hints, v6Hints int
	for _, kv := range httpsRR.Value {
		switch h := kv.(type) {
		case *dns.SVCBIPv4Hint:
			v4Hints++
			if len(h.Hint) != 1 || h.Hint[0].String() != "140.82.121.4" {
				t.Fatalf("unexpected HTTPS ipv4hint: %v", h.Hint)
			}
		case *dns.SVCBIPv6Hint:
			v6Hints++
		}
	}
	if v4Hints != 1 || v6Hints != 0 {
		t.Fatalf("expected 1 filtered ipv4hint and 0 ipv6hints, got v4=%d v6=%d", v4Hints, v6Hints)
	}
	// Check SVCB with only private/v6 hints has both hint params removed.
	svcbRR := ans.Answer[1].(*dns.SVCB)
	for _, kv := range svcbRR.Value {
		switch kv.(type) {
		case *dns.SVCBIPv4Hint, *dns.SVCBIPv6Hint:
			t.Fatalf("expected private/v6 hints removed from SVCB, got %v", svcbRR.Value)
		}
	}
	// Check Authority (Ns) keeps only public IPv4.
	if len(ans.Ns) != 1 || ans.Ns[0].(*dns.A).A.String() != "140.82.121.9" {
		t.Fatalf("unexpected filtered Ns section: %v", ans.Ns)
	}
	// Check Extra HTTPS hint filtered.
	extraRR := ans.Extra[0].(*dns.HTTPS)
	for _, kv := range extraRR.Value {
		if h, ok := kv.(*dns.SVCBIPv4Hint); ok {
			if len(h.Hint) != 1 || h.Hint[0].String() != "140.82.121.5" {
				t.Fatalf("unexpected Extra HTTPS ipv4hint: %v", h.Hint)
			}
		}
	}

	// Over 200 networks -> fail closed (hide all IPs including public ones).
	var tooMany []netip.Prefix
	for i := range 201 {
		tooMany = append(tooMany, netip.MustParsePrefix(fmt.Sprintf("198.51.0.%d/32", i)))
	}
	b.mu.Lock()
	b.reach = api.Reach{Allow: tooMany}
	b.mu.Unlock()
	ans, _, err = (&dns.Client{Net: "udp"}).Exchange(new(dns.Msg).SetQuestion("hints.example.", dns.TypeHTTPS), listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Ns) != 0 {
		t.Fatalf("expected all Ns IPs hidden when >200 networks, got %v", ans.Ns)
	}
}

func TestDNSForwarderRateAndTCPLimits(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	srv := startFakeDNS(t, map[string][]string{"ok.example.": {"A 140.82.121.4"}})

	d := newDNSForwarder(t.Context(), b, port)
	d.serverAddrs = func() []string { return []string{srv} }
	d.udpRate = 0.5
	d.udpBurst = 2
	d.maxTCPConns = 3
	d.maxGuestTCPConns = 2
	d.maxTCPQueries = 2
	d.tcpIdleTimeout = 150 * time.Millisecond
	if err := d.reopen(); err != nil {
		t.Fatal(err)
	}
	defer d.close()

	listenAddr := net.JoinHostPort(b.host.String(), strconv.Itoa(port))

	// First 2 UDP queries pass burst; 3rd is dropped.
	for i := range 2 {
		if got := queryA(t, "udp", listenAddr, "ok.example."); got != "140.82.121.4" {
			t.Fatalf("UDP query %d failed: %q", i+1, got)
		}
	}
	if _, _, err := (&dns.Client{Net: "udp", Timeout: 150 * time.Millisecond}).Exchange(new(dns.Msg).SetQuestion("ok.example.", dns.TypeA), listenAddr); err == nil {
		t.Fatal("expected 3rd UDP query to be rate-limited")
	}

	// TCP MaxTCPQueries closes connection after 2 queries.
	conn, err := net.Dial("tcp4", listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	dconn := &dns.Conn{Conn: conn}
	for i := range 2 {
		if err := dconn.WriteMsg(new(dns.Msg).SetQuestion("ok.example.", dns.TypeA)); err != nil {
			t.Fatalf("write query %d: %v", i+1, err)
		}
		if _, err := dconn.ReadMsg(); err != nil {
			t.Fatalf("read query %d: %v", i+1, err)
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if err := dconn.WriteMsg(new(dns.Msg).SetQuestion("ok.example.", dns.TypeA)); err == nil {
		if _, err := dconn.ReadMsg(); err == nil {
			t.Fatal("expected TCP connection closed after MaxTCPQueries")
		}
	}

	// Per-guest TCP semaphore allows 2 concurrent idle connections and rejects 3rd.
	c1, err := net.Dial("tcp4", listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := net.Dial("tcp4", listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	// Give the server accept loop a moment to register c1 and c2.
	waitFor(t, "two TCP connections tracked", func() bool {
		ll := d.tcp.Listener.(*limitedTCPListener)
		ll.mu.Lock()
		defer ll.mu.Unlock()
		return ll.total == 2
	})
	c3, err := net.Dial("tcp4", listenAddr)
	if err == nil {
		defer c3.Close()
		_ = c3.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 1)
		if n, rerr := c3.Read(buf); rerr == nil || n > 0 {
			t.Fatalf("expected 3rd concurrent TCP conn closed, got n=%d err=%v", n, rerr)
		}
	}

	// IdleTimeout closes c1 without sending queries.
	_ = c1.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := c1.Read(buf); err == nil {
		t.Fatal("expected idle TCP connection to close after IdleTimeout")
	}
}

func TestDHCPValidationAndOptions(t *testing.T) {
	// Empty DNS omits optionDNS (never emits length 0); invalid MTU omits optionMTU.
	l := testLease
	l.dns = nil
	l.mtu = 67
	a, _ := l.answer(question(l.mac, dhcpDiscover))
	o := optionsOf(t, a)
	if _, ok := o[optionDNS]; ok {
		t.Errorf("expected optionDNS omitted when empty, got %v", o[optionDNS])
	}
	if _, ok := o[optionMTU]; ok {
		t.Errorf("expected optionMTU omitted when <68, got %v", o[optionMTU])
	}

	// IPv6 DNS entries are skipped; only IPv4 bytes emitted.
	l.dns = []netip.Addr{netip.MustParseAddr("2606:4700::1111"), netip.MustParseAddr("1.1.1.1")}
	l.mtu = 68
	a, _ = l.answer(question(l.mac, dhcpDiscover))
	o = optionsOf(t, a)
	if !bytes.Equal(o[optionDNS], []byte{1, 1, 1, 1}) {
		t.Errorf("unexpected optionDNS: %v", o[optionDNS])
	}
	if len(o[optionMTU]) != 2 {
		t.Errorf("expected valid optionMTU for 68, got %v", o[optionMTU])
	}

	// Malformed optionRequested length is dropped rather than broadcast NAKed.
	if got, _ := testLease.answer(question(testLease.mac, dhcpRequest, optionRequested, 2, 10, 213)); got != nil {
		t.Errorf("expected malformed optionRequested dropped, got %x", got)
	}

	// Invalid lease addresses or MAC length are dropped safely.
	bad := testLease
	bad.address = netip.MustParsePrefix("fd00::1/64")
	if got, _ := bad.answer(question(bad.mac, dhcpDiscover)); got != nil {
		t.Error("expected IPv6 lease dropped")
	}
	bad = testLease
	bad.mac = net.HardwareAddr{1, 2, 3}
	if got, _ := bad.answer(question(testLease.mac, dhcpDiscover)); got != nil {
		t.Error("expected short MAC dropped")
	}
}

func TestBaseNameValidation(t *testing.T) {
	for _, good := range []string{"linux-x64@one.vhdx", "linux-x64@sha256-deadbeef.vhdx", "img@1"} {
		if !validBaseName(good) {
			t.Errorf("expected valid base name %q", good)
		}
	}
	for _, bad := range []string{"", ".", "..", "../secret.vhdx", "a/b.vhdx", `a\b.vhdx`, `C:\evil.vhdx`, "foo..bar.vhdx", "img.vhdx:stream", "img.vhdx.", " img.vhdx"} {
		if validBaseName(bad) {
			t.Errorf("expected invalid base name %q", bad)
		}
	}

	b, m := testBackend(t)
	dir := b.path("vms", "evil")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vm.json"), []byte(`{"address":"127.77.0.25","base":"../secret.vhdx","vm_id":"`+testGUID1+`","owner":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)
	if err := b.recordError("evil"); err == nil || !strings.Contains(err.Error(), "invalid base image name") {
		t.Fatalf("expected invalid base error in b.broken, got %v", err)
	}
	if r, ok := b.record("evil"); !ok || r.Address != netip.MustParseAddr("127.77.0.25") {
		t.Fatalf("expected address still reserved for broken base record, got %+v (ok=%v)", r, ok)
	}
}

func TestStaleSubnetVMReportedStoppedAndLockedDown(t *testing.T) {
	b, m := testBackend(t)
	const id = "old-sub"
	writeRecord(t, b, id, record{Address: netip.MustParseAddr("10.213.0.10"), VMID: testGUID1, Owner: "tok-old", LocalDNS: true})
	b = openBackend(t, b.Options, m)

	// Stale-subnet record is NOT marked broken so Destroy can clean it up.
	if err := b.recordError(id); err != nil {
		t.Fatalf("stale-subnet VM should not be marked broken: %v", err)
	}
	dir := b.path("vms", id)
	disk := filepath.Join(dir, "disk.vhdx")
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID: testGUID1, Name: prefix + id, State: 2, Path: dir, Disks: []string{disk}, Notes: ownerNote(id, "tok-old"),
		}},
	}))
	states, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].ID != id || states[0].Running {
		t.Fatalf("expected stale-subnet VM reported stopped, got %+v", states)
	}
	if _, err := b.Dial(t.Context(), id, 22); err == nil || !strings.Contains(err.Error(), "different subnet") {
		t.Fatalf("expected Dial to reject stale-subnet VM, got %v", err)
	}

	// Configure locks down the stale-subnet VM once with fail-closed ACLs.
	if err := b.Configure(t.Context(), api.Reach{Allow: prefixes("10.20.0.0/16")}); err != nil {
		t.Fatal(err)
	}
	if got := m.requests(t, "protect"); len(got) != 1 {
		t.Fatalf("expected 1 fail-closed protect for stale-subnet VM, got %d", len(got))
	} else {
		var p protectRequest
		if err := json.Unmarshal(got[0], &p); err != nil {
			t.Fatal(err)
		}
		if len(p.Rules) != 6 {
			t.Fatalf("expected 6 fail-closed rules for stale-subnet VM, got %d", len(p.Rules))
		}
	}
	if err := b.Configure(t.Context(), api.Reach{Allow: prefixes("10.20.0.0/16")}); err != nil {
		t.Fatal(err)
	}
	if got := m.requests(t, "protect"); len(got) != 1 {
		t.Fatalf("expected no duplicate protect for already locked stale-subnet VM, got %d", len(got))
	}

	// Destroy removes it cleanly and clears staleClosed.
	m.answer(t, "destroy", `{"status":"removed"}`)
	if err := b.Destroy(t.Context(), id); err != nil {
		t.Fatalf("Destroy stale-subnet VM failed: %v", err)
	}
	b.mu.Lock()
	_, stillTracked := b.staleClosed[id]
	b.mu.Unlock()
	if stillTracked {
		t.Error("expected staleClosed entry cleared on Destroy")
	}

	// Verify network, host, and broadcast addresses are rejected.
	b2, _ := testBackend(t, func(o *Options) { o.Network.Subnet = "127.77.0.0/29" })
	for _, bad := range []string{"127.77.0.0", "127.77.0.1", "127.77.0.7", "127.77.1.2"} {
		if b2.subnetContainsGuest(netip.MustParseAddr(bad)) {
			t.Errorf("expected %s rejected as guest address in %s", bad, b2.subnet)
		}
	}
	for _, good := range []string{"127.77.0.2", "127.77.0.6"} {
		if !b2.subnetContainsGuest(netip.MustParseAddr(good)) {
			t.Errorf("expected %s accepted as guest address in %s", good, b2.subnet)
		}
	}
}

func TestBuildRejectsSavedState(t *testing.T) {
	b, m := testBackend(t)
	const id = "build-saved"
	writeRecord(t, b, id, record{Address: netip.MustParseAddr("127.77.0.12"), VMID: testGUID1, Owner: "tok-b", Build: true})
	dir := b.path("vms", id)
	disk := filepath.Join(dir, "disk.vhdx")
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID: testGUID1, Name: prefix + id, State: 6, Path: dir, Disks: []string{disk}, Notes: ownerNote(id, "tok-b"),
		}},
	}))

	power, err := b.vmPowerStates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if power[id] != powerSaved {
		t.Fatalf("expected powerSaved for EnabledState=6, got %v", power[id])
	}
	// List still reports Saved as Running: false (memory released).
	list, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Running {
		t.Fatalf("expected List Running=false for Saved VM, got %+v", list)
	}
	// Build poweredOff must treat Saved as an error rather than clean shutdown.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = b.poweredOff(ctx, id)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "saved") {
		t.Fatalf("expected poweredOff to reject Saved state, got %v", err)
	}
}

func TestProtectScriptOrderAndHostMAC(t *testing.T) {
	// verify normal slot validates new rules before removing old rules.
	normalStart := strings.Index(script, "if ((-not $hasHigh) -and ($maxUsed -lt 64))")
	guardStart := strings.Index(script, "# Capacity or high-weight rule path:")
	if normalStart < 0 || guardStart <= normalStart {
		t.Fatalf("could not locate Set-PortRule normal slot block")
	}
	normalBlock := script[normalStart:guardStart]
	addIdx := strings.Index(normalBlock, "InvokeMethod('AddFeatureSettings'")
	verifyIdx := strings.Index(normalBlock, "keeping previous rules")
	removeIdx := strings.Index(normalBlock, "Remove-PortRuleWithRetry $service $port $old")
	if addIdx < 0 || verifyIdx <= addIdx || removeIdx <= verifyIdx {
		t.Fatalf("Set-PortRule normal slot order wrong: add=%d verify=%d remove=%d", addIdx, verifyIdx, removeIdx)
	}

	// protect sends hostMac and re-protects when the host switch adapter MAC changes.
	b, m := testBackend(t)
	const id = "vm-1"
	writeRecord(t, b, id, record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok", LocalDNS: true, Base: "linux-x64@one.vhdx"})
	const staleID = "stale-1"
	writeRecord(t, b, staleID, record{Address: netip.MustParseAddr("10.213.0.10"), VMID: testGUID2, Owner: "tok-s", LocalDNS: true, Base: "linux-x64@one.vhdx"})

	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	reqs := m.requests(t, "protect")
	if len(reqs) != 2 {
		t.Fatalf("expected 2 initial protect calls (normal + stale), got %d", len(reqs))
	}
	for _, raw := range reqs {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.HostMAC != "00-15-5D-01-02-03" {
			t.Fatalf("protect %s HostMAC = %q, want 00-15-5D-01-02-03", pr.Name, pr.HostMAC)
		}
	}

	// Same host MAC does not churn.
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	if got := len(m.requests(t, "protect")); got != 2 {
		t.Fatalf("expected no duplicate protect calls, got %d", got)
	}

	// Rotating the virtual switch adapter MAC re-protects both normal and stale-subnet VMs.
	rotated := inner
	rotated.MAC = net.HardwareAddr{0, 0x15, 0x5d, 4, 5, 6}
	m.setAdapters(lan, rotated)
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	reqs = m.requests(t, "protect")
	if len(reqs) != 4 {
		t.Fatalf("expected re-protect for both VMs after host MAC change, got %d total", len(reqs))
	}
	for _, raw := range reqs[2:] {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.HostMAC != "00-15-5D-04-05-06" {
			t.Fatalf("re-protect %s HostMAC = %q, want 00-15-5D-04-05-06", pr.Name, pr.HostMAC)
		}
	}

	// Missing/invalid host MAC fails closed without caching enforced*.
	b2, m2 := testBackend(t)
	writeRecord(t, b2, "vm-2", record{Address: netip.MustParseAddr("127.77.0.12"), VMID: testGUID1, Owner: "tok-2", LocalDNS: true, Base: "linux-x64@one.vhdx"})
	badMAC := inner
	badMAC.MAC = nil
	m2.setAdapters(lan, badMAC)
	if err := b2.Configure(t.Context(), api.Reach{}); err == nil || !strings.Contains(err.Error(), "host MAC") {
		t.Fatalf("expected error for missing host MAC, got %v", err)
	}
	if len(m2.requests(t, "protect")) != 0 {
		t.Fatalf("protect should not be called without valid host MAC")
	}
	b2.mu.Lock()
	cached := b2.enforcedLocal != nil
	b2.mu.Unlock()
	if cached {
		t.Fatal("enforcedLocal must not be cached when host MAC is invalid")
	}
}

func TestStaleClosedTracksHostMACWithoutEnforcedCache(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "healthy-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-h", LocalDNS: true, Base: "linux-x64@one.vhdx"})
	writeRecord(t, b, "stale-1", record{Address: netip.MustParseAddr("10.213.0.10"), VMID: testGUID2, Owner: "tok-s", LocalDNS: true, Base: "linux-x64@one.vhdx"})

	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatalf("initial Configure failed: %v", err)
	}
	b.mu.Lock()
	// Simulate enforcedLocal/enforcedDirect/protected* being nil (e.g. healthy protect failed
	// or was invalidated) while stale-1 was already closed with the initial host MAC.
	b.enforcedLocal = nil
	b.enforcedDirect = nil
	b.protectedLocal = nil
	b.protectedDirect = nil
	staleMAC := b.staleClosed["stale-1"]
	b.mu.Unlock()
	if staleMAC != "00-15-5D-01-02-03" {
		t.Fatalf("staleClosed[stale-1] = %q, want 00-15-5D-01-02-03", staleMAC)
	}

	// Same host MAC must not churn stale-1 even when enforced* are nil.
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatalf("Configure with same MAC failed: %v", err)
	}
	staleCount := func() []string {
		var macs []string
		for _, raw := range m.requests(t, "protect") {
			var pr protectRequest
			if err := json.Unmarshal(raw, &pr); err != nil {
				t.Fatal(err)
			}
			if pr.Name == "runherd-stale-1" {
				macs = append(macs, pr.HostMAC)
			}
		}
		return macs
	}
	if got := staleCount(); !slices.Equal(got, []string{"00-15-5D-01-02-03"}) {
		t.Fatalf("stale-1 protect HostMACs with unchanged MAC = %v, want [00-15-5D-01-02-03]", got)
	}

	// Rotating the host MAC must re-protect stale-1 even though enforced* are nil.
	b.mu.Lock()
	b.enforcedLocal = nil
	b.enforcedDirect = nil
	b.protectedLocal = nil
	b.protectedDirect = nil
	b.mu.Unlock()
	rotated := inner
	rotated.MAC = net.HardwareAddr{0, 0x15, 0x5d, 7, 8, 9}
	m.setAdapters(lan, rotated)

	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatalf("Configure after MAC rotation failed: %v", err)
	}
	if got := staleCount(); !slices.Equal(got, []string{"00-15-5D-01-02-03", "00-15-5D-07-08-09"}) {
		t.Fatalf("stale-1 protect HostMACs = %v, want [00-15-5D-01-02-03 00-15-5D-07-08-09]", got)
	}

	// Invalid host MAC must fail closed even when stale-1 was previously closed.
	badMAC := inner
	badMAC.MAC = nil
	m.setAdapters(lan, badMAC)
	if err := b.Configure(t.Context(), api.Reach{}); err == nil || !strings.Contains(err.Error(), "host MAC") {
		t.Fatalf("expected host MAC error with invalid MAC, got %v", err)
	}
}

func TestBrokenRecordNoChurnAndTracksMACRotation(t *testing.T) {
	b, m := testBackend(t)
	brokenDir := b.path("vms", "broken-1")
	if err := os.Mkdir(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "vm.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)
	writeRecord(t, b, "healthy-local", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-l", LocalDNS: true, Base: "linux-x64@one.vhdx"})
	writeRecord(t, b, "healthy-direct", record{Address: netip.MustParseAddr("127.77.0.11"), VMID: testGUID2, Owner: "tok-d", LocalDNS: false, Base: "linux-x64@one.vhdx"})
	writeRecord(t, b, "stale-1", record{Address: netip.MustParseAddr("10.213.0.10"), VMID: "33333333-3333-3333-3333-333333333333", Owner: "tok-s", LocalDNS: true, Base: "linux-x64@one.vhdx"})

	reach1 := api.Reach{Block: prefixes("130.92.0.0/16")}
	// First Configure protects healthy + stale, keeps enforced* nil, and returns error naming broken-1.
	if err := b.Configure(t.Context(), reach1); err == nil || !strings.Contains(err.Error(), "broken-1") {
		t.Fatalf("Configure #1 = %v, want error naming broken-1", err)
	}
	if got := len(m.requests(t, "protect")); got != 3 {
		t.Fatalf("Configure #1 protect count = %d, want 3", got)
	}
	b.mu.Lock()
	if b.enforcedLocal != nil || b.enforcedDirect != nil {
		b.mu.Unlock()
		t.Fatal("enforcedLocal/Direct must stay nil while broken-1 exists")
	}
	b.mu.Unlock()

	// Repeating Configure with same reach & host MAC must keep failing without re-protecting healthy or stale VMs.
	if err := b.Configure(t.Context(), reach1); err == nil || !strings.Contains(err.Error(), "broken-1") {
		t.Fatalf("Configure #2 = %v, want error naming broken-1", err)
	}
	if got := len(m.requests(t, "protect")); got != 3 {
		t.Fatalf("Configure #2 churned protect calls: got %d total, want 3", got)
	}

	// Rotating the host MAC while broken-1 still exists must re-protect healthy local, healthy direct, and stale-1.
	rotated := inner
	rotated.MAC = net.HardwareAddr{0, 0x15, 0x5d, 9, 8, 7}
	m.setAdapters(lan, rotated)
	if err := b.Configure(t.Context(), reach1); err == nil || !strings.Contains(err.Error(), "broken-1") {
		t.Fatalf("Configure #3 (MAC rotation) = %v, want error naming broken-1", err)
	}
	reqs := m.requests(t, "protect")
	if len(reqs) != 6 {
		t.Fatalf("Configure #3 protect count = %d total, want 6", len(reqs))
	}
	seenRotated := map[string]bool{}
	for _, raw := range reqs[3:] {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.HostMAC != "00-15-5D-09-08-07" {
			t.Fatalf("rotated protect %s HostMAC = %q, want 00-15-5D-09-08-07", pr.Name, pr.HostMAC)
		}
		seenRotated[pr.Name] = true
	}
	if !seenRotated["runherd-healthy-local"] || !seenRotated["runherd-healthy-direct"] || !seenRotated["runherd-stale-1"] {
		t.Fatalf("missing VM on MAC rotation: %v", seenRotated)
	}

	// Repeating Configure after rotation must not churn.
	if err := b.Configure(t.Context(), reach1); err == nil || !strings.Contains(err.Error(), "broken-1") {
		t.Fatalf("Configure #4 = %v, want error naming broken-1", err)
	}
	if got := len(m.requests(t, "protect")); got != 6 {
		t.Fatalf("Configure #4 churned protect calls: got %d total, want 6", got)
	}

	// Changing reach re-protects only healthy VMs (stale-1 already has the new host MAC).
	reach2 := api.Reach{Block: prefixes("198.51.100.0/24")}
	if err := b.Configure(t.Context(), reach2); err == nil || !strings.Contains(err.Error(), "broken-1") {
		t.Fatalf("Configure #5 = %v, want error naming broken-1", err)
	}
	reqs = m.requests(t, "protect")
	if len(reqs) != 8 {
		t.Fatalf("Configure #5 protect count = %d total, want 8", len(reqs))
	}
	for _, raw := range reqs[6:] {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.Name == "runherd-stale-1" {
			t.Fatalf("stale-1 unexpectedly re-protected on reach-only change")
		}
	}
}

func TestDialRejectsBrokenRecord(t *testing.T) {
	b, m := testBackend(t)
	const id = "broken-dial"
	dir := b.path("vms", id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(dir, "vm.json")
	if err := os.WriteFile(recordPath, []byte(`{"address":"127.77.0.20","vm_id":"not-a-guid","owner":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)
	guest, err := net.Listen("tcp4", "127.77.0.20:0")
	if err != nil {
		t.Skip(err)
	}
	defer guest.Close()
	port := guest.Addr().(*net.TCPAddr).Port

	if _, err := b.Dial(t.Context(), id, port); err == nil || !strings.Contains(err.Error(), "invalid VM GUID") {
		t.Fatalf("Dial() on broken record = %v, want invalid VM GUID error", err)
	}

	// Once vm.json is repaired, Dial recovers automatically.
	if err := os.WriteFile(recordPath, []byte(`{"address":"127.77.0.20","vm_id":"`+testGUID1+`","owner":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := b.Dial(t.Context(), id, port)
	if err != nil {
		t.Fatalf("Dial() after record repair failed: %v", err)
	}
	_ = c.Close()
}

type closerMachine struct {
	*machineForTest
	mu     sync.Mutex
	closes int
}

func (c *closerMachine) Close() error {
	c.mu.Lock()
	c.closes++
	c.mu.Unlock()
	return nil
}

func TestBackendCloseIdempotent(t *testing.T) {
	b, m := testBackend(t)
	cm := &closerMachine{machineForTest: m}
	b.sys = cm
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	cm.mu.Lock()
	closes := cm.closes
	cm.mu.Unlock()
	if closes != 2 {
		t.Fatalf("expected sys.Close forwarded, got %d", closes)
	}
}

func TestPortRulePartialAddRollbackModel(t *testing.T) {
	type simRule struct {
		key    string
		weight int
		action int
	}
	getNew := func(after []simRule, oldKeys map[string]bool, minW, maxW int) []simRule {
		var out []simRule
		for _, r := range after {
			if r.weight < minW || r.weight > maxW {
				continue
			}
			if r.key != "" && oldKeys[r.key] {
				continue
			}
			out = append(out, r)
		}
		return out
	}
	apply := func(old []simRule, newCount int, addedByHost []simRule, addErr, rollbackErr error) ([]simRule, error) {
		oldKeys := map[string]bool{}
		maxUsed := 0
		for _, r := range old {
			if r.key != "" {
				oldKeys[r.key] = true
			}
			if slot := r.weight / 1000; slot > maxUsed {
				maxUsed = slot
			}
		}
		slot := maxUsed + 1
		maxW := slot*1000 + 999
		minW := maxW - newCount + 1
		state := append(slices.Clone(old), addedByHost...)
		remove := func(targets []simRule) error {
			if rollbackErr != nil {
				return rollbackErr
			}
			drop := map[string]bool{}
			for _, r := range targets {
				drop[r.key] = true
			}
			state = slices.DeleteFunc(state, func(r simRule) bool { return drop[r.key] })
			return nil
		}
		added := getNew(state, oldKeys, minW, maxW)
		if addErr != nil {
			if len(added) > 0 {
				if err := remove(added); err != nil {
					return state, fmt.Errorf("%w; rollback failed: %w", addErr, err)
				}
			}
			return state, addErr
		}
		if len(added) != newCount {
			if len(added) > 0 {
				if err := remove(added); err != nil {
					return state, fmt.Errorf("count mismatch %d != %d; rollback failed: %w", len(added), newCount, err)
				}
			}
			return state, fmt.Errorf("count mismatch %d != %d; keeping previous rules", len(added), newCount)
		}
		state = slices.DeleteFunc(state, func(r simRule) bool { return oldKeys[r.key] })
		return state, nil
	}

	old := []simRule{{key: "old-1", weight: 1999, action: 2}}
	partialAllow := []simRule{{key: "new-1", weight: 2999, action: 1}}

	// Count mismatch rolls back partial high-priority allow rule and leaves previous rule intact.
	after, err := apply(old, 3, partialAllow, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "keeping previous rules") {
		t.Fatalf("expected count mismatch error, got %v", err)
	}
	if !slices.Equal(after, old) {
		t.Fatalf("expected old rules preserved after partial-add rollback, got %+v", after)
	}

	// AddFeatureSettings throwing after partial apply also rolls back partial rule.
	after, err = apply(old, 3, partialAllow, errors.New("boom"), nil)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected add error, got %v", err)
	}
	if !slices.Equal(after, old) {
		t.Fatalf("expected old rules preserved after throwing partial add, got %+v", after)
	}

	// Rollback failure surfaces clearly rather than claiming previous rules are intact.
	after, err = apply(old, 3, partialAllow, nil, errors.New("remove denied"))
	if err == nil || !strings.Contains(err.Error(), "rollback failed") || strings.Contains(err.Error(), "keeping previous rules") {
		t.Fatalf("expected explicit rollback failure, got %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("expected failed rollback state returned unchanged for inspection, got %+v", after)
	}
}

func TestEnforcePeriodicDriftRefresh(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "local-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-l", LocalDNS: true, Base: "linux-x64@one.vhdx"})
	writeRecord(t, b, "direct-1", record{Address: netip.MustParseAddr("127.77.0.11"), VMID: testGUID2, Owner: "tok-d", LocalDNS: false, Base: "linux-x64@one.vhdx"})
	writeRecord(t, b, "stale-1", record{Address: netip.MustParseAddr("10.213.0.10"), VMID: "33333333-3333-3333-3333-333333333333", Owner: "tok-s", LocalDNS: true, Base: "linux-x64@one.vhdx"})

	reach := api.Reach{Block: prefixes("130.92.0.0/16")}
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatalf("initial Configure failed: %v", err)
	}
	if got := len(m.requests(t, "protect")); got != 3 {
		t.Fatalf("initial protect count = %d, want 3", got)
	}

	// Immediate repeat with identical state does not churn.
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatalf("repeat Configure failed: %v", err)
	}
	if got := len(m.requests(t, "protect")); got != 3 {
		t.Fatalf("repeat Configure churned protect calls: got %d, want 3", got)
	}

	// Aging the cache past enforceRefreshInterval re-applies protection to repair external drift.
	aged := time.Now().Add(-enforceRefreshInterval - time.Second)
	b.mu.Lock()
	b.protectedLocalAt = aged
	b.protectedDirectAt = aged
	b.staleClosedAt["stale-1"] = aged
	b.mu.Unlock()

	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatalf("drift-refresh Configure failed: %v", err)
	}
	reqs := m.requests(t, "protect")
	if len(reqs) != 6 {
		t.Fatalf("after refresh interval, protect count = %d, want 6", len(reqs))
	}
	refreshed := map[string]bool{}
	for _, raw := range reqs[3:] {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		refreshed[pr.Name] = true
	}
	for _, want := range []string{"runherd-local-1", "runherd-direct-1", "runherd-stale-1"} {
		if !refreshed[want] {
			t.Errorf("periodic drift refresh skipped %s (got %v)", want, refreshed)
		}
	}

	// Immediately repeating after refresh does not churn again.
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatalf("post-refresh Configure failed: %v", err)
	}
	if got := len(m.requests(t, "protect")); got != 6 {
		t.Fatalf("post-refresh Configure churned protect calls: got %d, want 6", got)
	}

	// A failed periodic refresh clears the timestamp so the next Configure retries immediately.
	b.mu.Lock()
	b.protectedLocalAt = aged
	b.mu.Unlock()
	m.answer(t, "protect", "!transient drift repair failure")
	if err := b.Configure(t.Context(), reach); err == nil || !strings.Contains(err.Error(), "transient drift repair failure") {
		t.Fatalf("expected failed refresh error, got %v", err)
	}
	m.answer(t, "protect", "{}")
	if err := b.Configure(t.Context(), reach); err != nil {
		t.Fatalf("retry after failed refresh failed: %v", err)
	}
	if got := len(m.requests(t, "protect")); got != 8 {
		t.Fatalf("expected failed refresh to retry local-1 once, got %d total calls (want 8)", got)
	}
}
