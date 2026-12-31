package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPrepareAndOpenManaged(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, File)

	if err := Prepare(ctx, dbPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		t.Fatalf("prepared db mode=%v size=%d", info.Mode(), info.Size())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("prepared db perm = %o, want 0600", info.Mode().Perm())
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(dbPath + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected companion file %s%s after Prepare (err=%v)", dbPath, suffix, err)
		}
	}

	// Prepare must never clobber an existing file.
	orig, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := Prepare(ctx, dbPath); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second Prepare err = %v, want os.ErrExist", err)
	}
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(orig) {
		t.Fatal("second Prepare modified existing database")
	}

	// OpenManaged opens the prepared DB in mode=rw and enables WAL.
	s, err := OpenManaged(ctx, "", dbPath)
	if err != nil {
		t.Fatalf("OpenManaged: %v", err)
	}
	defer s.Close()
	if !s.wal {
		t.Fatal("expected OpenManaged to enable WAL mode")
	}
	if err := s.Set(ctx, "k", []byte("v")); err != nil {
		t.Fatalf("write through OpenManaged: %v", err)
	}
	got, err := s.Get(ctx, "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("Get = %q, %v; want %q, nil", got, err, "v")
	}
}

func TestPrepareNoClobberSymlinkAndSidecars(t *testing.T) {
	ctx := t.Context()

	t.Run("existing_symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "missing.db")
		link := filepath.Join(dir, File)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := Prepare(ctx, link); !errors.Is(err, os.ErrExist) {
			t.Fatalf("Prepare over symlink err = %v, want os.ErrExist", err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Prepare created symlink target %s", target)
		}
	})

	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run("existing_sidecar"+suffix, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, File)
			if err := os.WriteFile(dbPath+suffix, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := Prepare(ctx, dbPath); !errors.Is(err, os.ErrExist) {
				t.Fatalf("Prepare with sidecar %s err = %v, want os.ErrExist", suffix, err)
			}
			if _, err := os.Lstat(dbPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Prepare created %s despite sidecar %s", dbPath, suffix)
			}
		})
	}

	t.Run("invalid_paths", func(t *testing.T) {
		for _, p := range []string{"", ".", "..", t.TempDir() + string(filepath.Separator)} {
			if err := Prepare(ctx, p); err == nil {
				t.Errorf("Prepare(%q) succeeded", p)
			}
		}
	})
}

func TestOpenManagedRejectsMissingEmptyAndInvalid(t *testing.T) {
	ctx := t.Context()

	t.Run("missing_dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "unmounted")
		dbPath := filepath.Join(dir, File)
		if s, err := OpenManaged(ctx, "", dbPath); err == nil {
			s.Close()
			t.Fatal("OpenManaged succeeded for missing directory")
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenManaged created directory %s", dir)
		}
	})

	t.Run("missing_file", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), File)
		if s, err := OpenManaged(ctx, "", dbPath); err == nil {
			s.Close()
			t.Fatal("OpenManaged succeeded for missing file")
		}
		if _, err := os.Lstat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenManaged created %s", dbPath)
		}
	})

	t.Run("empty_file", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), File)
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if s, err := OpenManaged(ctx, "", dbPath); err == nil {
			s.Close()
			t.Fatal("OpenManaged succeeded for empty file")
		}
		info, err := os.Stat(dbPath)
		if err != nil || info.Size() != 0 {
			t.Fatalf("empty file changed: info=%v err=%v", info, err)
		}
	})

	t.Run("blank_sqlite_db", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), File)
		raw, err := sql.Open("sqlite", uri(dbPath, ""))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, "CREATE TABLE other (id INTEGER PRIMARY KEY)"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		if s, err := OpenManaged(ctx, "", dbPath); err == nil {
			s.Close()
			t.Fatal("OpenManaged succeeded for uninitialized SQLite database")
		}
		// Ensure neither schema_version nor WAL sidecars were created.
		raw, err = sql.Open("sqlite", uri(dbPath, "mode=ro"))
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		var count int
		if err := raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'schema_version'").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatal("OpenManaged created schema_version in uninitialized database")
		}
		var mode string
		if err := raw.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if mode != "delete" {
			t.Fatalf("journal_mode = %q, want delete", mode)
		}
	})

	t.Run("bad_schema_versions", func(t *testing.T) {
		for _, tc := range []struct {
			q       string
			wantErr string
		}{
			{"DELETE FROM schema_version", "not an initialized"},
			{"UPDATE schema_version SET version = 0", "not an initialized"},
			{"UPDATE schema_version SET version = -1", "not an initialized"},
			{"UPDATE schema_version SET version = 99", "newer version"},
		} {
			dbPath := filepath.Join(t.TempDir(), File)
			if err := Prepare(ctx, dbPath); err != nil {
				t.Fatal(err)
			}
			raw, err := sql.Open("sqlite", uri(dbPath, "mode=rw"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, tc.q); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := OpenManaged(ctx, "", dbPath)
			if err == nil {
				s.Close()
				t.Fatalf("OpenManaged succeeded after %q", tc.q)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("after %q: err = %q, want substring %q", tc.q, err.Error(), tc.wantErr)
			}
		}
	})

	t.Run("missing_required_table", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), File)
		if err := Prepare(ctx, dbPath); err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", uri(dbPath, "mode=rw"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, "DROP TABLE kv"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		if s, err := OpenManaged(ctx, "", dbPath); err == nil || !strings.Contains(err.Error(), "kv") {
			if s != nil {
				s.Close()
			}
			t.Fatalf("OpenManaged without kv: err = %v", err)
		}
	})

	t.Run("broken_symlink", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "gone.db")
		link := filepath.Join(t.TempDir(), File)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if s, err := OpenManaged(ctx, "", link); err == nil {
			s.Close()
			t.Fatal("OpenManaged succeeded for broken symlink")
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenManaged created symlink target %s", target)
		}
	})

	t.Run("canceled_context", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), File)
		if err := Prepare(ctx, dbPath); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if s, err := OpenManaged(cctx, "", dbPath); err == nil {
			s.Close()
			t.Fatal("OpenManaged succeeded with canceled context")
		}
	})
}

