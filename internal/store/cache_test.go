package store_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

// clock is the time of a store under test. Entries are ordered by milliseconds.
type clock struct{ now time.Time }

func newClock(s *store.Store) *clock {
	c := &clock{time.Now().UTC().Truncate(time.Millisecond)}
	s.SetNow(func() time.Time { return c.now })
	return c
}

func (c *clock) pass(d time.Duration) { c.now = c.now.Add(d) }

// upload is a reservation of agent "agt" for one key of a repository's branch.
func (c *clock) upload(id, repoID, ref, key string) *store.CacheUpload {
	return &store.CacheUpload{
		ID: id, Agent: "agt", Instance: "ins", RepoID: repoID, Until: c.now.Add(6 * time.Hour),
		Entry: api.CacheEntry{Kind: api.CacheActions, Repo: "name/" + repoID, Scope: ref, Key: key, Version: "v"},
	}
}

// save stores an entry whose bytes agent "agt" has.
func (c *clock) save(t *testing.T, s *store.Store, u *store.CacheUpload, digest string, size int64) *api.CacheEntry {
	t.Helper()
	check(t, s.ReserveCache(t.Context(), u))
	e, err := s.CommitCache(t.Context(), u.ID, u.Instance, u.Agent, digest, size)
	check(t, err)
	c.pass(time.Millisecond)
	return e
}

// delivers is for tests in which all bytes are at hand.
func delivers(string) error { return nil }

// without is for tests in which the machines that have some of them are off.
func without(off string) func(digest string) error {
	return func(digest string) error {
		if strings.Contains(off, digest) {
			return store.ErrNotFound
		}
		return nil
	}
}

func digest(t *testing.T, e *api.CacheEntry, err error) string {
	t.Helper()
	if errors.Is(err, store.ErrNotFound) {
		return ""
	}
	check(t, err)
	return e.Digest
}

func TestFindCache(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		c := newClock(s)
		pr, main := store.CacheScope{RepoID: "1", Ref: "refs/pull/1/merge"}, store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
		for n, u := range []*store.CacheUpload{
			c.upload("", "1", main.Ref, "deps-abc"),
			c.upload("", "1", main.Ref, "deps-abcdef"),
			c.upload("", "1", main.Ref, "deps-x%_"),
			c.upload("", "1", pr.Ref, "deps-old"),
			c.upload("", "2", main.Ref, "deps-abc"),
			c.upload("", "1", main.Ref, "日本🗾-1"),
			c.upload("", "1", main.Ref, "ｄｅｐｓ-1"),
		} {
			u.ID = fmt.Sprint("u", n+1)
			c.save(t, s, u, fmt.Sprint("d", n+1), 10)
		}
		for _, tt := range []struct {
			want   string
			keys   []string
			scopes []store.CacheScope
		}{
			{"d1", []string{"deps-abc"}, []store.CacheScope{main}},              // exact beats newer prefix match
			{"d2", []string{"deps-abcd"}, []store.CacheScope{main}},             // prefix
			{"d3", []string{"deps-"}, []store.CacheScope{main}},                 // newest prefix match
			{"d4", []string{"deps-abc", "deps-"}, []store.CacheScope{pr, main}}, // own branch first, even for a later key
			{"d6", []string{"日本"}, []store.CacheScope{main}},
			{"", []string{"\uD7FF"}, []store.CacheScope{main}},  // the next characters cannot be written in UTF-8
			{"", []string{"deps-x_"}, []store.CacheScope{main}}, // no wildcards
			{"", []string{"DEPS-abc"}, []store.CacheScope{main}},
			{"", []string{"deps-abc"}, []store.CacheScope{{RepoID: "3", Ref: main.Ref}}},
			{"", []string{"deps-abc"}, []store.CacheScope{{RepoID: "1", Ref: "refs/heads/other"}}},
			{"", nil, []store.CacheScope{main}},
		} {
			e, err := s.FindCache(t.Context(), api.CacheActions, tt.scopes, tt.keys, "v", delivers)
			if got := digest(t, e, err); got != tt.want {
				t.Errorf("find %v in %v = %q, want %q", tt.keys, tt.scopes, got, tt.want)
			}
		}
		// Machines that are off have some of it.
		for _, tt := range []struct {
			off, want string
			keys      []string
		}{
			{"d1", "d2", []string{"deps-abc"}},
			{"d3", "d2", []string{"deps-"}},
			{"d1 d2", "d6", []string{"deps-abc", "日本"}},
			{"d1 d2 d3 d6", "", []string{"deps-abc", "deps-", "日本"}},
		} {
			e, err := s.FindCache(t.Context(), api.CacheActions, []store.CacheScope{main}, tt.keys, "v", without(tt.off))
			if got := digest(t, e, err); got != tt.want {
				t.Errorf("find %v without %s = %q, want %q", tt.keys, tt.off, got, tt.want)
			}
		}
		for what, find := range map[string]func() (*api.CacheEntry, error){
			"another version": func() (*api.CacheEntry, error) {
				return s.FindCache(t.Context(), api.CacheActions, []store.CacheScope{main}, []string{"deps-abc"}, "w", delivers)
			},
			"another kind": func() (*api.CacheEntry, error) {
				return s.FindCache(t.Context(), api.CacheVolume, []store.CacheScope{main}, []string{"deps-abc"}, "v", delivers)
			},
			"part of a key": func() (*api.CacheEntry, error) {
				return s.CacheEntry(t.Context(), api.CacheActions, main, "deps-ab", "v")
			},
		} {
			if e, err := find(); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("%s: %+v, %v", what, e, err)
			}
		}
	})
}

