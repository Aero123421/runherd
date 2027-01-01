package server

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

func TestAdminJobsHistorySurvivesScaleSetRemoval(t *testing.T) {
	ctx := t.Context()
	s := startServer(t)
	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_acme", Kind: "github", App: "main", Name: "acme", URL: "https://github.com/acme"}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_site", Kind: "github", App: "main", Name: "me/site", URL: "https://github.com/me/site"}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_other", Kind: "github", App: "main", Name: "acme-other", URL: "https://github.com/acme-other"}))

	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_old", TargetID: "tgt_acme", Label: "linux-old"}))
	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_keep", TargetID: "tgt_acme", Label: "linux-keep"}))
	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_site_old", TargetID: "tgt_site", Label: "linux-old"}))
	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_other", TargetID: "tgt_other", Label: "linux-keep"}))

	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_acme_old", ScaleSetID: "set_old", TargetID: "tgt_acme", RequestID: 1, Label: "linux-old", Repo: "acme/app", State: api.JobCompleted, QueuedAt: base.Add(1 * time.Minute), FinishedAt: base.Add(2 * time.Minute)}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_acme_keep", ScaleSetID: "set_keep", TargetID: "tgt_acme", RequestID: 2, Label: "linux-keep", Repo: "acme/lib", State: api.JobCompleted, QueuedAt: base.Add(2 * time.Minute), FinishedAt: base.Add(3 * time.Minute)}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_site_old", ScaleSetID: "set_site_old", TargetID: "tgt_site", RequestID: 1, Label: "linux-old", Repo: "me/site", State: api.JobCompleted, QueuedAt: base.Add(3 * time.Minute), FinishedAt: base.Add(4 * time.Minute)}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_other", ScaleSetID: "set_other", TargetID: "tgt_other", RequestID: 1, Label: "linux-keep", Repo: "acme-other/app", State: api.JobCompleted, QueuedAt: base.Add(4 * time.Minute), FinishedAt: base.Add(5 * time.Minute)}))

	orgViewer := s.person(api.RoleOperator, "acme")
	siteViewer := s.person(api.RoleOperator, "me/site")
	repoViewer := s.person(api.RoleViewer, "acme/app")
	globalAdmin := s.person(api.RoleAdmin)

	jobIDs := func(t *testing.T, got []api.Job) []string {
		t.Helper()
		out := make([]string, len(got))
		for i, j := range got {
			out[i] = j.ID
		}
		return out
	}
	assertIDs := func(t *testing.T, name string, got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, got, want)
			}
		}
	}

	assertIDs(t, "before removal org", jobIDs(t, adminGet[[]api.Job](t, orgViewer, "jobs")), []string{"job_acme_keep", "job_acme_old"})

	// Remove retired scale sets (as worker.remove/forget does).
	adminCheck(t, s.db.DeleteScaleSet(ctx, "set_old"))
	adminCheck(t, s.db.DeleteScaleSet(ctx, "set_site_old"))

	assertIDs(t, "after removal org", jobIDs(t, adminGet[[]api.Job](t, orgViewer, "jobs")), []string{"job_acme_keep", "job_acme_old"})
	assertIDs(t, "after removal site", jobIDs(t, adminGet[[]api.Job](t, siteViewer, "jobs")), []string{"job_site_old"})
	assertIDs(t, "after removal single repo", jobIDs(t, adminGet[[]api.Job](t, repoViewer, "jobs")), []string{"job_acme_old"})
	assertIDs(t, "after removal global", jobIDs(t, adminGet[[]api.Job](t, globalAdmin, "jobs")), []string{"job_other", "job_site_old", "job_acme_keep", "job_acme_old"})

	// Detail endpoint agrees with list.
	if d := adminGet[api.JobDetail](t, orgViewer, "jobs/job_acme_old"); d.ID != "job_acme_old" || d.Target != "acme" {
		t.Fatalf("detail = %+v, want job_acme_old for acme", d)
	}
	// Deleted scale set must not reappear as active target label.
	for _, tgt := range adminGet[[]api.Target](t, orgViewer, "targets") {
		if tgt.ID == "tgt_acme" {
			assertIDs(t, "active labels", tgt.Labels, []string{"linux-keep"})
		}
	}

	// Filter, repo, and limit continue to work cleanly.
	assertIDs(t, "filtered state+limit", jobIDs(t, adminGet[[]api.Job](t, orgViewer, "jobs?state=completed&limit=1")), []string{"job_acme_keep"})
	assertIDs(t, "filtered repo", jobIDs(t, adminGet[[]api.Job](t, orgViewer, "jobs?repo=ACME/APP")), []string{"job_acme_old"})

	// Re-add the same label under a new scale set ID and add a new completed job.
	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_new", TargetID: "tgt_acme", Label: "linux-old"}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_acme_new", ScaleSetID: "set_new", TargetID: "tgt_acme", RequestID: 1, Label: "linux-old", Repo: "acme/app", State: api.JobCompleted, QueuedAt: base.Add(10 * time.Minute), FinishedAt: base.Add(11 * time.Minute)}))
	assertIDs(t, "after label re-add", jobIDs(t, adminGet[[]api.Job](t, orgViewer, "jobs")), []string{"job_acme_new", "job_acme_keep", "job_acme_old"})

	// Flood another target with newer jobs; acme's history including deleted set stays visible.
	for i := range 120 {
		adminCheck(t, s.db.PutJob(ctx, &store.Job{
			ID: fmt.Sprintf("job_other_%03d", i), ScaleSetID: "set_other", TargetID: "tgt_other",
			RequestID: int64(10 + i), Label: "linux-keep", Repo: "acme-other/app",
			State: api.JobCompleted, QueuedAt: base.Add(time.Duration(20+i) * time.Minute),
		}))
	}
	assertIDs(t, "after other flood", jobIDs(t, adminGet[[]api.Job](t, orgViewer, "jobs")), []string{"job_acme_new", "job_acme_keep", "job_acme_old"})

	// Reopening the existing SQLite database preserves full queryability with no migration.
	reopened, err := store.Open(ctx, "", filepath.Join(s.cfg.DataDir, store.File))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.JobsFor(ctx, store.JobFilter{States: []api.JobState{api.JobCompleted}}, []string{"tgt_acme"}, nil, []string{"acme"})
	if err != nil {
		t.Fatal(err)
	}
	var reopenedIDs []string
	for _, j := range got {
		reopenedIDs = append(reopenedIDs, j.ID)
	}
	assertIDs(t, "reopened DB", reopenedIDs, []string{"job_acme_new", "job_acme_keep", "job_acme_old"})
}

