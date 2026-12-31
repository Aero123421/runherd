package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func hexDigest(n int) string {
	return fmt.Sprintf("%064x", n)
}

func makeBlobs(count, offset int, tier string, size int64) []api.BlobState {
	out := make([]api.BlobState, count)
	for i := range count {
		out[i] = api.BlobState{
			Digest: hexDigest(offset + i),
			Tier:   tier,
			Size:   size + int64(i%7),
		}
	}
	return out
}

func openRawDB(t testing.TB, s *store.Store, pgURL, sqlitePath string) (*sql.DB, func()) {
	t.Helper()
	if s.Postgres() {
		db, err := sql.Open("pgx", pgURL)
		if err != nil {
			t.Fatal(err)
		}
		return db, func() { db.Close() }
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(sqlitePath)+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	return db, func() { db.Close() }
}

func eachWithRaw(t *testing.T, fn func(t *testing.T, s *store.Store, raw *sql.DB, reopen func() *store.Store)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		p := filepath.Join(t.TempDir(), "runherd.db")
		s, err := store.Open(t.Context(), "", p)
		check(t, err)
		t.Cleanup(func() { s.Close() })
		raw, closeRaw := openRawDB(t, s, "", p)
		t.Cleanup(closeRaw)
		reopen := func() *store.Store {
			ns, err := store.Open(t.Context(), "", p)
			check(t, err)
			t.Cleanup(func() { ns.Close() })
			return ns
		}
		fn(t, s, raw, reopen)
	})
	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		u := storetest.PostgresURL(t)
		s, err := store.Open(t.Context(), u, "")
		check(t, err)
		t.Cleanup(func() { s.Close() })
		raw, closeRaw := openRawDB(t, s, u, "")
		t.Cleanup(closeRaw)
		reopen := func() *store.Store {
			ns, err := store.Open(t.Context(), u, "")
			check(t, err)
			t.Cleanup(func() { ns.Close() })
			return ns
		}
		fn(t, s, raw, reopen)
	})
}

func agentBlobSnapshot(t *testing.T, s *store.Store, raw *sql.DB, agent string) map[string]struct {
	state  api.BlobState
	unused int64
} {
	t.Helper()
	q := "SELECT digest, tier, size, unused_since FROM cache_blobs WHERE agent_id = ?"
	if s.Postgres() {
		q = "SELECT digest, tier, size, unused_since FROM cache_blobs WHERE agent_id = $1"
	}
	rows, err := raw.QueryContext(t.Context(), q, agent)
	check(t, err)
	defer rows.Close()
	out := map[string]struct {
		state  api.BlobState
		unused int64
	}{}
	for rows.Next() {
		var b api.BlobState
		var unused int64
		check(t, rows.Scan(&b.Digest, &b.Tier, &b.Size, &unused))
		out[b.Digest] = struct {
			state  api.BlobState
			unused int64
		}{state: b, unused: unused}
	}
	check(t, rows.Err())
	return out
}