func TestFindSharedCache(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		c := newClock(s)
		for n, u := range []struct{ repoID, server, key string }{
			{"1", "github.com", "deps-1"},
			{"2", "github.com", "deps-1"},
			{"3", "github.com", "deps-3"},
			{"4", "", "deps-1"}, // not from the default branch
			{"5", "ghe.example.com", "deps-1"},
			{"6", "github.com", "deps-6"},
		} {
			up := c.upload(fmt.Sprint("u", n+1), u.repoID, "refs/heads/main", u.key)
			up.Shared = u.server
			c.save(t, s, up, "d"+u.repoID, 10)
		}
		friends := func(repo string) bool { return repo != "name/6" }
		for _, tt := range []struct {
			want string
			keys []string
			me   string
			off  string
		}{
			{"d2", []string{"deps-1"}, "1", ""}, // the own repository has other rules
			{"d2", []string{"deps-1"}, "9", ""}, // the newest
			{"d3", []string{"deps-"}, "9", ""},  // the newest that is allowed
			{"", []string{"deps-6"}, "9", ""},
			{"d3", []string{"deps-6", "deps-3"}, "9", ""},
			{"d1", []string{"deps-1"}, "9", "d2"}, // the newest within reach
		} {
			e, err := s.FindSharedCache(t.Context(), api.CacheActions, "github.com", tt.me, tt.keys, "v", friends, without(tt.off))
			if got := digest(t, e, err); got != tt.want {
				t.Errorf("%s finds %q for %v without %q, want %q", tt.me, got, tt.keys, tt.off, tt.want)
			}
		}

		// Saved again, after main has stopped being the default branch.
		up := c.upload("again", "3", "refs/heads/main", "deps-3")
		up.Lost = "d3"
		c.save(t, s, up, "new", 10)
		if e, err := s.FindSharedCache(t.Context(), api.CacheActions, "github.com", "9", []string{"deps-3"}, "v", friends, delivers); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("the entry is still shared: %+v, %v", e, err)
		}
	})
}

// TestUseCache checks that lookups write no more than they have to.
func TestUseCache(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		c := newClock(s)
		saved := c.now
		c.save(t, s, c.upload("u", "1", "refs/heads/main", "k"), "d", 1)
		for _, tt := range []struct{ now, used time.Duration }{
			{59 * time.Minute, 0},
			{time.Hour, time.Hour},
			{119 * time.Minute, time.Hour},
			{-time.Hour, -time.Hour}, // the clock was wrong before
		} {
			c.now = saved.Add(tt.now)
			_, err := s.FindCache(t.Context(), api.CacheActions, []store.CacheScope{{RepoID: "1", Ref: "refs/heads/main"}}, []string{"k"}, "v", delivers)
			check(t, err)
			e, err := s.CacheEntries(t.Context(), "name/1", "", 1)
			check(t, err)
			if got := e[0].UsedAt.Sub(saved); got != tt.used {
				t.Errorf("used after %v, noted as %v instead of %v", tt.now, got, tt.used)
			}
		}
	})
}

