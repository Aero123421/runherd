package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

func TestAdminUsageDurationsPricingAndScope(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	s := startServer(t, func(c *config.Server) {
		c.Sizes = map[string]config.Size{
			"rh-linux": {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"rh-macos": {OS: api.MacOS, Arch: api.ARM64, CPU: 4, Memory: 8 * config.GiB, Disk: 100 * config.GiB},
			"free":     {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"unknown":  {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
		}
		c.Pricing = config.Pricing{
			Currency: "USD",
			RoundTo:  config.Duration(time.Minute),
			Exclude:  []string{"acme/public-secret"},
			Rates: map[string]config.Rate{
				"rh-linux": 16_000, // $0.016/min
				"rh-macos": 62_000, // $0.062/min
				"free":     0,      // explicitly priced at 0
			},
		}
	})
	s.admin.usage.now = func() time.Time { return now }

	// Two GitHub hosts + one retired target with #deleted fragment.
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_acme", Kind: "github", Name: "acme", URL: "https://github.com/acme"}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_ghes", Kind: "github", Name: "ghes-acme", URL: "https://ghes.example.com/acme#deleted-1"}))

	// Warm VM claimed for acme/website: 2h warm idle should NOT be charged to repo.
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_warm_claimed", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceGone, Report: &api.JobReport{Repository: "acme/website"},
		CreatedAt:  now.Add(-3 * time.Hour),
		PlacedAt:   now.Add(-3 * time.Hour),
		ReadyAt:    now.Add(-3*time.Hour + 10*time.Second),
		AssignedAt: now.Add(-1*time.Hour + 10*time.Second), // 2h idle
		StartedAt:  now.Add(-1*time.Hour + 15*time.Second),
		FinishedAt: now.Add(-1*time.Hour + 76*time.Second), // 61s exec -> 2m billed ($0.032)
		GoneAt:     now.Add(-1*time.Hour + 78*time.Second),
	}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_web", ScaleSetID: "set_deleted", TargetID: "tgt_acme", RequestID: 1,
		Label: "rh-linux", Repo: "acme/website", State: api.JobCompleted, Result: "succeeded",
		InstanceID: "ins_warm_claimed",
		QueuedAt:   now.Add(-1 * time.Hour),
		StartedAt:  now.Add(-1*time.Hour + 15*time.Second),
		FinishedAt: now.Add(-1*time.Hour + 76*time.Second),
	}))

	// Reopened job: earlier failed VM + retry VM -> 2 VMs in vm_seconds, 1 billed job.
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_retry_1", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceGone, Failed: true, Report: &api.JobReport{Repository: "Acme/Website"},
		CreatedAt: now.Add(-50 * time.Minute),
		PlacedAt:  now.Add(-50 * time.Minute), ReadyAt: now.Add(-50*time.Minute + 5*time.Second),
		AssignedAt: now.Add(-50*time.Minute + 5*time.Second), FinishedAt: now.Add(-50*time.Minute + 25*time.Second),
		GoneAt: now.Add(-50*time.Minute + 25*time.Second),
	}))
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_retry_2", Purpose: api.PurposeGitHub, Size: "rh-macos", TargetID: "tgt_acme",
		State: api.InstanceGone, Report: &api.JobReport{Repository: "acme/website"},
		CreatedAt: now.Add(-45 * time.Minute),
		PlacedAt:  now.Add(-45 * time.Minute), ReadyAt: now.Add(-45*time.Minute + 5*time.Second),
		AssignedAt: now.Add(-45*time.Minute + 5*time.Second), StartedAt: now.Add(-45*time.Minute + 6*time.Second),
		FinishedAt: now.Add(-45*time.Minute + 18*time.Second), // 12s exec -> 1m billed ($0.062)
		GoneAt:     now.Add(-45*time.Minute + 20*time.Second),
	}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_retry", ScaleSetID: "set_deleted", TargetID: "tgt_acme", RequestID: 2,
		Label: "rh-macos", Repo: "acme/website", State: api.JobCompleted, Result: "failed",
		InstanceID: "ins_retry_2",
		QueuedAt:   now.Add(-50 * time.Minute), StartedAt: now.Add(-45*time.Minute + 6*time.Second),
		FinishedAt: now.Add(-45*time.Minute + 18*time.Second),
	}))

	// Unstarted canceled job -> 0s, $0.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_cancel", ScaleSetID: "set_deleted", TargetID: "tgt_acme", RequestID: 3,
		Label: "rh-linux", Repo: "acme/website", State: api.JobCompleted, Result: "canceled",
		QueuedAt: now.Add(-40 * time.Minute), FinishedAt: now.Add(-39 * time.Minute),
	}))

	// Hook-refused fork job -> 0s, $0, VM goes to unassigned overhead.
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_refused", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceGone, Report: &api.JobReport{Repository: "acme/website", Refused: "fork"},
		CreatedAt: now.Add(-35 * time.Minute),
		PlacedAt:  now.Add(-35 * time.Minute), FinishedAt: now.Add(-34 * time.Minute), GoneAt: now.Add(-34 * time.Minute),
	}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_refused", ScaleSetID: "set_deleted", TargetID: "tgt_acme", RequestID: 4,
		Label: "rh-linux", Repo: "acme/website", State: api.JobCompleted, Result: "failed",
		InstanceID: "ins_refused", QueuedAt: now.Add(-35 * time.Minute), FinishedAt: now.Add(-34 * time.Minute),
	}))

	// Unpriced size & explicit zero rate in sibling hidden repo acme/internal.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_unpriced", ScaleSetID: "set_other", TargetID: "tgt_acme", RequestID: 5,
		Label: "unknown", Repo: "acme/internal", State: api.JobCompleted, Result: "succeeded",
		QueuedAt: now.Add(-30 * time.Minute), StartedAt: now.Add(-29 * time.Minute), FinishedAt: now.Add(-28 * time.Minute),
	}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_free", ScaleSetID: "set_other", TargetID: "tgt_acme", RequestID: 6,
		Label: "free", Repo: "acme/internal", State: api.JobCompleted, Result: "succeeded",
		QueuedAt: now.Add(-27 * time.Minute), StartedAt: now.Add(-26 * time.Minute), FinishedAt: now.Add(-25 * time.Minute),
	}))

	// Excluded repo (name must never leak in UsagePricing).
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_excl", ScaleSetID: "set_other", TargetID: "tgt_acme", RequestID: 7,
		Label: "rh-linux", Repo: "acme/public-secret", State: api.JobCompleted, Result: "succeeded",
		QueuedAt: now.Add(-24 * time.Minute), StartedAt: now.Add(-23 * time.Minute), FinishedAt: now.Add(-22 * time.Minute),
	}))

	// Same repo name on GHES must remain separate.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_ghes", ScaleSetID: "set_ghes", TargetID: "tgt_ghes", RequestID: 1,
		Label: "rh-linux", Repo: "acme/website", State: api.JobCompleted, Result: "succeeded",
		QueuedAt: now.Add(-20 * time.Minute), StartedAt: now.Add(-19 * time.Minute), FinishedAt: now.Add(-18 * time.Minute),
	}))

	// Unmatched warm VM and failed-before-job GitHub VM.
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_warm_idle", Purpose: api.PurposeWarm, Size: "rh-linux",
		State: api.InstanceGone, CreatedAt: now.Add(-10 * time.Minute), PlacedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-5 * time.Minute), GoneAt: now.Add(-5 * time.Minute),
	}))
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_fail_boot", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceGone, Failed: true, CreatedAt: now.Add(-8 * time.Minute), PlacedAt: now.Add(-8 * time.Minute), FinishedAt: now.Add(-7 * time.Minute), GoneAt: now.Add(-7 * time.Minute),
	}))

	// GitLab VMs in two groups.
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_gl_1", Purpose: api.PurposeGitLab, Group: "acme/runners", Size: "rh-linux",
		State: api.InstanceGone, CreatedAt: now.Add(-15 * time.Minute), PlacedAt: now.Add(-15 * time.Minute), FinishedAt: now.Add(-10 * time.Minute), GoneAt: now.Add(-10 * time.Minute),
	}))
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_gl_2", Purpose: api.PurposeGitLab, Group: "other/runners", Size: "rh-linux",
		State: api.InstanceGone, CreatedAt: now.Add(-12 * time.Minute), PlacedAt: now.Add(-12 * time.Minute), FinishedAt: now.Add(-10 * time.Minute), GoneAt: now.Add(-10 * time.Minute),
	}))

	admin := s.person(api.RoleAdmin)
	scoped := s.person(api.RoleViewer, "acme/website")
	gitlab := s.person(api.RoleGitLab)

	// GitLab token denied.
	if err := adminDo(t, gitlab, http.MethodGet, "usage", nil); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Fatalf("gitlab usage err = %v, want forbidden", err)
	}
	// Invalid query params rejected.
	for _, path := range []string{"usage?window=1y", "usage?sort=bogus", "usage?limit=0", "usage?limit=201"} {
		if err := adminDo(t, admin, http.MethodGet, path, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Fatalf("%s err = %v, want bad_request", path, err)
		}
	}

	u := adminGet[api.UsageResponse](t, admin, "usage?window=24h&sort=cost&limit=2")
	if u.Pricing == nil || u.Pricing.Currency != "USD" || u.Pricing.RoundToSeconds != 60 || u.Pricing.MinDurationSeconds != 60 {
		t.Fatalf("pricing = %+v", u.Pricing)
	}
	// Verify Total covers all 4 repo buckets (github.com website, ghes website, internal, public-secret).
	if u.Total.Repos != 4 {
		t.Fatalf("total.repos = %d, want 4 (%+v)", u.Total.Repos, u.Repos)
	}
	if u.OtherRepos == nil || u.OtherRepos.Repos != 2 {
		t.Fatalf("other_repos = %+v, want 2 repos", u.OtherRepos)
	}
	// 2m ($0.032) + 1m ($0.062) + ghes 1m ($0.016) = $0.110 -> "0.11"
	if u.Total.Cost != "0.11" || u.Total.CostMicros != 110_000 {
		t.Fatalf("total cost = %q (%d), want 0.11 (110000)", u.Total.Cost, u.Total.CostMicros)
	}
	if u.Total.UnpricedJobs != 1 || u.Total.ExcludedJobs != 1 || u.Total.RefusedJobs != 1 {
		t.Fatalf("total coverage = %+v", u.Total)
	}
	if u.Overhead == nil || u.Overhead.WarmIdleSeconds != 7200+300 || u.Overhead.FailedBeforeJobVMs != 1 || u.Overhead.UnassignedVMs != 3 {
		t.Fatalf("overhead = %+v", u.Overhead)
	}
	// Top repo is github.com acme/website (case-merged Acme/Website).
	web := u.Repos[0]
	if web.Repo != "acme/website" || web.Host != "https://github.com" || web.Jobs != 2 || web.VMs != 3 || web.ExecutionSeconds != 73 || web.VMSeconds != 123 || web.Cost != "0.09" {
		t.Fatalf("web repo = %+v", web)
	}
	if len(u.GitLab) != 2 {
		t.Fatalf("gitlab = %+v, want 2 groups", u.GitLab)
	}

	// Verify explicit "0" rate is marked Priced=true while "unknown" is Priced=false,
	// and per-size counts match repo pricing classification.
	var sawFree, sawUnknown, sawLinux, sawMac bool
	for _, sz := range u.Sizes {
		switch sz.Size {
		case "free":
			sawFree = true
			if !sz.Priced || sz.Rate != "0" || sz.Cost != "0.00" || sz.PricedJobs != 1 || sz.UnpricedJobs != 0 || sz.ExcludedJobs != 0 {
				t.Fatalf("free size = %+v", sz)
			}
		case "unknown":
			sawUnknown = true
			if sz.Priced || sz.PricedJobs != 0 || sz.UnpricedJobs != 1 || sz.ExcludedJobs != 0 {
				t.Fatalf("unknown size = %+v", sz)
			}
		case "rh-linux":
			sawLinux = true
			if !sz.Priced || sz.Jobs != 3 || sz.PricedJobs != 2 || sz.UnpricedJobs != 0 || sz.ExcludedJobs != 1 {
				t.Fatalf("rh-linux size = %+v", sz)
			}
		case "rh-macos":
			sawMac = true
			if !sz.Priced || sz.Jobs != 1 || sz.PricedJobs != 1 || sz.UnpricedJobs != 0 || sz.ExcludedJobs != 0 {
				t.Fatalf("rh-macos size = %+v", sz)
			}
		}
	}
	if !sawFree || !sawUnknown || !sawLinux || !sawMac {
		t.Fatalf("missing sizes in %+v", u.Sizes)
	}

	// Verify scoped viewer sees only acme/website, no overhead, no other GitLab groups,
	// and never sees excluded repo name anywhere.
	su := adminGet[api.UsageResponse](t, scoped, "usage?window=24h")
	if su.Overhead != nil {
		t.Fatalf("scoped caller saw overhead: %+v", su.Overhead)
	}
	if len(su.GitLab) != 0 {
		t.Fatalf("scoped caller saw gitlab groups: %+v", su.GitLab)
	}
	if su.Total.Repos != 2 || su.Total.UnpricedJobs != 0 || su.Total.ExcludedJobs != 0 {
		t.Fatalf("scoped total = %+v, want 2 website repos (github.com + ghes), 0 unpriced, 0 excluded", su.Total)
	}
	if strings.Contains(fmt.Sprintf("%+v", su), "public-secret") || strings.Contains(fmt.Sprintf("%+v", su), "internal") {
		t.Fatalf("scoped response leaked hidden repo names: %+v", su)
	}
}