func TestPutInventoryEdgeCases(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		ctx, c := t.Context(), newClock(s)

		// Seed d1, d2, d3, d4 with d2 marked unused by ExpireCache.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Full: true,
			Blobs: []api.BlobState{
				{Digest: "d1", Tier: "ssd", Size: 10},
				{Digest: "d2", Tier: "ssd", Size: 20},
				{Digest: "d3", Tier: "hdd", Size: 30},
				{Digest: "d4", Tier: "hdd", Size: 40},
			},
		}))
		_, err := s.ExpireCache(ctx, c.now.Add(-time.Hour), 1000, 100)
		check(t, err)
		markUnused := c.now.UnixMilli()

		// Delta with duplicate digests (last wins), duplicate removed, overlap
		// between Blobs and Removed (Removed wins), and unchanged d1/d2.
		inBlobs := []api.BlobState{
			{Digest: "d1", Tier: "ssd", Size: 10}, // unchanged
			{Digest: "d2", Tier: "hdd", Size: 25}, // overwritten below back to original
			{Digest: "d2", Tier: "ssd", Size: 20}, // matches existing, keeps unused_since
			{Digest: "d3", Tier: "hdd", Size: 30}, // overwritten below
			{Digest: "d3", Tier: "ssd", Size: 35}, // changed, keeps unused_since
			{Digest: "d4", Tier: "ssd", Size: 99}, // removed below
			{Digest: "d5", Tier: "hdd", Size: 50}, // new
			{Digest: "d5", Tier: "ssd", Size: 55}, // last wins for new
		}
		inRemoved := []string{"d4", "d4", "d9"}
		blobsCopy := slices.Clone(inBlobs)
		removedCopy := slices.Clone(inRemoved)

		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Blobs:   inBlobs,
			Removed: inRemoved,
		}))
		if d := cmp.Diff(blobsCopy, inBlobs); d != "" {
			t.Errorf("in.Blobs mutated: %s", d)
		}
		if d := cmp.Diff(removedCopy, inRemoved); d != "" {
			t.Errorf("in.Removed mutated: %s", d)
		}

		snap := agentBlobSnapshot(t, s, raw, "agt")
		want := map[string]struct {
			state  api.BlobState
			unused int64
		}{
			"d1": {state: api.BlobState{Digest: "d1", Tier: "ssd", Size: 10}, unused: markUnused},
			"d2": {state: api.BlobState{Digest: "d2", Tier: "ssd", Size: 20}, unused: markUnused},
			"d3": {state: api.BlobState{Digest: "d3", Tier: "ssd", Size: 35}, unused: markUnused},
			"d5": {state: api.BlobState{Digest: "d5", Tier: "ssd", Size: 55}, unused: 0},
		}
		if d := cmp.Diff(want, snap, cmp.AllowUnexported(struct {
			state  api.BlobState
			unused int64
		}{})); d != "" {
			t.Errorf("after delta: %s", d)
		}

		// Empty delta is a no-op.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{}))
		if len(agentBlobSnapshot(t, s, raw, "agt")) != 4 {
			t.Errorf("empty delta altered row count")
		}

		// Full refresh ignores Removed, deduplicates last-wins, preserves unused_since,
		// and handles out-of-range blob + inverted range safely.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Full:    true,
			From:    "d2",
			To:      "d4",
			Removed: []string{"d2", "d3"},
			Blobs: []api.BlobState{
				{Digest: "d2", Tier: "hdd", Size: 1},
				{Digest: "d2", Tier: "ssd", Size: 20}, // final matches DB -> unused_since preserved
				{Digest: "d3", Tier: "hdd", Size: 35}, // changed -> unused_since preserved
				{Digest: "d6", Tier: "ssd", Size: 60}, // outside [d2, d4), still upserted
			},
		}))
		snap = agentBlobSnapshot(t, s, raw, "agt")
		if snap["d1"].state.Size != 10 || snap["d2"].unused != markUnused || snap["d3"].state.Tier != "hdd" || snap["d3"].unused != markUnused || snap["d5"].state.Size != 55 || snap["d6"].state.Size != 60 {
			t.Errorf("unexpected snapshot after ranged full refresh: %+v", snap)
		}

		// Inverted range deletes nothing, still upserts Blobs.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Full:  true,
			From:  "z",
			To:    "a",
			Blobs: []api.BlobState{{Digest: "d7", Tier: "hdd", Size: 70}},
		}))
		if len(agentBlobSnapshot(t, s, raw, "agt")) != 6 {
			t.Errorf("inverted range unexpectedly deleted rows")
		}

		// Empty Blobs with ranged Full deletes only [From, To).
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Full: true,
			From: "d2",
			To:   "d5",
		}))
		snap = agentBlobSnapshot(t, s, raw, "agt")
		for _, kept := range []string{"d1", "d5", "d6", "d7"} {
			if _, ok := snap[kept]; !ok {
				t.Errorf("expected %s to remain after empty ranged full refresh", kept)
			}
		}
		for _, gone := range []string{"d2", "d3"} {
			if _, ok := snap[gone]; ok {
				t.Errorf("expected %s to be deleted by empty ranged full refresh", gone)
			}
		}

		// Empty Blobs with unbounded Full clears the agent, leaves other agents alone.
		check(t, s.PutInventory(ctx, "other", api.InventoryRequest{Blobs: []api.BlobState{{Digest: "d1", Tier: "ssd", Size: 10}}}))
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
		if len(agentBlobSnapshot(t, s, raw, "agt")) != 0 {
			t.Errorf("expected empty snapshot for agt")
		}
		if len(agentBlobSnapshot(t, s, raw, "other")) != 1 {
			t.Errorf("other agent rows were affected")
		}
	})
}