func TestAdminJobsHostFilterAndNormalization(t *testing.T) {
	ctx := t.Context()
	s := startServer(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Host A (github.com), Host B (ghes.example.com active + retired with :443), Host C (non-default port :8443).
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_a", Kind: "github", App: "a", Name: "teamkit", URL: "https://github.com/teamkit"}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_b1", Kind: "github", App: "b", Name: "ghes-teamkit", URL: "https://ghes.example.com/teamkit"}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_b2", Kind: "github", App: "b", Name: "ghes-retired", URL: "https://GHES.EXAMPLE.COM:443/teamkit#deleted-1", Gone: true}))
	adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_c", Kind: "github", App: "c", Name: "ghes-8443", URL: "https://ghes.example.com:8443/teamkit"}))

	// One older job on Host A, one retired job + 105 newer jobs on Host B, one on Host C, one legacy empty TargetID.
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_a", ScaleSetID: "sa", TargetID: "tgt_a", RequestID: 1, Label: "linux", Repo: "teamkit/iris", State: api.JobCompleted, QueuedAt: base.Add(1 * time.Minute), FinishedAt: base.Add(2 * time.Minute)}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_b_retired", ScaleSetID: "sb_old", TargetID: "tgt_b2", RequestID: 1, Label: "linux", Repo: "teamkit/iris", State: api.JobCompleted, QueuedAt: base.Add(2 * time.Minute), FinishedAt: base.Add(3 * time.Minute)}))
	for i := range 105 {
		adminCheck(t, s.db.PutJob(ctx, &store.Job{
			ID: fmt.Sprintf("job_b_%03d", i), ScaleSetID: "sb", TargetID: "tgt_b1", RequestID: int64(i + 2),
			Label: "linux", Repo: "teamkit/iris", State: api.JobCompleted,
			QueuedAt: base.Add(time.Duration(10+i) * time.Minute), FinishedAt: base.Add(time.Duration(11+i) * time.Minute),
		}))
	}
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_c", ScaleSetID: "sc", TargetID: "tgt_c", RequestID: 1, Label: "linux", Repo: "teamkit/iris", State: api.JobCompleted, QueuedAt: base.Add(200 * time.Minute), FinishedAt: base.Add(201 * time.Minute)}))
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_legacy", ScaleSetID: "sleg", TargetID: "", RequestID: 1, Label: "linux", Repo: "teamkit/iris", State: api.JobCompleted, QueuedAt: base.Add(202 * time.Minute), FinishedAt: base.Add(203 * time.Minute)}))

	admin := s.person(api.RoleAdmin)
	scopedIris := s.person(api.RoleViewer, "teamkit/iris")
	scopedOther := s.person(api.RoleViewer, "other/repo")

	// Reject malformed or non-origin host filters.
	for _, bad := range []string{
		"ftp://github.com",
		"not-a-url",
		"https://github.com/teamkit",
		"https://github.com?x=1",
		"https://user@github.com",
		"https://github.com%23frag",
		"%20https://github.com",
	} {
		if err := adminDo(t, admin, http.MethodGet, "jobs?host="+bad, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Fatalf("host=%q err = %v, want bad_request", bad, err)
		}
	}

	// Host A must remain visible even though Host B has 105 newer jobs.
	for _, tc := range []struct {
		name string
		who  *httpjson.Client
		path string
	}{
		{"admin normalized", admin, "jobs?limit=100&repo=teamkit/iris&host=https://GITHUB.COM:443"},
		{"scoped viewer", scopedIris, "jobs?limit=100&repo=teamkit/iris&host=https://github.com"},
	} {
		got := adminGet[[]api.Job](t, tc.who, tc.path)
		if len(got) != 1 || got[0].ID != "job_a" || got[0].Host != "https://github.com" {
			t.Fatalf("%s = %+v, want only job_a on https://github.com", tc.name, got)
		}
	}

	// Host B aggregates active and retired targets sharing the same normalized origin,
	// excluding Host C (:8443) and legacy TargetID=="" in multi-host mode.
	gotB := adminGet[[]api.Job](t, admin, "jobs?limit=200&repo=teamkit/iris&host=https://ghes.example.com")
	if len(gotB) != 106 {
		t.Fatalf("host B len = %d, want 106 (105 active + 1 retired)", len(gotB))
	}
	var sawRetired bool
	for _, j := range gotB {
		if j.Host != "https://ghes.example.com" || j.ID == "job_a" || j.ID == "job_c" || j.ID == "job_legacy" {
			t.Fatalf("unexpected job in host B: %+v", j)
		}
		if j.ID == "job_b_retired" {
			sawRetired = true
		}
	}
	if !sawRetired {
		t.Fatalf("host B omitted retired target job_b_retired")
	}

	// Non-default port stays isolated.
	gotC := adminGet[[]api.Job](t, admin, "jobs?repo=teamkit/iris&host=https://ghes.example.com:8443")
	if len(gotC) != 1 || gotC[0].ID != "job_c" || gotC[0].Host != "https://ghes.example.com:8443" {
		t.Fatalf("host C = %+v, want only job_c", gotC)
	}

	// Unknown origin returns empty slice, never widens scope.
	if got := adminGet[[]api.Job](t, admin, "jobs?host=https://unknown.example.com"); len(got) != 0 {
		t.Fatalf("unknown host = %+v, want empty", got)
	}
	// Scoped caller for another repo cannot see teamkit/iris via host filter.
	if got := adminGet[[]api.Job](t, scopedOther, "jobs?repo=teamkit/iris&host=https://github.com"); len(got) != 0 {
		t.Fatalf("scopedOther = %+v, want empty", got)
	}

	// Legacy no-host query still returns across hosts (including legacy job_legacy).
	gotLegacyAll := adminGet[[]api.Job](t, admin, "jobs?limit=5&repo=teamkit/iris")
	if gotLegacyAll[0].ID != "job_legacy" || gotLegacyAll[1].ID != "job_c" {
		t.Fatalf("unfiltered newest = %+v, want job_legacy then job_c", gotLegacyAll[:2])
	}

	// Single-host mode: legacy empty TargetID merges with the sole GitHub origin.
	sSingle := startServer(t)
	adminCheck(t, sSingle.db.PutTarget(ctx, &store.Target{ID: "tgt_1", Kind: "github", App: "main", Name: "acme", URL: "https://github.com/acme"}))
	adminCheck(t, sSingle.db.PutTarget(ctx, &store.Target{ID: "tgt_2", Kind: "github", App: "main", Name: "acme/web", URL: "https://GITHUB.COM:443/acme/web"}))
	adminCheck(t, sSingle.db.PutJob(ctx, &store.Job{ID: "j_t1", ScaleSetID: "s1", TargetID: "tgt_1", RequestID: 1, Repo: "acme/web", State: api.JobCompleted, QueuedAt: base}))
	adminCheck(t, sSingle.db.PutJob(ctx, &store.Job{ID: "j_t2", ScaleSetID: "s2", TargetID: "tgt_2", RequestID: 2, Repo: "acme/web", State: api.JobCompleted, QueuedAt: base.Add(time.Minute)}))
	adminCheck(t, sSingle.db.PutJob(ctx, &store.Job{ID: "j_empty", ScaleSetID: "s_old", TargetID: "", RequestID: 3, Repo: "acme/web", State: api.JobCompleted, QueuedAt: base.Add(2 * time.Minute)}))
	const filtered = "jobs?repo=acme/web&host=https://github.com"
	for _, client := range []*httpjson.Client{sSingle.person(api.RoleAdmin), sSingle.person(api.RoleViewer, "acme/web")} {
		got := adminGet[[]api.Job](t, client, filtered)
		if len(got) != 3 || got[0].ID != "j_empty" {
			t.Fatalf("single host = %+v, want legacy job followed by two targets", got)
		}
	}
	if got := adminGet[[]api.Job](t, sSingle.person(api.RoleViewer, "other/repo"), filtered); len(got) != 0 {
		t.Fatalf("unrelated viewer got %+v", got)
	}
}