func TestOpenManagedValidUpgrade(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), File)
	if err := Prepare(ctx, dbPath); err != nil {
		t.Fatal(err)
	}
	v1, err := OpenManaged(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := v1.Set(ctx, "existing", []byte("preserved")); err != nil {
		v1.Close()
		t.Fatal(err)
	}
	if err := v1.Close(); err != nil {
		t.Fatal(err)
	}

	origMigrations := migrations
	origSchemas := recoverySchemas
	t.Cleanup(func() {
		migrations = origMigrations
		recoverySchemas = origSchemas
	})
	migrations = append(append([]string(nil), origMigrations...), `CREATE TABLE upgrade_marker (id TEXT PRIMARY KEY);`)
	recoverySchemas = append(append([][]schemaTable(nil), origSchemas...), []schemaTable{{name: "upgrade_marker", columns: []string{"id"}}})

	// Valid v1 DB upgrades cleanly to v2 under OpenManaged.
	v2, err := OpenManaged(ctx, "", dbPath)
	if err != nil {
		t.Fatalf("OpenManaged upgrade: %v", err)
	}
	defer v2.Close()
	if !v2.wal {
		t.Fatal("expected WAL mode after managed upgrade")
	}
	var version int
	if err := v2.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("schema_version = %d, want 2", version)
	}
	got, err := v2.Get(ctx, "existing")
	if err != nil || string(got) != "preserved" {
		t.Fatalf("Get(existing) = %q, %v; want preserved", got, err)
	}
	if _, err := v2.db.ExecContext(ctx, "INSERT INTO upgrade_marker (id) VALUES ('ok')"); err != nil {
		t.Fatalf("insert into upgraded table: %v", err)
	}

	// Damaged v1 DB missing a v1 table must fail before migration v2 runs.
	badPath := filepath.Join(t.TempDir(), File)
	migrations = origMigrations
	recoverySchemas = origSchemas
	if err := Prepare(ctx, badPath); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", uri(badPath, "mode=rw"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, "DROP TABLE agents"); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	migrations = append(append([]string(nil), origMigrations...), `CREATE TABLE upgrade_marker (id TEXT PRIMARY KEY);`)
	recoverySchemas = append(append([][]schemaTable(nil), origSchemas...), []schemaTable{{name: "upgrade_marker", columns: []string{"id"}}})
	if s, err := OpenManaged(ctx, "", badPath); err == nil {
		s.Close()
		t.Fatal("OpenManaged upgraded damaged v1 database")
	}
	raw, err = sql.Open("sqlite", uri(badPath, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := raw.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("damaged DB schema_version changed to %d, want 1", version)
	}
}

func TestOpenManagedSymlink(t *testing.T) {
	ctx := t.Context()
	realDir := t.TempDir()
	realPath := filepath.Join(realDir, File)
	if err := Prepare(ctx, realPath); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), File)
	if err := os.Symlink(realPath, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	s, err := OpenManaged(ctx, "", link)
	if err != nil {
		t.Fatalf("OpenManaged via symlink: %v", err)
	}
	defer s.Close()
	if err := s.Set(ctx, "via", []byte("symlink")); err != nil {
		t.Fatal(err)
	}
}
