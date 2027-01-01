package cache

import (
	"fmt"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestPeerStatsRanking(t *testing.T) {
	t.Parallel()
	var ps peerStats
	now := time.Now()

	sources := []api.BlobSource{
		{Agent: "hdd-ded", Tier: "hdd", Mode: "dedicated", SameSubnet: true, LoadPct: 0},
		{Agent: "ssd-shared", Tier: "ssd", Mode: "shared", SameSubnet: true, LoadPct: 0},
		{Agent: "ssd-sched", Tier: "ssd", Mode: "schedule", SameSubnet: false, LoadPct: 0},
		{Agent: "ssd-ded-remote", Tier: "ssd", Mode: "dedicated", SameSubnet: false, LoadPct: 10},
		{Agent: "ssd-ded-local-busy", Tier: "ssd", Mode: "dedicated", SameSubnet: true, LoadPct: 90},
		{Agent: "ssd-ded-local-idle", Tier: "ssd", Mode: "dedicated", SameSubnet: true, LoadPct: 5},
	}

	got := ps.rank(sources, 16<<20, nil, true, now)
	if got[0].Agent != "ssd-ded-local-idle" {
		t.Fatalf("top ranked peer = %s, want ssd-ded-local-idle", got[0].Agent)
	}
	idxOf := func(id string) int {
		for i, s := range got {
			if s.Agent == id {
				return i
			}
		}
		return -1
	}
	if idxOf("ssd-ded-local-idle") >= idxOf("ssd-shared") || idxOf("ssd-ded-local-idle") >= idxOf("hdd-ded") {
		t.Fatalf("expected idle dedicated SSD ahead of shared/HDD, got %+v", got)
	}
	if idxOf("ssd-ded-remote") >= idxOf("ssd-shared") || idxOf("ssd-ded-remote") >= idxOf("hdd-ded") {
		t.Fatalf("expected low-load remote dedicated SSD ahead of shared/HDD, got %+v", got)
	}

	// Passive remote load header shifts traffic away from previously best peer.
	ps.recordHeader("ssd-ded-local-idle", 500*time.Microsecond, "30/32", now)
	ps.recordHeader("ssd-ded-local-busy", 500*time.Microsecond, "0/32", now)
	ps.recordHeader("ssd-ded-remote", 2*time.Millisecond, "0/32", now)
	got = ps.rank(sources, 16<<20, nil, true, now)
	if got[0].Agent == "ssd-ded-local-idle" {
		t.Fatalf("expected high X-Runherd-Peer-Load to demote ssd-ded-local-idle, got %+v", got)
	}

	// Throttled throughput shifts away within 2 batches.
	var ps2 peerStats
	pair := []api.BlobSource{
		{Agent: "a", Tier: "ssd", Mode: "dedicated", SameSubnet: true},
		{Agent: "b", Tier: "ssd", Mode: "dedicated", SameSubnet: true},
	}
	for range 2 {
		ps2.recordThroughput("a", 4<<20, 2*time.Second, now) // 2 MiB/s
		ps2.recordThroughput("b", 4<<20, 20*time.Millisecond, now)
	}
	got2 := ps2.rank(pair, 16<<20, nil, true, now)
	if got2[0].Agent != "b" {
		t.Fatalf("expected faster peer b ahead of throttled a, got %+v", got2)
	}

	// Cooldown demotes failing peer until cleared by success or expiry.
	ps2.recordFailure("b", now)
	got2 = ps2.rank(pair, 16<<20, nil, true, now)
	if got2[0].Agent != "a" {
		t.Fatalf("expected cooled-down peer b behind a, got %+v", got2)
	}
	ps2.recordSuccess("b", now)
	got2 = ps2.rank(pair, 16<<20, nil, true, now)
	if got2[0].Agent != "b" {
		t.Fatalf("expected recovered peer b back on top, got %+v", got2)
	}

	// Bounded memory cap holds.
	var ps3 peerStats
	for i := range maxPeerTransports + 25 {
		ps3.recordHeader(fmt.Sprintf("peer-%d", i), time.Millisecond, "1/32", now.Add(time.Duration(i)*time.Millisecond))
	}
	ps3.mu.Lock()
	n := len(ps3.peers)
	ps3.mu.Unlock()
	if n != maxPeerTransports {
		t.Fatalf("peerStats size = %d, want capped at %d", n, maxPeerTransports)
	}
}

func TestParsePeerLoad(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in     string
		active int
		max    int
		ok     bool
	}{
		{"0/32", 0, 32, true},
		{" 7/32 ", 7, 32, true},
		{"", 0, 0, false},
		{"-1/32", 0, 0, false},
		{"3/0", 0, 0, false},
		{"bad", 0, 0, false},
	} {
		a, m, ok := parsePeerLoad(tc.in)
		if a != tc.active || m != tc.max || ok != tc.ok {
			t.Errorf("parsePeerLoad(%q) = (%d, %d, %v), want (%d, %d, %v)", tc.in, a, m, ok, tc.active, tc.max, tc.ok)
		}
	}
}
