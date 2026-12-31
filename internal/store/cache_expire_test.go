package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestExpireCacheRevivedEntryGuard(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		ctx, c := t.Context(), newClock(s)

		// Save two entries and drop their blobs so ExpireCache marks both lost.
		c.save(t, s, c.upload("u1", "1", "refs/heads/main", "revived"), "d-revived", 10)
		c.save(t, s, c.upload("u2", "1", "refs/heads/main", "still-lost"), "d-lost", 10)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))

		dropped, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		check(t, err)
		if dropped != 0 {
			t.Fatalf("initial expire dropped %d, want 0", dropped)
		}

		// Move past the 1-hour lost grace period.
		c.pass(2 * time.Hour)

		// Revive d-revived before running the guarded DELETE directly, simulating
		// a blob appearing after the reset UPDATE under PostgreSQL READ COMMITTED.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: "d-revived", Tier: "ssd", Size: 10}},
		}))
		cutoff := c.now.Add(-time.Hour).UnixMilli()
		q := "DELETE FROM cache_entries WHERE lost_since > 0 AND lost_since <= ? AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)"
		if s.Postgres() {
			q = "DELETE FROM cache_entries WHERE lost_since > 0 AND lost_since <= $1 AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)"
		}
		res, err := raw.ExecContext(ctx, q, cutoff)
		check(t, err)
		n, err := res.RowsAffected()
		check(t, err)
		if n != 1 {
			t.Fatalf("guarded delete removed %d rows, want 1 (only d-lost)", n)
		}

		sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
		if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "revived", "v"); err != nil {
			t.Fatalf("revived entry was deleted: %v", err)
		}
		if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "still-lost", "v"); err == nil {
			t.Fatalf("still-lost entry should have been deleted")
		}

		// Running ExpireCache resets lost_since on the revived entry with 0 dropped.
		dropped, err = s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		check(t, err)
		if dropped != 0 {
			t.Fatalf("expire after revive dropped %d, want 0", dropped)
		}
		var lostSince int64
		lq := "SELECT lost_since FROM cache_entries WHERE key = ?"
		if s.Postgres() {
			lq = "SELECT lost_since FROM cache_entries WHERE key = $1"
		}
		check(t, raw.QueryRowContext(ctx, lq, "revived").Scan(&lostSince))
		if lostSince != 0 {
			t.Fatalf("revived entry lost_since = %d, want 0", lostSince)
		}
	})
}

func TestExpireCacheDroppedZeroOnRollback(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		if s.Postgres() {
			t.Skip("SQLite trigger injection test")
		}
		ctx, c := t.Context(), newClock(s)

		// Seed an expired cache_entry and an expired cache_days row.
		c.save(t, s, c.upload("u1", "1", "refs/heads/main", "old"), "d-old", 10)
		check(t, s.CountCache(ctx, map[string]store.CacheCount{"name/1": {Hits: 1}}))
		c.pass(100 * 24 * time.Hour)

		_, err := raw.ExecContext(ctx, `CREATE TRIGGER fail_cache_days_delete BEFORE DELETE ON cache_days
			BEGIN SELECT RAISE(ABORT, 'injected rollback'); END`)
		check(t, err)
		t.Cleanup(func() { raw.ExecContext(context.Background(), "DROP TRIGGER IF EXISTS fail_cache_days_delete") })

		dropped, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		if err == nil {
			t.Fatal("expected ExpireCache to fail on trigger")
		}
		if dropped != 0 {
			t.Fatalf("ExpireCache returned dropped=%d on rollback, want 0", dropped)
		}
		sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
		if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "old", "v"); err != nil {
			t.Fatalf("rolled-back entry missing: %v", err)
		}
	})
}

func TestExpireCacheLostEntriesQueryPlan(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, _ func() *store.Store) {
		if s.Postgres() {
			t.Skip("SQLite EXPLAIN QUERY PLAN check")
		}
		ctx := t.Context()
		check(t, s.EnsureCacheIndexes(ctx))
		rows, err := raw.QueryContext(ctx, "EXPLAIN QUERY PLAN DELETE FROM cache_entries WHERE lost_since > 0 AND lost_since <= 100 AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)")
		check(t, err)
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			check(t, rows.Scan(&id, &parent, &notused, &detail))
			plan.WriteString(detail)
			plan.WriteByte('\n')
		}
		check(t, rows.Err())
		if !strings.Contains(plan.String(), "cache_entries_lost") {
			t.Fatalf("guarded lost_entries plan does not use cache_entries_lost:\n%s", plan.String())
		}
	})
}

