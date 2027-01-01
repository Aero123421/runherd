package store_test

import (
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestJobsFor(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		check(t, s.PutScaleSet(ctx, &store.ScaleSet{ID: "set_old", TargetID: "tgt_acme", Label: "old"}))
		check(t, s.PutScaleSet(ctx, &store.ScaleSet{ID: "set_keep", TargetID: "tgt_acme", Label: "keep"}))
		check(t, s.PutScaleSet(ctx, &store.ScaleSet{ID: "set_other", TargetID: "tgt_other", Label: "keep"}))

		jobs := []*store.Job{
			{ID: "j1", Name: "input\x00name", ScaleSetID: "set_old", TargetID: "tgt_acme", RequestID: 1, Repo: "Acme/App", State: api.JobCompleted, QueuedAt: at.Add(1 * time.Minute), FinishedAt: at.Add(2 * time.Minute)},
			{ID: "j2", ScaleSetID: "set_keep", TargetID: "tgt_acme", RequestID: 2, Repo: "acme/lib", State: api.JobCompleted, QueuedAt: at.Add(2 * time.Minute), FinishedAt: at.Add(3 * time.Minute)},
			{ID: "j3", ScaleSetID: "set_other", TargetID: "tgt_other", RequestID: 3, Repo: "acme-other/app", State: api.JobCompleted, QueuedAt: at.Add(3 * time.Minute), FinishedAt: at.Add(4 * time.Minute)},
			{ID: "j4", ScaleSetID: "set_old", TargetID: "tgt_acme", RequestID: 4, Repo: "acme/app", State: api.JobRunning, QueuedAt: at.Add(4 * time.Minute)},
			{ID: "j5", ScaleSetID: "set_legacy", TargetID: "", RequestID: 5, Repo: "acme/legacy", State: api.JobCompleted, QueuedAt: at.Add(5 * time.Minute)},
			{ID: "j6", ScaleSetID: "set_other", TargetID: "tgt_other", RequestID: 6, Repo: "other/site", State: api.JobQueued, QueuedAt: at.Add(6 * time.Minute)},
		}
		for _, j := range jobs {
			check(t, s.PutJob(ctx, j))
		}
		// Delete old scale set while keeping its jobs.
		check(t, s.DeleteScaleSet(ctx, "set_old"))

		// Upgrade a populated database, including a NUL in an unrelated
		// string field. Reopening as leader must also be idempotent.
		check(t, s.EnsureJobIndexes(ctx))
		check(t, s.EnsureJobIndexes(ctx))

		ids := func(f store.JobFilter, targetIDs, repos, accounts []string) []string {
			t.Helper()
			got, err := s.JobsFor(ctx, f, targetIDs, repos, accounts)
			check(t, err)
			out := make([]string, len(got))
			for i, j := range got {
				out[i] = j.ID
			}
			return out
		}
		assertEq := func(name string, got, want []string) {
			t.Helper()
			if len(got) != len(want) {
				t.Fatalf("%s: got %v, want %v", name, got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("%s: got %v, want %v", name, got, want)
				}
			}
		}

		assertEq("empty scope", ids(store.JobFilter{}, nil, nil, nil), nil)
		assertEq("target only keeps deleted set", ids(store.JobFilter{}, []string{"tgt_acme"}, nil, nil), []string{"j4", "j2", "j1"})
		assertEq("account prefix ignores acme-other", ids(store.JobFilter{}, nil, nil, []string{"ACME"}), []string{"j5", "j4", "j2", "j1"})
		assertEq("union target+account deduplicates", ids(store.JobFilter{}, []string{"tgt_acme"}, nil, []string{"acme"}), []string{"j5", "j4", "j2", "j1"})
		assertEq("repo scope exact case-insensitive", ids(store.JobFilter{}, nil, []string{"acme/app"}, nil), []string{"j4", "j1"})
		assertEq("completed filter + oldest + limit", ids(store.JobFilter{States: []api.JobState{api.JobCompleted}, Oldest: true, Limit: 2}, []string{"tgt_acme"}, nil, nil), []string{"j1", "j2"})
		assertEq("repo filter narrows scope", ids(store.JobFilter{Repo: "acme/lib"}, []string{"tgt_acme"}, []string{"other/site"}, nil), []string{"j2"})
		assertEq("other target isolated", ids(store.JobFilter{}, []string{"tgt_other"}, nil, []string{"acme-other"}), []string{"j6", "j3"})

		// Re-add same label as a new scale set and verify combined history.
		check(t, s.PutScaleSet(ctx, &store.ScaleSet{ID: "set_new", TargetID: "tgt_acme", Label: "old"}))
		check(t, s.PutJob(ctx, &store.Job{ID: "j7", ScaleSetID: "set_new", TargetID: "tgt_acme", RequestID: 7, Repo: "acme/app", State: api.JobCompleted, QueuedAt: at.Add(7 * time.Minute)}))
		assertEq("after label re-add", ids(store.JobFilter{States: []api.JobState{api.JobCompleted}}, []string{"tgt_acme"}, nil, nil), []string{"j7", "j2", "j1"})

		// The stored JSON escapes quotes, backslashes and angle brackets.
		check(t, s.PutJob(ctx, &store.Job{ID: "j8", ScaleSetID: "set_new", TargetID: `tgt_"weird"\<1>`, RequestID: 8, Repo: "weird/repo", State: api.JobCompleted, QueuedAt: at.Add(8 * time.Minute)}))
		assertEq("special chars targetID", ids(store.JobFilter{}, []string{`tgt_"weird"\<1>`}, nil, nil), []string{"j8"})

		// TargetIDs and IncludeEmptyTarget filter before LIMIT on both Jobs and JobsFor.
		jobsAll := func(f store.JobFilter) []string {
			t.Helper()
			got, err := s.Jobs(ctx, f)
			check(t, err)
			out := make([]string, len(got))
			for i, j := range got {
				out[i] = j.ID
			}
			return out
		}
		assertEq("Jobs TargetIDs + limit", jobsAll(store.JobFilter{TargetIDs: []string{"tgt_acme"}, Limit: 2}), []string{"j7", "j4"})
		assertEq("Jobs TargetIDs special chars", jobsAll(store.JobFilter{TargetIDs: []string{`tgt_"weird"\<1>`}}), []string{"j8"})
		assertEq("Jobs IncludeEmptyTarget only", jobsAll(store.JobFilter{IncludeEmptyTarget: true}), []string{"j5"})
		assertEq("Jobs TargetIDs + IncludeEmptyTarget", jobsAll(store.JobFilter{TargetIDs: []string{"tgt_acme"}, IncludeEmptyTarget: true, Limit: 2}), []string{"j7", "j5"})
		// JobsFor intersects f.TargetIDs with authorization scope before LIMIT.
		assertEq("JobsFor TargetIDs intersects scope", ids(store.JobFilter{TargetIDs: []string{"tgt_acme"}, Limit: 1}, nil, nil, []string{"acme"}), []string{"j7"})
		assertEq("JobsFor TargetIDs blocks outside scope", ids(store.JobFilter{TargetIDs: []string{"tgt_other"}}, nil, nil, []string{"acme"}), nil)
		assertEq("JobsFor IncludeEmptyTarget within repo scope", ids(store.JobFilter{IncludeEmptyTarget: true}, nil, []string{"acme/legacy"}, nil), []string{"j5"})
		assertEq("JobsFor empty scope ignores TargetIDs", ids(store.JobFilter{TargetIDs: []string{"tgt_acme"}, IncludeEmptyTarget: true}, nil, nil, nil), nil)
		// Newer jobs on tgt_other must not crowd out tgt_acme under LIMIT.
		check(t, s.PutJob(ctx, &store.Job{ID: "j9", ScaleSetID: "set_other", TargetID: "tgt_other", RequestID: 9, Repo: "acme/app", State: api.JobCompleted, QueuedAt: at.Add(20 * time.Minute)}))
		check(t, s.PutJob(ctx, &store.Job{ID: "j10", ScaleSetID: "set_other", TargetID: "tgt_other", RequestID: 10, Repo: "acme/app", State: api.JobCompleted, QueuedAt: at.Add(21 * time.Minute)}))
		assertEq("JobsFor filters target before LIMIT", ids(store.JobFilter{Repo: "acme/app", TargetIDs: []string{"tgt_acme"}, Limit: 1}, nil, []string{"acme/app"}, nil), []string{"j7"})
	})
}
