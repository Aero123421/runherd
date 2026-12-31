package store_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestCacheTotals(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		entries, bytes, hits, misses, err := s.CacheTotals(ctx, 1)
		check(t, err)
		if entries != 0 || bytes != 0 || hits != 0 || misses != 0 {
			t.Fatalf("empty CacheTotals = (%d, %d, %d, %d)", entries, bytes, hits, misses)
		}

		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		s.SetNow(func() time.Time { return now })

		// Yesterday's hits/misses should be excluded for days=1.
		s.SetNow(func() time.Time { return now.Add(-24 * time.Hour) })
		check(t, s.CountCache(ctx, map[string]store.CacheCount{"acme/a": {Hits: 10, Misses: 5}}))
		s.SetNow(func() time.Time { return now })
		check(t, s.CountCache(ctx, map[string]store.CacheCount{
			"acme/a": {Hits: 3, Misses: 1},
			"acme/b": {Hits: 2, Misses: 4},
		}))

		for n, repo := range []string{"acme/a", "acme/a", "acme/b"} {
			id := fmt.Sprintf("u%d", n)
			check(t, s.ReserveCache(ctx, &store.CacheUpload{
				ID: id, Agent: "agt", Instance: "ins", RepoID: repo, Until: now.Add(time.Hour),
				Entry: api.CacheEntry{Kind: api.CacheActions, Repo: repo, Scope: "refs/heads/main", Key: id, Version: "v"},
			}))
			_, err := s.CommitCache(ctx, id, "ins", "agt", fmt.Sprintf("d%d", n), int64((n+1)*100))
			check(t, err)
		}

		entries, bytes, hits, misses, err = s.CacheTotals(ctx, 1)
		check(t, err)
		sum, err := s.CacheSummary(ctx, 1)
		check(t, err)
		if entries != int64(sum.Entries) || bytes != sum.Bytes || hits != sum.Hits || misses != sum.Misses {
			t.Fatalf("CacheTotals = (%d, %d, %d, %d), want matching CacheSummary %+v", entries, bytes, hits, misses, sum)
		}
		if entries != 3 || bytes != 600 || hits != 5 || misses != 5 {
			t.Fatalf("CacheTotals = (%d, %d, %d, %d), want (3, 600, 5, 5)", entries, bytes, hits, misses)
		}

		_, _, hits2, misses2, err := s.CacheTotals(ctx, 2)
		check(t, err)
		if hits2 != 15 || misses2 != 10 {
			t.Fatalf("CacheTotals(2) hits/misses = (%d, %d), want (15, 10)", hits2, misses2)
		}
	})
}

func TestCountRepoJobs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		now := time.Now().UTC()

		empty, err := s.CountRepoJobs(ctx, nil)
		check(t, err)
		if len(empty.Queued) != 0 || len(empty.Running) != 0 {
			t.Fatalf("empty CountRepoJobs = %+v", empty)
		}

		const queuedTotal = 1050
		for i := range queuedTotal {
			st := api.JobQueued
			if i%5 == 0 {
				st = api.JobAssigned
			}
			check(t, s.PutJob(ctx, &store.Job{
				ID: fmt.Sprintf("q-%04d", i), ScaleSetID: "set_a", RequestID: int64(i + 1),
				State: st, Repo: "Acme/App", QueuedAt: now.Add(-time.Duration(i) * time.Second),
			}))
		}
		for _, j := range []*store.Job{
			{ID: "run-1", ScaleSetID: "set_a", RequestID: 2001, State: api.JobRunning, Repo: "acme/app", InstanceID: "ins-1", QueuedAt: now},
			{ID: "run-2", ScaleSetID: "set_a", RequestID: 2002, State: api.JobRunning, Repo: "ACME/APP", InstanceID: "ins-1", QueuedAt: now}, // duplicate instance
			{ID: "run-3", ScaleSetID: "set_a", RequestID: 2003, State: api.JobRunning, Repo: "acme/app", InstanceID: "", QueuedAt: now},      // empty instance
			{ID: "run-4", ScaleSetID: "set_b", RequestID: 2004, State: api.JobRunning, Repo: "acme/app", InstanceID: "ins-2", QueuedAt: now},
			{ID: "done-1", ScaleSetID: "set_a", RequestID: 2005, State: api.JobCompleted, Repo: "acme/app", InstanceID: "ins-3", QueuedAt: now, FinishedAt: now},
			{ID: "other-1", ScaleSetID: "set_b", RequestID: 2006, State: api.JobQueued, Repo: "other/repo", QueuedAt: now},
		} {
			check(t, s.PutJob(ctx, j))
		}

		got, err := s.CountRepoJobs(ctx, []string{"acme/app", "ACME/APP", ""})
		check(t, err)
		if got.Queued["set_a"] != queuedTotal || got.Queued["set_b"] != 0 {
			t.Fatalf("queued = %v, want set_a=%d", got.Queued, queuedTotal)
		}
		if len(got.Running) != 2 {
			t.Fatalf("running = %+v, want 2 distinct entries", got.Running)
		}
		seen := map[store.RepoRunningJob]bool{}
		for _, r := range got.Running {
			seen[r] = true
		}
		if !seen[store.RepoRunningJob{ScaleSetID: "set_a", InstanceID: "ins-1"}] || !seen[store.RepoRunningJob{ScaleSetID: "set_b", InstanceID: "ins-2"}] {
			t.Fatalf("running = %+v", got.Running)
		}

		// Also verify multi-chunk lookup (> 500 repos).
		many := make([]string, 550)
		for i := range many {
			many[i] = fmt.Sprintf("org/r%04d", i)
		}
		many[520] = "other/repo"
		chunked, err := s.CountRepoJobs(ctx, many)
		check(t, err)
		if chunked.Queued["set_b"] != 1 {
			t.Fatalf("chunked queued = %v, want set_b=1", chunked.Queued)
		}
	})
}

func TestCountJobsUsesStateIndexSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), store.File)
	s, err := store.Open(t.Context(), "", path)
	check(t, err)
	defer s.Close()

	db, err := sql.Open("sqlite", path)
	check(t, err)
	defer db.Close()

	rows, err := db.QueryContext(t.Context(),
		"EXPLAIN QUERY PLAN SELECT scale_set_id, state, COUNT(*) FROM jobs WHERE state IN ('queued', 'assigned', 'running') GROUP BY scale_set_id, state",
	)
	check(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		check(t, rows.Scan(&id, &parent, &notUsed, &detail))
		plan = append(plan, detail)
	}
	check(t, rows.Err())
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "jobs_state") {
		t.Fatalf("CountJobs query plan did not use jobs_state index:\n%s", joined)
	}
}