func TestCacheUploads(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, c := t.Context(), newClock(s)
		reserve := func(id, instance, lost string) error {
			u := c.upload(id, "1", "refs/heads/main", "k")
			u.Instance, u.Lost, u.Replace = instance, lost, lost == "*"
			return s.ReserveCache(ctx, u)
		}
		refuse := func(what, id, instance, agent string) {
			t.Helper()
			if _, err := s.CommitCache(ctx, id, instance, agent, "bad", 1); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("%s: %v", what, err)
			}
		}
		check(t, reserve("a", "ins", ""))
		if err := reserve("b", "ins2", ""); !errors.Is(err, store.ErrExists) {
			t.Errorf("two VMs save the same key: %v", err)
		}
		check(t, reserve("c", "ins", "")) // asks again
		refuse("a reservation that was replaced", "a", "ins", "agt")
		refuse("another machine's", "c", "ins", "agt2")
		refuse("another VM's", "c", "ins2", "agt")
		refuse("one that never was", "zzz", "ins", "agt")
		check(t, s.AbortCache(ctx, "c", "ins", "agt2"))
		check(t, s.AbortCache(ctx, "c", "ins2", "agt"))
		if _, err := s.CommitCache(ctx, "c", "ins", "agt", "d1", 1); err != nil {
			t.Errorf("others must not be able to give it back: %v", err)
		}
		refuse("a second time", "c", "ins", "agt")

		if err := reserve("d", "ins", ""); !errors.Is(err, store.ErrExists) {
			t.Errorf("an entry is saved again: %v", err)
		}
		if err := reserve("d", "ins", "d0"); !errors.Is(err, store.ErrExists) {
			t.Errorf("an entry is saved again because another one was lost: %v", err)
		}
		check(t, reserve("d", "ins", "d1"))
		check(t, s.AbortCache(ctx, "d", "ins", "agt"))
		check(t, s.AbortCache(ctx, "d", "ins", "agt"))
		refuse("given back", "d", "ins", "agt")

		check(t, reserve("e", "ins", "d1"))
		check(t, s.AbortUploads(ctx, "ins"))
		refuse("of a VM that is gone", "e", "ins", "agt")
		check(t, s.PutInstance(ctx, &store.Instance{ID: "ins0", State: api.InstanceGone}))
		check(t, reserve("late", "ins0", "d1")) // had been under way

		check(t, reserve("f", "ins", "d1"))
		c.pass(7 * time.Hour)
		refuse("too late", "f", "ins", "agt")
		check(t, reserve("g", "ins2", "d1")) // no longer blocked
		check(t, reserve("h", "ins", "*"))
		refuse("replaced", "g", "ins2", "agt")

		e, err := s.CacheEntry(ctx, api.CacheActions, store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}, "k", "v")
		if got := digest(t, e, err); got != "d1" {
			t.Errorf("the entry has changed to %q", got)
		}

		// Only one of many commits at the same moment works.
		var wg sync.WaitGroup
		done := make(chan string, 8)
		for n := range cap(done) {
			wg.Go(func() {
				if e, err := s.CommitCache(ctx, "h", "ins", "agt", fmt.Sprint("race", n), 1); err == nil {
					done <- e.Digest
				} else if !errors.Is(err, store.ErrNotFound) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if len(done) != 1 {
			t.Errorf("%d commits of one reservation", len(done))
		}
	})
}

func TestCacheObjects(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		c := newClock(s)
		scope := store.CacheScope{RepoID: "project/1"}
		var first int64
		for n, d := range []string{"o1", "o2"} {
			u := &store.CacheUpload{
				ID: d, Agent: "agt", RepoID: scope.RepoID, Until: c.now.Add(time.Hour), Replace: true,
				Entry: api.CacheEntry{Kind: api.CacheObject, Repo: scope.RepoID, Key: "k", Meta: map[string]string{"n": d}},
			}
			check(t, s.ReserveCache(t.Context(), u))
			e, err := s.CommitCache(t.Context(), d, "", "agt", d, int64(n))
			check(t, err)
			c.pass(time.Second)
			if n == 0 {
				first = e.ID
			}
		}
		e, err := s.CacheEntry(t.Context(), api.CacheObject, scope, "k", "")
		check(t, err)
		want := &api.CacheEntry{
			ID: first, Kind: api.CacheObject, Repo: "project/1", Key: "k", Digest: "o2", Size: 1, Meta: map[string]string{"n": "o2"},
			CreatedAt: c.now.Add(-time.Second), UsedAt: c.now.Add(-time.Second),
		}
		if d := cmp.Diff(want, e); d != "" {
			t.Error(d)
		}
	})
}

func TestTooManyCacheUploads(t *testing.T) {
	t.Parallel()
	s := storetest.Open(t)
	c := newClock(s)
	reserve := func(agent, instance string, n int) error {
		name := fmt.Sprint(agent, "-", instance, "-", n)
		u := c.upload(name, "1", "refs/heads/main", name)
		u.Agent, u.Instance = agent, instance
		return s.ReserveCache(t.Context(), u)
	}
	for n := range 200 {
		check(t, reserve("agt", "", n))
	}
	if err := reserve("agt", "", 200); !errors.Is(err, store.ErrUploads) {
		t.Errorf("one more: %v", err)
	}
	check(t, reserve("agt", "", 7)) // instead of the first one
	check(t, reserve("agt", "ins", 0))
	check(t, reserve("agt2", "", 0)) // objects have no VM; their machines count
}

