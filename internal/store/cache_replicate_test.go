package store_test

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func testDigest(ch string) string {
	return "sha256:" + strings.Repeat(ch, 64)
}

func saveTestCacheEntry(t *testing.T, s *store.Store, agent, inst, repoID, key, digest string, size int64) int64 {
	t.Helper()
	ctx := t.Context()
	u := &store.CacheUpload{
		ID:       "upl-" + key,
		Agent:    agent,
		Instance: inst,
		RepoID:   repoID,
		Until:    time.Now().Add(time.Hour),
		Entry: api.CacheEntry{
			Kind:    api.CacheActions,
			Repo:    "org/repo",
			Scope:   "refs/heads/main",
			Key:     key,
			Version: "v1",
		},
	}
	check(t, s.ReserveCache(ctx, u))
	e, err := s.CommitCache(ctx, u.ID, inst, agent, digest, size)
	check(t, err)
	return e.ID
}

func TestSharedOnlyBlobs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		clock := now
		s.SetNow(func() time.Time { return clock })

		dOld := testDigest("1")
		dNew := testDigest("2")
		dDedOnline := testDigest("3")
		dDedOffline := testDigest("4")
		dRevived := testDigest("5")
		dMixed := testDigest("6")
		dOther := testDigest("7")
		dMulti := testDigest("8")

		// Older shared-only blob.
		clock = now.Add(-10 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-old", dOld, 100)

		// Newer shared-only blob.
		clock = now.Add(-1 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-new", dNew, 200)

		// Held by shared AND online dedicated.
		clock = now
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-ded-on", dDedOnline, 300)

		// Held by shared AND offline enrolled dedicated.
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-ded-off", dDedOffline, 400)

		// Briefly removed and re-added on shared; stays excluded while lost_since > 0.
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-lost", dRevived, 500)

		// Two entries share dMixed; both are live and deduplicated into one row.
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-mixed-a", dMixed, 600)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-mixed-b", dMixed, 600)

		// Held only by a non-listed / removed agent.
		saveTestCacheEntry(t, s, "removed-1", "i2", "r1", "k-other", dOther, 700)

		// Duplicate entries on shared-1 & shared-2 for the same digest -> returned once.
		clock = now.Add(-5 * time.Minute)
		saveTestCacheEntry(t, s, "shared-2", "i3", "r1", "k-multi-a", dMulti, 800)
		clock = now.Add(-2 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-multi-b", dMulti, 800)

		check(t, s.PutInventory(ctx, "shared-1", api.InventoryRequest{
			Full: true,
			Blobs: []api.BlobState{
				{Digest: dOld, Size: 100, Tier: "ssd"},
				{Digest: dNew, Size: 200, Tier: "ssd"},
				{Digest: dDedOnline, Size: 300, Tier: "ssd"},
				{Digest: dDedOffline, Size: 400, Tier: "ssd"},
				{Digest: dRevived, Size: 500, Tier: "ssd"},
				{Digest: dMixed, Size: 600, Tier: "ssd"},
				{Digest: dMulti, Size: 800, Tier: "ssd"},
			},
		}))
		check(t, s.PutInventory(ctx, "shared-2", api.InventoryRequest{
			Full: true,
			Blobs: []api.BlobState{
				{Digest: dMulti, Size: 800, Tier: "hdd"},
			},
		}))
		check(t, s.PutInventory(ctx, "ded-online", api.InventoryRequest{
			Full:  true,
			Blobs: []api.BlobState{{Digest: dDedOnline, Size: 300, Tier: "ssd"}},
		}))
		check(t, s.PutInventory(ctx, "ded-offline", api.InventoryRequest{
			Full:  true,
			Blobs: []api.BlobState{{Digest: dDedOffline, Size: 400, Tier: "ssd"}},
		}))
		check(t, s.PutInventory(ctx, "removed-1", api.InventoryRequest{
			Full:  true,
			Blobs: []api.BlobState{{Digest: dOther, Size: 700, Tier: "ssd"}},
		}))

		// Temporarily remove dRevived, run ExpireCache to set lost_since > 0, then
		// re-add it to verify SharedOnlyBlobs still excludes entries with lost_since > 0.
		check(t, s.PutInventory(ctx, "shared-1", api.InventoryRequest{Removed: []string{dRevived}}))
		clock = now.Add(time.Minute)
		_, err := s.ExpireCache(ctx, now.Add(-24*time.Hour), 1<<40, 1000)
		check(t, err)
		check(t, s.PutInventory(ctx, "shared-1", api.InventoryRequest{Blobs: []api.BlobState{{Digest: dRevived, Size: 500, Tier: "ssd"}}}))

		// Empty inputs & limit <= 0 return empty without error.
		got, err := s.SharedOnlyBlobs(ctx, nil, []string{"ded-online"}, math.MaxInt64, 10)
		check(t, err)
		if len(got) != 0 {
			t.Fatalf("empty sharedAgents = %+v, want empty", got)
		}
		got, err = s.SharedOnlyBlobs(ctx, []string{"shared-1"}, []string{"ded-online"}, math.MaxInt64, 0)
		check(t, err)
		if len(got) != 0 {
			t.Fatalf("limit 0 = %+v, want empty", got)
		}
		got, err = s.SharedOnlyBlobs(ctx, []string{"shared-1"}, []string{"ded-online"}, -1, 10)
		check(t, err)
		if len(got) != 0 {
			t.Fatalf("maxSize -1 = %+v, want empty", got)
		}

		// With duplicate agent IDs and empty strings cleaned.
		got, err = s.SharedOnlyBlobs(ctx,
			[]string{"shared-1", "", "shared-2", "shared-1"},
			[]string{"ded-online", "", "ded-offline", "ded-online"},
			math.MaxInt64,
			32,
		)
		check(t, err)
		wantOrder := []string{dMixed, dNew, dMulti, dOld}
		gotDigests := make([]string, len(got))
		for i, b := range got {
			gotDigests[i] = b.Digest
		}
		if !slices.Equal(gotDigests, wantOrder) {
			t.Fatalf("SharedOnlyBlobs digests = %v, want %v", gotDigests, wantOrder)
		}
		if got[1].Size != 200 || got[2].Size != 800 || got[3].Size != 100 {
			t.Fatalf("unexpected sizes in %+v", got)
		}

		// Verify limit is respected and newest used_at comes first.
		limited, err := s.SharedOnlyBlobs(ctx, []string{"shared-1", "shared-2"}, []string{"ded-online", "ded-offline"}, math.MaxInt64, 2)
		check(t, err)
		if len(limited) != 2 || limited[0].Digest != dMixed || limited[1].Digest != dNew {
			t.Fatalf("limited SharedOnlyBlobs = %+v, want [%s, %s]", limited, dMixed, dNew)
		}

		// With no enrolled dedicated agents, dedicated-held live blobs are returned too.
		noDed, err := s.SharedOnlyBlobs(ctx, []string{"shared-1"}, nil, math.MaxInt64, 32)
		check(t, err)
		if len(noDed) != 6 {
			t.Fatalf("no dedicated agents count = %d, want 6 (%+v)", len(noDed), noDed)
		}
	})
}

