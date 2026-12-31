package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

func testManagedConfig(t *testing.T, dataDir string) config.Server {
	t.Helper()
	cfg := config.Server{DataDir: dataDir, Listen: "127.0.0.1:0", UI: config.UI{Listen: "off"}}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPrepareSetupAndManagedLifecycle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	cfg := testManagedConfig(t, dir)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := PrepareSetup(ctx, cfg); err != nil {
		t.Fatalf("PrepareSetup: %v", err)
	}
	dbPath := filepath.Join(dir, store.File)
	keyPath := cfg.MasterKey.File
	for _, p := range []string{dbPath, keyPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("expected %s: %v", p, err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("%s perm = %o, want 0600", p, info.Mode().Perm())
		}
	}

	// Re-running PrepareSetup with complete state (e.g. after service.Install failed) preserves both files.
	dbBefore, _ := os.ReadFile(dbPath)
	keyBefore, _ := os.ReadFile(keyPath)
	if err := PrepareSetup(ctx, cfg); err != nil {
		t.Fatalf("idempotent PrepareSetup: %v", err)
	}
	dbAfter, _ := os.ReadFile(dbPath)
	keyAfter, _ := os.ReadFile(keyPath)
	if string(dbBefore) != string(dbAfter) || string(keyBefore) != string(keyAfter) {
		t.Fatal("second PrepareSetup modified existing database or master key")
	}

	startManaged := func() (string, func()) {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		s, err := NewManaged(runCtx, cfg, log)
		if err != nil {
			cancel()
			l.Close()
			t.Fatalf("NewManaged: %v", err)
		}
		s.listener = l
		done := make(chan error, 1)
		go func() { done <- s.Run(runCtx) }()
		select {
		case <-s.Addr:
		case err := <-done:
			cancel()
			t.Fatalf("managed server exited early: %v", err)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("managed server did not start")
		}
		fp := s.ca.Fingerprint()
		return fp, func() {
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("managed server stop: %v", err)
			}
		}
	}

	fp1, stop1 := startManaged()
	stop1()

	// Restarting with NewManaged keeps the same CA identity.
	fp2, stop2 := startManaged()
	stop2()
	if fp1 != fp2 {
		t.Fatalf("CA fingerprint changed across managed restart: %q != %q", fp1, fp2)
	}
}

func TestNewManagedRejectsMissingAndUninitializedState(t *testing.T) {
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("missing_data_dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "unmounted")
		cfg := testManagedConfig(t, dir)
		if s, err := NewManaged(ctx, cfg, log); err == nil {
			s.db.Close()
			t.Fatal("NewManaged succeeded for missing data_dir")
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("NewManaged created missing data_dir %s", dir)
		}
	})

	t.Run("empty_data_dir", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if s, err := NewManaged(ctx, cfg, log); err == nil {
			s.db.Close()
			t.Fatal("NewManaged succeeded for empty data_dir")
		}
		for _, p := range []string{filepath.Join(dir, store.File), cfg.MasterKey.File} {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("NewManaged created %s", p)
			}
		}
	})

	t.Run("empty_db_file", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		dbPath := filepath.Join(dir, store.File)
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if s, err := NewManaged(ctx, cfg, log); err == nil {
			s.db.Close()
			t.Fatal("NewManaged succeeded for empty db file")
		}
		if _, err := os.Lstat(cfg.MasterKey.File); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("NewManaged created master key for empty db")
		}
	})

	t.Run("blank_sqlite_db", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		dbPath := filepath.Join(dir, store.File)
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, "CREATE TABLE foreign_data (id INTEGER PRIMARY KEY)"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		raw.Close()
		if s, err := NewManaged(ctx, cfg, log); err == nil {
			s.db.Close()
			t.Fatal("NewManaged succeeded for uninitialized sqlite db")
		}
		if _, err := os.Lstat(cfg.MasterKey.File); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("NewManaged created master key for uninitialized db")
		}
	})

	t.Run("prepared_db_missing_master_key", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if err := store.Prepare(ctx, filepath.Join(dir, store.File)); err != nil {
			t.Fatal(err)
		}
		if s, err := NewManaged(ctx, cfg, log); err == nil {
			s.db.Close()
			t.Fatal("NewManaged succeeded without master key")
		}
		if _, err := os.Lstat(cfg.MasterKey.File); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("NewManaged created a new master key")
		}
	})

	t.Run("established_db_missing_master_key", func(t *testing.T) {
		s := startServer(t)
		cfg := s.cfg
		if err := os.Remove(cfg.MasterKey.File); err != nil {
			t.Fatal(err)
		}
		if m, err := NewManaged(ctx, cfg, log); err == nil {
			m.db.Close()
			t.Fatal("NewManaged succeeded on established DB without master key")
		}
		if _, err := os.Lstat(cfg.MasterKey.File); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("NewManaged created a new master key on established DB")
		}
	})

	t.Run("established_db_wrong_master_key", func(t *testing.T) {
		s := startServer(t)
		cfg := s.cfg
		otherKey := filepath.Join(t.TempDir(), "master.key")
		cfg.MasterKey.File = otherKey
		if _, err := secrets.Open(ctx, cfg.MasterKey, true); err != nil {
			t.Fatal(err)
		}
		if m, err := NewManaged(ctx, cfg, log); err == nil || !strings.Contains(err.Error(), "wrong master key") {
			if m != nil {
				m.db.Close()
			}
			t.Fatalf("NewManaged with wrong master key: err = %v", err)
		}
	})
}

