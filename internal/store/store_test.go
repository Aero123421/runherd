package store_test

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentPostgresMigration(t *testing.T) {
	u, err := url.Parse(storetest.PostgresURL(t))
	check(t, err)
	q := u.Query()
	q.Set("default_transaction_isolation", "serializable")
	u.RawQuery = q.Encode()
	start := make(chan struct{})
	const servers = 4
	results := make(chan error, servers)
	for range servers {
		go func() {
			<-start
			db, err := store.Open(t.Context(), u.String(), "")
			if err == nil {
				err = db.Close()
			}
			results <- err
		}()
	}
	close(start)
	for range servers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func TestPruneWaitsForRunnerCleanup(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		now := time.Now()
		vm := &store.Instance{ID: "old", ScaleSetID: "ss", Runner: "cleanup", State: api.InstanceGone, CreatedAt: now.Add(-time.Hour)}
		check(t, s.PutInstance(ctx, vm))
		check(t, s.Prune(ctx, now))
		left, err := s.Leftovers(ctx, vm.ScaleSetID)
		check(t, err)
		if len(left) != 1 || left[0].ID != vm.ID {
			t.Fatalf("pending cleanup lost: %v", left)
		}
		vm.RunnerDone = true
		check(t, s.PutInstance(ctx, vm))
		check(t, s.Prune(ctx, now))
		if _, err := s.Instance(ctx, vm.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected completed record to be pruned, got %v", err)
		}
	})
}

func TestDocuments(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		if _, err := s.Agent(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("missing agent: %v", err)
		}
		a := &store.Agent{ID: "agt-1", Name: "mac", Labels: map[string]string{"team": "web"}, CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
		check(t, s.PutAgent(ctx, a))
		if err := s.PutAgent(ctx, &store.Agent{ID: "agt-2", Name: "mac"}); !errors.Is(err, store.ErrExists) {
			t.Errorf("second agent with the same name: %v", err)
		}
		_, err := s.UpdateAgent(ctx, "agt-1", func(a *store.Agent) error { a.Drained = true; return nil })
		check(t, err)
		if _, err := s.UpdateAgent(ctx, "agt-1", func(a *store.Agent) error { a.Drained = false; return errors.New("no") }); err == nil {
			t.Error("a failing update must fail")
		}
		got, err := s.Agent(ctx, "agt-1")
		check(t, err)
		a.Drained = true
		if d := cmp.Diff(a, got); d != "" {
			t.Error(d)
		}
		check(t, s.DeleteAgent(ctx, "agt-1"))
		if err := s.DeleteAgent(ctx, "agt-1"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("deleting twice: %v", err)
		}
	})
}

func TestKeyValue(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		check(t, s.Set(ctx, "k", []byte{0, 1, 255}))
		check(t, s.Set(ctx, "k", []byte{0, 2, 255}))
		v, err := s.Get(ctx, "k")
		if err != nil || !cmp.Equal(v, []byte{0, 2, 255}) {
			t.Errorf("Get = %v, %v", v, err)
		}
		check(t, s.Set(ctx, "k", nil))
		if _, err := s.Get(ctx, "k"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("after delete: %v", err)
		}
	})
}

func TestCompareAndSet(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		a, b := []byte{0, 1, 255}, []byte{0, 2, 255}
		swap := func(previous, next []byte, want bool) {
			t.Helper()
			ok, err := s.CompareAndSet(ctx, "marker", previous, next)
			check(t, err)
			if ok != want {
				t.Fatalf("CompareAndSet(%v, %v) = %v, want %v", previous, next, ok, want)
			}
		}
		swap(a, b, false)
		swap(nil, a, true)
		swap(nil, b, false)
		swap(b, a, false)
		swap(a, b, true)
		swap(a, a, false)
		got, err := s.Get(ctx, "marker")
		check(t, err)
		if !cmp.Equal(got, b) {
			t.Fatalf("stale write changed marker to %v", got)
		}
	})
}

