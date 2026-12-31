package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func openCleanupTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), store.File)
	db, err := store.Open(t.Context(), "", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var cfg config.Server
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	return &Server{
		cfg: cfg,
		db:  db,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, path
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCleanupDelayRange(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 64 {
		d := cleanupDelay()
		if d < cleanupDelayMin || d >= cleanupDelayMin+cleanupDelayJitter {
			t.Fatalf("cleanupDelay() = %v, want in [%v, %v)", d, cleanupDelayMin, cleanupDelayMin+cleanupDelayJitter)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("cleanupDelay() returned no variation across 64 calls: %v", seen)
	}
}

func TestForgetEveryDelayRhythmAndShutdown(t *testing.T) {
	s, _ := openCleanupTestServer(t)
	old := time.Now().UTC().Add(-remembered - time.Hour)
	jobExists := func(id string) bool {
		_, err := s.db.Job(t.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	}

	if err := s.db.PutJob(t.Context(), &store.Job{
		ID: "job-old-1", ScaleSetID: "s1", RequestID: 1, State: api.JobCompleted, QueuedAt: old, FinishedAt: old,
	}); err != nil {
		t.Fatal(err)
	}

	// Cancel before initial delay: exits cleanly without pruning.
	earlyCtx, earlyCancel := context.WithCancel(t.Context())
	earlyDone := make(chan struct{})
	go func() {
		defer close(earlyDone)
		s.forgetEvery(earlyCtx, 30*time.Millisecond, time.Hour)
	}()
	time.Sleep(30 * time.Millisecond)
	if !jobExists("job-old-1") {
		earlyCancel()
		t.Fatal("forgetEvery pruned before firstDelay")
	}
	earlyCancel()
	select {
	case <-earlyDone:
	case <-time.After(2 * time.Second):
		t.Fatal("forgetEvery did not stop promptly on cancel before firstDelay")
	}
	if !jobExists("job-old-1") {
		t.Fatal("job-old-1 disappeared after early cancel")
	}

	// Runs after firstDelay and repeats on every.
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.forgetEvery(ctx, 40*time.Millisecond, 100*time.Millisecond)
	}()
	time.Sleep(35 * time.Millisecond)
	if !jobExists("job-old-1") {
		cancel()
		t.Fatal("forgetEvery pruned earlier than firstDelay")
	}
	waitFor(t, "first scheduled prune", func() bool { return !jobExists("job-old-1") })

	if err := s.db.PutJob(t.Context(), &store.Job{
		ID: "job-old-2", ScaleSetID: "s1", RequestID: 2, State: api.JobCompleted, QueuedAt: old, FinishedAt: old,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "repeating scheduled prune", func() bool { return !jobExists("job-old-2") })

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("forgetEvery did not stop promptly on cancel")
	}
}

func TestCacheRunDelayStatsAndShutdown(t *testing.T) {
	s, dbPath := openCleanupTestServer(t)
	s.cache.counts = map[string]store.CacheCount{}
	digest := "sha256:0000000000000000000000000000000000000000000000000000000000000001"
	now := time.Now().UTC()
	stale := now.Add(-s.cfg.Cache.Retention.D() - 2*time.Hour)
	upload := &store.CacheUpload{
		ID: "upl-1", Agent: "agt-1", Instance: "ins-1", RepoID: "repo-1",
		Entry: api.CacheEntry{Kind: api.CacheActions, Repo: "org/repo", Scope: "refs/heads/main", Key: "k1", Version: "v1"},
		Until: now.Add(time.Hour),
	}
	if err := s.db.ReserveCache(t.Context(), upload); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.CommitCache(t.Context(), "upl-1", "ins-1", "agt-1", digest, 10); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(t.Context(), "UPDATE cache_entries SET used_at = ?", stale.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	entryExists := func() bool {
		_, err := s.db.CacheEntry(t.Context(), api.CacheActions, store.CacheScope{RepoID: "repo-1", Ref: "refs/heads/main"}, "k1", "v1")
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	}
	counted := func() store.CacheCount {
		sum, err := s.db.CacheSummary(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return store.CacheCount{Hits: sum.Hits, Misses: sum.Misses}
	}

	// Cancel before firstClean: flushes stats and skips ExpireCache.
	earlyCtx, earlyCancel := context.WithCancel(t.Context())
	earlyDone := make(chan error, 1)
	s.cache.count("org/repo", 1, 0)
	go func() {
		earlyDone <- s.cache.runWithSchedule(earlyCtx, s, time.Hour, time.Hour, time.Hour)
	}()
	time.Sleep(25 * time.Millisecond)
	earlyCancel()
	select {
	case err := <-earlyDone:
		if err != nil {
			t.Fatalf("early-canceled cache run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cache run did not stop promptly on early cancel")
	}
	if got, want := counted(), (store.CacheCount{Hits: 1, Misses: 0}); got != want {
		t.Fatalf("counted after early cancel = %+v, want %+v", got, want)
	}
	if !entryExists() {
		t.Fatal("cache cleaned on early cancel before firstClean")
	}

	s.cache.count("org/repo", 2, 1)
	s.cache.warned.Store([2]string{"ins-1", "warn"}, true)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- s.cache.runWithSchedule(ctx, s, 25*time.Millisecond, 200*time.Millisecond, 150*time.Millisecond)
	}()

	// Minute stats flush runs during the initial cleanup delay, while ExpireCache waits.
	waitFor(t, "periodic stats flush before first clean", func() bool {
		return counted() == (store.CacheCount{Hits: 3, Misses: 1})
	})
	if !entryExists() {
		cancel()
		t.Fatal("cache cleaned before firstClean delay")
	}
	if _, ok := s.cache.warned.Load([2]string{"ins-1", "warn"}); !ok {
		cancel()
		t.Fatal("warned map cleared before repeating clean")
	}

	// First clean removes stale entries without clearing warned yet.
	waitFor(t, "first scheduled cache clean", func() bool { return !entryExists() })
	if _, ok := s.cache.warned.Load([2]string{"ins-1", "warn"}); !ok {
		cancel()
		t.Fatal("warned map cleared on first clean instead of repeating clean")
	}
	// Subsequent clean tick clears warned.
	waitFor(t, "repeating cache clean clearing warned", func() bool {
		_, ok := s.cache.warned.Load([2]string{"ins-1", "warn"})
		return !ok
	})

	// Shutdown flushes remaining stats cleanly.
	s.cache.count("org/repo", 3, 4)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cache run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cache run did not stop promptly on cancel")
	}
	if got, want := counted(), (store.CacheCount{Hits: 6, Misses: 5}); got != want {
		t.Fatalf("counted after shutdown = %+v, want %+v", got, want)
	}
}
