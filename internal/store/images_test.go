package store_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestActivateImageWithKV(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		for _, i := range []*store.Image{
			{ID: "1", Name: "linux", Recipe: "r1", Active: true},
			{ID: "2", Name: "linux", Recipe: ""},
			{ID: "3", Name: "mac", Recipe: "r2", Active: true},
		} {
			check(t, s.PutImage(ctx, i))
		}
		orig := []byte(`{"linux":{"ID":"img-auto","Machine":"agt-1"}}`)
		check(t, s.Set(ctx, "images", orig))

		// Reserved key fails without touching active image.
		if _, err := s.ActivateImageWithKV(ctx, "2", "lead.token", []byte("bad")); err == nil {
			t.Fatal("expected reserved key error")
		}
		assertActiveImages(t, s, map[string]bool{"1": true, "2": false, "3": true})

		// Nonexistent image fails without touching KV.
		if _, err := s.ActivateImageWithKV(ctx, "missing", "images", []byte(`{}`)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing image err = %v, want ErrNotFound", err)
		}
		got, err := s.Get(ctx, "images")
		check(t, err)
		if string(got) != string(orig) {
			t.Fatalf("kv changed on missing image: got %s, want %s", got, orig)
		}

		// Happy path commits image switch and KV update together.
		cleared := []byte(`{"linux":{}}`)
		out, err := s.ActivateImageWithKV(ctx, "2", "images", cleared)
		check(t, err)
		if out == nil || out.ID != "2" || !out.Active {
			t.Fatalf("returned image = %+v", out)
		}
		assertActiveImages(t, s, map[string]bool{"1": false, "2": true, "3": true})
		all, err := s.Images(ctx)
		check(t, err)
		for _, i := range all {
			if i.RetiredAt.IsZero() != (i.ID != "1") {
				t.Errorf("image %s RetiredAt = %v", i.ID, i.RetiredAt)
			}
		}
		got, err = s.Get(ctx, "images")
		check(t, err)
		if string(got) != string(cleared) {
			t.Fatalf("kv = %s, want %s", got, cleared)
		}

		// nil value deletes the KV key atomically with activation.
		_, err = s.ActivateImageWithKV(ctx, "1", "images", nil)
		check(t, err)
		assertActiveImages(t, s, map[string]bool{"1": true, "2": false, "3": true})
		if _, err := s.Get(ctx, "images"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("after nil KV update got %v, want ErrNotFound", err)
		}
	})
}