func TestSharedOnlyBlobsExcludesLostEntries(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		dLost := testDigest("a")
		dLive := testDigest("b")
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-lost", dLost, 128)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-live", dLive, 256)
		// Mark k-lost lost while it has no blob holder, and keep k-live held.
		check(t, s.PutInventory(ctx, "shared-1", api.InventoryRequest{
			Full:  true,
			Blobs: []api.BlobState{{Digest: dLive, Size: 256, Tier: "ssd"}},
		}))
		_, err := s.ExpireCache(ctx, time.Now().Add(-24*time.Hour), 1<<40, 1000)
		check(t, err)

		got, err := s.SharedOnlyBlobs(ctx, []string{"shared-1"}, []string{"ded-1"}, math.MaxInt64, 32)
		check(t, err)
		if len(got) != 1 || got[0].Digest != dLive {
			t.Fatalf("got %+v, want only %s", got, dLive)
		}
	})
}

func TestSharedOnlyBlobsFiltersSizeBeforeLimit(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)
		clock := now
		s.SetNow(func() time.Time { return clock })

		const maxSize int64 = 100 << 10
		dZero := testDigest("0")
		dExact := testDigest("1")
		dSmall := testDigest("2")
		dMismatched := testDigest("3")

		clock = now.Add(-60 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-zero", dZero, 0)
		clock = now.Add(-50 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-small", dSmall, 50<<10)
		clock = now.Add(-40 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-exact", dExact, maxSize)
		// Duplicate digest with one small and one oversized entry: HAVING MAX(size) must exclude it.
		clock = now.Add(-30 * time.Minute)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-mm-a", dMismatched, 10<<10)
		saveTestCacheEntry(t, s, "shared-1", "i1", "r1", "k-mm-b", dMismatched, maxSize+1)

		blobs := []api.BlobState{
			{Digest: dZero, Size: 0, Tier: "ssd"},
			{Digest: dSmall, Size: 50 << 10, Tier: "ssd"},
			{Digest: dExact, Size: maxSize, Tier: "ssd"},
			{Digest: dMismatched, Size: maxSize + 1, Tier: "ssd"},
		}

		// Add 35 newer blobs strictly over maxSize (past LIMIT 32).
		for i := range 35 {
			clock = now.Add(time.Duration(i) * time.Second)
			d := fmt.Sprintf("sha256:f%063x", i)
			sz := maxSize + 1
			saveTestCacheEntry(t, s, "shared-1", "i1", "r1", fmt.Sprintf("k-big-%02d", i), d, sz)
			blobs = append(blobs, api.BlobState{Digest: d, Size: sz, Tier: "ssd"})
		}
		check(t, s.PutInventory(ctx, "shared-1", api.InventoryRequest{Full: true, Blobs: blobs}))

		got, err := s.SharedOnlyBlobs(ctx, []string{"shared-1"}, []string{"ded-1"}, maxSize, 32)
		check(t, err)
		want := []string{dExact, dSmall, dZero}
		gotDigests := make([]string, len(got))
		for i, b := range got {
			gotDigests[i] = b.Digest
		}
		if !slices.Equal(gotDigests, want) {
			t.Fatalf("SharedOnlyBlobs(maxSize=%d) = %v, want %v", maxSize, gotDigests, want)
		}

		// maxSize == 0 returns only the 0-byte blob.
		gotZero, err := s.SharedOnlyBlobs(ctx, []string{"shared-1"}, []string{"ded-1"}, 0, 32)
		check(t, err)
		if len(gotZero) != 1 || gotZero[0].Digest != dZero {
			t.Fatalf("SharedOnlyBlobs(maxSize=0) = %+v, want [%s]", gotZero, dZero)
		}
	})
}