func TestJoinToken(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		ok := func(*store.JoinToken) error { return nil }
		check(t, s.PutJoinToken(ctx, &store.JoinToken{ID: "a", Uses: 1, ExpiresAt: time.Now().Add(time.Hour)}))
		if _, err := s.UseJoinToken(ctx, "a", func(*store.JoinToken) error { return errors.New("wrong secret") }); err == nil {
			t.Error("a wrong secret must not work")
		}
		_, err := s.UseJoinToken(ctx, "a", ok)
		check(t, err)
		if _, err := s.UseJoinToken(ctx, "a", ok); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("second use: %v", err)
		}
		check(t, s.PutJoinToken(ctx, &store.JoinToken{ID: "b", Uses: 1, ExpiresAt: time.Now().Add(-time.Second)}))
		if _, err := s.UseJoinToken(ctx, "b", ok); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("expired: %v", err)
		}
	})
}

func TestJobs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		at := time.Now().Add(-time.Hour)
		for i, st := range []api.JobState{api.JobQueued, api.JobQueued, api.JobRunning, api.JobCompleted} {
			j := &store.Job{ID: string(rune('a' + i)), ScaleSetID: "s1", RequestID: int64(i), State: st, Repo: "me/site", QueuedAt: at.Add(time.Duration(i) * time.Minute)}
			if st == api.JobCompleted {
				j.FinishedAt = at
			}
			check(t, s.PutJob(ctx, j))
		}
		if err := s.PutJob(ctx, &store.Job{ID: "z", ScaleSetID: "s1", RequestID: 0}); !errors.Is(err, store.ErrExists) {
			t.Errorf("same request twice: %v", err)
		}
		ids := func(f store.JobFilter) (out string) {
			got, err := s.Jobs(ctx, f)
			check(t, err)
			for _, j := range got {
				out += j.ID
			}
			return out
		}
		if got := ids(store.JobFilter{}); got != "dcba" {
			t.Errorf("all = %q", got)
		}
		if got := ids(store.JobFilter{States: []api.JobState{api.JobQueued, api.JobRunning}, Oldest: true, ScaleSetID: "s1", Repo: "me/site"}); got != "abc" {
			t.Errorf("open, oldest first = %q", got)
		}
		n, err := s.CountJobs(ctx)
		check(t, err)
		if n["s1"][api.JobQueued] != 2 || n["s1"][api.JobRunning] != 1 || n["s1"][api.JobCompleted] != 0 {
			t.Errorf("counts = %v", n)
		}
		check(t, s.Prune(ctx, time.Now()))
		if got := ids(store.JobFilter{}); got != "cba" {
			t.Errorf("after prune = %q", got)
		}
	})
}

func TestActivateImage(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		for _, i := range []*store.Image{{ID: "1", Name: "linux", Active: true}, {ID: "2", Name: "linux"}, {ID: "3", Name: "mac", Active: true}} {
			check(t, s.PutImage(ctx, i))
		}
		_, err := s.ActivateImage(ctx, "2")
		check(t, err)
		all, err := s.Images(ctx)
		check(t, err)
		active := map[string]bool{}
		for _, i := range all {
			active[i.ID] = i.Active
			if i.RetiredAt.IsZero() != (i.ID != "1") {
				t.Errorf("image %s was retired at %v", i.ID, i.RetiredAt)
			}
		}
		if active["1"] || !active["2"] || !active["3"] {
			t.Errorf("active = %v", active)
		}
	})
}

func TestAudit(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		for _, a := range []string{"login", "drain", "kill"} {
			check(t, s.AppendAudit(ctx, &api.AuditEvent{Actor: "me", Action: a, Detail: map[string]any{"n": 1.0}}))
		}
		if n, err := s.VerifyAudit(ctx, 0, ""); n != 3 || err != nil {
			t.Fatalf("verify = %d, %v", n, err)
		}
		last, err := s.Audit(ctx, -1, 2)
		check(t, err)
		if len(last) != 2 || last[0].Action != "drain" || last[1].Seq != 3 {
			t.Errorf("newest two = %+v", last)
		}
		// Retention keeps the newest event and a chain that still verifies.
		if _, _, err := s.AuditBefore(ctx, time.Now().Add(-time.Hour)); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("an hour ago there was nothing: %v", err)
		}
		seq, hash, err := s.AuditBefore(ctx, time.Now().Add(time.Hour))
		check(t, err)
		check(t, s.DropAudit(ctx, seq))
		if n, err := s.VerifyAudit(ctx, seq, hash); seq != 2 || n != 1 || err != nil {
			t.Fatalf("after dropping: %d, %d, %v", seq, n, err)
		}
		check(t, s.AppendAudit(ctx, &api.AuditEvent{Actor: "me", Action: "again"}))
		if n, err := s.VerifyAudit(ctx, seq, hash); n != 2 || err != nil {
			t.Fatalf("after appending: %d, %v", n, err)
		}
		// Nobody can shorten it further without knowing where it begins.
		check(t, s.DropAudit(ctx, 3))
		if _, err := s.VerifyAudit(ctx, seq, hash); !errors.Is(err, store.ErrTampered) {
			t.Errorf("a shorter log: %v", err)
		}
	})
}

