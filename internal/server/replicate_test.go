package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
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

func saveSizedEntryOn(t *testing.T, s *cacheServer, m *cacheMachine, key, digest string, size int64, usedAt time.Time) {
	t.Helper()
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
	e, err := s.db.CommitCache(ctx, u.ID, u.Instance, m.id, digest, size)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutInventory(ctx, m.id, api.InventoryRequest{
		Blobs: []api.BlobState{{Digest: digest, Size: size, Tier: "ssd"}},
	}); err != nil {
		t.Fatal(err)
	}
	q := "UPDATE cache_entries SET used_at = ? WHERE id = ?"
	if s.db.Postgres() {
		q = "UPDATE cache_entries SET used_at = $1 WHERE id = $2"
	}
	if _, err := s.raw.ExecContext(ctx, q, usedAt.UnixMilli(), e.ID); err != nil {
		t.Fatal(err)
	}
}

func TestReplicaPlanOversizedBoundary32(t *testing.T) {
	for _, oversized := range []int{0, 31, 32, 33, 64} {
		t.Run(fmt.Sprintf("oversized_%d", oversized), func(t *testing.T) {
			cacheTest(t, func(t *testing.T, s *cacheServer) {
				// The per-tier floor permits 50 MiB, but the machine budget
				// permits at most half the free space (35 MiB).
				tier := api.TierState{Kind: "ssd", Path: "/cache", Capacity: 100 << 20, Used: 30 << 20}
				shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
				shared.setMode("shared", tier)
				ded := s.cacheMachine("ded", "https://10.0.1.20:7444")
				ded.setMode("dedicated", tier)

				base := time.Now().UTC().Truncate(time.Millisecond)
				dSmall := fmt.Sprintf("sha256:%064x", 1)
				saveSizedEntryOn(t, s, shared, "k-small", dSmall, 1<<20, base.Add(-time.Hour))

				for i := range oversized {
					d := fmt.Sprintf("sha256:a%063x", i+1)
					saveSizedEntryOn(t, s, shared, fmt.Sprintf("k-big-%02d", i), d, 40<<20, base.Add(time.Duration(i)*time.Second))
				}

				s.cache.planReplicas(t.Context(), s.Server, base)
				got := s.cache.replicasFor(ded.id)
				if len(got) != 1 || got[0].Digest != dSmall {
					t.Fatalf("oversized=%d: ded replicas = %+v, want [%s]", oversized, got, dSmall)
				}

				// Verify the plan matches the agent headroom check.
				for _, spec := range got {
					if !api.HasReplicaHeadroom(ded.state.State.Tiers, spec.Size, 0) {
						t.Fatalf("server assigned %+v which fails agent headroom check", spec)
					}
				}
			})
		})
	}
}

