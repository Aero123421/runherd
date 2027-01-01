package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/cache"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/store"
)

func (m *cacheMachine) setMode(mode string, tiers ...api.TierState) {
	m.state.State.Mode = mode
	m.state.State.Tiers = tiers
	m.sync()
}

func saveEntryOn(t *testing.T, s *cacheServer, m *cacheMachine, key string, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	ctx := t.Context()
	u := &store.CacheUpload{
		ID:       "upl-" + key,
		Agent:    m.id,
		Instance: "ins-" + m.id,
		RepoID:   "repo-1",
		Until:    time.Now().Add(time.Hour),
		Entry: api.CacheEntry{
			Kind:    api.CacheActions,
			Repo:    "my-org/app",
			Scope:   "refs/heads/main",
			Key:     key,
			Version: "v1",
		},
	}
	if err := s.db.ReserveCache(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.CommitCache(ctx, u.ID, u.Instance, m.id, digest, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutInventory(ctx, m.id, api.InventoryRequest{
		Blobs: []api.BlobState{{Digest: digest, Size: int64(len(data)), Tier: "ssd"}},
	}); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestReplicaPlanEligibilityLimitsAndSources(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		tierOK := api.TierState{Kind: "ssd", Path: "/cache", Capacity: 100 << 20, Used: 10 << 20}
		tierFull := api.TierState{Kind: "ssd", Path: "/cache", Capacity: 100 << 20, Used: 85 << 20}

		shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
		shared.setMode("shared", tierOK)
		shared2 := s.cacheMachine("shared-2", "https://10.0.2.10:7444")
		shared2.setMode("shared", tierOK)

		dedOK := s.cacheMachine("ded-ok", "https://10.0.1.20:7444")
		dedOK.setMode("dedicated", tierOK)

		dedFull := s.cacheMachine("ded-full", "https://10.0.1.21:7444")
		dedFull.setMode("dedicated", tierFull)

		dedBuilding := s.cacheMachine("ded-build", "https://10.0.1.22:7444")
		dedBuilding.state.State.Building = api.Resources{CPU: 2, MemoryMiB: 2048}
		dedBuilding.setMode("dedicated", tierOK)

		dedDrained := s.cacheMachine("ded-drained", "https://10.0.1.23:7444")
		dedDrained.setMode("dedicated", tierOK)
		if _, err := s.fleet.UpdateAgent(t.Context(), dedDrained.id, func(a *store.Agent) error {
			a.Drained = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Save 3 blobs on shared -> only 2 assigned (maxReplicasPerAgent = 2).
		saveEntryOn(t, s, shared, "k1", []byte("one"))
		saveEntryOn(t, s, shared, "k2", []byte("two"))
		saveEntryOn(t, s, shared, "k3", []byte("three"))

		now := time.Now()
		s.cache.planReplicas(t.Context(), s.Server, now)

		if got := s.cache.replicasFor(dedFull.id); len(got) != 0 {
			t.Fatalf("low-headroom dedicated got replicas: %+v", got)
		}
		if got := s.cache.replicasFor(dedBuilding.id); len(got) != 0 {
			t.Fatalf("building dedicated got replicas: %+v", got)
		}
		if got := s.cache.replicasFor(dedDrained.id); len(got) != 0 {
			t.Fatalf("drained dedicated got replicas: %+v", got)
		}
		if got := s.cache.replicasFor(shared.id); len(got) != 0 {
			t.Fatalf("shared got replicas: %+v", got)
		}
		assigned := s.cache.replicasFor(dedOK.id)
		if len(assigned) != maxReplicasPerAgent {
			t.Fatalf("ded-ok replicas = %d, want %d (%+v)", len(assigned), maxReplicasPerAgent, assigned)
		}

		// Check Settings JSON omits Replicate when empty.
		rawSettings, err := json.Marshal(s.settings(s.fleet.Agent(shared.id)))
		if err != nil {
			t.Fatal(err)
		}
		if jsonHasKey(rawSettings, "replicate") {
			t.Fatalf("expected empty replicate omitted in JSON, got %s", rawSettings)
		}

		// Stickiness: add a second idle dedicated node on the same subnet; existing assignments stay put within 5m.
		ded2 := s.cacheMachine("ded-2", "https://10.0.1.25:7444")
		ded2.setMode("dedicated", tierOK)
		s.cache.planReplicas(t.Context(), s.Server, now.Add(time.Minute))
		if len(s.cache.replicasFor(dedOK.id)) != 2 {
			t.Fatalf("sticky replicas moved off ded-ok: ded-ok=%+v ded-2=%+v", s.cache.replicasFor(dedOK.id), s.cache.replicasFor(ded2.id))
		}
		// The 3rd unassigned blob now goes to ded-2.
		if len(s.cache.replicasFor(ded2.id)) != 1 {
			t.Fatalf("3rd blob did not spill to ded-2: %+v", s.cache.replicasFor(ded2.id))
		}

		// Sources changing: add shared2 as holder of one of ded-ok's replicas -> Sources updates.
		dedOKSpecs := s.cache.replicasFor(dedOK.id)
		dFirst, dSecond := dedOKSpecs[0].Digest, dedOKSpecs[1].Digest
		if err := s.db.PutInventory(t.Context(), shared2.id, api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: dFirst, Size: dedOKSpecs[0].Size, Tier: "ssd"}},
		}); err != nil {
			t.Fatal(err)
		}
		s.cache.planReplicas(t.Context(), s.Server, now.Add(2*time.Minute))
		foundShared2 := false
		for _, spec := range s.cache.replicasFor(dedOK.id) {
			if spec.Digest == dFirst {
				for _, src := range spec.Sources {
					if src.Agent == shared2.id {
						foundShared2 = true
					}
				}
			}
		}
		if !foundShared2 {
			t.Fatalf("ReplicaSpec.Sources did not update with new shared holder: %+v", s.cache.replicasFor(dedOK.id))
		}

		// Offline enrolled dedicated holder suppresses re-replication.
		if err := s.db.PutInventory(t.Context(), dedFull.id, api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: dSecond, Size: dedOKSpecs[1].Size, Tier: "ssd"}},
		}); err != nil {
			t.Fatal(err)
		}
		s.cache.planReplicas(t.Context(), s.Server, now.Add(3*time.Minute))
		for _, spec := range s.cache.replicasFor(dedOK.id) {
			if spec.Digest == dSecond {
				t.Fatalf("blob already held by enrolled dedicated node stayed in plan: %+v", spec)
			}
		}

		// cache.disabled clears plan immediately.
		s.cfg.Cache.Disabled = true
		s.cache.planReplicas(t.Context(), s.Server, now.Add(4*time.Minute))
		if len(s.cache.replicasFor(dedOK.id)) != 0 || len(s.cache.replicasFor(ded2.id)) != 0 {
			t.Fatalf("expected empty plan when cache.disabled=true")
		}
	})
}