func TestPutInventoryMultiBatch(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		ctx, c := t.Context(), newClock(s)

		// Exceeds SQLite's 32,766 variable limit (10,503 * 4 = 42,012 vars) and
		// crosses multiple batches on both SQLite (1000) and PostgreSQL (5000).
		const total = 10_503
		initial := makeBlobs(total, 0, "ssd", 100)
		// Reverse order to prove sorting/dedup handles unsorted inputs.
		slices.Reverse(initial)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: initial}))

		snap := agentBlobSnapshot(t, s, raw, "agt")
		if len(snap) != total {
			t.Fatalf("got %d blobs, want %d", len(snap), total)
		}

		// Mark all unused, then perform a no-op full refresh and verify unused_since survives.
		_, err := s.ExpireCache(ctx, c.now.Add(-time.Hour), 1000, 100)
		check(t, err)
		markUnused := c.now.UnixMilli()
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: initial}))
		snap = agentBlobSnapshot(t, s, raw, "agt")
		if snap[hexDigest(0)].unused != markUnused || snap[hexDigest(total-1)].unused != markUnused {
			t.Fatalf("no-op full refresh cleared unused_since")
		}

		// Incremental delta changing 1,100 rows and deleting 1,200 rows (> 1000 delete batch).
		changes := make([]api.BlobState, 1100)
		for i := range changes {
			changes[i] = api.BlobState{Digest: hexDigest(i), Tier: "hdd", Size: 500 + int64(i)}
		}
		removed := make([]string, 1200)
		for i := range removed {
			removed[i] = hexDigest(total - 1 - i)
		}
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Blobs: changes, Removed: removed}))
		snap = agentBlobSnapshot(t, s, raw, "agt")
		if want := total - len(removed); len(snap) != want {
			t.Fatalf("after delta got %d blobs, want %d", len(snap), want)
		}
		if got := snap[hexDigest(1099)]; got.state.Tier != "hdd" || got.state.Size != 1599 || got.unused != markUnused {
			t.Errorf("changed blob mismatch: %+v", got)
		}
		if _, ok := snap[hexDigest(total-1200)]; ok {
			t.Errorf("deleted blob still present")
		}

		// Full refresh deleting 1,200 rows via diff, updating 500, adding 1,500.
		next := make([]api.BlobState, 0, total-1200)
		for i := 1200; i < total-1200; i++ {
			tier := "ssd"
			if i < 1700 {
				tier = "hdd"
			}
			next = append(next, api.BlobState{Digest: hexDigest(i), Tier: tier, Size: 100 + int64(i%7)})
		}
		next = append(next, makeBlobs(1500, total, "ssd", 200)...)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: next}))
		snap = agentBlobSnapshot(t, s, raw, "agt")
		if len(snap) != len(next) {
			t.Fatalf("after second full refresh got %d blobs, want %d", len(snap), len(next))
		}
		if _, ok := snap[hexDigest(0)]; ok {
			t.Errorf("expected %s deleted", hexDigest(0))
		}
		if got := snap[hexDigest(1200)]; got.state.Tier != "hdd" || got.unused != markUnused {
			t.Errorf("expected %s moved to hdd preserving unused_since, got %+v", hexDigest(1200), got)
		}
		if got := snap[hexDigest(total+1499)]; got.state.Tier != "ssd" || got.unused != 0 {
			t.Errorf("expected new blob %s, got %+v", hexDigest(total+1499), got)
		}

		// Full refresh with empty Blobs clears everything in one statement.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
		if got := len(agentBlobSnapshot(t, s, raw, "agt")); got != 0 {
			t.Fatalf("after empty full refresh got %d blobs, want 0", got)
		}
	})
}