func TestPurgeCache(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		c := newClock(s)
		for n, key := range []string{"deps-1", "deps-2", "build"} {
			c.save(t, s, c.upload(fmt.Sprint("u", n), fmt.Sprint(n), "refs/heads/main", key), "d", 1)
		}
		for _, tt := range []struct {
			repo, prefix string
			want         int64
		}{{"name/9", "", 0}, {"name/0", "build", 0}, {"name/0", "", 1}, {"", "none", 0}, {"", "deps-", 1}, {"", "", 1}} {
			if n, err := s.PurgeCache(t.Context(), tt.repo, tt.prefix); n != tt.want || err != nil {
				t.Errorf("of %q with %q: %d, %v, want %d", tt.repo, tt.prefix, n, err, tt.want)
			}
		}
	})
}

func TestInventory(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, c := t.Context(), newClock(s)
		has := func(digest string, want ...store.BlobHolder) {
			t.Helper()
			got, err := s.BlobHolders(ctx, digest)
			check(t, err)
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("%s: %s", digest, d)
			}
		}
		unused := func(what string, want ...string) {
			t.Helper()
			got, err := s.UnusedBlobs(ctx, "agt", c.now.Add(-time.Hour))
			check(t, err)
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("%s: %s", what, d)
			}
		}
		upkeep := func() {
			t.Helper()
			_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1000, 10)
			check(t, err)
		}
		c.save(t, s, c.upload("u1", "1", "refs/heads/main", "k1"), "d1", 10)
		c.save(t, s, c.upload("u2", "1", "refs/heads/main", "k2"), "d2", 10)
		check(t, s.PutInventory(ctx, "agt2", api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: "d1", Size: 10, Tier: "hdd"}}}))
		has("d1", store.BlobHolder{Agent: "agt", Tier: "ssd"}, store.BlobHolder{Agent: "agt2", Tier: "hdd"})
		check(t, s.PutInventory(ctx, "agt2", api.InventoryRequest{Blobs: []api.BlobState{{Digest: "d1", Size: 10, Tier: "ssd"}, {Digest: "d2", Tier: "ssd"}}, Removed: []string{"d2", "d9"}}))
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Blobs: []api.BlobState{{Digest: "d1", Size: 10, Tier: "hdd"}, {Digest: "junk", Tier: "ssd"}}}))
		has("d1", store.BlobHolder{Agent: "agt2", Tier: "ssd"}, store.BlobHolder{Agent: "agt", Tier: "hdd"})
		has("d2", store.BlobHolder{Agent: "agt", Tier: "ssd"})
		has("d9")

		// Junk goes an hour after it was noticed, whatever the machine reports
		// meanwhile, and what an entry refers to stays.
		full := []api.BlobState{{Digest: "d1", Size: 10, Tier: "hdd"}, {Digest: "d2", Size: 10, Tier: "hdd"}, {Digest: "junk", Tier: "hdd"}}
		c.pass(2 * time.Hour)
		unused("nobody has looked yet")
		upkeep()
		c.pass(59 * time.Minute)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: full}))
		upkeep()
		unused("not for an hour")
		c.pass(time.Minute)
		unused("for an hour", "junk")

		// An entry that goes away starts the hour, one that appears ends it.
		if n, err := s.PurgeCache(ctx, "name/1", "k2"); n != 1 || err != nil {
			t.Fatalf("purge = %d, %v", n, err)
		}
		unused("just purged", "junk")
		upkeep()
		c.pass(30 * time.Minute)
		c.save(t, s, c.upload("u3", "2", "refs/heads/main", "k"), "d2", 10)
		c.pass(time.Hour)
		upkeep()
		unused("saved again", "junk")
		if n, err := s.PurgeCache(ctx, "name/2", ""); n != 1 || err != nil {
			t.Fatalf("purge = %d, %v", n, err)
		}
		unused("just purged again", "junk")

		// A full inventory ends all doubt.
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: full[1:2], Removed: []string{"d2"}}))
		has("d1", store.BlobHolder{Agent: "agt2", Tier: "ssd"})
		has("d2", store.BlobHolder{Agent: "agt", Tier: "hdd"})
		has("junk")

		// Machines with many blobs send it in parts.
		check(t, s.PutInventory(ctx, "agt3", api.InventoryRequest{Blobs: []api.BlobState{{Digest: "0a", Tier: "ssd"}, {Digest: "5a", Tier: "ssd"}, {Digest: "5b", Tier: "ssd"}, {Digest: "f0", Tier: "ssd"}}}))
		third := store.BlobHolder{Agent: "agt3", Tier: "ssd"}
		check(t, s.PutInventory(ctx, "agt3", api.InventoryRequest{Full: true, To: "5b", Blobs: []api.BlobState{{Digest: "0a", Tier: "ssd"}}}))
		has("0a", third)
		has("5a")
		has("5b", third)
		has("f0", third)
		check(t, s.PutInventory(ctx, "agt3", api.InventoryRequest{Full: true, From: "5b", Blobs: []api.BlobState{{Digest: "5b", Tier: "ssd"}}}))
		has("0a", third)
		has("5b", third)
		has("f0")
	})
}