// TestAuditWrongClock has a clock that was wrong for a while. The events of that time
// must not take others with them when old ones go.
func TestAuditWrongClock(t *testing.T) {
	const day = 24 * time.Hour
	for name, tt := range map[string]struct {
		days []time.Duration // when the events happened, from today
		drop int64           // the last of those older than 400 days
	}{
		"right":                 {[]time.Duration{-500, -450, -399, 0}, 2},
		"all old":               {[]time.Duration{-500, -450, -430}, 2},
		"behind":                {[]time.Duration{-300, -200, -2000, -100, 0}, 0},
		"behind, after old":     {[]time.Duration{-500, -450, -300, -2000, -100, 0}, 2},
		"ahead":                 {[]time.Duration{-500, 3000, -450, -300, 0}, 3},
		"ahead, long ago":       {[]time.Duration{3000, -500, -450, -430}, 3},
		"ahead, nothing is old": {[]time.Duration{-300, 3000, -200, 0}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, s *store.Store) {
				today := time.Now()
				now := today
				s.SetNow(func() time.Time { return now })
				for _, d := range tt.days {
					now = today.Add(d * day)
					check(t, s.AppendAudit(t.Context(), &api.AuditEvent{Actor: "me", Action: "drain"}))
				}
				now = today
				seq, _, err := s.AuditBefore(t.Context(), now.Add(-400*day))
				if errors.Is(err, store.ErrNotFound) != (tt.drop == 0) || seq != tt.drop {
					t.Errorf("drops up to event %d (%v), not %d", seq, err, tt.drop)
				}
			})
		})
	}
}

func TestReopenAndCopy(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := store.Open(ctx, "", filepath.Join(dir, store.File))
	check(t, err)
	check(t, s.Set(ctx, "k", []byte("v")))
	check(t, store.Copy(ctx, dir, filepath.Join(dir, "while-open.db")))
	check(t, s.Close())
	check(t, store.Copy(ctx, dir, filepath.Join(dir, "while-closed.db")))
	if err := store.Copy(ctx, dir, filepath.Join(dir, "while-open.db")); err == nil {
		t.Error("a copy replaced another file")
	}
	for _, name := range []string{store.File, "while-open.db", "while-closed.db"} {
		s, err := store.Open(ctx, "", filepath.Join(dir, name))
		check(t, err)
		if v, err := s.Get(ctx, "k"); string(v) != "v" {
			t.Errorf("%s: %q, %v", name, v, err)
		}
		s.Close()
	}
}

func TestLead(t *testing.T) {
	open := map[string]func(t *testing.T) (a, b *store.Store){
		"sqlite": func(t *testing.T) (a, b *store.Store) {
			p := filepath.Join(t.TempDir(), "a.db")
			a, err := store.Open(t.Context(), "", p)
			check(t, err)
			b, err = store.Open(t.Context(), "", p)
			check(t, err)
			return a, b
		},
		"postgres": func(t *testing.T) (a, b *store.Store) {
			u := storetest.PostgresURL(t)
			a, err := store.Open(t.Context(), u, "")
			check(t, err)
			b, err = store.Open(t.Context(), u, "")
			check(t, err)
			return a, b
		},
	}
	for name, open := range open {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := open(t)
			defer a.Close()
			defer b.Close()
			alone := func() { t.Error("stands by although nobody else leads") }
			_, release, err := a.Lead(t.Context(), alone)
			check(t, err)
			short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			if _, _, err := b.Lead(short, alone); err == nil {
				t.Fatal("two leaders at once")
			}
			release()
			_, release, err = b.Lead(t.Context(), alone)
			check(t, err)
			release()
		})
	}
}
