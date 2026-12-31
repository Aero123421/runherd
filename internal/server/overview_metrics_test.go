package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/store"
)

func TestOverviewSingleRepoOverThousandJobs(t *testing.T) {
	s := adminWorld(t)
	ctx, now := t.Context(), time.Now().UTC()
	// Add 1,050 open jobs to acme/app (in addition to the 1 running job in adminWorld).
	const extraQueued = 1050
	for i := range extraQueued {
		st := api.JobQueued
		if i%10 == 0 {
			st = api.JobAssigned
		}
		adminCheck(t, s.db.PutJob(ctx, &store.Job{
			ID: fmt.Sprintf("job_many_%04d", i), ScaleSetID: "set_acme", TargetID: "tgt_acme",
			RequestID: int64(1000 + i), Label: "runherd-linux", Repo: "acme/app",
			State: st, QueuedAt: now.Add(-time.Duration(i) * time.Millisecond),
		}))
	}
	// Case-duplicate repository targets must not double-count.
	o := adminGet[api.Overview](t, s.person(api.RoleViewer, "acme/app", "ACME/APP"), "overview")
	if o.Queued != extraQueued || o.Running != 1 {
		t.Fatalf("overview = {Queued:%d Running:%d}, want {%d 1}", o.Queued, o.Running, extraQueued)
	}
}

func TestOverviewExcludesRunnerDoneAndGoneTargets(t *testing.T) {
	s := adminWorld(t)
	ctx, now := t.Context(), time.Now().UTC()

	// Mark job_run's VM as RunnerDone=true while still InstanceRunning.
	var runVMID string
	for _, i := range s.fleet.Instances(nil) {
		if i.JobID == "job_run" {
			runVMID = i.ID
			break
		}
	}
	if runVMID == "" {
		t.Fatal("job_run VM not found")
	}
	adminCheck(t, s.fleet.Finished(ctx, runVMID))

	// Add a Gone target with a queued job for an impossible size (no macos machine in adminWorld).
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_gone", Kind: "github", App: "main", Name: "gone-org", URL: "https://github.com/gone-org", Gone: true, CreatedAt: now}))
	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_gone_mac", TargetID: "tgt_gone", Label: "runherd-macos"}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_gone_mac", ScaleSetID: "set_gone_mac", TargetID: "tgt_gone", RequestID: 50, Label: "runherd-macos", Repo: "gone-org/repo", State: api.JobQueued, QueuedAt: now}))

	// Admin overview: only job_site is running; gone-org produces no stuck-job problem.
	admin := adminGet[api.Overview](t, s.person(api.RoleViewer), "overview")
	if admin.Running != 1 {
		t.Errorf("admin overview Running = %d, want 1", admin.Running)
	}
	for _, target := range admin.Targets {
		if target.Name == "acme" && target.Running != 0 {
			t.Errorf("acme target Running = %d, want 0 after RunnerDone", target.Running)
		}
		if target.Name == "me/site" && target.Running != 1 {
			t.Errorf("me/site target Running = %d, want 1", target.Running)
		}
	}
	for _, p := range admin.Problems {
		if p.Subject == "gone-org" {
			t.Errorf("unexpected problem for gone target: %+v", p)
		}
	}
	// Active target me/site still reports its stuck macos job.
	hasActiveStuck := false
	for _, p := range admin.Problems {
		if p.Subject == "me/site" && strings.Contains(p.Message, "runherd-macos") {
			hasActiveStuck = true
		}
	}
	if !hasActiveStuck {
		t.Errorf("expected stuck-job problem for active target me/site, got %+v", admin.Problems)
	}

	// Single-repo viewer for acme/app also sees RunnerDone VM as not running.
	single := adminGet[api.Overview](t, s.person(api.RoleViewer, "acme/app"), "overview")
	if single.Running != 0 {
		t.Errorf("single-repo overview Running = %d, want 0 after RunnerDone", single.Running)
	}

	// Single-repo viewer for gone-org/repo ignores jobs on Gone target.
	goneRepo := adminGet[api.Overview](t, s.person(api.RoleViewer, "gone-org/repo"), "overview")
	if goneRepo.Queued != 0 || goneRepo.Running != 0 {
		t.Errorf("gone-org/repo overview = {Queued:%d Running:%d}, want {0 0}", goneRepo.Queued, goneRepo.Running)
	}
}

