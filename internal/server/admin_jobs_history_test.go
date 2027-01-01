package server

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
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