func TestAdminUsageCoalescedCacheAndCachePrefix(t *testing.T) {
	ctx := t.Context()
	s := startServer(t)
	var c usageCache
	c.ttl = 5 * time.Second
	var loads atomic.Int32
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.load(ctx, "7d", func(_ context.Context, _ time.Time) (*usageSnapshot, error) {
				loads.Add(1)
				<-gate
				return &usageSnapshot{window: "7d"}, nil
			})
			if err != nil {
				t.Errorf("load: %v", err)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	if got := loads.Load(); got != 1 {
		t.Fatalf("coalesced loads = %d, want 1", got)
	}

	// Cache entries prefix query param on admin API.
	now := time.Now().UTC()
	for i, k := range []string{"npm-one", "npm-two", "go-mod", "npm spaced"} {
		id := fmt.Sprintf("up%d", i)
		e := api.CacheEntry{Kind: api.CacheActions, Repo: "acme/app", Scope: "refs/heads/main", Key: k, Version: "v"}
		adminCheck(t, s.db.ReserveCache(ctx, &store.CacheUpload{ID: id, Agent: "a", Instance: "i", RepoID: "r", Until: now.Add(time.Hour), Entry: e}))
		_, err := s.db.CommitCache(ctx, id, "i", "a", fmt.Sprintf("d%d", i), 10)
		adminCheck(t, err)
	}
	admin := s.person(api.RoleAdmin)
	got := adminGet[[]api.CacheEntry](t, admin, "cache/entries?repo=acme/app&prefix=npm-&limit=10")
	if len(got) != 2 {
		t.Fatalf("filtered entries = %+v, want 2", got)
	}
	const spaced = "cache/entries?repo=acme/app&prefix=npm%20"
	if got := adminGet[[]api.CacheEntry](t, admin, spaced); len(got) != 1 || got[0].Key != "npm spaced" {
		t.Fatalf("trailing space lost: %+v", got)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		for _, bad := range []string{strings.Repeat("日", 171), "%00", "%FF"} {
			if err := adminDo(t, admin, method, "cache/entries?repo=acme/app&prefix="+bad, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
				t.Fatalf("%s accepted invalid prefix: %v", method, err)
			}
		}
	}
	if err := adminDo(t, admin, http.MethodGet, "cache/entries?repo=acme/app&prefix="+strings.Repeat("a", 513), nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("long prefix err = %v, want bad_request", err)
	}
}

func TestAdminUsageReviewFixes(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	s := startServer(t, func(c *config.Server) {
		c.Sizes = map[string]config.Size{
			"rh-linux": {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"unknown":  {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
		}
		c.Pricing = config.Pricing{
			Currency: "USD",
			RoundTo:  config.Duration(time.Minute),
			Rates:    map[string]config.Rate{"rh-linux": 16_000}, // $0.016/min
		}
	})
	s.admin.usage.now = func() time.Time { return now }
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_acme", Kind: "github", Name: "acme", URL: "https://github.com/acme"}))

	// Finding 3: completed refused fork job & StartLocal job whose VMs are still ending (GoneAt zero).
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_end_refused", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceEnding, Report: &api.JobReport{Repository: "acme/only-refused", Refused: "fork"},
		CreatedAt: now.Add(-3 * time.Hour), PlacedAt: now.Add(-3 * time.Hour),
		ReadyAt:    now.Add(-3*time.Hour + 10*time.Second),
		AssignedAt: now.Add(-1*time.Hour + 10*time.Second), // 2h warm idle
		FinishedAt: now.Add(-1*time.Hour + 25*time.Second), // 10s boot + 15s active
	}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_end_refused", ScaleSetID: "s1", TargetID: "tgt_acme", RequestID: 1,
		Label: "rh-linux", Repo: "acme/only-refused", State: api.JobCompleted, Result: "failed",
		InstanceID: "ins_end_refused", QueuedAt: now.Add(-1 * time.Hour),
		StartedAt: now.Add(-1*time.Hour + 12*time.Second), FinishedAt: now.Add(-1*time.Hour + 25*time.Second),
	}))
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_end_local", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceEnding, Report: &api.JobReport{Repository: "acme/website"},
		CreatedAt: now.Add(-50 * time.Minute), PlacedAt: now.Add(-50 * time.Minute),
		ReadyAt:    now.Add(-50*time.Minute + 5*time.Second),
		AssignedAt: now.Add(-50*time.Minute + 5*time.Second),
		StartedAt:  now.Add(-50*time.Minute + 6*time.Second),
		FinishedAt: now.Add(-50*time.Minute + 36*time.Second), // 30s server-clock exec -> 1m billed ($0.016)
	}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_end_local", ScaleSetID: "s1", TargetID: "tgt_acme", RequestID: 2,
		Label: "rh-linux", Repo: "acme/website", State: api.JobCompleted, Result: "succeeded",
		InstanceID: "ins_end_local", StartLocal: true,
		QueuedAt: now.Add(-50 * time.Minute), FinishedAt: now.Add(-50*time.Minute + 36*time.Second),
	}))

	// Finding 4a: reopened job where attempt 1 VM has JobID set and Report == nil.
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{
		ID: "ins_retry_no_report", Purpose: api.PurposeGitHub, Size: "rh-linux", TargetID: "tgt_acme",
		State: api.InstanceGone, Failed: true, JobID: "job_end_local",
		CreatedAt: now.Add(-55 * time.Minute), PlacedAt: now.Add(-55 * time.Minute),
		ReadyAt:    now.Add(-55*time.Minute + 4*time.Second),
		AssignedAt: now.Add(-55*time.Minute + 4*time.Second),
		FinishedAt: now.Add(-55*time.Minute + 24*time.Second),
		GoneAt:     now.Add(-55*time.Minute + 24*time.Second),
	}))

	// Finding 4c: repo with only an unstarted "gone" job -> omitted from Repos and Total.Repos.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_unstarted_gone", ScaleSetID: "s1", TargetID: "tgt_acme", RequestID: 3,
		Label: "rh-linux", Repo: "acme/only-canceled", State: api.JobCompleted, Result: "gone",
		QueuedAt: now.Add(-45 * time.Minute), FinishedAt: now.Add(-44 * time.Minute),
	}))

	// Finding 5: legacy TargetID=="" job for same single-host repo merges cleanly with deterministic casing.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_legacy_same_sec", ScaleSetID: "s_old", TargetID: "", RequestID: 4,
		Label: "rh-linux", Repo: "Acme/Website", State: api.JobCompleted, Result: "succeeded",
		QueuedAt: now.Add(-40 * time.Minute), StartedAt: now.Add(-39 * time.Minute), FinishedAt: now.Add(-39 * time.Minute), // Finding 6a: same-second -> min_duration 60s
	}))

	// Finding 6a: unknown-duration StartLocal started job with no VM -> unpriced_jobs == 1.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_local_no_vm", ScaleSetID: "s1", TargetID: "tgt_acme", RequestID: 5,
		Label: "rh-linux", Repo: "acme/website", State: api.JobCompleted, Result: "succeeded",
		StartLocal: true, QueuedAt: now.Add(-35 * time.Minute),
		StartedAt: now.Add(-34*time.Minute - 20*time.Second), FinishedAt: now.Add(-34 * time.Minute),
	}))

	admin := s.person(api.RoleAdmin)
	scoped := s.person(api.RoleViewer, "acme/website")

	u := adminGet[api.UsageResponse](t, admin, "usage?window=24h")
	// Only acme/website has jobs > 0 or vms > 0; only-refused and only-canceled are omitted.
	if u.Total.Repos != 1 || len(u.Repos) != 1 {
		t.Fatalf("total.repos = %d, repos = %+v, want 1 (Acme/Website)", u.Total.Repos, u.Repos)
	}
	if u.Total.RefusedJobs != 1 || u.Total.CanceledJobs != 1 {
		t.Fatalf("refused/canceled = %d/%d, want 1/1", u.Total.RefusedJobs, u.Total.CanceledJobs)
	}
	// Warm idle from ending refused VM (2h = 7200s) goes to WarmIdleSeconds; boot (10s) + active (15s) to UnassignedVMSeconds.
	if u.Overhead == nil || u.Overhead.WarmIdleSeconds != 7200 || u.Overhead.UnassignedVMSeconds != 25 || u.Overhead.UnassignedVMs != 1 {
		t.Fatalf("overhead = %+v, want warm=7200 unassigned=25s/1vm", u.Overhead)
	}
	web := u.Repos[0]
	// Merged legacy TargetID=="" ("Acme/Website", -39m) + current ("acme/website", newest at -34m) -> "acme/website" on github.com.
	if web.Repo != "acme/website" || web.Host != "https://github.com" {
		t.Fatalf("merged web repo = %q host = %q, want acme/website https://github.com", web.Repo, web.Host)
	}
	// 3 started jobs: job_end_local (30s -> 1m billed), job_legacy_same_sec (0s known -> 1m billed), job_local_no_vm (unknown -> unpriced).
	// 2 VMs: ins_end_local (36s) + ins_retry_no_report (24s) = 60s.
	if web.Jobs != 3 || web.VMs != 2 || web.ExecutionSeconds != 30 || web.VMSeconds != 60 || web.BilledSeconds != 120 || web.CostMicros != 32_000 || web.Cost != "0.03" || web.UnpricedJobs != 1 {
		t.Fatalf("web = %+v", web)
	}
	su := adminGet[api.UsageResponse](t, scoped, "usage?window=24h")
	if su.Total.Repos != 1 || su.Repos[0].VMs != 2 || su.Repos[0].VMSeconds != 60 || su.Total.RefusedJobs != 0 || su.Total.CanceledJobs != 0 {
		t.Fatalf("scoped = %+v", su)
	}
}