func TestActivateImageWithKVRollback(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		dbPath := filepath.Join(t.TempDir(), "runherd.db")
		s, err := store.Open(ctx, "", dbPath)
		check(t, err)
		defer s.Close()

		check(t, s.PutImage(ctx, &store.Image{ID: "1", Name: "linux", Recipe: "r1", Active: true}))
		check(t, s.PutImage(ctx, &store.Image{ID: "2", Name: "linux", Recipe: ""}))
		orig := []byte(`{"linux":{"ID":"img-auto","Machine":"agt-1"}}`)
		check(t, s.Set(ctx, "images", orig))

		raw, err := sql.Open("sqlite", dbPath)
		check(t, err)
		defer raw.Close()
		_, err = raw.ExecContext(ctx, `CREATE TRIGGER fail_images_kv BEFORE UPDATE ON kv WHEN NEW.id = 'images' BEGIN SELECT RAISE(ABORT, 'injected kv failure'); END;`)
		check(t, err)

		if _, err := s.ActivateImageWithKV(ctx, "2", "images", []byte(`{"linux":{}}`)); err == nil {
			t.Fatal("expected KV trigger failure")
		}
		assertActiveImages(t, s, map[string]bool{"1": true, "2": false})
		got, err := s.Get(ctx, "images")
		check(t, err)
		if string(got) != string(orig) {
			t.Fatalf("kv = %s, want %s", got, orig)
		}

		// Drop trigger and confirm normal atomic commit + persistence across reopen.
		_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_images_kv`)
		check(t, err)
		cleared := []byte(`{"linux":{}}`)
		_, err = s.ActivateImageWithKV(ctx, "2", "images", cleared)
		check(t, err)
		check(t, s.Close())

		reopened, err := store.Open(ctx, "", dbPath)
		check(t, err)
		defer reopened.Close()
		assertActiveImages(t, reopened, map[string]bool{"1": false, "2": true})
		got, err = reopened.Get(ctx, "images")
		check(t, err)
		if string(got) != string(cleared) {
			t.Fatalf("reopened kv = %s, want %s", got, cleared)
		}
	})

	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		pgURL := storetest.PostgresURL(t)
		s, err := store.Open(ctx, pgURL, "")
		check(t, err)
		defer s.Close()

		check(t, s.PutImage(ctx, &store.Image{ID: "1", Name: "linux", Recipe: "r1", Active: true}))
		check(t, s.PutImage(ctx, &store.Image{ID: "2", Name: "linux", Recipe: ""}))
		orig := []byte(`{"linux":{"ID":"img-auto","Machine":"agt-1"}}`)
		check(t, s.Set(ctx, "images", orig))

		conn, err := pgx.Connect(ctx, pgURL)
		check(t, err)
		defer conn.Close(ctx)
		_, err = conn.Exec(ctx, `
			CREATE FUNCTION fail_images_kv() RETURNS trigger AS $$
			BEGIN
				IF NEW.id = 'images' THEN
					RAISE EXCEPTION 'injected kv failure';
				END IF;
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;
			CREATE TRIGGER fail_images_kv BEFORE UPDATE ON kv FOR EACH ROW EXECUTE FUNCTION fail_images_kv();
		`)
		check(t, err)

		if _, err := s.ActivateImageWithKV(ctx, "2", "images", []byte(`{"linux":{}}`)); err == nil {
			t.Fatal("expected KV trigger failure")
		}
		assertActiveImages(t, s, map[string]bool{"1": true, "2": false})
		got, err := s.Get(ctx, "images")
		check(t, err)
		if string(got) != string(orig) {
			t.Fatalf("kv = %s, want %s", got, orig)
		}

		// Drop trigger, confirm atomic commit and persistence on fresh connection.
		_, err = conn.Exec(ctx, `DROP TRIGGER fail_images_kv ON kv`)
		check(t, err)
		cleared := []byte(`{"linux":{}}`)
		_, err = s.ActivateImageWithKV(ctx, "2", "images", cleared)
		check(t, err)
		check(t, s.Close())

		reopened, err := store.Open(ctx, pgURL, "")
		check(t, err)
		defer reopened.Close()
		assertActiveImages(t, reopened, map[string]bool{"1": false, "2": true})
		got, err = reopened.Get(ctx, "images")
		check(t, err)
		if string(got) != string(cleared) {
			t.Fatalf("reopened kv = %s, want %s", got, cleared)
		}
	})
}

func TestActivateImageWithKVDeposedLeader(t *testing.T) {
	ctx := t.Context()
	pgURL := storetest.PostgresURL(t)
	s, err := store.Open(ctx, pgURL, "")
	check(t, err)
	defer s.Close()

	_, release, err := s.Lead(ctx, func() { t.Error("unexpected standby") })
	check(t, err)
	defer release()

	check(t, s.PutImage(ctx, &store.Image{ID: "1", Name: "linux", Recipe: "r1", Active: true}))
	check(t, s.PutImage(ctx, &store.Image{ID: "2", Name: "linux", Recipe: ""}))
	orig := []byte(`{"linux":{"ID":"img-auto","Machine":"agt-1"}}`)
	check(t, s.Set(ctx, "images", orig))

	// Replace lead.token out-of-band to simulate another server taking leadership.
	conn, err := pgx.Connect(ctx, pgURL)
	check(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `UPDATE kv SET value = $1 WHERE id = 'lead.token'`, []byte("new-leader-token"))
	check(t, err)

	if _, err := s.ActivateImageWithKV(ctx, "2", "images", []byte(`{"linux":{}}`)); !errors.Is(err, store.ErrNotLeader) {
		t.Fatalf("deposed leader err = %v, want ErrNotLeader", err)
	}
	assertActiveImages(t, s, map[string]bool{"1": true, "2": false})
	got, err := s.Get(ctx, "images")
	check(t, err)
	if string(got) != string(orig) {
		t.Fatalf("kv changed by deposed leader: got %s, want %s", got, orig)
	}
}

func TestActivateImagePGConcurrent(t *testing.T) {
	ctx := t.Context()
	pgURL := storetest.PostgresURL(t)
	s, err := store.Open(ctx, pgURL, "")
	check(t, err)
	defer s.Close()

	for _, i := range []*store.Image{
		{ID: "a", Name: "linux", Active: true},
		{ID: "b", Name: "linux"},
		{ID: "c", Name: "linux"},
	} {
		check(t, s.PutImage(ctx, i))
	}

	for range 10 {
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, id := range []string{"b", "c"} {
			wg.Go(func() {
				<-start
				_, err := s.ActivateImage(ctx, id)
				errs <- err
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			check(t, err)
		}
		all, err := s.Images(ctx)
		check(t, err)
		activeCount := 0
		for _, i := range all {
			if i.Active {
				activeCount++
			}
		}
		if activeCount != 1 {
			t.Fatalf("expected exactly 1 active image after concurrent activations, got %d (%+v)", activeCount, all)
		}
		_, err = s.ActivateImage(ctx, "a")
		check(t, err)
	}
}

func assertActiveImages(t *testing.T, s *store.Store, want map[string]bool) {
	t.Helper()
	all, err := s.Images(t.Context())
	check(t, err)
	got := map[string]bool{}
	for _, i := range all {
		got[i.ID] = i.Active
	}
	if len(got) != len(want) {
		t.Fatalf("active images = %v, want %v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Fatalf("image %s active = %v, want %v (all=%v)", id, got[id], w, got)
		}
	}
}