func TestPrepareSetupHandlesPartialAndSpecialCases(t *testing.T) {
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("db_exists_without_default_key", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if err := store.Prepare(ctx, filepath.Join(dir, store.File)); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err == nil || !strings.Contains(err.Error(), "without master key") {
			t.Fatalf("PrepareSetup = %v, want missing master key error", err)
		}
		if _, err := os.Lstat(cfg.MasterKey.File); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("PrepareSetup generated master key over existing DB")
		}
	})

	t.Run("default_key_exists_without_db", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if _, err := secrets.Open(ctx, cfg.MasterKey, true); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err == nil || !strings.Contains(err.Error(), "without database") {
			t.Fatalf("PrepareSetup = %v, want missing database error", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, store.File)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("PrepareSetup created fresh DB alongside existing key")
		}
	})

	t.Run("sidecar_without_db", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if err := os.WriteFile(filepath.Join(dir, store.File+"-wal"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err == nil || !strings.Contains(err.Error(), "companion file") {
			t.Fatalf("PrepareSetup = %v, want companion file error", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, store.File)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("PrepareSetup created fresh DB despite WAL sidecar")
		}
	})

	t.Run("empty_db_file", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		dbPath := filepath.Join(dir, store.File)
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err == nil {
			t.Fatal("PrepareSetup succeeded with empty db file")
		}
		info, err := os.Stat(dbPath)
		if err != nil || info.Size() != 0 {
			t.Fatalf("empty db altered: info=%v err=%v", info, err)
		}
	})

	t.Run("custom_master_key_not_created", func(t *testing.T) {
		dir := t.TempDir()
		customKey := filepath.Join(t.TempDir(), "custom.key")
		cfg := config.Server{
			DataDir:   dir,
			Listen:    "127.0.0.1:0",
			UI:        config.UI{Listen: "off"},
			MasterKey: config.KeySource{File: customKey},
		}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err != nil {
			t.Fatalf("PrepareSetup: %v", err)
		}
		if _, err := os.Lstat(customKey); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("PrepareSetup created non-default master key")
		}
		if s, err := NewManaged(ctx, cfg, log); err == nil {
			s.db.Close()
			t.Fatal("NewManaged succeeded without custom master key")
		}
	})

	t.Run("postgres_skipped", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "unused")
		cfg := config.Server{
			DataDir:  dir,
			Listen:   "127.0.0.1:0",
			UI:       config.UI{Listen: "off"},
			Database: "postgres://user:pass@127.0.0.1:1/runherd",
		}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err != nil {
			t.Fatalf("PrepareSetup for postgres: %v", err)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("PrepareSetup created data_dir %s for postgres", dir)
		}
	})
}

