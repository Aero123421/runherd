package server

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
)

func TestCacheReachableRanksByTierModeSubnetAndLoad(t *testing.T) {
	t.Parallel()
	machines := []api.Machine{
		{ID: "ask", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.10:7444"}},
		{ID: "hdd-ded", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.11:7444"}, State: api.AgentState{Mode: "dedicated", Room: api.Resources{CPU: 8}}},
		{ID: "ssd-shared", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.12:7444"}, State: api.AgentState{Mode: "shared", Room: api.Resources{CPU: 8}}},
		{ID: "ssd-ded-remote", Online: true, Facts: api.Facts{PeerURL: "https://10.0.2.13:7444"}, State: api.AgentState{Mode: "dedicated", Room: api.Resources{CPU: 8}}},
		{ID: "ssd-ded-busy", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.14:7444"}, State: api.AgentState{Mode: "dedicated", Room: api.Resources{CPU: 8}, Building: api.Resources{CPU: 2}}, Used: api.Resources{CPU: 4}},
		{ID: "ssd-ded-idle", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.15:7444"}, State: api.AgentState{Mode: "dedicated", Room: api.Resources{CPU: 8}}, Used: api.Resources{CPU: 1}},
	}
	holders := []store.BlobHolder{
		{Agent: "hdd-ded", Tier: "hdd"},
		{Agent: "ssd-shared", Tier: "ssd"},
		{Agent: "ssd-ded-remote", Tier: "ssd"},
		{Agent: "ssd-ded-busy", Tier: "ssd"},
		{Agent: "ssd-ded-idle", Tier: "ssd"},
	}
	got, local, err := cacheReachable(machines, holders, "ask", "d")
	if err != nil || local {
		t.Fatalf("cacheReachable: local=%v err=%v", local, err)
	}
	wantOrder := []string{"ssd-ded-idle", "ssd-ded-busy", "ssd-ded-remote", "ssd-shared", "hdd-ded"}
	var gotOrder []string
	for _, s := range got {
		gotOrder = append(gotOrder, s.Agent)
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("order = %v, want %v (full=%+v)", gotOrder, wantOrder, got)
	}
	if !got[0].SameSubnet || got[0].Mode != "dedicated" || got[0].LoadPct != 12 {
		t.Errorf("idle source hints = %+v", got[0])
	}
	if got[1].LoadPct != 85 {
		t.Errorf("busy building source load = %d, want 85", got[1].LoadPct)
	}
	if got[2].SameSubnet {
		t.Errorf("remote source marked same_subnet: %+v", got[2])
	}
}

func TestSwarmTrackerBoundsAndLeechers(t *testing.T) {
	t.Parallel()
	var st swarmTracker
	now := time.Now()
	machines := []api.Machine{
		{ID: "a", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.1:7444"}, State: api.AgentState{Mode: "dedicated"}},
		{ID: "b", Online: true, Facts: api.Facts{PeerURL: "https://10.0.1.2:7444"}, State: api.AgentState{Mode: "dedicated"}},
		{ID: "c", Online: true, Facts: api.Facts{PeerURL: "https://10.0.2.3:7444"}, State: api.AgentState{Mode: "shared"}},
		{ID: "off", Online: false, Facts: api.Facts{PeerURL: "https://10.0.1.4:7444"}},
	}
	for _, id := range []string{"a", "b", "c", "off"} {
		st.record("d1", id, now)
	}
	got := st.leechers("d1", "ask", "https://10.0.1.9:7444", machines, map[string]bool{"b": true}, 4, now)
	if len(got) != 2 || got[0].Agent != "a" || !got[0].Partial || !got[0].SameSubnet || got[1].Agent != "c" || !got[1].Partial {
		t.Fatalf("leechers = %+v", got)
	}
	// Expired entries are dropped.
	if expired := st.leechers("d1", "ask", "", machines, nil, 4, now.Add(swarmTTL+time.Second)); len(expired) != 0 {
		t.Fatalf("expected expired leechers to be dropped, got %+v", expired)
	}
	// Digest cap holds.
	for i := range maxSwarmDigests + 50 {
		st.record(fmt.Sprintf("digest-%d", i), "a", now.Add(time.Duration(i)*time.Millisecond))
	}
	st.mu.Lock()
	n := len(st.digests)
	st.mu.Unlock()
	if n != maxSwarmDigests {
		t.Fatalf("swarmTracker digest count = %d, want capped at %d", n, maxSwarmDigests)
	}
}

func TestImagesRingNeighborsDeterministic(t *testing.T) {
	t.Parallel()
	var lacking []api.BlobSource
	for i := range 10 {
		lacking = append(lacking, api.BlobSource{
			Agent: fmt.Sprintf("m-%02d", i),
			URL:   fmt.Sprintf("https://10.0.1.%d:7444/peer/v1/blobs/d", i+1),
		})
	}
	got := imagesRingNeighbors(lacking, "m-02", "https://10.0.1.3:7444", 4)
	want := []string{"m-03", "m-04", "m-06", "m-00"}
	var gotIDs []string
	for _, s := range got {
		if !s.Partial {
			t.Errorf("ring neighbor %s not marked Partial", s.Agent)
		}
		gotIDs = append(gotIDs, s.Agent)
	}
	if !slices.Equal(gotIDs, want) {
		t.Fatalf("ring neighbors = %v, want %v", gotIDs, want)
	}
	// No duplicates for small pools.
	small := lacking[:2]
	gotSmall := imagesRingNeighbors(small, "m-00", "https://10.0.1.1:7444", 4)
	if len(gotSmall) != 1 || gotSmall[0].Agent != "m-01" {
		t.Fatalf("small ring neighbors = %+v", gotSmall)
	}
}
