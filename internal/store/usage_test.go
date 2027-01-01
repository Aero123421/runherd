package store_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestUsageIndexesAndQueries(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		if err := s.EnsureUsageIndexes(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.EnsureUsageIndexes(ctx); err != nil {
			t.Fatal(err)
		}

		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		// Include NUL character inside Name/Reason to prove PostgreSQL does not
		// cast doc to json/jsonb.
		rows := []*store.Job{
			{ID: "job_old", ScaleSetID: "s1", TargetID: "t1", RequestID: 1, Label: "linux", Repo: "acme/a", Name: "old", State: api.JobCompleted, QueuedAt: base.Add(-48 * time.Hour), FinishedAt: base.Add(-47 * time.Hour)},
			{ID: "job_in1", ScaleSetID: "s1", TargetID: "t1", RequestID: 2, Label: "linux", Repo: "acme/a", Name: "nul\x00job", State: api.JobCompleted, QueuedAt: base.Add(-2 * time.Hour), StartedAt: base.Add(-110 * time.Minute), FinishedAt: base.Add(-100 * time.Minute)},
			{ID: "job_in2", ScaleSetID: "s1", TargetID: "t1", RequestID: 3, Label: "linux", Repo: "acme/b", Name: "recent", State: api.JobCompleted, QueuedAt: base.Add(-30 * time.Minute), StartedAt: base.Add(-25 * time.Minute), FinishedAt: base.Add(-10 * time.Minute)},
			{ID: "job_future", ScaleSetID: "s1", TargetID: "t1", RequestID: 4, Label: "linux", Repo: "acme/c", Name: "future", State: api.JobCompleted, QueuedAt: base.Add(10 * time.Minute), FinishedAt: base.Add(2 * time.Hour)},
			{ID: "job_run", ScaleSetID: "s1", TargetID: "t1", RequestID: 5, Label: "linux", Repo: "acme/d", Name: "running", State: api.JobRunning, QueuedAt: base.Add(-5 * time.Minute)},
		}
		for _, j := range rows {
			if err := s.PutJob(ctx, j); err != nil {
				t.Fatal(err)
			}
		}

		got, trunc, cov, err := s.UsageJobs(ctx, base.Add(-24*time.Hour), base, 10)
		if err != nil {
			t.Fatal(err)
		}
		if trunc || !cov.IsZero() {
			t.Fatalf("unexpected truncation: %v %v", trunc, cov)
		}
		if len(got) != 2 || got[0].ID != "job_in2" || got[1].ID != "job_in1" {
			t.Fatalf("UsageJobs = %+v, want [job_in2 job_in1]", got)
		}

		// Scan cap sets truncated + coveredFrom.
		got, trunc, cov, err = s.UsageJobs(ctx, base.Add(-24*time.Hour), base, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !trunc || len(got) != 1 || got[0].ID != "job_in2" || !cov.Equal(got[0].FinishedAt) {
			t.Fatalf("truncated UsageJobs = (%+v, %v, %v)", got, trunc, cov)
		}

		// Instances including NUL in Reason, plus a future-clock instance and an ending instance.
		ins := &store.Instance{
			ID: "ins_1", Purpose: api.PurposeGitHub, Size: "linux", TargetID: "t1",
			State: api.InstanceGone, Reason: "exit\x00ok",
			Report:    &api.JobReport{Repository: "acme/a"},
			CreatedAt: base.Add(-2 * time.Hour), PlacedAt: base.Add(-2 * time.Hour),
			FinishedAt: base.Add(-1 * time.Hour), GoneAt: base.Add(-59 * time.Minute),
		}
		insFuture := &store.Instance{
			ID: "ins_future", Purpose: api.PurposeGitHub, Size: "linux", TargetID: "t1",
			State: api.InstanceGone, Reason: "future",
			CreatedAt: base.Add(2 * time.Hour), PlacedAt: base.Add(2 * time.Hour),
			FinishedAt: base.Add(3 * time.Hour), GoneAt: base.Add(3 * time.Hour),
		}
		insEnding := &store.Instance{
			ID: "ins_ending", Purpose: api.PurposeGitHub, Size: "linux", TargetID: "t1",
			State: api.InstanceEnding, Reason: "stopping",
			Report:    &api.JobReport{Repository: "acme/a", Refused: "fork"},
			CreatedAt: base.Add(-30 * time.Minute), PlacedAt: base.Add(-30 * time.Minute),
			FinishedAt: base.Add(-25 * time.Minute),
		}
		insGL := &store.Instance{
			ID: "ins_gl", Purpose: api.PurposeGitLab, Size: "linux", Group: "acme/runners",
			State:     api.InstanceGone,
			CreatedAt: base.Add(-40 * time.Minute), PlacedAt: base.Add(-40 * time.Minute),
			FinishedAt: base.Add(-35 * time.Minute), GoneAt: base.Add(-35 * time.Minute),
		}
		for _, v := range []*store.Instance{ins, insFuture, insEnding, insGL} {
			if err := s.PutInstance(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		gotIns, iTrunc, _, err := s.UsageInstances(ctx, base.Add(-3*time.Hour), base, 10)
		if err != nil || iTrunc || len(gotIns) != 2 || gotIns[0].ID != "ins_gl" || gotIns[1].ID != "ins_1" || gotIns[1].Repository != "acme/a" {
			t.Fatalf("UsageInstances = (%+v, %v, %v)", gotIns, iTrunc, err)
		}

		// Scoped queries filter in SQL and avoid global truncation.
		sJobs, sTrunc, _, err := s.UsageJobsFor(ctx, base.Add(-24*time.Hour), base, 1, nil, []string{"acme/a"}, nil)
		if err != nil || sTrunc || len(sJobs) != 1 || sJobs[0].ID != "job_in1" {
			t.Fatalf("UsageJobsFor = (%+v, %v, %v)", sJobs, sTrunc, err)
		}
		sIns, siTrunc, _, err := s.UsageInstancesFor(ctx, base.Add(-3*time.Hour), base, 1, nil, []string{"acme/a"}, nil)
		if err != nil || siTrunc || len(sIns) != 1 || sIns[0].ID != "ins_1" {
			t.Fatalf("UsageInstancesFor repo = (%+v, %v, %v)", sIns, siTrunc, err)
		}
		sGL, sglTrunc, _, err := s.UsageInstancesFor(ctx, base.Add(-3*time.Hour), base, 1, nil, nil, []string{"acme"})
		// Two gone instances match account "acme" (ins_gl and ins_1), so limit=1 truncates.
		if err != nil || !sglTrunc || len(sGL) != 1 || sGL[0].ID != "ins_gl" {
			t.Fatalf("UsageInstancesFor account = (%+v, %v, %v)", sGL, sglTrunc, err)
		}
		// Specific group name matches only the GitLab VM.
		sGLOnly, sglOnlyTrunc, _, err := s.UsageInstancesFor(ctx, base.Add(-3*time.Hour), base, 1, nil, []string{"acme/runners"}, nil)
		if err != nil || sglOnlyTrunc || len(sGLOnly) != 1 || sGLOnly[0].ID != "ins_gl" {
			t.Fatalf("UsageInstancesFor group = (%+v, %v, %v)", sGLOnly, sglOnlyTrunc, err)
		}

		// UsageInstancesByIDs finds non-gone instances and future/old instances.
		byIDs, err := s.UsageInstancesByIDs(ctx, []string{"ins_ending", "ins_future", "missing"})
		if err != nil || len(byIDs) != 2 {
			t.Fatalf("UsageInstancesByIDs = (%+v, %v)", byIDs, err)
		}
		seenEnd := false
		for _, v := range byIDs {
			if v.ID == "ins_ending" && v.State == api.InstanceEnding && v.Refused == "fork" {
				seenEnd = true
			}
		}
		if !seenEnd {
			t.Fatalf("missing ending refused instance in %+v", byIDs)
		}
	})
}

func TestUsageQueryPlanSQLite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "plan.db")
	s, err := store.Open(t.Context(), "", p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.EnsureUsageIndexes(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query("EXPLAIN QUERY PLAN SELECT id, doc, scale_set_id, repo, instance_id, queued_at, finished_at FROM jobs WHERE state = 'completed' AND finished_at > 0 AND finished_at >= 1000 AND finished_at <= 2000 ORDER BY finished_at DESC LIMIT 100")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var a, b, c int
		var d string
		if err := rows.Scan(&a, &b, &c, &d); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&plan, d)
	}
	if !strings.Contains(plan.String(), "jobs_finished") {
		t.Fatalf("expected query plan to use jobs_finished, got:\n%s", plan.String())
	}
}