func TestForegroundNewStillInitializes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fresh")
	cfg := testManagedConfig(t, dir)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(t.Context(), cfg, log)
	if err != nil {
		t.Fatalf("foreground New: %v", err)
	}
	s.db.Close()
	for _, p := range []string{filepath.Join(dir, store.File), cfg.MasterKey.File} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected foreground New to create %s: %v", p, err)
		}
	}
}

func TestManagedPreMarkerUpgradeAndPartialPKIUnderRun(t *testing.T) {
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("pre_marker_complete_pki_upgrades_and_preserves_ca", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		dbPath := filepath.Join(dir, store.File)

		s0, err := New(ctx, cfg, log)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ca0, err := pki.Open(ctx, s0.db, s0.box)
		if err != nil {
			s0.db.Close()
			t.Fatalf("pki.Open: %v", err)
		}
		fpBefore := ca0.Fingerprint()
		if err := s0.db.Close(); err != nil {
			t.Fatal(err)
		}

		// Simulate a pre-marker database containing both PKI keys without pki.initialized.
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, "DELETE FROM kv WHERE id = 'pki.initialized'"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		s, err := NewManaged(runCtx, cfg, log)
		if err != nil {
			cancel()
			l.Close()
			t.Fatalf("NewManaged pre-marker: %v", err)
		}
		s.listener = l
		done := make(chan error, 1)
		go func() { done <- s.Run(runCtx) }()
		select {
		case <-s.Addr:
		case err := <-done:
			cancel()
			t.Fatalf("managed server exited early: %v", err)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("managed server did not start")
		}
		fpAfter := s.ca.Fingerprint()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("managed server stop: %v", err)
		}
		if fpAfter != fpBefore {
			t.Fatalf("CA fingerprint changed across pre-marker upgrade: %q != %q", fpAfter, fpBefore)
		}
		// Verify pki.initialized was backfilled.
		raw, err = sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		var marker string
		if err := raw.QueryRowContext(ctx, "SELECT value FROM kv WHERE id = 'pki.initialized'").Scan(&marker); err != nil {
			t.Fatalf("expected pki.initialized backfill: %v", err)
		}
		if marker != "1" {
			t.Fatalf("pki.initialized = %q, want %q", marker, "1")
		}
	})

	for _, tc := range []struct {
		name    string
		deleteQ string
		wantErr string
	}{
		{"ca_only", "DELETE FROM kv WHERE id IN ('pki.signing', 'pki.initialized')", "pki.signing"},
		{"signing_only", "DELETE FROM kv WHERE id IN ('pki.ca', 'pki.initialized')", "pki.ca"},
		{"marker_only", "DELETE FROM kv WHERE id IN ('pki.ca', 'pki.signing')", "pki.initialized"},
	} {
		t.Run("partial_pki_"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := testManagedConfig(t, dir)
			dbPath := filepath.Join(dir, store.File)

			s0, err := New(ctx, cfg, log)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := pki.Open(ctx, s0.db, s0.box); err != nil {
				s0.db.Close()
				t.Fatalf("pki.Open: %v", err)
			}
			if err := s0.db.Close(); err != nil {
				t.Fatal(err)
			}

			// First verify NewManaged rejects the partial state before Run.
			raw, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, tc.deleteQ); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			if m, err := NewManaged(ctx, cfg, log); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				if m != nil {
					m.db.Close()
				}
				t.Fatalf("NewManaged(%s): err = %v, want substring %q", tc.name, err, tc.wantErr)
			}

			// Also verify Run fails closed if PKI state becomes partial after NewManaged.
			dir2 := t.TempDir()
			cfg2 := testManagedConfig(t, dir2)
			dbPath2 := filepath.Join(dir2, store.File)
			s1, err := New(ctx, cfg2, log)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pki.Open(ctx, s1.db, s1.box); err != nil {
				s1.db.Close()
				t.Fatal(err)
			}
			if err := s1.db.Close(); err != nil {
				t.Fatal(err)
			}
			m, err := NewManaged(ctx, cfg2, log)
			if err != nil {
				t.Fatalf("NewManaged before tamper: %v", err)
			}
			raw2, err := sql.Open("sqlite", dbPath2)
			if err != nil {
				m.db.Close()
				t.Fatal(err)
			}
			if _, err := raw2.ExecContext(ctx, tc.deleteQ); err != nil {
				raw2.Close()
				m.db.Close()
				t.Fatal(err)
			}
			if err := raw2.Close(); err != nil {
				m.db.Close()
				t.Fatal(err)
			}
			err = m.Run(ctx)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Run(%s): err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestCheckManagedState(t *testing.T) {
	ctx := t.Context()

	t.Run("missing_dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "missing")
		cfg := testManagedConfig(t, dir)
		err := CheckManagedState(cfg)
		if err == nil || !strings.Contains(err.Error(), "runherd setup") {
			t.Fatalf("CheckManagedState = %v, want guidance to runherd setup", err)
		}
		if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("CheckManagedState created %s", dir)
		}
	})

	t.Run("empty_dir", func(t *testing.T) {
		cfg := testManagedConfig(t, t.TempDir())
		if err := CheckManagedState(cfg); err == nil || !strings.Contains(err.Error(), "runherd setup") {
			t.Fatalf("CheckManagedState = %v, want guidance to runherd setup", err)
		}
	})

	t.Run("db_without_default_key", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if err := store.Prepare(ctx, filepath.Join(dir, store.File)); err != nil {
			t.Fatal(err)
		}
		if err := CheckManagedState(cfg); err == nil || !strings.Contains(err.Error(), "without master key") {
			t.Fatalf("CheckManagedState = %v", err)
		}
	})

	t.Run("key_without_db", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if _, err := secrets.Open(ctx, cfg.MasterKey, true); err != nil {
			t.Fatal(err)
		}
		if err := CheckManagedState(cfg); err == nil || !strings.Contains(err.Error(), "without database") {
			t.Fatalf("CheckManagedState = %v", err)
		}
	})

	t.Run("sidecar_without_db", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testManagedConfig(t, dir)
		if err := os.WriteFile(filepath.Join(dir, store.File+"-wal"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := CheckManagedState(cfg); err == nil || !strings.Contains(err.Error(), "companion file") {
			t.Fatalf("CheckManagedState = %v", err)
		}
	})

	t.Run("complete_default", func(t *testing.T) {
		cfg := testManagedConfig(t, t.TempDir())
		if err := PrepareSetup(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if err := CheckManagedState(cfg); err != nil {
			t.Fatalf("CheckManagedState = %v", err)
		}
	})

	t.Run("complete_custom_key", func(t *testing.T) {
		dir := t.TempDir()
		cfg := config.Server{
			DataDir:   dir,
			Listen:    "127.0.0.1:0",
			UI:        config.UI{Listen: "off"},
			MasterKey: config.KeySource{File: filepath.Join(t.TempDir(), "custom.key")},
		}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := PrepareSetup(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if err := CheckManagedState(cfg); err != nil {
			t.Fatalf("CheckManagedState = %v", err)
		}
	})

	t.Run("postgres_skipped", func(t *testing.T) {
		cfg := config.Server{
			DataDir:  filepath.Join(t.TempDir(), "unused"),
			Listen:   "127.0.0.1:0",
			UI:       config.UI{Listen: "off"},
			Database: "postgres://user:pass@127.0.0.1:1/runherd",
		}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := CheckManagedState(cfg); err != nil {
			t.Fatalf("CheckManagedState = %v", err)
		}
	})
}