func TestPutInventoryCancellationAtomic(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		ctx := t.Context()
		seed := makeBlobs(20, 0, "ssd", 10)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: seed}))
		before := agentBlobSnapshot(t, s, raw, "agt")

		// Pre-canceled context leaves DB untouched for delta, full, and empty full.
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		for name, req := range map[string]api.InventoryRequest{
			"delta":      {Blobs: makeBlobs(5, 100, "ssd", 1), Removed: []string{hexDigest(0)}},
			"full":       {Full: true, Blobs: makeBlobs(5, 100, "ssd", 1)},
			"empty full": {Full: true},
		} {
			if err := s.PutInventory(canceled, "agt", req); !errors.Is(err, context.Canceled) {
				t.Errorf("%s with canceled ctx: got %v, want context.Canceled", name, err)
			}
		}
		if d := cmp.Diff(before, agentBlobSnapshot(t, s, raw, "agt"), cmp.AllowUnexported(struct {
			state  api.BlobState
			unused int64
		}{})); d != "" {
			t.Fatalf("pre-canceled call changed state: %s", d)
		}

		// Force a failure in the final batch after earlier batches already ran inside
		// the transaction, and verify all-or-nothing rollback.
		const batchTotal = 10_503
		failing := makeBlobs(batchTotal, 1000, "hdd", 50)
		if s.Postgres() {
			// Invalid UTF-8 / NUL byte fails on the last UNNEST chunk after the first
			// two 5,000-row chunks have executed inside the transaction.
			failing[batchTotal-1].Digest = "zzz\x00bad"
		} else {
			_, err := raw.ExecContext(ctx, `CREATE TRIGGER fail_last_blob BEFORE INSERT ON cache_blobs
				WHEN NEW.digest = 'zzz-fail'
				BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
			check(t, err)
			t.Cleanup(func() { raw.ExecContext(context.Background(), "DROP TRIGGER IF EXISTS fail_last_blob") })
			failing[batchTotal-1].Digest = "zzz-fail"
		}

		for name, full := range map[string]bool{"delta": false, "full": true} {
			req := api.InventoryRequest{Full: full, Blobs: failing}
			if !full {
				req.Removed = []string{hexDigest(0)}
			}
			if err := s.PutInventory(ctx, "agt", req); err == nil {
				t.Fatalf("%s: expected error on failing final batch", name)
			}
			if d := cmp.Diff(before, agentBlobSnapshot(t, s, raw, "agt"), cmp.AllowUnexported(struct {
				state  api.BlobState
				unused int64
			}{})); d != "" {
				t.Fatalf("%s did not roll back atomically: %s", name, d)
			}
		}
	})
}

func TestPutInventoryFencing(t *testing.T) {
	t.Parallel()
	u := storetest.PostgresURL(t)
	ctx := t.Context()
	a, err := store.Open(ctx, u, "")
	check(t, err)
	defer a.Close()

	_, release, err := a.Lead(ctx, func() {})
	check(t, err)
	check(t, a.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: "d1", Tier: "ssd", Size: 10}}}))

	// Overwrite lead.token directly to simulate a takeover while store a has not
	// yet observed release or heartbeat failure.
	conn, err := pgx.Connect(ctx, u)
	check(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "UPDATE kv SET value = $1 WHERE id = 'lead.token'", []byte("new-leader-token"))
	check(t, err)

	reqs := []struct {
		name string
		req  api.InventoryRequest
	}{
		{"non-empty delta", api.InventoryRequest{Blobs: []api.BlobState{{Digest: "d2", Tier: "ssd", Size: 20}}}},
		{"empty delta", api.InventoryRequest{}},
		{"non-empty full", api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: "d2", Tier: "ssd", Size: 20}}}},
		{"empty full", api.InventoryRequest{Full: true}},
	}
	for _, tt := range reqs {
		if err := a.PutInventory(ctx, "agt", tt.req); !errors.Is(err, store.ErrNotLeader) {
			t.Errorf("%s after takeover: got %v, want ErrNotLeader", tt.name, err)
		}
	}
	release()
	for _, tt := range reqs {
		if err := a.PutInventory(ctx, "agt", tt.req); !errors.Is(err, store.ErrNotLeader) {
			t.Errorf("%s after release: got %v, want ErrNotLeader", tt.name, err)
		}
	}

	holders, err := a.BlobHolders(ctx, "d1")
	check(t, err)
	if len(holders) != 1 || holders[0].Agent != "agt" {
		t.Errorf("fenced writes altered d1 holders: %+v", holders)
	}
	holders, err = a.BlobHolders(ctx, "d2")
	check(t, err)
	if len(holders) != 0 {
		t.Errorf("fenced writes inserted d2: %+v", holders)
	}
}

func TestCacheIndexesAfterLeadership(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, reopen func() *store.Store) {
		ctx, c := t.Context(), newClock(s)

		// Reopening a database on a standby must leave the original indexes alone.
		c.save(t, s, c.upload("u1", "1", "refs/heads/main", "k1"), "d1", 10)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: "d1", Tier: "ssd", Size: 10}, {Digest: "junk", Tier: "hdd", Size: 5}},
		}))
		migrated := reopen()
		migrated.SetNow(func() time.Time { return c.now })
		var q string
		if s.Postgres() {
			q = "SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND indexname IN ('cache_blobs_agent', 'cache_blobs_agent_digest', 'cache_blobs_agent_unused', 'cache_entries_lost') ORDER BY indexname"
		} else {
			q = "SELECT name FROM sqlite_master WHERE type = 'index' AND name IN ('cache_blobs_agent', 'cache_blobs_agent_digest', 'cache_blobs_agent_unused', 'cache_entries_lost') ORDER BY name"
		}
		assertIndexes := func(want ...string) {
			t.Helper()
			var indexNames []string
			rows, err := raw.QueryContext(ctx, q)
			check(t, err)
			defer rows.Close()
			for rows.Next() {
				var name string
				check(t, rows.Scan(&name))
				indexNames = append(indexNames, name)
			}
			check(t, rows.Err())
			if d := cmp.Diff(want, indexNames); d != "" {
				t.Fatalf("indexes mismatch: %s", d)
			}
		}
		assertIndexes("cache_blobs_agent")
		_, release, err := migrated.Lead(ctx, func() { t.Error("unexpected standby") })
		check(t, err)
		defer release()
		check(t, migrated.EnsureCacheIndexes(ctx))
		check(t, migrated.EnsureCacheIndexes(ctx))
		assertIndexes("cache_blobs_agent_digest", "cache_blobs_agent_unused", "cache_entries_lost")
		var ver int
		check(t, raw.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&ver))
		if ver != 1 {
			t.Fatalf("index preparation changed schema_version to %d", ver)
		}
		// Data survives migration and upkeep/query paths work.
		_, err = migrated.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 10)
		check(t, err)
		unused, err := migrated.UnusedBlobs(ctx, "agt", c.now)
		check(t, err)
		if d := cmp.Diff([]string{"junk"}, unused); d != "" {
			t.Errorf("unused after migration: %s", d)
		}
		check(t, migrated.PutInventory(ctx, "agt", api.InventoryRequest{
			Full:  true,
			From:  "d0",
			To:    "d9",
			Blobs: []api.BlobState{{Digest: "d1", Tier: "ssd", Size: 10}},
		}))
		holders, err := migrated.BlobHolders(ctx, "junk")
		check(t, err)
		if len(holders) != 1 || holders[0].Agent != "agt" {
			t.Errorf("out-of-range junk lost after migration: %+v", holders)
		}
	})
}

func TestCacheCleanupQueryPlans(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		ctx, c := t.Context(), newClock(s)
		check(t, s.EnsureCacheIndexes(ctx))
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: makeBlobs(500, 0, "ssd", 10)}))
		c.save(t, s, c.upload("u1", "1", "refs/heads/main", "k1"), hexDigest(0), 10)
		_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1_000_000, 10_000)
		check(t, err)

		unused, err := s.UnusedBlobs(ctx, "agt", c.now)
		check(t, err)
		if len(unused) != 499 {
			t.Fatalf("got %d unused blobs, want 499", len(unused))
		}

		// Verify SQLite uses the new indexes directly.
		if !s.Postgres() {
			for name, tc := range map[string]struct {
				query string
				want  string
			}{
				"range_blobs": {
					query: "EXPLAIN QUERY PLAN SELECT digest, tier, size FROM cache_blobs WHERE agent_id = 'agt' AND digest >= '0' AND digest < '1'",
					want:  "cache_blobs_agent_digest",
				},
				"unused_blobs": {
					query: "EXPLAIN QUERY PLAN SELECT digest FROM cache_blobs b WHERE agent_id = 'agt' AND unused_since > 0 AND unused_since <= 9999999999999 AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = b.digest) ORDER BY unused_since, digest LIMIT 10000",
					want:  "cache_blobs_agent_unused",
				},
				"lost_entries": {
					query: "EXPLAIN QUERY PLAN DELETE FROM cache_entries WHERE lost_since > 0 AND lost_since <= 100",
					want:  "cache_entries_lost",
				},
			} {
				rows, err := raw.QueryContext(ctx, tc.query)
				check(t, err)
				var plan strings.Builder
				for rows.Next() {
					var id, parent, notused int
					var detail string
					check(t, rows.Scan(&id, &parent, &notused, &detail))
					plan.WriteString(detail)
					plan.WriteByte('\n')
				}
				check(t, rows.Err())
				rows.Close()
				if !strings.Contains(plan.String(), tc.want) {
					t.Errorf("%s plan does not use %s:\n%s", name, tc.want, plan.String())
				}
			}
		}
	})
}

func benchBackends(b *testing.B, fn func(b *testing.B, s *store.Store)) {
	b.Run("sqlite", func(b *testing.B) {
		s, err := store.Open(b.Context(), "", filepath.Join(b.TempDir(), "runherd.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { s.Close() })
		if err := s.EnsureCacheIndexes(b.Context()); err != nil {
			b.Fatal(err)
		}
		fn(b, s)
	})
	if os.Getenv(storetest.PostgresEnv) != "" {
		b.Run("postgres", func(b *testing.B) {
			s, err := store.Open(b.Context(), storetest.PostgresURL(b), "")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { s.Close() })
			if err := s.EnsureCacheIndexes(b.Context()); err != nil {
				b.Fatal(err)
			}
			fn(b, s)
		})
	}
}

func BenchmarkPutInventory(b *testing.B) {
	const total = 10_000
	base := makeBlobs(total, 0, "ssd", 1024)
	delta := slices.Clone(base)
	for i := range total / 20 {
		delta[i*20].Tier = "hdd"
		delta[i*20+1] = api.BlobState{Digest: hexDigest(total + i), Tier: "ssd", Size: 2048}
	}

	b.Run("initial_full_10k", func(b *testing.B) {
		benchBackends(b, func(b *testing.B, s *store.Store) {
			ctx := b.Context()
			b.ResetTimer()
			for range b.N {
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: base}); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	})

	b.Run("noop_full_10k", func(b *testing.B) {
		benchBackends(b, func(b *testing.B, s *store.Store) {
			ctx := b.Context()
			if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: base}); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for range b.N {
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: base}); err != nil {
					b.Fatal(err)
				}
			}
		})
	})

	b.Run("delta_10pct_full_10k", func(b *testing.B) {
		benchBackends(b, func(b *testing.B, s *store.Store) {
			ctx := b.Context()
			if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: base}); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := range b.N {
				in := delta
				if i%2 == 1 {
					in = base
				}
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: in}); err != nil {
					b.Fatal(err)
				}
			}
		})
	})

	b.Run("delete_full_10k", func(b *testing.B) {
		benchBackends(b, func(b *testing.B, s *store.Store) {
			ctx := b.Context()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: base}); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}); err != nil {
					b.Fatal(err)
				}
			}
		})
	})

	b.Run("range_shard_2k_of_20k", func(b *testing.B) {
		benchBackends(b, func(b *testing.B, s *store.Store) {
			ctx := b.Context()
			all := makeBlobs(20_000, 0, "ssd", 1024)
			if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: all}); err != nil {
				b.Fatal(err)
			}
			shard := all[10_000:12_000]
			from, to := all[10_000].Digest, all[12_000].Digest
			b.ResetTimer()
			for range b.N {
				if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, From: from, To: to, Blobs: shard}); err != nil {
					b.Fatal(err)
				}
			}
		})
	})

	b.Run("unused_blobs_0_of_20k", func(b *testing.B) {
		benchBackends(b, func(b *testing.B, s *store.Store) {
			ctx := b.Context()
			all := makeBlobs(20_000, 0, "ssd", 1024)
			if err := s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: all}); err != nil {
				b.Fatal(err)
			}
			cutoff := time.Now().UTC()
			b.ResetTimer()
			for range b.N {
				if _, err := s.UnusedBlobs(ctx, "agt", cutoff); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}