func TestExpireCache(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, c := t.Context(), newClock(s)
		main := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
		left := func(what string, want ...string) {
			t.Helper()
			entries, err := s.CacheEntries(ctx, "name/1", "", 10)
			check(t, err)
			var got []string
			for _, e := range entries {
				got = append(got, e.Digest)
			}
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("%s: %s", what, d)
			}
		}
		for n, size := range []int64{10, 20, 30, 40} {
			c.save(t, s, c.upload(fmt.Sprint("u", n+1), "1", main.Ref, fmt.Sprint("k", n+1)), fmt.Sprint("d", n+1), size)
		}
		c.save(t, s, c.upload("other", "2", main.Ref, "k"), "d5", 60)
		check(t, s.CountCache(ctx, map[string]store.CacheCount{"name/1": {Hits: 1, Misses: 1}, "name/2": {}}))
		check(t, s.CountCache(ctx, map[string]store.CacheCount{"name/1": {Hits: 1}}))
		sum, err := s.CacheSummary(ctx, 7)
		check(t, err)
		if sum.Entries != 5 || sum.Bytes != 160 || sum.Hits != 2 || sum.Misses != 1 || sum.Repos[0].Repo != "name/1" || sum.Repos[0].Bytes != 100 {
			t.Errorf("summary = %+v", sum)
		}

		// With room for 70 bytes, the least recently used go.
		for _, k := range []string{"k1", "k4"} {
			c.pass(time.Hour)
			_, err := s.FindCache(ctx, api.CacheActions, []store.CacheScope{main}, []string{k}, "v", delivers)
			check(t, err)
		}
		n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 70, 3)
		if n != 2 || err != nil {
			t.Errorf("dropped %d, %v", n, err)
		}
		left("by size", "d4", "d1")
		for n := range 3 {
			c.save(t, s, c.upload(fmt.Sprint("t", n), "3", main.Ref, fmt.Sprint("k", n)), "tiny", 0)
		}
		if n, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 70, 2); n != 1 || err != nil {
			t.Errorf("dropped %d of 3 where 2 may stay, %v", n, err)
		}

		// Bytes that nobody has any more are given an hour to turn up again, from
		// the moment that this is noticed.
		upkeep := func() {
			t.Helper()
			_, err := s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 70, 3)
			check(t, err)
		}
		c.pass(2 * time.Hour)
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: "d1", Tier: "ssd"}, {Digest: "d5", Tier: "ssd"}, {Digest: "tiny", Tier: "ssd"}}}))
		upkeep()
		c.pass(59 * time.Minute)
		upkeep()
		left("too early", "d4", "d1")
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Blobs: []api.BlobState{{Digest: "d4", Tier: "ssd"}}}))
		c.pass(time.Hour)
		upkeep()
		left("bytes found again", "d4", "d1")
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Removed: []string{"d4"}}))
		upkeep()
		left("bytes lost again", "d4", "d1")
		again := c.upload("again", "1", main.Ref, "k1") // saved while it is lost
		check(t, s.PutInventory(ctx, "agt", api.InventoryRequest{Removed: []string{"d1"}}))
		upkeep()
		again.Lost = "d1"
		c.save(t, s, again, "d6", 10)
		c.pass(time.Hour)
		upkeep()
		left("bytes lost for an hour", "d6")

		c.pass(24 * time.Hour)
		n, err = s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 70, 3)
		if n != 4 || err != nil { // of all three repositories
			t.Errorf("dropped %d, %v", n, err)
		}
		left("unused for a day")
		c.pass(100 * 24 * time.Hour)
		_, err = s.ExpireCache(ctx, c.now, 70, 3)
		check(t, err)
		if sum, err := s.CacheSummary(ctx, 365); err != nil || sum.Hits != 0 {
			t.Errorf("old counts stay: %+v, %v", sum, err)
		}
	})
}

