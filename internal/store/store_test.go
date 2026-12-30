package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"runherd/internal/api"
	"runherd/internal/store"
	"runherd/internal/store/storetest"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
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
		if n, err := s.VerifyAudit(ctx); n != 3 || err != nil {
			t.Fatalf("verify = %d, %v", n, err)
		}
		last, err := s.Audit(ctx, -1, 2)
		check(t, err)
		if len(last) != 2 || last[0].Action != "drain" || last[1].Seq != 3 {
			t.Errorf("newest two = %+v", last)
		}
		// Retention keeps the newest event and a chain that still verifies.
		check(t, s.PruneAudit(ctx, time.Now().Add(time.Hour)))
		if n, err := s.VerifyAudit(ctx); n != 1 || err != nil {
			t.Fatalf("after pruning: %d, %v", n, err)
		}
		check(t, s.AppendAudit(ctx, &api.AuditEvent{Actor: "me", Action: "again"}))
		if n, err := s.VerifyAudit(ctx); n != 2 || err != nil {
			t.Fatalf("after appending: %d, %v", n, err)
		}
	})
}

func TestCache(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		save := func(repo, ref, key, digest string, size int64) {
			t.Helper()
			e := &api.CacheEntry{Kind: api.CacheActions, Repo: repo, Scope: ref, Key: key, Version: "v"}
			check(t, s.ReserveCache(ctx, "u-"+digest, "ins", e, false, time.Now().Add(time.Hour)))
			_, err := s.CommitCache(ctx, "u-"+digest, "ins", "agt", digest, size)
			check(t, err)
			time.Sleep(2 * time.Millisecond) // times have millisecond resolution
		}
		find := func(keys []string, scopes ...store.CacheScope) string {
			t.Helper()
			e, err := s.FindCache(ctx, api.CacheActions, scopes, keys, "v")
			if errors.Is(err, store.ErrNotFound) {
				return ""
			}
			check(t, err)
			return e.Digest
		}
		pr, main := store.CacheScope{Repo: "me/site", Ref: "refs/pull/1/merge"}, store.CacheScope{Repo: "me/site", Ref: "refs/heads/main"}
		save("me/site", main.Ref, "deps-abc", "d1", 10)
		save("me/site", main.Ref, "deps-abcdef", "d2", 20)
		save("me/site", main.Ref, "deps-x%_", "d3", 30)
		save("me/site", pr.Ref, "deps-old", "d4", 40)
		save("other/site", main.Ref, "deps-abc", "d5", 50)

		for _, tt := range []struct {
			want   string
			keys   []string
			scopes []store.CacheScope
		}{
			{"d1", []string{"deps-abc"}, []store.CacheScope{main}},              // exact beats newer prefix match
			{"d2", []string{"deps-abcd"}, []store.CacheScope{main}},             // prefix
			{"d3", []string{"deps-"}, []store.CacheScope{main}},                 // newest prefix match
			{"d4", []string{"deps-abc", "deps-"}, []store.CacheScope{pr, main}}, // own branch first, even for a later key
			{"", []string{"deps-x_"}, []store.CacheScope{main}},                 // no wildcards
			{"", []string{"deps-abc"}, []store.CacheScope{{Repo: "me/other", Ref: main.Ref}}},
		} {
			if got := find(tt.keys, tt.scopes...); got != tt.want {
				t.Errorf("find %v in %v = %q, want %q", tt.keys, tt.scopes, got, tt.want)
			}
		}

		again := &api.CacheEntry{Kind: api.CacheActions, Repo: "me/site", Scope: main.Ref, Key: "deps-abc", Version: "v"}
		if err := s.ReserveCache(ctx, "u9", "ins", again, false, time.Now().Add(time.Hour)); !errors.Is(err, store.ErrExists) {
			t.Errorf("saving an existing key: %v", err)
		}
		fresh := &api.CacheEntry{Kind: api.CacheActions, Repo: "me/site", Scope: main.Ref, Key: "new", Version: "v"}
		check(t, s.ReserveCache(ctx, "u10", "ins", fresh, false, time.Now().Add(time.Hour)))
		if err := s.ReserveCache(ctx, "u11", "ins2", fresh, false, time.Now().Add(time.Hour)); !errors.Is(err, store.ErrExists) {
			t.Errorf("two jobs saving the same key: %v", err)
		}
		if _, err := s.CommitCache(ctx, "u10", "ins2", "agt", "dx", 1); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("committing another instance's upload: %v", err)
		}
		check(t, s.AbortUploads(ctx, "ins"))
		check(t, s.ReserveCache(ctx, "u12", "ins2", fresh, false, time.Now().Add(time.Hour)))

		object := &api.CacheEntry{Kind: api.CacheObject, Repo: "gl", Scope: "", Key: "k", Meta: map[string]string{"a": "b"}}
		for _, d := range []string{"o1", "o2"} {
			check(t, s.ReserveCache(ctx, "u-"+d, "ins", object, true, time.Now().Add(time.Hour)))
			_, err := s.CommitCache(ctx, "u-"+d, "ins", "agt", d, 5)
			check(t, err)
		}
		e, err := s.FindCache(ctx, api.CacheObject, []store.CacheScope{{Repo: "gl"}}, []string{"k"}, "")
		if err != nil || e.Digest != "o2" || e.Meta["a"] != "b" {
			t.Errorf("replaced object = %+v, %v", e, err)
		}

		check(t, s.PutInventory(ctx, "agt2", true, []api.BlobState{{Digest: "d1", Tier: "ssd"}, {Digest: "junk", Tier: "hdd"}}, nil))
		check(t, s.PutInventory(ctx, "agt", false, []api.BlobState{{Digest: "d1", Tier: "hdd", Size: 10}}, []string{"d5"}))
		holders, err := s.BlobHolders(ctx, "d1")
		check(t, err)
		if d := cmp.Diff([]store.BlobHolder{{Agent: "agt2", Tier: "ssd"}, {Agent: "agt", Tier: "hdd"}}, holders); d != "" {
			t.Error(d)
		}
		unused, err := s.UnusedBlobs(ctx, "agt2", time.Now().Add(time.Minute))
		if err != nil || !cmp.Equal(unused, []string{"junk"}) {
			t.Errorf("unused = %v, %v", unused, err)
		}

		check(t, s.CountCache(ctx, "me/site", true))
		check(t, s.CountCache(ctx, "me/site", true))
		check(t, s.CountCache(ctx, "me/site", false))
		sum, err := s.CacheSummary(ctx, 7)
		check(t, err)
		if sum.Entries != 6 || sum.Bytes != 155 || sum.Hits != 2 || sum.Misses != 1 || sum.Repos[0].Repo != "me/site" {
			t.Errorf("summary = %+v", sum)
		}

		// me/site holds 100 bytes. With room for 70, the least recently used go.
		if find([]string{"deps-abc"}, main) != "d1" {
			t.Fatal("d1 is missing")
		}
		time.Sleep(2 * time.Millisecond)
		if find([]string{"deps-old"}, pr) != "d4" {
			t.Fatal("d4 is missing")
		}
		_, err = s.ExpireCache(ctx, time.Now().Add(-time.Hour), 70)
		check(t, err)
		left, err := s.CacheEntries(ctx, "me/site", 10)
		check(t, err)
		if len(left) != 2 || left[0].Digest != "d4" || left[1].Digest != "d1" {
			t.Errorf("left = %+v", left)
		}
		if n, err := s.PurgeCache(ctx, "me/site", "deps-o"); n != 1 || err != nil {
			t.Errorf("purge = %d, %v", n, err)
		}
	})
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
			_, release, err := a.Lead(t.Context())
			check(t, err)
			short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			if _, _, err := b.Lead(short); err == nil {
				t.Fatal("two leaders at once")
			}
			release()
			_, release, err = b.Lead(t.Context())
			check(t, err)
			release()
		})
	}
}
