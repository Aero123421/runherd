package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func listDirNames(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, ",")
}

func makeCorruptIndexDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", uri(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT UNIQUE)"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	for i := range 200 {
		if _, err := db.Exec("INSERT INTO t VALUES (?, ?)", i, fmt.Sprintf("name-%04d", i)); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 4096 {
		t.Fatalf("expected multi-page sqlite file, got %d bytes", len(raw))
	}
	for i := len(raw) - 512; i < len(raw)-256; i++ {
		raw[i] ^= 0x55
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQuickCheck(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	good := filepath.Join(dir, "good.db")
	s, err := Open(ctx, "", good)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Make a standalone rollback-journal copy so quickCheck leaves no sidecars.
	standalone := filepath.Join(dir, "standalone.db")
	db, err := sql.Open("sqlite", uri(good, "mode=rw"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", standalone); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := quickCheck(ctx, standalone); err != nil {
		t.Fatalf("healthy quickCheck failed: %v", err)
	}
	if got := listDirNames(t, dir); strings.Contains(got, "standalone.db-") {
		t.Fatalf("quickCheck created sidecars on standalone snapshot: %s", got)
	}

	corrupt := filepath.Join(dir, "corrupt.db")
	makeCorruptIndexDB(t, corrupt)
	if err := quickCheck(ctx, corrupt); err == nil || !strings.Contains(err.Error(), "quick_check") {
		t.Fatalf("corrupt quickCheck = %v, want quick_check error", err)
	}

	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := quickCheck(ctx, empty); err == nil {
		t.Fatal("empty file passed quickCheck")
	}

	garbage := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(garbage, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := quickCheck(ctx, garbage); err == nil {
		t.Fatal("non-SQLite file passed quickCheck")
	}

	if err := quickCheck(ctx, filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing quickCheck = %v, want os.ErrNotExist", err)
	}
	if err := quickCheck(ctx, dir); err == nil {
		t.Fatal("directory passed quickCheck")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := quickCheck(canceled, standalone); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled quickCheck = %v, want context.Canceled", err)
	}
}

func TestCopyCheckedNoPublishOnFailure(t *testing.T) {
	ctx := t.Context()
	srcDir := t.TempDir()
	s, err := Open(ctx, "", filepath.Join(srcDir, File))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	assertNoStaging := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".runherd-backup-") {
				t.Errorf("leftover staging entry %q", e.Name())
			}
		}
	}

	t.Run("validate_failure_skips_check_and_publish", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "snap.db")
		checkCalled := false
		sentinel := errors.New("quick_check failed")
		err := copySnapshot(ctx, srcDir, dst,
			func(context.Context, string) error { return sentinel },
			func(context.Context, string) error { checkCalled = true; return nil },
		)
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if checkCalled {
			t.Fatal("check callback ran after validate failed")
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dst published despite validate failure: %v", err)
		}
		assertNoStaging(t, dstDir)
	})

	t.Run("check_failure_skips_publish", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "snap.db")
		sentinel := errors.New("missing pki")
		err := CopyChecked(ctx, srcDir, dst, func(context.Context, string) error { return sentinel })
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dst published despite check failure: %v", err)
		}
		assertNoStaging(t, dstDir)
	})

	t.Run("success", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "snap.db")
		called := false
		err := CopyChecked(ctx, srcDir, dst, func(ctx context.Context, snap string) error {
			called = true
			snapStore, err := OpenExisting(ctx, "", snap)
			if err != nil {
				return err
			}
			return snapStore.Close()
		})
		if err != nil {
			t.Fatal(err)
		}
		if !called {
			t.Fatal("check callback was not called")
		}
		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %o, want 600", info.Mode().Perm())
		}
		assertNoStaging(t, dstDir)
	})

	t.Run("existing_dest_skips_callbacks", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "existing.db")
		if err := os.WriteFile(dst, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		called := false
		err := copySnapshot(ctx, srcDir, dst,
			func(context.Context, string) error { called = true; return nil },
			func(context.Context, string) error { called = true; return nil },
		)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("err = %v, want os.ErrExist", err)
		}
		if called {
			t.Fatal("callbacks ran for existing destination")
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != "keep" {
			t.Fatalf("existing file = %q, %v", got, err)
		}
		assertNoStaging(t, dstDir)
	})
}

