package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestResolveGitHubTarget(t *testing.T) {
	run := func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Millisecond)

		// 1. Fresh target and immutable ID mapping saved atomically.
		t1, retired, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/100", App: "app", Name: "me/site",
			URL: "https://github.com/me/site", InstallationID: 1, NewID: "tgt_1", CreatedAt: now,
		})
		if err != nil || retired != "" || t1 == nil || t1.ID != "tgt_1" {
			t.Fatalf("fresh resolve = (%+v, %q, %v)", t1, retired, err)
		}
		mapped, err := db.Get(ctx, "github.target/https://github.com/true/100")
		if err != nil || string(mapped) != "tgt_1" {
			t.Fatalf("kv mapping = (%q, %v), want tgt_1", mapped, err)
		}
		if err := db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_old", TargetID: t1.ID, Label: "linux", RemoteID: 42}); err != nil {
			t.Fatal(err)
		}

		// 2. Same immutable ID with a new name reuses the target ID.
		renamed, retired, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/100", App: "app", Name: "me/renamed",
			URL: "https://github.com/me/renamed", InstallationID: 1, NewID: "tgt_unused", CreatedAt: now,
		})
		if err != nil || retired != "" || renamed == nil || renamed.ID != "tgt_1" || renamed.Name != "me/renamed" {
			t.Fatalf("rename resolve = (%+v, %q, %v)", renamed, retired, err)
		}

		// Rename back to me/site, then simulate delete + recreate under ID 200 (M57).
		if _, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/100", App: "app", Name: "me/site",
			URL: "https://github.com/me/site", InstallationID: 1, NewID: "tgt_unused", CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		// If the old target is still in Served, do not retire or reuse it.
		blocked, retired, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/200", App: "app", Name: "me/site",
			URL: "https://github.com/me/site", InstallationID: 2, NewID: "tgt_2", CreatedAt: now,
			Served: map[string]bool{"tgt_1": true},
		})
		if err != nil || blocked != nil || retired != "" {
			t.Fatalf("served conflict = (%+v, %q, %v), want (nil, \"\", nil)", blocked, retired, err)
		}

		// Recreated repo with a new immutable ID gets a brand-new Target ID,
		// while the old target is retired (Gone=true) with its history intact.
		t2, retired, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/200", App: "app", Name: "me/site",
			URL: "https://github.com/me/site", InstallationID: 2, NewID: "tgt_2", CreatedAt: now,
		})
		if err != nil || retired != "tgt_1" || t2 == nil || t2.ID != "tgt_2" || t2.Gone {
			t.Fatalf("recreated resolve = (%+v, %q, %v), want (tgt_2, tgt_1, nil)", t2, retired, err)
		}
		old, err := db.Target(ctx, "tgt_1")
		if err != nil || !old.Gone || !strings.Contains(old.URL, "#deleted-tgt_1") || old.Name != "me/site" {
			t.Fatalf("old target = (%+v, %v), want Gone with retired URL", old, err)
		}
		oldSet, err := db.ScaleSet(ctx, "tgt_1", "linux")
		if err != nil || oldSet.ID != "set_old" || oldSet.RemoteID != 42 {
			t.Fatalf("old scale set = (%+v, %v), want preserved", oldSet, err)
		}
		if _, err := db.ScaleSet(ctx, "tgt_2", "linux"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("new target unexpectedly inherited scale set: %v", err)
		}
		if got, err := db.Get(ctx, "github.target/https://github.com/true/200"); err != nil || string(got) != "tgt_2" {
			t.Fatalf("new mapping = (%q, %v), want tgt_2", got, err)
		}
		if got, err := db.Get(ctx, "github.target/https://github.com/true/100"); err != nil || string(got) != "tgt_1" {
			t.Fatalf("old mapping = (%q, %v), want tgt_1", got, err)
		}

		// 3. Legacy target with no immutable ID mapping is adopted via URL fallback.
		legacy := &store.Target{
			ID: "tgt_legacy", Kind: "github", App: "app", Name: "me/legacy",
			URL: "https://github.com/me/legacy", InstallationID: 3, CreatedAt: now,
		}
		if err := db.PutTarget(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		adopted, retired, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/300", App: "app", Name: "me/legacy",
			URL: "https://github.com/me/legacy", InstallationID: 3, NewID: "tgt_new", CreatedAt: now,
		})
		if err != nil || retired != "" || adopted == nil || adopted.ID != "tgt_legacy" {
			t.Fatalf("legacy adopt = (%+v, %q, %v), want tgt_legacy", adopted, retired, err)
		}
		if got, err := db.Get(ctx, "github.target/https://github.com/true/300"); err != nil || string(got) != "tgt_legacy" {
			t.Fatalf("legacy mapping = (%q, %v), want tgt_legacy", got, err)
		}

		// 4. Rename into a URL occupied by another GitHub target retires that other target.
		t3, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/400", App: "app", Name: "me/old400",
			URL: "https://github.com/me/old400", InstallationID: 4, NewID: "tgt_4", CreatedAt: now,
		})
		if err != nil || t3.ID != "tgt_4" {
			t.Fatalf("t3 = (%+v, %v)", t3, err)
		}
		moved, retired, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/400", App: "app", Name: "me/site",
			URL: "https://github.com/me/site", InstallationID: 4, NewID: "tgt_unused", CreatedAt: now,
		})
		if err != nil || retired != "tgt_2" || moved == nil || moved.ID != "tgt_4" || moved.URL != "https://github.com/me/site" {
			t.Fatalf("rename collision = (%+v, %q, %v), want (tgt_4, tgt_2, nil)", moved, retired, err)
		}

		// 5. Non-GitHub target occupying the URL is never adopted or retired.
		gitlab := &store.Target{
			ID: "tgt_gl", Kind: "gitlab", Name: "team", URL: "https://github.com/me/gitlab", CreatedAt: now,
		}
		if err := db.PutTarget(ctx, gitlab); err != nil {
			t.Fatal(err)
		}
		if _, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: "github.target/https://github.com/true/500", App: "app", Name: "me/gitlab",
			URL: "https://github.com/me/gitlab", InstallationID: 5, NewID: "tgt_5", CreatedAt: now,
		}); !errors.Is(err, store.ErrExists) {
			t.Fatalf("non-github collision err = %v, want ErrExists", err)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		run(t, storetest.Open(t))
	})

	t.Run("postgres", func(t *testing.T) {
		db, err := store.Open(t.Context(), storetest.PostgresURL(t), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		run(t, db)
	})
}