func TestAdminClockIsolatedPerHost(t *testing.T) {
	var offsetA, offsetB time.Duration
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", time.Now().Add(offsetA).UTC().Format(http.TimeFormat))
	}))
	defer serverA.Close()
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", time.Now().Add(offsetB).UTC().Format(http.TimeFormat))
	}))
	defer serverB.Close()

	s := startServer(t)
	client := &http.Client{Transport: s.admin.outside.watch(http.DefaultTransport)}
	do := func(url string) {
		t.Helper()
		r, err := http.NewRequestWithContext(context.Background(), "GET", url, nil)
		adminCheck(t, err)
		resp, err := client.Do(r)
		adminCheck(t, err)
		resp.Body.Close()
	}

	// Server A agrees with us, server B is an hour ahead (we are behind).
	// Interleaved answers from A must not reset B's skew counter.
	offsetA, offsetB = 0, time.Hour
	do(serverB.URL)
	do(serverA.URL)
	do(serverB.URL)
	do(serverA.URL)
	if got := s.admin.outside.problems(); len(got) != 0 {
		t.Fatalf("after 2 skewed answers from B: %+v", got)
	}
	do(serverB.URL)
	do(serverA.URL) // must not clear B's alert
	got := s.admin.outside.problems()
	if len(got) != 1 || !strings.Contains(got[0].Message, "behind of GitHub's") {
		t.Fatalf("after 3 skewed answers from B: %+v", got)
	}

	// Server A skewed in the opposite direction does not overwrite B's direction.
	offsetA = -time.Hour
	do(serverA.URL)
	do(serverA.URL)
	do(serverA.URL)
	got = s.admin.outside.problems()
	if len(got) != 2 {
		t.Fatalf("expected 2 isolated clock problems, got %+v", got)
	}
	var ahead, behind bool
	for _, p := range got {
		ahead = ahead || strings.Contains(p.Message, "ahead of GitHub's")
		behind = behind || strings.Contains(p.Message, "behind of GitHub's")
	}
	if !ahead || !behind {
		t.Fatalf("expected both ahead and behind problems, got %+v", got)
	}

	// Recovering B clears only B's problem.
	offsetB = 0
	do(serverB.URL)
	got = s.admin.outside.problems()
	if len(got) != 1 || !strings.Contains(got[0].Message, "ahead of GitHub's") {
		t.Fatalf("after B recovers: %+v", got)
	}

	// Default port normalization.
	if a, b := adminClockHost(httptest.NewRequest("GET", "https://GHES.Example.com:443/api", nil).URL),
		adminClockHost(httptest.NewRequest("GET", "https://ghes.example.com/api", nil).URL); a != b {
		t.Errorf("host normalization mismatch: %q vs %q", a, b)
	}
}

func TestMetricsUsesCacheTotals(t *testing.T) {
	s := adminWorld(t)
	adminCheck(t, s.db.CountCache(t.Context(), map[string]store.CacheCount{"acme/app": {Hits: 7, Misses: 3}}))
	// Ensure a live VM exists and metricsNow gathers cleanly matching CacheSummary.
	_, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux-small", TargetID: "tgt_acme", ScaleSetID: "set_acme"})
	adminCheck(t, err)

	r := prometheus.NewRegistry()
	r.MustRegister(metricsNow{t.Context(), adminAPI{s.Server}})
	families, err := r.Gather()
	adminCheck(t, err)
	got := map[string]float64{}
	for _, f := range families {
		switch f.GetName() {
		case "runherd_cache_entries", "runherd_cache_bytes", "runherd_cache_hits_total", "runherd_cache_misses_total":
			got[f.GetName()] = f.GetMetric()[0].GetGauge().GetValue()
			if f.GetMetric()[0].GetCounter() != nil {
				got[f.GetName()] = f.GetMetric()[0].GetCounter().GetValue()
			}
		}
	}
	if got["runherd_cache_entries"] != 3 || got["runherd_cache_bytes"] != 300 || got["runherd_cache_hits_total"] != 7 || got["runherd_cache_misses_total"] != 3 {
		t.Fatalf("cache metrics = %v", got)
	}
}