// TestLongCacheNames uses the longest names the server lets through. PostgreSQL
// limits the size of index entries.
func TestLongCacheNames(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		c := newClock(s)
		noise := func(n int) string {
			var b strings.Builder
			for i := 0; b.Len() < n; i++ {
				fmt.Fprintf(&b, "%x", i*i*7919+i)
			}
			return b.String()[:n]
		}
		u := c.upload("u", strings.Repeat("a.", 126)+"/"+noise(20), "refs/heads/"+noise(255), noise(1024))
		u.Entry.Version, u.Shared = noise(1024), noise(255)
		c.save(t, s, u, "d", 1)
	})
}

func TestCommitCacheIdempotent(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, c := t.Context(), newClock(s)
		u := c.upload("upl-idem", "1", "refs/heads/main", "k1")
		check(t, s.ReserveCache(ctx, u))
		first, err := s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-idem", 42)
		check(t, err)

		// Retrying with identical parameters returns the same entry ID and kind.
		retry, err := s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-idem", 42)
		check(t, err)
		if retry.ID != first.ID || retry.Kind != first.Kind || retry.Digest != "d-idem" || retry.Size != 42 {
			t.Fatalf("retry = %+v, want ID=%d Kind=%q Digest=d-idem Size=42", retry, first.ID, first.Kind)
		}

		// Mismatched caller, digest, or size must still be refused.
		for name, args := range map[string]struct {
			inst, agt, digest string
			size              int64
		}{
			"other digest":   {u.Instance, u.Agent, "other", 42},
			"other size":     {u.Instance, u.Agent, "d-idem", 43},
			"other instance": {"other-ins", u.Agent, "d-idem", 42},
			"other agent":    {u.Instance, "other-agt", "d-idem", 42},
		} {
			if _, err := s.CommitCache(ctx, u.ID, args.inst, args.agt, args.digest, args.size); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("%s: got %v, want ErrNotFound", name, err)
			}
		}

		// Abort after commit is a no-op and does not invalidate the receipt.
		check(t, s.AbortCache(ctx, u.ID, u.Instance, u.Agent))
		retry, err = s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-idem", 42)
		check(t, err)
		if retry.ID != first.ID {
			t.Fatalf("retry after abort = %+v, want ID=%d", retry, first.ID)
		}

		// Purging the entry does not make retry resurrect it.
		if n, err := s.PurgeCache(ctx, "name/1", "k1"); err != nil || n != 1 {
			t.Fatalf("purge = %d, %v", n, err)
		}
		retry, err = s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-idem", 42)
		check(t, err)
		if retry.ID != first.ID {
			t.Fatalf("retry after purge = %+v, want ID=%d", retry, first.ID)
		}
		if _, err := s.CacheEntry(ctx, api.CacheActions, store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}, "k1", "v"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("retry resurrected purged entry: %v", err)
		}

		// Unrelated kv keys stay untouched while expired/corrupt receipts are pruned.
		check(t, s.Set(ctx, "unrelated.key", []byte("keep")))
		check(t, s.Set(ctx, "cache.commit/corrupt", []byte("{bad")))
		if _, err := s.CommitCache(ctx, "corrupt", u.Instance, u.Agent, "d", 1); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("corrupt receipt: got %v, want ErrNotFound", err)
		}

		// Receipt stays valid inside its TTL and is preserved by ExpireCache.
		c.pass(4 * time.Minute)
		_, err = s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1<<30, 1<<30)
		check(t, err)
		if _, err := s.Get(ctx, "cache.commit/corrupt"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("corrupt receipt was not pruned: %v", err)
		}
		if _, err := s.Get(ctx, "cache.commit/upl-idem"); err != nil {
			t.Errorf("valid receipt was pruned early: %v", err)
		}

		// After TTL expires, retry fails and ExpireCache prunes the receipt.
		c.pass(2 * time.Minute)
		if _, err := s.CommitCache(ctx, u.ID, u.Instance, u.Agent, "d-idem", 42); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("expired receipt: got %v, want ErrNotFound", err)
		}
		_, err = s.ExpireCache(ctx, c.now.Add(-24*time.Hour), 1<<30, 1<<30)
		check(t, err)
		if _, err := s.Get(ctx, "cache.commit/upl-idem"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("expired receipt was not pruned: %v", err)
		}
		if got, err := s.Get(ctx, "unrelated.key"); err != nil || string(got) != "keep" {
			t.Errorf("unrelated key = %q, %v", got, err)
		}

		// Concurrent identical retries all observe the same committed entry ID.
		u2 := c.upload("upl-race-idem", "1", "refs/heads/main", "k2")
		check(t, s.ReserveCache(ctx, u2))
		ids := make(chan int64, 8)
		var wg sync.WaitGroup
		for range cap(ids) {
			wg.Go(func() {
				e, err := s.CommitCache(ctx, u2.ID, u2.Instance, u2.Agent, "d-race", 7)
				if err != nil {
					t.Errorf("concurrent identical commit failed: %v", err)
					return
				}
				ids <- e.ID
			})
		}
		wg.Wait()
		close(ids)
		var seenID int64
		count := 0
		for id := range ids {
			count++
			if seenID == 0 {
				seenID = id
			} else if id != seenID {
				t.Errorf("concurrent commit returned ID %d, want %d", id, seenID)
			}
		}
		if count != cap(ids) {
			t.Errorf("got %d successful concurrent commits, want %d", count, cap(ids))
		}
	})
}

