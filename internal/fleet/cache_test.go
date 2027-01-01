package fleet

import (
	"fmt"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestCacheHints(t *testing.T) {
	p := newPool(t, Config{})
	p.add("a", 16, 64)
	p.add("b", 16, 64)
	p.step(0)
	launch := func(l Launch) string {
		t.Helper()
		i, err := p.Launch(t.Context(), l)
		if err != nil {
			t.Fatal(err)
		}
		return i.ID
	}
	ss1 := Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss1"}
	ss1B := Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss1", Prefer: []string{"b"}}
	gh := launch(ss1B)
	empty := launch(Launch{Purpose: api.PurposeGitHub, Size: "small", Prefer: []string{"b"}})
	gl := launch(Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g", ScaleSetID: "ss-gl", Prefer: []string{"b"}})
	for _, bad := range [][2]string{{gh, "a"}, {gh, "missing"}, {gh, ""}, {empty, "b"}, {gl, "b"}, {"ins-missing", "b"}, {"", "b"}} {
		p.NoteCache(bad[0], bad[1])
	}
	p.mu.Lock()
	invalid := len(p.cacheHints.bySet)
	p.mu.Unlock()
	if invalid != 0 {
		t.Fatalf("recorded %d invalid hints, want 0", invalid)
	}
	p.NoteCache(gh, "b")
	for _, id := range []string{gh, empty, gl} {
		p.end(id)
	}
	p.step(0)
	for _, tc := range []struct {
		l    Launch
		want string
	}{
		{ss1, "b"},
		{Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss2"}, "a"},
		{Launch{Purpose: api.PurposeGitHub, Size: "small"}, "a"},
		{Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g"}, "a"},
	} {
		id := launch(tc.l)
		if got := p.on(id); got != tc.want {
			t.Errorf("%s/%s on %q, want %q", tc.l.Purpose, tc.l.ScaleSetID, got, tc.want)
		}
		p.end(id)
		p.step(0)
	}
	// Refresh extends TTL; expiry prunes the entry and falls back to a.
	holder := launch(ss1B)
	p.step(cacheHintTTL - time.Minute)
	p.NoteCache(holder, "b")
	p.end(holder)
	p.step(cacheHintTTL - time.Minute)
	id := launch(ss1)
	if p.on(id) != "b" {
		t.Errorf("refreshed hint on %q, want b", p.on(id))
	}
	p.end(id)
	p.step(time.Minute)
	id = launch(ss1)
	if p.on(id) != "a" {
		t.Errorf("expired hint on %q, want a", p.on(id))
	}
	p.end(id)
	p.mu.Lock()
	_, still := p.cacheHints.bySet["ss1"]
	p.cacheHints.record(p.clock, "ss1", "b")
	p.mu.Unlock()
	if still {
		t.Error("expired hint was not pruned")
	}
	// Tick placement uses hint; unavailable hinted machine falls back to a.
	p.Pause(t.Context(), &api.Pause{Reason: "hold"})
	queued := launch(ss1)
	p.Pause(t.Context(), nil)
	p.Tick(t.Context())
	if p.on(queued) != "b" {
		t.Errorf("tick-placed ss1 VM on %q, want b", p.on(queued))
	}
	p.end(queued)
	p.state["b"].Accepting = false
	p.step(0)
	if p.on(launch(ss1)) != "a" {
		t.Error("unavailable hinted machine did not fall back to a")
	}
}

func TestCacheHintsWarmBoundedAndPreferIsolated(t *testing.T) {
	var h cacheHints
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range maxCacheHintAgents + 2 {
		h.record(base.Add(time.Duration(i)*time.Second), "ss1", fmt.Sprintf("m%d", i))
	}
	if got := h.lookup(base, "ss1"); len(got) != maxCacheHintAgents || got[0] != fmt.Sprintf("m%d", maxCacheHintAgents+1) {
		t.Fatalf("per-set lookup = %v, want %d newest-first", got, maxCacheHintAgents)
	}
	for i := range maxCacheHintSets + 5 {
		h.record(base.Add(time.Duration(i+10)*time.Second), fmt.Sprintf("set-%d", i), "m0")
	}
	if _, ok := h.bySet["ss1"]; len(h.bySet) != maxCacheHintSets || ok {
		t.Fatalf("tracked %d sets (ss1 present=%v), want %d without oldest ss1", len(h.bySet), ok, maxCacheHintSets)
	}
	if _, ok := h.bySet[fmt.Sprintf("set-%d", maxCacheHintSets+4)]; !ok {
		t.Error("newest set was evicted")
	}
	// Warm VMs ignore hints; explicit Launch.Prefer stays scoped to one VM.
	p := newPool(t, Config{Warm: map[string]config.Warm{"large": {Count: 1}}})
	p.add("a", 16, 64)
	p.add("b", 16, 64)
	p.mu.Lock()
	p.cacheHints.record(p.clock, "ss1", "b")
	p.mu.Unlock()
	p.step(0)
	for _, i := range p.Instances(nil) {
		if i.Purpose == api.PurposeWarm && i.AgentID != "a" {
			t.Errorf("warm VM on %q, want a", i.AgentID)
		}
	}
	q := newPool(t, Config{})
	q.add("a", 16, 64)
	q.add("b", 16, 64)
	q.step(0)
	launch := func(l Launch) string { i, _ := q.Launch(t.Context(), l); return i.ID }
	hA := launch(Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss1", Prefer: []string{"a"}})
	hB := launch(Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss3", Prefer: []string{"b"}})
	q.Pause(t.Context(), &api.Pause{Reason: "hold"})
	other := launch(Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss2"})
	q.mu.Lock()
	q.paused = nil
	q.cacheHints.record(q.clock, "ss1", "a")
	q.mu.Unlock()
	target := launch(Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss1", Prefer: []string{"b"}})
	if q.on(other) != "a" || q.on(target) != "b" {
		t.Errorf("got other=%q target=%q, want a and b", q.on(other), q.on(target))
	}
	for _, id := range []string{hA, hB, other, target} {
		q.end(id)
	}
	q.step(0)
	if id := launch(Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss1"}); q.on(id) != "a" {
		t.Errorf("follow-up ss1 VM on %q, want a", q.on(id))
	}
}

func TestCacheHintPeers(t *testing.T) {
	p := newPool(t, Config{})
	p.clock = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.mu.Lock()
	p.cacheHints.record(p.clock, "ss1", "shared-a")
	p.cacheHints.record(p.clock, "ss1", "ded-a")
	p.cacheHints.record(p.clock, "ss2", "ded-b")
	p.mu.Unlock()

	peers := p.CacheHintPeers([]string{"shared-a"})
	if !peers["ded-a"] || peers["ded-b"] || peers["shared-a"] {
		t.Fatalf("CacheHintPeers = %v, want only ded-a", peers)
	}
	if len(p.CacheHintPeers(nil)) != 0 {
		t.Fatal("expected empty peers for nil holders")
	}

	p.clock = p.clock.Add(cacheHintTTL + time.Second)
	if len(p.CacheHintPeers([]string{"shared-a"})) != 0 {
		t.Fatal("expected expired hints to be ignored")
	}
}