func openPGExpire(t *testing.T) (*store.Store, *sql.DB) {
	t.Helper()
	t.Parallel()
	u := storetest.PostgresURL(t)
	s, err := store.Open(t.Context(), u, "")
	check(t, err)
	t.Cleanup(func() { s.Close() })
	raw, closeRaw := openRawDB(t, s, u, "")
	t.Cleanup(closeRaw)
	raw.SetMaxOpenConns(8)
	return s, raw
}

func waitForPGLockWait(t *testing.T, ctx context.Context, raw *sql.DB, queryLike string, done <-chan struct {
	dropped int64
	err     error
}) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		var n int
		check(t, raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND state = 'active' AND wait_event_type = 'Lock'
			  AND query LIKE $1`, queryLike).Scan(&n))
		if n > 0 {
			return
		}
		select {
		case res := <-done:
			t.Fatalf("ExpireCache finished before waiting on lock (dropped=%d, err=%v)", res.dropped, res.err)
		default:
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for ExpireCache lock wait matching %q", queryLike)
}

func TestExpireCachePGConcurrentLostRevivalByRowLock(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	c.save(t, s, c.upload("u1", "1", "refs/heads/main", "revived"), "d-revived", 10)
	c.save(t, s, c.upload("u2", "1", "refs/heads/main", "still-lost"), "d-lost", 10)
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
	dropped, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)
	if dropped != 0 {
		t.Fatalf("initial expire dropped %d, want 0", dropped)
	}
	c.pass(2 * time.Hour)

	// Hold a row lock on the revived entry and insert its blob without clearing
	// lost_since. ExpireCache must wait for the row lock and then revalidate
	// NOT EXISTS against a fresh READ COMMITTED snapshot.
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	var id int64
	check(t, tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE key = 'revived' FOR UPDATE").Scan(&id))
	_, err = tx.ExecContext(ctx, "INSERT INTO cache_blobs (digest, agent_id, tier, size, unused_since) VALUES ('d-revived', 'agt', 'ssd', 10, 0)")
	check(t, err)

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%FOR UPDATE%", done)
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 1 {
		t.Fatalf("dropped = %d, want 1 (only still-lost)", res.dropped)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "revived", "v"); err != nil {
		t.Fatalf("revived entry was deleted: %v", err)
	}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "still-lost", "v"); err == nil {
		t.Fatal("still-lost entry should have been deleted")
	}
	var lostSince int64
	check(t, raw.QueryRowContext(ctx, "SELECT lost_since FROM cache_entries WHERE id = $1", id).Scan(&lostSince))
	if lostSince != 0 {
		t.Fatalf("revived entry lost_since = %d, want 0", lostSince)
	}
}

func TestExpireCachePGConcurrentLostRevivalDigestSwap(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	c.save(t, s, c.upload("u1", "1", "refs/heads/main", "swapped"), "d-old", 10)
	c.save(t, s, c.upload("u2", "1", "refs/heads/main", "live"), "d-live", 10)
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
		Full:  true,
		Blobs: []api.BlobState{{Digest: "d-live", Tier: "ssd", Size: 10}},
	}))
	_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)
	c.pass(2 * time.Hour)

	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "UPDATE cache_entries SET digest = 'd-live' WHERE key = 'swapped'")
	check(t, err)

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%FOR UPDATE%", done)
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 0 {
		t.Fatalf("dropped = %d, want 0", res.dropped)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	got, err := s.CacheEntry(ctx, api.CacheActions, sc, "swapped", "v")
	check(t, err)
	if got.Digest != "d-live" {
		t.Fatalf("swapped entry digest = %q, want d-live", got.Digest)
	}
}

func TestExpireCachePGConcurrentPutInventoryRevival(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	c.save(t, s, c.upload("u1", "1", "refs/heads/main", "revived"), "d-revived", 10)
	c.save(t, s, c.upload("u2", "1", "refs/heads/main", "still-lost"), "d-lost", 10)
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
	_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)
	c.pass(2 * time.Hour)

	// FOR KEY SHARE blocks ExpireCache's FOR UPDATE while still allowing
	// PutInventory's FOR KEY SHARE to pass through and commit d-revived.
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	var id int64
	check(t, tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE key = 'revived' FOR KEY SHARE").Scan(&id))

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%FOR UPDATE%", done)
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
		Blobs: []api.BlobState{{Digest: "d-revived", Tier: "ssd", Size: 10}},
	}))
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 1 {
		t.Fatalf("dropped = %d, want 1", res.dropped)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "revived", "v"); err != nil {
		t.Fatalf("revived entry was deleted after PutInventory committed: %v", err)
	}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "still-lost", "v"); err == nil {
		t.Fatal("still-lost entry should have been deleted")
	}
	var lostSince int64
	check(t, raw.QueryRowContext(ctx, "SELECT lost_since FROM cache_entries WHERE id = $1", id).Scan(&lostSince))
	if lostSince != 0 {
		t.Fatalf("revived entry lost_since = %d, want 0", lostSince)
	}
}

func TestExpireCachePGConcurrentSameIDCapacityRefresh(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	e1 := c.save(t, s, c.upload("u1", "1", "refs/heads/main", "k1"), "d1", 40)
	c.pass(time.Hour)
	c.save(t, s, c.upload("u2", "1", "refs/heads/main", "k2"), "d2", 40)
	c.pass(time.Hour)

	// Refresh k1 (same ID) to be newest while holding its row lock uncommitted.
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "UPDATE cache_entries SET used_at = $1, digest = 'd1-new' WHERE id = $2", c.now.UnixMilli(), e1.ID)
	check(t, err)

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 50, 10)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%HAVING SUM(size)%FOR UPDATE%", done)
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 1 {
		t.Fatalf("dropped = %d, want 1 (only k2)", res.dropped)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	got, err := s.CacheEntry(ctx, api.CacheActions, sc, "k1", "v")
	check(t, err)
	if got.ID != e1.ID || got.Digest != "d1-new" {
		t.Fatalf("refreshed k1 = %+v, want id=%d digest=d1-new", got, e1.ID)
	}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "k2", "v"); err == nil {
		t.Fatal("older k2 should have been evicted")
	}
}

func TestExpireCachePGConcurrentSameIDSizeShrink(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	e1 := c.save(t, s, c.upload("u1", "1", "refs/heads/main", "k1"), "d1", 40)
	c.pass(time.Hour)
	c.save(t, s, c.upload("u2", "1", "refs/heads/main", "k2"), "d2", 40)
	c.pass(time.Hour)

	// Shrink k1 (same ID) so total size drops to 50 <= maxBytes (50).
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "UPDATE cache_entries SET size = 10 WHERE id = $1", e1.ID)
	check(t, err)

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 50, 10)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%HAVING SUM(size)%FOR UPDATE%", done)
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 0 {
		t.Fatalf("dropped = %d, want 0 after same-ID size shrink", res.dropped)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "k1", "v"); err != nil {
		t.Fatalf("k1 missing: %v", err)
	}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "k2", "v"); err != nil {
		t.Fatalf("k2 missing: %v", err)
	}
}

func TestExpireCachePGConcurrentExpireAndMutations(t *testing.T) {
	s, _ := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	for r := range 3 {
		repoID := fmt.Sprint(r + 1)
		for k := range 4 {
			key := fmt.Sprint("k", k)
			d := fmt.Sprintf("d-%d-%d", r, k)
			c.save(t, s, c.upload(fmt.Sprintf("u-%d-%d", r, k), repoID, "refs/heads/main", key), d, 30)
		}
	}
	// Mark some entries lost.
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
	_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)
	c.pass(2 * time.Hour)

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 3 {
		wg.Go(func() {
			for range 10 {
				if _, err := s.ExpireCache(ctx, c.now.Add(-48*time.Hour), 60, 2); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 10 {
			if err := s.PutInventory(ctx, "agt", api.InventoryRequest{
				Blobs: []api.BlobState{{Digest: fmt.Sprintf("d-%d-0", i%3), Tier: "ssd", Size: 30}},
			}); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Go(func() {
		for i := range 10 {
			repoID := fmt.Sprint(i%3 + 1)
			u := &store.CacheUpload{
				ID: fmt.Sprintf("rep-%d", i), Agent: "agt", Instance: "ins", RepoID: repoID,
				Until: c.now.Add(6 * time.Hour), Replace: true,
				Entry: api.CacheEntry{Kind: api.CacheActions, Repo: "name/" + repoID, Scope: "refs/heads/main", Key: "k0", Version: "v"},
			}
			if err := s.ReserveCache(ctx, u); err != nil {
				errs <- err
				return
			}
			if _, err := s.CommitCache(ctx, u.ID, u.Instance, u.Agent, fmt.Sprintf("d-%d-0", i%3), 30); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent cache error: %v", err)
	}
}

func TestCommitCachePGLocksEntriesInIDOrder(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	// Row A has the smaller id (target key to replace); row B has the larger id
	// (lost entry sharing the digest CommitCache will commit).
	rowA := c.save(t, s, c.upload("uA", "1", "refs/heads/main", "target"), "d-old", 30)
	rowB := c.save(t, s, c.upload("uB", "1", "refs/heads/main", "lost-other"), "d-shared", 30)
	if rowA.ID >= rowB.ID {
		t.Fatalf("expected rowA.ID (%d) < rowB.ID (%d)", rowA.ID, rowB.ID)
	}

	// Mark both entries lost so rowB matches (digest = $1 AND lost_since > 0).
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
	_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)

	u := &store.CacheUpload{
		ID: "uReplace", Agent: "agt", Instance: "ins", RepoID: "1",
		Until: c.now.Add(6 * time.Hour), Replace: true,
		Entry: api.CacheEntry{Kind: api.CacheActions, Repo: "name/1", Scope: "refs/heads/main", Key: "target", Version: "v"},
	}
	check(t, s.ReserveCache(ctx, u))

	// Hold rowA like expireCachePG does (A before B).
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	var id int64
	check(t, tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE id = $1 FOR UPDATE", rowA.ID).Scan(&id))

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		_, err := s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-shared", 42)
		done <- struct {
			dropped int64
			err     error
		}{err: err}
	}()

	// Wait until CommitCache blocks on rowA.
	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%FOR NO KEY UPDATE%", done)

	// Because CommitCache locks A and B together in ORDER BY id, it must wait
	// on A without holding B. Otherwise expireCachePG locking A->B deadlocks.
	if err := tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE id = $1 FOR UPDATE NOWAIT", rowB.ID).Scan(&id); err != nil {
		t.Fatalf("rowB was already locked by CommitCache while waiting on rowA (deadlock risk): %v", err)
	}
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)

	var digest string
	var lostSince int64
	check(t, raw.QueryRowContext(ctx, "SELECT digest, lost_since FROM cache_entries WHERE id = $1", rowA.ID).Scan(&digest, &lostSince))
	if digest != "d-shared" || lostSince != 0 {
		t.Fatalf("rowA digest=%q lost_since=%d, want d-shared and 0", digest, lostSince)
	}
}

func TestExpireCachePGCrossPhaseCommitCacheLockOrder(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	// rowA (smaller id) is fresh and live, only touched by Phase 5 (over-budget repo).
	// rowB (larger id) is expired (Phase 1) and lost (Phase 3).
	rowA := c.save(t, s, c.upload("uA", "1", "refs/heads/main", "target"), "d-a", 40)
	rowB := c.save(t, s, c.upload("uB", "1", "refs/heads/main", "expired-lost"), "d-shared", 40)
	if rowA.ID >= rowB.ID {
		t.Fatalf("expected rowA.ID (%d) < rowB.ID (%d)", rowA.ID, rowB.ID)
	}
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
		Full:  true,
		Blobs: []api.BlobState{{Digest: "d-a", Tier: "ssd", Size: 40}},
	}))
	_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)
	c.pass(2 * time.Hour)
	_, err = raw.ExecContext(ctx, "UPDATE cache_entries SET used_at = $1 WHERE id = $2", c.now.UnixMilli(), rowA.ID)
	check(t, err)
	_, err = raw.ExecContext(ctx, "UPDATE cache_entries SET used_at = $1 WHERE id = $2", c.now.Add(-48*time.Hour).UnixMilli(), rowB.ID)
	check(t, err)

	// Hold rowA like CommitCache does (A before B).
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	var id int64
	check(t, tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE id = $1 FOR UPDATE", rowA.ID).Scan(&id))

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 50, 10)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%HAVING SUM(size)%FOR UPDATE%", done)

	// ExpireCache must lock rowA before rowB across all phases. Previously Phase 1
	// locked rowB before Phase 5 waited on rowA, deadlocking against CommitCache.
	if err := tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE id = $1 FOR UPDATE NOWAIT", rowB.ID).Scan(&id); err != nil {
		t.Fatalf("rowB was already locked by ExpireCache while waiting on rowA (cross-phase deadlock): %v", err)
	}
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 1 {
		t.Fatalf("dropped = %d, want 1 (only rowB)", res.dropped)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "target", "v"); err != nil {
		t.Fatalf("rowA missing after expire: %v", err)
	}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "expired-lost", "v"); err == nil {
		t.Fatal("rowB should have been deleted")
	}
}

func TestExpireCachePGCrossPhasePutInventoryLockOrder(t *testing.T) {
	s, raw := openPGExpire(t)
	ctx, c := t.Context(), newClock(s)

	// rowA (smaller id) is a revived lost entry (Phase 2).
	// rowB (larger id) is an expired lost entry (Phase 1 / Phase 3).
	rowA := c.save(t, s, c.upload("uA", "1", "refs/heads/main", "revived"), "d-revived", 10)
	rowB := c.save(t, s, c.upload("uB", "1", "refs/heads/main", "expired-lost"), "d-expired", 10)
	if rowA.ID >= rowB.ID {
		t.Fatalf("expected rowA.ID (%d) < rowB.ID (%d)", rowA.ID, rowB.ID)
	}
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true}))
	_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
	check(t, err)
	c.pass(2 * time.Hour)
	check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
		Blobs: []api.BlobState{{Digest: "d-revived", Tier: "ssd", Size: 10}},
	}))
	_, err = raw.ExecContext(ctx, "UPDATE cache_entries SET used_at = $1 WHERE id = $2", c.now.Add(-48*time.Hour).UnixMilli(), rowB.ID)
	check(t, err)

	// Hold rowA like PutInventory does (A before B).
	tx, err := raw.BeginTx(ctx, nil)
	check(t, err)
	defer tx.Rollback()
	var id int64
	check(t, tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE id = $1 FOR UPDATE", rowA.ID).Scan(&id))

	done := make(chan struct {
		dropped int64
		err     error
	}, 1)
	go func() {
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		done <- struct {
			dropped int64
			err     error
		}{n, err}
	}()

	waitForPGLockWait(t, ctx, raw, "%FROM cache_entries%HAVING SUM(size)%FOR UPDATE%", done)

	// Previously Phase 1 locked rowB before Phase 2 waited on rowA, deadlocking
	// against PutInventory locking lost entries in ORDER BY id FOR KEY SHARE.
	if err := tx.QueryRowContext(ctx, "SELECT id FROM cache_entries WHERE id = $1 FOR KEY SHARE NOWAIT", rowB.ID).Scan(&id); err != nil {
		t.Fatalf("rowB was already locked by ExpireCache while waiting on rowA (cross-phase deadlock): %v", err)
	}
	check(t, tx.Commit())

	res := <-done
	check(t, res.err)
	if res.dropped != 1 {
		t.Fatalf("dropped = %d, want 1 (only rowB)", res.dropped)
	}
	var lostSince int64
	check(t, raw.QueryRowContext(ctx, "SELECT lost_since FROM cache_entries WHERE id = $1", rowA.ID).Scan(&lostSince))
	if lostSince != 0 {
		t.Fatalf("rowA lost_since = %d, want 0", lostSince)
	}
	sc := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
	if _, err := s.CacheEntry(ctx, api.CacheActions, sc, "expired-lost", "v"); err == nil {
		t.Fatal("rowB should have been deleted")
	}
}

func TestCacheBlobsPGLockOrder(t *testing.T) {
	t.Run("expire_locks_blobs_in_digest_agent_order", func(t *testing.T) {
		s, raw := openPGExpire(t)
		ctx, c := t.Context(), newClock(s)

		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{
			Blobs: []api.BlobState{
				{Digest: "d-a", Tier: "ssd", Size: 10},
				{Digest: "d-z", Tier: "ssd", Size: 10},
			},
		}))

		tx, err := raw.BeginTx(ctx, nil)
		check(t, err)
		defer tx.Rollback()
		var got string
		check(t, tx.QueryRowContext(ctx, "SELECT digest FROM cache_blobs WHERE digest = 'd-a' AND agent_id = 'agt' FOR NO KEY UPDATE").Scan(&got))

		done := make(chan struct {
			dropped int64
			err     error
		}, 1)
		go func() {
			n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
			done <- struct {
				dropped int64
				err     error
			}{n, err}
		}()

		waitForPGLockWait(t, ctx, raw, "%FROM cache_blobs%ORDER BY digest, agent_id%FOR NO KEY UPDATE%", done)

		if err := tx.QueryRowContext(ctx, "SELECT digest FROM cache_blobs WHERE digest = 'd-z' AND agent_id = 'agt' FOR NO KEY UPDATE NOWAIT").Scan(&got); err != nil {
			t.Fatalf("d-z was already locked by ExpireCache while waiting on d-a: %v", err)
		}
		check(t, tx.Commit())

		res := <-done
		check(t, res.err)
		var unusedA, unusedZ int64
		check(t, raw.QueryRowContext(ctx, "SELECT unused_since FROM cache_blobs WHERE digest = 'd-a' AND agent_id = 'agt'").Scan(&unusedA))
		check(t, raw.QueryRowContext(ctx, "SELECT unused_since FROM cache_blobs WHERE digest = 'd-z' AND agent_id = 'agt'").Scan(&unusedZ))
		if unusedA == 0 || unusedZ == 0 {
			t.Fatalf("unused_since = (%d, %d), want both > 0", unusedA, unusedZ)
		}
	})

	t.Run("commit_locks_blobs_in_agent_order", func(t *testing.T) {
		s, raw := openPGExpire(t)
		ctx, c := t.Context(), newClock(s)

		check(t, s.PutInventory(ctx, "agt-a", api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: "d-blob", Tier: "ssd", Size: 10}},
		}))
		check(t, s.PutInventory(ctx, "agt-z", api.InventoryRequest{
			Blobs: []api.BlobState{{Digest: "d-blob", Tier: "ssd", Size: 10}},
		}))
		_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 100)
		check(t, err)

		u := &store.CacheUpload{
			ID: "u-blob", Agent: "agt-z", Instance: "ins", RepoID: "1",
			Until: c.now.Add(6 * time.Hour), Replace: true,
			Entry: api.CacheEntry{Kind: api.CacheActions, Repo: "name/1", Scope: "refs/heads/main", Key: "k", Version: "v"},
		}
		check(t, s.ReserveCache(ctx, u))

		tx, err := raw.BeginTx(ctx, nil)
		check(t, err)
		defer tx.Rollback()
		var agt string
		check(t, tx.QueryRowContext(ctx, "SELECT agent_id FROM cache_blobs WHERE digest = 'd-blob' AND agent_id = 'agt-a' FOR NO KEY UPDATE").Scan(&agt))

		done := make(chan struct {
			dropped int64
			err     error
		}, 1)
		go func() {
			_, err := s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-blob", 10)
			done <- struct {
				dropped int64
				err     error
			}{err: err}
		}()

		waitForPGLockWait(t, ctx, raw, "%FROM cache_blobs%ORDER BY agent_id%FOR NO KEY UPDATE%", done)

		if err := tx.QueryRowContext(ctx, "SELECT agent_id FROM cache_blobs WHERE digest = 'd-blob' AND agent_id = 'agt-z' FOR NO KEY UPDATE NOWAIT").Scan(&agt); err != nil {
			t.Fatalf("agt-z was already locked by CommitCache while waiting on agt-a: %v", err)
		}
		check(t, tx.Commit())

		res := <-done
		check(t, res.err)
		var unusedA, unusedZ int64
		check(t, raw.QueryRowContext(ctx, "SELECT unused_since FROM cache_blobs WHERE digest = 'd-blob' AND agent_id = 'agt-a'").Scan(&unusedA))
		check(t, raw.QueryRowContext(ctx, "SELECT unused_since FROM cache_blobs WHERE digest = 'd-blob' AND agent_id = 'agt-z'").Scan(&unusedZ))
		if unusedA != 0 || unusedZ != 0 {
			t.Fatalf("unused_since = (%d, %d), want both 0", unusedA, unusedZ)
		}
	})
}