func TestReplicaAffinityPrefersSameSubnet(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		tier := api.TierState{Kind: "ssd", Path: "/cache", Capacity: 100 << 20, Used: 10 << 20}
		shared := s.cacheMachine("shared", "https://10.0.10.5:7444")
		shared.setMode("shared", tier)
		dedSame := s.cacheMachine("ded-same", "https://10.0.10.99:7444")
		dedSame.setMode("dedicated", tier)
		dedOther := s.cacheMachine("ded-other", "https://10.0.99.99:7444")
		dedOther.setMode("dedicated", tier)

		d := saveEntryOn(t, s, shared, "k-aff", []byte("affinity-payload"))
		s.cache.planReplicas(t.Context(), s.Server, time.Now())

		if got := s.cache.replicasFor(dedSame.id); len(got) != 1 || got[0].Digest != d {
			t.Fatalf("expected same-subnet dedicated target to be chosen; same=%+v other=%+v", got, s.cache.replicasFor(dedOther.id))
		}
	})
}

func TestReplicaEndToEndSharedToDedicated(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		payload := []byte("shared-workstation-cache-payload-0123456789")
		sum := sha256.Sum256(payload)
		digest := "sha256:" + hex.EncodeToString(sum[:])

		openCache := func(name string, link *cacheMachine) (*cache.Cache, *blob.Store, string) {
			t.Helper()
			b, err := blob.Open(ctx, blob.Options{
				Tiers: []config.Tier{{Path: t.TempDir(), Kind: "ssd", Max: config.Bytes(10 << 20)}},
				Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 10 << 30, Free: 10 << 30}, nil },
				Log:   slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			bctx, bstop := context.WithCancel(context.Background())
			bdone := make(chan struct{})
			go func() {
				defer close(bdone)
				_ = b.Run(bctx)
			}()
			t.Cleanup(func() { bstop(); <-bdone })
			peerTLS, err := link.PeerTLS()
			if err != nil {
				t.Fatal(err)
			}
			c := cache.New(cache.Options{Blobs: b, Server: link.Link, Peer: peerTLS, Log: slog.New(slog.DiscardHandler)})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			go func() { _ = c.ServePeers(ctx, ln) }()
			return c, b, "https://" + ln.Addr().String()
		}

		// Register shared and dedicated machines with real peer TLS listeners.
		shared := s.cacheMachine("shared-pc", "")
		sharedCache, sharedBlobs, sharedURL := openCache("shared", shared)
		_ = sharedCache
		shared.state.Facts.PeerURL = sharedURL
		shared.setMode("shared", sharedBlobs.Tiers()...)

		ded := s.cacheMachine("ded-srv", "")
		dedCache, dedBlobs, dedURL := openCache("ded", ded)
		ded.state.Facts.PeerURL = dedURL
		ded.setMode("dedicated", dedBlobs.Tiers()...)

		// Write payload into shared workstation's blob store and record cache entry on server.
		w, err := sharedBlobs.Create(int64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Commit(int64(len(payload))); err != nil {
			t.Fatal(err)
		}
		gotDigest := saveEntryOn(t, s, shared, "k-e2e", payload)
		if gotDigest != digest {
			t.Fatalf("digest mismatch: %s vs %s", gotDigest, digest)
		}

		// Server plans replica for idle dedicated machine.
		s.cache.planReplicas(ctx, s.Server, time.Now())
		specs := s.settings(s.fleet.Agent(ded.id)).Replicate
		if len(specs) != 1 || specs[0].Digest != digest {
			t.Fatalf("dedicated Settings.Replicate = %+v, want [%s]", specs, digest)
		}

		// Start dedicated agent's cache.Run (replica pull + inventory report).
		go func() { _ = dedCache.Run(ctx) }()
		dedCache.SetReplicas(specs)

		// Wait until dedicated machine pulls the blob and reports it in server inventory.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			holders, err := s.db.BlobHolders(ctx, digest)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range holders {
				if h.Agent == ded.id {
					goto replicated
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("timed out waiting for dedicated machine to replicate and report inventory")
	replicated:
		// Next planner tick clears Settings.Replicate.
		s.cache.planReplicas(ctx, s.Server, time.Now().Add(time.Minute))
		if got := s.cache.replicasFor(ded.id); len(got) != 0 {
			t.Fatalf("expected Settings.Replicate cleared after replication, got %+v", got)
		}

		// Verify dedicated blob store holds exact bytes, and server returns ded as holder.
		f, err := dedBlobs.Open(digest)
		if err != nil {
			t.Fatalf("dedicated missing replicated blob: %v", err)
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		if err != nil || string(got) != string(payload) {
			t.Fatalf("replicated bytes mismatch: got=%q err=%v", got, err)
		}

		// Simulate shared workstation going away (removed from inventory).
		if err := s.db.PutInventory(ctx, shared.id, api.InventoryRequest{Removed: []string{digest}}); err != nil {
			t.Fatal(err)
		}
		sources, local, err := s.cacheSources(ctx, s.fleet.Machines(), s.fleet.Agent(ded.id), digest)
		if err != nil || !local || len(sources) != 0 {
			t.Fatalf("expected local cache hit on dedicated after shared stopped: local=%v sources=%+v err=%v", local, sources, err)
		}
	})
}

func TestReplicaAffinityPrefersCacheHints(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		tier := api.TierState{Kind: "ssd", Path: "/cache", Capacity: 100 << 20, Used: 10 << 20}
		shared := s.cacheMachine("shared", "https://10.0.10.5:7444")
		shared.setMode("shared", tier)
		dedHinted := s.cacheMachine("ded-hinted", "https://10.0.20.1:7444")
		dedHinted.setMode("dedicated", tier)
		dedPlain := s.cacheMachine("ded-plain", "https://10.0.30.1:7444")
		dedPlain.setMode("dedicated", tier)

		ctx := t.Context()
		// Launch short-lived GitHub VMs on shared and dedHinted for the same scale
		// set, record cache hints, then end them so both dedicated nodes are idle.
		for _, m := range []*cacheMachine{shared, dedHinted} {
			ins, err := s.fleet.Launch(ctx, fleet.Launch{
				Purpose:    api.PurposeGitHub,
				Size:       "runherd-linux",
				ScaleSetID: "ss-1",
				Prefer:     []string{m.id},
			})
			if err != nil {
				t.Fatal(err)
			}
			s.fleet.NoteCache(ins.ID, m.id)
			if err := s.fleet.End(ctx, ins.ID, "done"); err != nil {
				t.Fatal(err)
			}
			m.sync() // report the ended VM removed so both dedicated nodes have Instances == 0
		}

		d := saveEntryOn(t, s, shared, "k-hint", []byte("hint-payload"))
		s.cache.planReplicas(ctx, s.Server, time.Now())

		if got := s.cache.replicasFor(dedHinted.id); len(got) != 1 || got[0].Digest != d {
			t.Fatalf("expected cache-hinted dedicated target to be chosen; hinted=%+v plain=%+v", got, s.cache.replicasFor(dedPlain.id))
		}
	})
}

