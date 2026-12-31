package store_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestOpenRejectsNegativeSchemaVersion(t *testing.T) {
	for _, ver := range []int{-1, -99} {
		t.Run(fmt.Sprintf("sqlite/%d", ver), func(t *testing.T) {
			t.Parallel()
			p := filepath.Join(t.TempDir(), "runherd.db")
			s, err := store.Open(t.Context(), "", p)
			check(t, err)
			check(t, s.Close())

			raw, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)")
			check(t, err)
			_, err = raw.ExecContext(t.Context(), "UPDATE schema_version SET version = ?", ver)
			check(t, err)
			check(t, raw.Close())

			if _, err := store.Open(t.Context(), "", p); err == nil {
				t.Fatalf("expected Open to reject negative schema version %d", ver)
			}
		})
	}
	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		u := storetest.PostgresURL(t)
		s, err := store.Open(t.Context(), u, "")
		check(t, err)
		check(t, s.Close())

		raw, closeRaw := openRawDB(t, s, u, "")
		defer closeRaw()
		_, err = raw.ExecContext(t.Context(), "UPDATE schema_version SET version = -1")
		check(t, err)

		if _, err := store.Open(t.Context(), u, ""); err == nil {
			t.Fatal("expected Open to reject negative PostgreSQL schema version -1")
		}
	})
}