func TestConcurrentObjectUploads(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, c := t.Context(), newClock(s)
		scope := store.CacheScope{RepoID: "project/42"}
		mk := func(id, agent, inst string) *store.CacheUpload {
			return &store.CacheUpload{
				ID: id, Agent: agent, Instance: inst, RepoID: scope.RepoID, Until: c.now.Add(time.Hour), Replace: true,
				Entry: api.CacheEntry{Kind: api.CacheObject, Repo: scope.RepoID, Key: "deps", Meta: map[string]string{"id": id}},
			}
		}
		// Earlier PUT survives when a concurrent later PUT is aborted.
		uA := mk("obj-a", "agt1", "")
		uB := mk("obj-b", "agt2", "")
		check(t, s.ReserveCache(ctx, uA))
		check(t, s.ReserveCache(ctx, uB))
		check(t, s.AbortCache(ctx, uB.ID, "", "agt2"))
		eA, err := s.CommitCache(ctx, uA.ID, "", "agt1", "d-a", 10)
		check(t, err)
		got, err := s.CacheEntry(ctx, api.CacheObject, scope, "deps", "")
		check(t, err)
		if got.ID != eA.ID || got.Digest != "d-a" || got.Scope != "" || got.Version != "" {
			t.Fatalf("after abort B commit A: got %+v", got)
		}

		// When two concurrent PUTs both commit, last committer wins with empty scope/version.
		uC := mk("obj-c", "agt1", "")
		uD := mk("obj-d", "agt2", "")
		check(t, s.ReserveCache(ctx, uC))
		check(t, s.ReserveCache(ctx, uD))
		c.pass(time.Millisecond)
		if _, err := s.CommitCache(ctx, uC.ID, "", "agt1", "d-c", 20); err != nil {
			t.Fatal(err)
		}
		c.pass(time.Millisecond)
		if _, err := s.CommitCache(ctx, uD.ID, "", "agt2", "d-d", 30); err != nil {
			t.Fatal(err)
		}
		got, err = s.CacheEntry(ctx, api.CacheObject, scope, "deps", "")
		check(t, err)
		if got.ID != eA.ID || got.Digest != "d-d" || got.Size != 30 || got.Scope != "" || got.Version != "" {
			t.Fatalf("after both commit: got %+v", got)
		}
	})
}