func TestReplicaPlanStableAcrossSourceLoadChanges(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		tier := api.TierState{Kind: "ssd", Path: "/cache", Capacity: 100 << 20, Used: 10 << 20}
		room := api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 100}

		sharedA := s.cacheMachine("shared-a", "https://10.0.1.10:7444")
		sharedA.state.State.Room = room
		sharedA.setMode("shared", tier)

		sharedB := s.cacheMachine("shared-b", "https://10.0.1.11:7444")
		sharedB.state.State.Room = room
		sharedB.setMode("shared", tier)

		ded := s.cacheMachine("ded", "https://10.0.1.20:7444")
		ded.state.State.Room = room
		ded.setMode("dedicated", tier)

		payload := []byte("load-stable-replica-payload")
		digest := saveEntryOn(t, s, sharedA, "k-load", payload)
		if err := s.db.PutInventory(t.Context(), sharedB.id, api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: digest, Size: int64(len(payload)), Tier: "ssd"}},
		}); err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		s.cache.planReplicas(t.Context(), s.Server, now)
		beforePtr := s.cache.replicas.Load()
		beforeSpecs := s.cache.replicasFor(ded.id)
		if len(beforeSpecs) != 1 || len(beforeSpecs[0].Sources) != 2 {
			t.Fatalf("unexpected initial replica plan: %+v", beforeSpecs)
		}
		for _, src := range beforeSpecs[0].Sources {
			if src.LoadPct != 0 {
				t.Fatalf("expected LoadPct=0 in durable ReplicaSpec, got %+v", beforeSpecs[0].Sources)
			}
		}

		// Increase CPU load on sharedA (both running instance and Building).
		if _, err := s.fleet.Launch(t.Context(), fleet.Launch{
			Purpose:    api.PurposeGitHub,
			Size:       "runherd-linux",
			ScaleSetID: "ss-1",
			Prefer:     []string{sharedA.id},
		}); err != nil {
			t.Fatal(err)
		}
		sharedA.state.State.Building = api.Resources{CPU: 2}
		sharedA.sync()

		// Lookup path (cacheReachable) must still rank dynamically by LoadPct.
		lookupSources, local, err := s.cacheSources(t.Context(), s.fleet.Machines(), s.fleet.Agent(ded.id), digest)
		if err != nil || local || len(lookupSources) != 2 {
			t.Fatalf("cacheSources: local=%v sources=%+v err=%v", local, lookupSources, err)
		}
		if lookupSources[0].Agent != sharedB.id || lookupSources[1].Agent != sharedA.id || lookupSources[1].LoadPct <= lookupSources[0].LoadPct {
			t.Fatalf("expected dynamic lookup ranking shared-b ahead of busy shared-a, got %+v", lookupSources)
		}

		// Re-plan replicas: view pointer, ordering, and LoadPct must remain unchanged.
		s.cache.planReplicas(t.Context(), s.Server, now.Add(15*time.Second))
		afterPtr := s.cache.replicas.Load()
		if afterPtr != beforePtr {
			t.Fatalf("replica plan pointer churned on holder CPU load change: before=%+v after=%+v", beforeSpecs, s.cache.replicasFor(ded.id))
		}
		afterSpecs := s.cache.replicasFor(ded.id)
		if afterSpecs[0].Sources[0].Agent != beforeSpecs[0].Sources[0].Agent || afterSpecs[0].Sources[1].Agent != beforeSpecs[0].Sources[1].Agent {
			t.Fatalf("replica source order changed on load change: before=%+v after=%+v", beforeSpecs[0].Sources, afterSpecs[0].Sources)
		}
		for _, src := range afterSpecs[0].Sources {
			if src.LoadPct != 0 {
				t.Fatalf("expected LoadPct=0 after load change, got %+v", afterSpecs[0].Sources)
			}
		}
	})
}

func jsonHasKey(b []byte, key string) bool {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}