func TestCacheEntriesPrefix(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		now := time.Now().UTC()
		keys := []string{
			"Linux-node-abc",
			"Linux-node_def",
			"Linux-node%ghi",
			"linux-node-lower",
			"Linux-go-1",
			"日本語-cache-1",
			" Linux-node",
			"Linux-node suffix",
			"Linux-node \U0010ffffend",
		}
		for i, k := range keys {
			id := fmt.Sprintf("u%d", i)
			e := api.CacheEntry{Kind: api.CacheActions, Repo: "acme/app", Scope: "refs/heads/main", Key: k, Version: "v"}
			if err := s.ReserveCache(ctx, &store.CacheUpload{
				ID: id, Agent: "agt", Instance: "ins", RepoID: "r1", Until: now.Add(time.Hour), Entry: e,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CommitCache(ctx, id, "ins", "agt", fmt.Sprintf("dig-%d", i), 100); err != nil {
				t.Fatal(err)
			}
		}

		checkPrefix := func(prefix string, want ...string) {
			t.Helper()
			got, err := s.CacheEntries(ctx, "acme/app", prefix, 100)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Fatalf("prefix %q: got %d entries (%+v), want %v", prefix, len(got), got, want)
			}
			seen := map[string]bool{}
			for _, e := range got {
				seen[e.Key] = true
			}
			for _, w := range want {
				if !seen[w] {
					t.Fatalf("prefix %q: missing %q in %v", prefix, w, seen)
				}
			}
		}

		checkPrefix("", keys...)
		checkPrefix("Linux-node-", "Linux-node-abc")
		checkPrefix("Linux-node_", "Linux-node_def")
		checkPrefix("Linux-node%", "Linux-node%ghi")
		checkPrefix("linux-node-", "linux-node-lower")
		checkPrefix("Linux-node-abc", "Linux-node-abc")
		checkPrefix("日本語-", "日本語-cache-1")
		checkPrefix("missing-")
		checkPrefix(" ", " Linux-node")
		checkPrefix("Linux-node ", "Linux-node suffix", "Linux-node \U0010ffffend")
		n, err := s.PurgeCache(ctx, "acme/app", "Linux-node ")
		check(t, err)
		if n != 2 {
			t.Fatalf("purged %d entries, want 2", n)
		}
		checkPrefix("Linux-node ")
		checkPrefix("Linux-node-", "Linux-node-abc")
	})
}