func TestReplicaPlanTierFloorMixedTiersAndAllocations(t *testing.T) {
	t.Run("single_ssd_floor_matches_agent", func(t *testing.T) {
		cacheTest(t, func(t *testing.T, s *cacheServer) {
			// 1000 KiB SSD, 700 KiB used -> 300 KiB free, 200 KiB floor -> 100 KiB headroom.
			tier := api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 10, Used: 700 << 10}
			shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
			shared.setMode("shared", tier)
			ded := s.cacheMachine("ded", "https://10.0.1.20:7444")
			ded.setMode("dedicated", tier)

			base := time.Now().UTC().Truncate(time.Millisecond)
			d50 := fmt.Sprintf("sha256:1%063x", 1)
			d45 := fmt.Sprintf("sha256:2%063x", 1)
			saveSizedEntryOn(t, s, shared, "k-45", d45, 45<<10, base.Add(-20*time.Minute))
			saveSizedEntryOn(t, s, shared, "k-50", d50, 50<<10, base.Add(-10*time.Minute))

			// 33 newer 105 KiB blobs (would pass old max(2*size, cap/5)=210<=300 but fail agent floor).
			for i := range 33 {
				d := fmt.Sprintf("sha256:b%063x", i+1)
				saveSizedEntryOn(t, s, shared, fmt.Sprintf("k-105-%02d", i), d, 105<<10, base.Add(time.Duration(i)*time.Second))
			}

			s.cache.planReplicas(t.Context(), s.Server, base)
			got := s.cache.replicasFor(ded.id)
			gotDigests := make([]string, len(got))
			for i, spec := range got {
				gotDigests[i] = spec.Digest
			}
			want := []string{d50, d45}
			if !slices.Equal(gotDigests, want) {
				t.Fatalf("single SSD plan = %v, want %v", gotDigests, want)
			}

			// Exact 100 KiB boundary fits; 100 KiB + 1 byte does not.
			dExact := fmt.Sprintf("sha256:3%063x", 1)
			dOver := fmt.Sprintf("sha256:4%063x", 1)
			saveSizedEntryOn(t, s, shared, "k-over", dOver, (100<<10)+1, base.Add(time.Minute))
			saveSizedEntryOn(t, s, shared, "k-exact", dExact, 100<<10, base.Add(2*time.Minute))
			s.cache.planReplicas(t.Context(), s.Server, base)
			got = s.cache.replicasFor(ded.id)
			if len(got) != 1 || got[0].Digest != dExact {
				t.Fatalf("exact boundary plan = %+v, want only [%s]", got, dExact)
			}
		})
	})

	t.Run("mixed_ssd_hdd_and_hdd_only", func(t *testing.T) {
		cacheTest(t, func(t *testing.T, s *cacheServer) {
			sharedTier := api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 20, Used: 0}
			shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
			shared.setMode("shared", sharedTier)

			// SSD below 20% floor + huge empty HDD -> ineligible.
			dedSSDFull := s.cacheMachine("ded-ssd-full", "https://10.0.1.21:7444")
			dedSSDFull.setMode("dedicated",
				api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 10, Used: 850 << 10},
				api.TierState{Kind: "hdd", Path: "/hdd", Capacity: 100 << 20, Used: 0},
			)
			// SSD with 0 capacity (failed/full) + huge empty HDD -> ineligible.
			dedSSDZero := s.cacheMachine("ded-ssd-zero", "https://10.0.1.22:7444")
			dedSSDZero.setMode("dedicated",
				api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 0, Used: 0},
				api.TierState{Kind: "hdd", Path: "/hdd", Capacity: 100 << 20, Used: 0},
			)
			// Mixed SSD with 50 KiB headroom + huge HDD -> capped at 50 KiB.
			dedMixed := s.cacheMachine("ded-mixed", "https://10.0.1.23:7444")
			dedMixed.setMode("dedicated",
				api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 10, Used: 750 << 10},
				api.TierState{Kind: "hdd", Path: "/hdd", Capacity: 100 << 20, Used: 0},
			)

			base := time.Now().UTC().Truncate(time.Millisecond)
			dBig := fmt.Sprintf("sha256:c%063x", 1)
			dSmall := fmt.Sprintf("sha256:d%063x", 1)
			saveSizedEntryOn(t, s, shared, "k-big", dBig, (50<<10)+1, base.Add(time.Minute))
			saveSizedEntryOn(t, s, shared, "k-small", dSmall, 50<<10, base)

			s.cache.planReplicas(t.Context(), s.Server, base)
			if got := s.cache.replicasFor(dedSSDFull.id); len(got) != 0 {
				t.Fatalf("mixed SSD-below-floor got replicas: %+v", got)
			}
			if got := s.cache.replicasFor(dedSSDZero.id); len(got) != 0 {
				t.Fatalf("mixed SSD-zero got replicas: %+v", got)
			}
			gotMixed := s.cache.replicasFor(dedMixed.id)
			if len(gotMixed) != 1 || gotMixed[0].Digest != dSmall {
				t.Fatalf("mixed SSD(50KiB)+HDD plan = %+v, want only [%s]", gotMixed, dSmall)
			}

			// HDD-only machine uses largest HDD tier headroom.
			dedHDD := s.cacheMachine("ded-hdd", "https://10.0.1.24:7444")
			dedHDD.setMode("dedicated",
				api.TierState{Kind: "hdd", Path: "/hdd1", Capacity: 1000 << 10, Used: 750 << 10}, // 50 KiB headroom
				api.TierState{Kind: "hdd", Path: "/hdd2", Capacity: 2000 << 10, Used: 0},         // 1600 KiB headroom
			)
			s.cache.planReplicas(t.Context(), s.Server, base.Add(time.Minute))
			if got := s.cache.replicasFor(dedHDD.id); len(got) != 1 || got[0].Digest != dBig {
				t.Fatalf("HDD-only plan = %+v, want [%s]", got, dBig)
			}
		})
	})

	t.Run("existing_allocations_and_multi_ssd", func(t *testing.T) {
		cacheTest(t, func(t *testing.T, s *cacheServer) {
			// Single SSD with 100 KiB headroom.
			tier := api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 10, Used: 700 << 10}
			shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
			shared.setMode("shared", tier)
			// Two SSD tiers, each with 100 KiB headroom; conservative per-agent accounting
			// avoids assigning two 60 KiB blobs that could both land on SSD1.
			ded := s.cacheMachine("ded", "https://10.0.1.20:7444")
			ded.setMode("dedicated",
				api.TierState{Kind: "ssd", Path: "/ssd1", Capacity: 1000 << 10, Used: 700 << 10},
				api.TierState{Kind: "ssd", Path: "/ssd2", Capacity: 1000 << 10, Used: 700 << 10},
			)

			base := time.Now().UTC().Truncate(time.Millisecond)
			d30 := fmt.Sprintf("sha256:e%063x", 1)
			saveSizedEntryOn(t, s, shared, "k-30", d30, 30<<10, base.Add(-time.Hour))
			var first60 string
			for i := range 33 {
				d := fmt.Sprintf("sha256:f%063x", i+1)
				if i == 32 {
					first60 = d
				}
				saveSizedEntryOn(t, s, shared, fmt.Sprintf("k-60-%02d", i), d, 60<<10, base.Add(time.Duration(i)*time.Second))
			}

			s.cache.planReplicas(t.Context(), s.Server, base)
			got := s.cache.replicasFor(ded.id)
			gotDigests := make([]string, len(got))
			for i, spec := range got {
				gotDigests[i] = spec.Digest
			}
			want := []string{first60, d30}
			if !slices.Equal(gotDigests, want) {
				t.Fatalf("allocation-aware plan = %v, want %v", gotDigests, want)
			}
		})
	})
}