func TestAdminUsageScopedNotStarvedByGlobalCap(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	s := startServer(t)
	s.admin.usage.now = func() time.Time { return now }
	s.admin.usage.scanLimit = 2

	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_acme", Kind: "github", Name: "acme", URL: "https://github.com/acme"}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_other", Kind: "github", Name: "other", URL: "https://github.com/other"}))

	// Older job for acme/website inside the window.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{
		ID: "job_web", ScaleSetID: "s1", TargetID: "tgt_acme", RequestID: 1,
		Label: "linux", Repo: "acme/website", State: api.JobCompleted, Result: "succeeded",
		QueuedAt: now.Add(-2 * time.Hour), StartedAt: now.Add(-2 * time.Hour), FinishedAt: now.Add(-110 * time.Minute),
	}))
	// Flood other/noise past scanLimit=2 with newer jobs.
	for i := 1; i <= 4; i++ {
		adminCheck(t, s.db.PutJob(ctx, &store.Job{
			ID: fmt.Sprintf("job_other_%d", i), ScaleSetID: "s2", TargetID: "tgt_other", RequestID: int64(i),
			Label: "linux", Repo: "other/noise", State: api.JobCompleted, Result: "succeeded",
			QueuedAt: now.Add(-time.Duration(i*5) * time.Minute), StartedAt: now.Add(-time.Duration(i*5) * time.Minute),
			FinishedAt: now.Add(-time.Duration(i*4) * time.Minute),
		}))
	}

	admin := s.person(api.RoleAdmin)
	scoped := s.person(api.RoleViewer, "acme/website")

	au := adminGet[api.UsageResponse](t, admin, "usage?window=24h")
	if !au.Truncated || au.CoveredFrom.IsZero() {
		t.Fatalf("admin should see truncated snapshot: %+v", au)
	}
	su := adminGet[api.UsageResponse](t, scoped, "usage?window=24h")
	if su.Truncated || !su.CoveredFrom.IsZero() {
		t.Fatalf("scoped caller leaked truncation: %+v", su)
	}
	if su.Total.Repos != 1 || su.Total.Jobs != 1 || su.Repos[0].Repo != "acme/website" {
		t.Fatalf("scoped caller starved: %+v", su)
	}
}