func TestCopyWALSidecarBehavior(t *testing.T) {
	ctx := t.Context()

	t.Run("closed_wal_leaves_no_sidecars", func(t *testing.T) {
		srcDir, dstDir := t.TempDir(), t.TempDir()
		s, err := Open(ctx, "", filepath.Join(srcDir, File))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, "k", []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if got := listDirNames(t, srcDir); got != File {
			t.Fatalf("source dir before Copy = %q, want %q", got, File)
		}
		if err := Copy(ctx, srcDir, filepath.Join(dstDir, "ok.db")); err != nil {
			t.Fatal(err)
		}
		if got := listDirNames(t, srcDir); got != File {
			t.Fatalf("source dir after Copy = %q, want %q", got, File)
		}
		// Failing check callback must also leave no WAL/SHM behind in source dir.
		_ = CopyChecked(ctx, srcDir, filepath.Join(dstDir, "fail.db"), func(context.Context, string) error {
			return errors.New("reject")
		})
		if got := listDirNames(t, srcDir); got != File {
			t.Fatalf("source dir after rejected CopyChecked = %q, want %q", got, File)
		}
	})

	t.Run("active_wal_reuses_sidecars", func(t *testing.T) {
		srcDir, dstDir := t.TempDir(), t.TempDir()
		dbPath := filepath.Join(srcDir, File)
		s, err := Open(ctx, "", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Set(ctx, "k", []byte("v")); err != nil {
			t.Fatal(err)
		}
		walBefore, err := os.Stat(dbPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		shmBefore, err := os.Stat(dbPath + "-shm")
		if err != nil {
			t.Fatal(err)
		}
		if err := Copy(ctx, srcDir, filepath.Join(dstDir, "live.db")); err != nil {
			t.Fatal(err)
		}
		walAfter, err := os.Stat(dbPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		shmAfter, err := os.Stat(dbPath + "-shm")
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(walBefore, walAfter) {
			t.Fatal("Copy replaced active WAL file")
		}
		if !os.SameFile(shmBefore, shmAfter) {
			t.Fatal("Copy replaced active SHM file")
		}
	})
}

func TestVerifySnapshot(t *testing.T) {
	ctx := t.Context()

	makeValid := func(t *testing.T) (string, string) {
		t.Helper()
		srcDir, dstDir := t.TempDir(), t.TempDir()
		s, err := Open(ctx, "", filepath.Join(srcDir, File))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, "hello", []byte("world")); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		snap := filepath.Join(dstDir, "snap.db")
		if err := Copy(ctx, srcDir, snap); err != nil {
			t.Fatal(err)
		}
		return snap, dstDir
	}

	assertUnchanged := func(t *testing.T, path string, beforeBytes []byte, beforeInfo os.FileInfo, beforeDir string) {
		t.Helper()
		afterBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(afterBytes) != string(beforeBytes) {
			t.Fatalf("%s bytes changed during VerifySnapshot", path)
		}
		afterInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || afterInfo.Mode() != beforeInfo.Mode() {
			t.Fatalf("%s metadata changed: before=(%v,%v) after=(%v,%v)", path, beforeInfo.ModTime(), beforeInfo.Mode(), afterInfo.ModTime(), afterInfo.Mode())
		}
		if afterDir := listDirNames(t, filepath.Dir(path)); afterDir != beforeDir {
			t.Fatalf("directory changed: before=%q after=%q", beforeDir, afterDir)
		}
	}

	t.Run("valid_standalone", func(t *testing.T) {
		snap, dstDir := makeValid(t)
		beforeBytes, err := os.ReadFile(snap)
		if err != nil {
			t.Fatal(err)
		}
		beforeInfo, err := os.Stat(snap)
		if err != nil {
			t.Fatal(err)
		}
		beforeDir := listDirNames(t, dstDir)
		var got []byte
		err = VerifySnapshot(ctx, snap, func(ctx context.Context, s *Store) error {
			var gerr error
			got, gerr = s.Get(ctx, "hello")
			return gerr
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "world" {
			t.Fatalf("got %q, want world", got)
		}
		assertUnchanged(t, snap, beforeBytes, beforeInfo, beforeDir)
	})

	t.Run("valid_closed_wal_not_modified", func(t *testing.T) {
		dir := t.TempDir()
		walSnap := filepath.Join(dir, "wal.db")
		s, err := Open(ctx, "", walSnap)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, "hello", []byte("wal-world")); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		beforeBytes, err := os.ReadFile(walSnap)
		if err != nil {
			t.Fatal(err)
		}
		beforeInfo, err := os.Stat(walSnap)
		if err != nil {
			t.Fatal(err)
		}
		beforeDir := listDirNames(t, dir)
		if err := VerifySnapshot(ctx, walSnap, nil); err != nil {
			t.Fatal(err)
		}
		assertUnchanged(t, walSnap, beforeBytes, beforeInfo, beforeDir)
	})

	t.Run("readonly_file_and_dir", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires non-root Unix permissions")
		}
		snap, dstDir := makeValid(t)
		if err := os.Chmod(snap, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dstDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(dstDir, 0o700)
			_ = os.Chmod(snap, 0o600)
		})
		if err := VerifySnapshot(ctx, snap, nil); err != nil {
			t.Fatalf("VerifySnapshot on read-only snapshot failed: %v", err)
		}
	})

	t.Run("symlink_to_valid", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks may require privileges on Windows")
		}
		snap, dstDir := makeValid(t)
		link := filepath.Join(dstDir, "latest.db")
		if err := os.Symlink(snap, link); err != nil {
			t.Fatal(err)
		}
		if err := VerifySnapshot(ctx, link, nil); err != nil {
			t.Fatalf("VerifySnapshot via symlink failed: %v", err)
		}
	})

	t.Run("rejects_sidecars_and_symlink_to_live", func(t *testing.T) {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			snap, _ := makeValid(t)
			if err := os.WriteFile(snap+suffix, []byte("side"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := VerifySnapshot(ctx, snap, nil); err == nil || !strings.Contains(err.Error(), "not standalone") {
				t.Errorf("suffix %s: err = %v, want not standalone", suffix, err)
			}
		}
		if runtime.GOOS != "windows" {
			snap, _ := makeValid(t)
			if err := os.WriteFile(snap+"-wal", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(t.TempDir(), "latest.db")
			if err := os.Symlink(snap, link); err != nil {
				t.Fatal(err)
			}
			if err := VerifySnapshot(ctx, link, nil); err == nil || !strings.Contains(err.Error(), "not standalone") {
				t.Errorf("symlink to live DB: err = %v, want not standalone", err)
			}
		}
	})

	t.Run("invalid_inputs", func(t *testing.T) {
		dir := t.TempDir()
		if err := VerifySnapshot(ctx, "", nil); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("empty path = %v, want os.ErrInvalid", err)
		}
		missing := filepath.Join(dir, "missing.db")
		if err := VerifySnapshot(ctx, missing, nil); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing = %v, want os.ErrNotExist", err)
		}
		if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing file was created: %v", err)
		}
		if err := VerifySnapshot(ctx, dir, nil); err == nil {
			t.Error("directory succeeded")
		}
		empty := filepath.Join(dir, "empty.db")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := VerifySnapshot(ctx, empty, nil); err == nil {
			t.Error("empty file succeeded")
		}
		garbage := filepath.Join(dir, "garbage.db")
		if err := os.WriteFile(garbage, []byte("not sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := VerifySnapshot(ctx, garbage, nil); err == nil {
			t.Error("garbage file succeeded")
		}
		if got, err := os.ReadFile(garbage); err != nil || string(got) != "not sqlite" {
			t.Errorf("garbage file modified: %q, %v", got, err)
		}
		corrupt := filepath.Join(dir, "corrupt.db")
		makeCorruptIndexDB(t, corrupt)
		beforeCorrupt, err := os.ReadFile(corrupt)
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifySnapshot(ctx, corrupt, nil); err == nil || !strings.Contains(err.Error(), "quick_check") {
			t.Errorf("corrupt = %v, want quick_check error", err)
		}
		if afterCorrupt, err := os.ReadFile(corrupt); err != nil || string(afterCorrupt) != string(beforeCorrupt) {
			t.Error("corrupt file modified")
		}
		generic := filepath.Join(dir, "generic.db")
		gdb, err := sql.Open("sqlite", uri(generic, ""))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gdb.Exec("CREATE TABLE demo (id INTEGER PRIMARY KEY)"); err != nil {
			gdb.Close()
			t.Fatal(err)
		}
		if err := gdb.Close(); err != nil {
			t.Fatal(err)
		}
		beforeGeneric, err := os.ReadFile(generic)
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifySnapshot(ctx, generic, nil); err == nil {
			t.Error("uninitialized DB succeeded")
		}
		if afterGeneric, err := os.ReadFile(generic); err != nil || string(afterGeneric) != string(beforeGeneric) {
			t.Error("uninitialized DB modified")
		}
		badSchema := filepath.Join(dir, "bad-schema.db")
		bs, err := Open(ctx, "", badSchema)
		if err != nil {
			t.Fatal(err)
		}
		if err := bs.Close(); err != nil {
			t.Fatal(err)
		}
		bdb, err := sql.Open("sqlite", uri(badSchema, "mode=rw"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bdb.Exec("UPDATE schema_version SET version = 99"); err != nil {
			bdb.Close()
			t.Fatal(err)
		}
		if err := bdb.Close(); err != nil {
			t.Fatal(err)
		}
		if err := VerifySnapshot(ctx, badSchema, nil); err == nil {
			t.Error("incompatible schema version succeeded")
		}
		snap, _ := makeValid(t)
		sentinel := errors.New("check rejected")
		if err := VerifySnapshot(ctx, snap, func(context.Context, *Store) error { return sentinel }); !errors.Is(err, sentinel) {
			t.Errorf("check error = %v, want %v", err, sentinel)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := VerifySnapshot(canceled, snap, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled = %v, want context.Canceled", err)
		}
	})
}

func TestValidateWindowsPath(t *testing.T) {
	valid := []string{
		`C:\dir\snap.db`,
		`C:/dir/snap.db`,
		`C:snap.db`,
		`\\server\share\dir\snap.db`,
		`\\?\C:\dir\snap.db`,
		`\\?\UNC\server\share\dir\snap.db`,
		`C:\dir\.\snap.db`,
		`C:\dir\..\snap.db`,
		`dir\snap.db`,
		`snap.db`,
		`C:\dir\console.db`,
		`C:\dir\null.db`,
		`C:\dir\com10.db`,
		`C:\dir\lpt0.db`,
		`C:\dir\runherd.db`,
		`C:\dir\my.con.db`,
	}
	for _, p := range valid {
		if err := validateWindowsPath("copy", p); err != nil {
			t.Errorf("validateWindowsPath(%q) = %v, want nil", p, err)
		}
	}

	invalid := []string{
		`C:\dir\snap.db.`,
		`C:\dir\snap.db `,
		"C:\\dir\\snap.db\t",
		`C:\dir\runherd.db-wal.`,
		`C:\dir\runherd.db-wal `,
		`C:\dir\runherd.db-shm.`,
		`C:\dir\runherd.db-journal `,
		`C:\dir\snap.db:stream`,
		`C:\dir\snap.db::$DATA`,
		`C:\dir\dir:ads\snap.db`,
		`C:\dir\sub.\snap.db`,
		`C:\dir\sub \snap.db`,
		`C:\dir\.. \snap.db`,
		`C:\dir\...\snap.db`,
		`\\?\C:\dir\snap.db.`,
		`\\?\C:\dir\snap.db `,
		`\\?\UNC\server\share\dir\snap.db.`,
		`C:\dir\CON`,
		`C:\dir\con.db`,
		`C:\dir\NUL.sqlite`,
		`C:\dir\PRN`,
		`C:\dir\AUX.db`,
		`C:\dir\COM1.db`,
		`C:\dir\COM9.db`,
		`C:\dir\LPT1.db`,
		`C:\dir\LPT9.db`,
		`C:\dir\con .db`,
		`CON`,
		`snap.db.`,
		`\\.\NUL`,
		`\\.\C:\dir\snap.db`,
		`\\?\pipe\foo`,
		`\\?\GLOBALROOT\Device\Harddisk0\snap.db`,
		`\\server`,
		`\\server\share:ads\snap.db`,
	}
	for _, p := range invalid {
		if err := validateWindowsPath("copy", p); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("validateWindowsPath(%q) = %v, want os.ErrInvalid", p, err)
		}
	}

	if got := normalizeWindowsName("runherd.db-wal. "); got != "runherd.db-wal" {
		t.Errorf("normalizeWindowsName trailing dot/space = %q, want runherd.db-wal", got)
	}
	if got := normalizeWindowsName("runherd.db-wal::$DATA"); got != "runherd.db-wal" {
		t.Errorf("normalizeWindowsName ADS = %q, want runherd.db-wal", got)
	}
}

func TestPublishCheckedRollbackOnRacingSidecar(t *testing.T) {
	t.Run("rolls_back_on_sidecar_created_during_publish", func(t *testing.T) {
		dir := t.TempDir()
		tmp := filepath.Join(dir, "snapshot.db")
		dst := filepath.Join(dir, "snap.db")
		if err := os.WriteFile(tmp, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := publishChecked(dst, tmp, dir, dst, func(from, to string) error {
			if err := os.Rename(from, to); err != nil {
				return err
			}
			// Simulate a conflicting sidecar appearing between pre-check and publish completion.
			return os.WriteFile(to+"-wal", []byte("stale-wal"), 0o600)
		})
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("publishChecked = %v, want os.ErrExist", err)
		}
		if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("dst was not rolled back after sidecar conflict: %v", lerr)
		}
		if got, rerr := os.ReadFile(dst + "-wal"); rerr != nil || string(got) != "stale-wal" {
			t.Fatalf("sidecar changed: %q, %v", got, rerr)
		}
	})

	t.Run("succeeds_without_sidecars", func(t *testing.T) {
		dir := t.TempDir()
		tmp := filepath.Join(dir, "snapshot.db")
		dst := filepath.Join(dir, "snap.db")
		if err := os.WriteFile(tmp, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := publishChecked(dst, tmp, dir, dst, publishNoReplace); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != "ok" {
			t.Fatalf("dst = %q, %v", got, err)
		}
	})

	t.Run("removeStagedMatch_preserves_different_file", func(t *testing.T) {
		dir := t.TempDir()
		staged := filepath.Join(dir, "staged.db")
		other := filepath.Join(dir, "other.db")
		if err := os.WriteFile(staged, []byte("staged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(other, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantInfo, err := os.Lstat(staged)
		if err != nil {
			t.Fatal(err)
		}
		if err := removeStagedMatch(wantInfo, other); err == nil {
			t.Fatal("expected error when target file does not match staged file")
		}
		if got, err := os.ReadFile(other); err != nil || string(got) != "keep" {
			t.Fatalf("unrelated file changed or removed: %q, %v", got, err)
		}
		if err := removeStagedMatch(wantInfo, filepath.Join(dir, "missing.db")); err != nil {
			t.Fatalf("missing file returned error: %v", err)
		}
	})
}