func TestReplicaPlanHeterogeneousMultipleTargets(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		sharedTier := api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 20, Used: 0}
		shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
		shared.setMode("shared", sharedTier)

		// dedSmall: 250 MiB cap, 150 MiB used -> 100 MiB free, 50 MiB floor -> 50 MiB headroom.
		dedSmall := s.cacheMachine("ded-small", "https://10.0.1.20:7444")
		dedSmall.setMode("dedicated", api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 250 << 20, Used: 150 << 20})
		// dedLarge: 1000 MiB cap, 600 MiB used -> 400 MiB free, 200 MiB floor -> 200 MiB headroom.
		dedLarge := s.cacheMachine("ded-large", "https://10.0.1.21:7444")
		dedLarge.setMode("dedicated", api.TierState{Kind: "ssd", Path: "/ssd", Capacity: 1000 << 20, Used: 600 << 20})

		base := time.Now().UTC().Truncate(time.Millisecond)
		d20 := fmt.Sprintf("sha256:7%063x", 1)
		saveSizedEntryOn(t, s, shared, "k-20", d20, 20<<20, base.Add(-time.Hour))
		// 32 newer 100 MiB blobs fill dedLarge (2x 100 MiB) and must not starve dedSmall.
		for i := range 32 {
			d := fmt.Sprintf("sha256:8%063x", i+1)
			saveSizedEntryOn(t, s, shared, fmt.Sprintf("k-100-%02d", i), d, 100<<20, base.Add(time.Duration(i)*time.Second))
		}
		// 5 newer 300 MiB blobs exceed both targets and must be skipped before SQL LIMIT.
		for i := range 5 {
			d := fmt.Sprintf("sha256:9%063x", i+1)
			saveSizedEntryOn(t, s, shared, fmt.Sprintf("k-300-%02d", i), d, 300<<20, base.Add(time.Minute+time.Duration(i)*time.Second))
		}

		s.cache.planReplicas(t.Context(), s.Server, base)
		gotLarge := s.cache.replicasFor(dedLarge.id)
		if len(gotLarge) != maxReplicasPerAgent {
			t.Fatalf("ded-large replicas = %d, want %d (%+v)", len(gotLarge), maxReplicasPerAgent, gotLarge)
		}
		for _, spec := range gotLarge {
			if spec.Size != 100<<20 {
				t.Fatalf("ded-large got unexpected blob %+v", spec)
			}
		}
		gotSmall := s.cache.replicasFor(dedSmall.id)
		if len(gotSmall) != 1 || gotSmall[0].Digest != d20 {
			t.Fatalf("ded-small replicas = %+v, want [%s]", gotSmall, d20)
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

func TestReplicaPlanSkipsSeenOnNarrowerQuery(t *testing.T) {
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		shared := s.cacheMachine("shared", "https://10.0.1.10:7444")
		shared.setMode("shared", api.TierState{Kind: "ssd", Capacity: 10 << 30})
		// The 16 newest entries fill eight nearby targets. The next two
		// fill the large target. The remaining 14 don't fit small.
		for i := range 8 {
			m := s.cacheMachine(fmt.Sprintf("near-%d", i), fmt.Sprintf("https://10.0.1.%d:7444", 20+i))
			m.setMode("dedicated", api.TierState{Kind: "ssd", Capacity: 250 << 20, Used: 150 << 20})
		}
		large := s.cacheMachine("large", "https://10.0.2.10:7444")
		large.setMode("dedicated", api.TierState{Kind: "ssd", Capacity: 1000 << 20, Used: 600 << 20})
		small := s.cacheMachine("small", "https://10.0.2.11:7444")
		small.setMode("dedicated", api.TierState{Kind: "ssd", Capacity: 150 << 20, Used: 90 << 20})
		now := time.Now()
		for i := range 32 {
			size := int64(25 << 20)
			if i >= 16 {
				size = 100 << 20
			}
			saveSizedEntryOn(t, s, shared, fmt.Sprintf("k-%d", i), fmt.Sprintf("sha256:%064x", i+1), size, now.Add(-time.Duration(i)*time.Second))
		}
		old := fmt.Sprintf("sha256:%064x", 33)
		saveSizedEntryOn(t, s, shared, "older", old, 10<<20, now.Add(-time.Hour))
		s.cache.planReplicas(t.Context(), s.Server, now)
		if got := s.cache.replicasFor(small.id); len(got) != 1 || got[0].Digest != old {
			t.Fatalf("small target got %+v, want the older blob", got)
		}
	})
}