func TestAdminUsageSizeAndOtherCostCoverage(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	minZero := config.Duration(0)

	s := startServer(t, func(c *config.Server) {
		c.Sizes = map[string]config.Size{
			"zero-ok":  {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"unk-only": {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"exc-only": {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"mixed":    {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"norate":   {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
			"norate-x": {CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB},
		}
		c.Pricing = config.Pricing{
			Currency:    "USD",
			RoundTo:     config.Duration(time.Minute),
			MinDuration: &minZero,
			Exclude:     []string{"acme/excluded"},
			Rates: map[string]config.Rate{
				"zero-ok":  100_000, // $0.10/min
				"unk-only": 100_000,
				"exc-only": 100_000,
				"mixed":    100_000,
			},
		}
	})
	s.admin.usage.now = func() time.Time { return now }
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_acme", Kind: "github", Name: "acme", URL: "https://github.com/acme"}))

	reqID := int64(0)
	put := func(id, repo, label string, start, end time.Time, startLocal bool) {
		reqID++
		adminCheck(t, s.db.PutJob(ctx, &store.Job{
			ID: id, ScaleSetID: "s1", TargetID: "tgt_acme", RequestID: reqID,
			Label: label, Repo: repo, State: api.JobCompleted, Result: "succeeded",
			StartLocal: startLocal, QueuedAt: start, StartedAt: start, FinishedAt: end,
		}))
	}
	// Exact zero (0s known with min_duration: 0).
	put("j1", "acme/app", "zero-ok", now.Add(-10*time.Minute), now.Add(-10*time.Minute), false)
	// Rate configured, unknown duration only.
	put("j2", "acme/app", "unk-only", now.Add(-9*time.Minute), now.Add(-8*time.Minute), true)
	// Rate configured, excluded only (125s).
	put("j3", "acme/excluded", "exc-only", now.Add(-15*time.Minute), now.Add(-15*time.Minute+125*time.Second), false)
	// Rate configured, mixed: 125s known ($0.30) + unknown + excluded.
	put("j4", "acme/app", "mixed", now.Add(-20*time.Minute), now.Add(-20*time.Minute+125*time.Second), false)
	put("j5", "acme/app", "mixed", now.Add(-19*time.Minute), now.Add(-18*time.Minute), true)
	put("j6", "acme/excluded", "mixed", now.Add(-17*time.Minute), now.Add(-16*time.Minute), false)
	// No rate configured: excluded only vs unpriced+excluded.
	put("j7", "acme/excluded", "norate", now.Add(-14*time.Minute), now.Add(-13*time.Minute), false)
	put("j8", "acme/app", "norate-x", now.Add(-13*time.Minute), now.Add(-12*time.Minute), false)
	put("j9", "acme/excluded", "norate-x", now.Add(-12*time.Minute), now.Add(-11*time.Minute), false)

	// Sort by cost descending with limit=1 so acme/excluded lands in OtherRepos.
	u := adminGet[api.UsageResponse](t, s.person(api.RoleAdmin), "usage?window=24h&sort=cost&limit=1")
	if u.OtherRepos == nil || u.OtherRepos.Repos != 1 || u.OtherRepos.ExcludedJobs != 4 || u.OtherRepos.UnpricedJobs != 0 {
		t.Fatalf("other_repos = %+v, want 1 repo with 4 excluded jobs", u.OtherRepos)
	}
	bySize := map[string]api.UsageSize{}
	for _, sz := range u.Sizes {
		bySize[sz.Size] = sz
	}
	want := map[string]struct {
		priced                         bool
		pricedJobs, unpriced, excluded int
		cost                           string
		billed                         int64
	}{
		"zero-ok":  {true, 1, 0, 0, "0.00", 0},
		"unk-only": {true, 0, 1, 0, "0.00", 0},
		"exc-only": {true, 0, 0, 1, "0.00", 0},
		"mixed":    {true, 1, 1, 1, "0.30", 180},
		"norate":   {false, 0, 0, 1, "", 0},
		"norate-x": {false, 0, 1, 1, "", 0},
	}
	for name, w := range want {
		got, ok := bySize[name]
		if !ok {
			t.Fatalf("missing size %q in %+v", name, u.Sizes)
		}
		if got.Priced != w.priced || got.PricedJobs != w.pricedJobs || got.UnpricedJobs != w.unpriced || got.ExcludedJobs != w.excluded || got.Cost != w.cost || got.BilledSeconds != w.billed {
			t.Fatalf("size %s = %+v, want %+v", name, got, w)
		}
	}
}