func TestFindCachePastMaxTries(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, c := t.Context(), newClock(s)
		main := store.CacheScope{RepoID: "1", Ref: "refs/heads/main"}
		// Oldest entry is deliverable; 120 newer entries are offline.
		c.save(t, s, c.upload("u-good", "1", main.Ref, "deps-000"), "d-good", 10)
		for i := 1; i <= 120; i++ {
			c.save(t, s, c.upload(fmt.Sprintf("u-bad-%d", i), "1", main.Ref, fmt.Sprintf("deps-%03d", i)), fmt.Sprintf("d-bad-%d", i), 10)
		}
		e, err := s.FindCache(ctx, api.CacheActions, []store.CacheScope{main}, []string{"deps-"}, "v", func(d string) error {
			if d == "d-good" {
				return nil
			}
			return store.ErrNotFound
		})
		if got := digest(t, e, err); got != "d-good" {
			t.Fatalf("FindCache past 100 entries = %q, want d-good", got)
		}

		// Duplicate offline digests are only checked once.
		sharedScope := store.CacheScope{RepoID: "2", Ref: "refs/heads/main"}
		c.save(t, s, c.upload("dup-good", "2", sharedScope.Ref, "dup-000"), "d-dup-good", 10)
		for i := 1; i <= 120; i++ {
			c.save(t, s, c.upload(fmt.Sprintf("dup-bad-%d", i), "2", sharedScope.Ref, fmt.Sprintf("dup-%03d", i)), "d-dup-off", 10)
		}
		calls := 0
		e, err = s.FindCache(ctx, api.CacheActions, []store.CacheScope{sharedScope}, []string{"dup-"}, "v", func(d string) error {
			if d == "d-dup-off" {
				calls++
				return store.ErrNotFound
			}
			return nil
		})
		if got := digest(t, e, err); got != "d-dup-good" || calls != 1 {
			t.Fatalf("deduped FindCache = %q with %d offline calls, want d-dup-good and 1", got, calls)
		}

		// FindSharedCache paginates across >100 disallowed repos and >100 offline allowed repos.
		uGood := c.upload("sh-good", "100", "refs/heads/main", "sh-exact")
		uGood.Shared = "github.com"
		uGood.Entry.Repo = "allow/good"
		c.save(t, s, uGood, "d-sh-good", 10)
		for i := range 110 {
			u := c.upload(fmt.Sprintf("sh-off-%d", i), fmt.Sprintf("off-%d", i), "refs/heads/main", "sh-exact")
			u.Shared = "github.com"
			u.Entry.Repo = "allow/off"
			c.save(t, s, u, fmt.Sprintf("d-sh-off-%d", i), 10)
		}
		for i := range 110 {
			u := c.upload(fmt.Sprintf("sh-deny-%d", i), fmt.Sprintf("deny-%d", i), "refs/heads/main", "sh-exact")
			u.Shared = "github.com"
			u.Entry.Repo = "deny/repo"
			c.save(t, s, u, "d-sh-deny", 10)
		}
		e, err = s.FindSharedCache(ctx, api.CacheActions, "github.com", "999", []string{"sh-exact"}, "v",
			func(repo string) bool { return strings.HasPrefix(repo, "allow/") },
			func(d string) error {
				if d == "d-sh-good" {
					return nil
				}
				return store.ErrNotFound
			})
		if got := digest(t, e, err); got != "d-sh-good" {
			t.Fatalf("FindSharedCache past 100 entries = %q, want d-sh-good", got)
		}
	})
}

func TestCacheDaysUTC(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		jst := time.FixedZone("UTC+9", 9*3600)
		// 2026-12-31 02:00:00 +09:00 is 2026-12-30 17:00:00 UTC.
		now := time.Date(2026, 12, 31, 2, 0, 0, 0, jst)
		s.SetNow(func() time.Time { return now })

		check(t, s.CountCache(ctx, map[string]store.CacheCount{"org/a": {Hits: 3, Misses: 1}}))
		check(t, s.CountCacheByDay(ctx, map[string]map[string]store.CacheCount{
			"2026-12-29": {"org/a": {Hits: 2, Misses: 4}},
			"2026-12-30": {"org/a": {Hits: 1, Misses: 0}},
		}))
		// Summary for 1 day from 2026-12-30 UTC includes only 2026-12-30 (day > 2026-12-29).
		sum, err := s.CacheSummary(ctx, 1)
		check(t, err)
		if sum.Hits != 4 || sum.Misses != 1 {
			t.Fatalf("CacheSummary(1) = %+v, want Hits=4 Misses=1 (UTC 2026-12-30 only)", sum)
		}
		// Summary for 2 days includes both 2026-12-29 and 2026-12-30.
		sum, err = s.CacheSummary(ctx, 2)
		check(t, err)
		if sum.Hits != 6 || sum.Misses != 5 {
			t.Fatalf("CacheSummary(2) = %+v, want Hits=6 Misses=5", sum)
		}
		// ExpireCache computes the 90-day cutoff in UTC.
		check(t, s.CountCacheByDay(ctx, map[string]map[string]store.CacheCount{
			"2026-09-30": {"org/a": {Hits: 10}}, // older than 2026-10-01 UTC
			"2026-10-01": {"org/a": {Hits: 20}}, // exact UTC cutoff (2026-12-30 - 90d)
		}))
		_, err = s.ExpireCache(ctx, now.Add(-24*time.Hour), 1<<30, 1<<30)
		check(t, err)
		sum, err = s.CacheSummary(ctx, 365)
		check(t, err)
		if sum.Hits != 26 || sum.Misses != 5 {
			t.Fatalf("after UTC ExpireCache summary = %+v, want Hits=26 Misses=5", sum)
		}
	})
}
