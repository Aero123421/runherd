package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/store"
)

func seedSQLite(t *testing.T, dir string) *sql.DB {
	t.Helper()
	src, err := sql.Open("sqlite", filepath.Join(dir, store.File))
	check(t, err)
	t.Cleanup(func() { src.Close() })
	src.SetMaxOpenConns(1)
	for _, q := range []string{
		"CREATE TABLE demo (id INTEGER PRIMARY KEY, body TEXT NOT NULL)",
		"INSERT INTO demo (id, body) VALUES (42, 'secret')",
	} {
		_, err = src.Exec(q)
		check(t, err)
	}
	return src
}

func assertNoStagingDirs(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	check(t, err)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".runherd-backup-") {
			t.Errorf("leftover staging entry %q in %s", e.Name(), dir)
		}
	}
}

func findStagingDir(dir string) (string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".runherd-backup-") {
			return filepath.Join(dir, e.Name()), true
		}
	}
	return "", false
}

func verifySnapshotDB(t *testing.T, path string, wantID int, wantBody string) {
	t.Helper()
	info, err := os.Lstat(path)
	check(t, err)
	if !info.Mode().IsRegular() {
		t.Fatalf("%s is not a regular file: %v", path, info.Mode())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %o, want 600", path, info.Mode().Perm())
	}
	copyDB, err := sql.Open("sqlite", path)
	check(t, err)
	defer copyDB.Close()
	var quick string
	check(t, copyDB.QueryRow("PRAGMA quick_check").Scan(&quick))
	if quick != "ok" {
		t.Fatalf("quick_check = %q, want ok", quick)
	}
	var id int
	var body string
	check(t, copyDB.QueryRow("SELECT id, body FROM demo").Scan(&id, &body))
	if id != wantID || body != wantBody {
		t.Fatalf("snapshot row = (%d, %q), want (%d, %q)", id, body, wantID, wantBody)
	}
}

func TestCopyHidesIncompleteSnapshot(t *testing.T) {
	ctx := t.Context()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	dst := filepath.Join(dstDir, "snap.db")
	src := seedSQLite(t, srcDir)
	_, err := src.Exec("BEGIN EXCLUSIVE")
	check(t, err)

	done := make(chan error, 1)
	go func() { done <- store.Copy(ctx, srcDir, dst) }()

	deadline := time.Now().Add(2 * time.Second)
	var sawStaging bool
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(dst); err == nil {
			t.Fatalf("destination %s became visible before Copy completed", dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lstat dst: %v", err)
		}
		if stageDir, ok := findStagingDir(dstDir); ok {
			sawStaging = true
			if runtime.GOOS != "windows" {
				dirInfo, err := os.Stat(stageDir)
				check(t, err)
				if dirInfo.Mode().Perm() != 0o700 {
					t.Errorf("staging dir mode = %o, want 700", dirInfo.Mode().Perm())
				}
				fileInfo, err := os.Stat(filepath.Join(stageDir, "snapshot.db"))
				if err == nil && fileInfo.Mode().Perm() != 0o600 {
					t.Errorf("staging file mode = %o, want 600", fileInfo.Mode().Perm())
				}
			}
			// Keep polling briefly while locked to ensure dst never appears.
			time.Sleep(100 * time.Millisecond)
			if _, err := os.Lstat(dst); err == nil {
				t.Fatalf("destination %s became visible while source remained locked", dst)
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !sawStaging {
		t.Error("expected staging directory in destination directory during backup")
	}
	_, err = src.Exec("ROLLBACK")
	check(t, err)
	check(t, <-done)
	verifySnapshotDB(t, dst, 42, "secret")
	assertNoStagingDirs(t, dstDir)
}

func TestCopyNoClobber(t *testing.T) {
	ctx := t.Context()
	srcDir := t.TempDir()
	seedSQLite(t, srcDir)

	t.Run("regular_file", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "existing.db")
		check(t, os.WriteFile(dst, []byte("keep-me"), 0o600))
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy = %v, want os.ErrExist", err)
		}
		got, err := os.ReadFile(dst)
		check(t, err)
		if string(got) != "keep-me" {
			t.Fatalf("existing file changed to %q", got)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("directory", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "existing-dir")
		check(t, os.Mkdir(dst, 0o700))
		marker := filepath.Join(dst, "marker")
		check(t, os.WriteFile(marker, []byte("keep"), 0o600))
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy = %v, want os.ErrExist", err)
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != "keep" {
			t.Fatalf("directory marker = %q, %v", got, err)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("symlink_to_file", func(t *testing.T) {
		dstDir := t.TempDir()
		target := filepath.Join(dstDir, "target.db")
		check(t, os.WriteFile(target, []byte("target-data"), 0o600))
		dst := filepath.Join(dstDir, "link.db")
		if err := os.Symlink(target, dst); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy = %v, want os.ErrExist", err)
		}
		info, err := os.Lstat(dst)
		check(t, err)
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was replaced with %v", info.Mode())
		}
		got, err := os.ReadFile(target)
		check(t, err)
		if string(got) != "target-data" {
			t.Fatalf("symlink target changed to %q", got)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("dangling_symlink", func(t *testing.T) {
		dstDir := t.TempDir()
		target := filepath.Join(dstDir, "missing-target.db")
		dst := filepath.Join(dstDir, "dangling.db")
		if err := os.Symlink(target, dst); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy = %v, want os.ErrExist", err)
		}
		info, err := os.Lstat(dst)
		check(t, err)
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("dangling symlink was replaced with %v", info.Mode())
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dangling symlink target exists: %v", err)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("symlink_to_dir", func(t *testing.T) {
		dstDir := t.TempDir()
		target := filepath.Join(dstDir, "real-dir")
		check(t, os.Mkdir(target, 0o700))
		dst := filepath.Join(dstDir, "dir-link")
		if err := os.Symlink(target, dst); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy = %v, want os.ErrExist", err)
		}
		info, err := os.Lstat(dst)
		check(t, err)
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("directory symlink was replaced with %v", info.Mode())
		}
		assertNoStagingDirs(t, dstDir)
	})
}

func TestCopyConcurrentWriters(t *testing.T) {
	ctx := t.Context()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	seedSQLite(t, srcDir)
	dst := filepath.Join(dstDir, "race.db")

	const writers = 8
	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			errs[i] = store.Copy(ctx, srcDir, dst)
		})
	}
	close(start)
	wg.Wait()

	var ok, exists int
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, os.ErrExist):
			exists++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || exists != writers-1 {
		t.Fatalf("results: ok=%d exists=%d (want 1 and %d)", ok, exists, writers-1)
	}
	verifySnapshotDB(t, dst, 42, "secret")
	assertNoStagingDirs(t, dstDir)
}

func TestCopyRacingCreateDuringBackup(t *testing.T) {
	for _, kind := range []string{"file", "dangling_symlink"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			srcDir, dstDir := t.TempDir(), t.TempDir()
			dst := filepath.Join(dstDir, "race.db")
			target := filepath.Join(dstDir, "never-create.db")
			src := seedSQLite(t, srcDir)
			_, err := src.Exec("BEGIN EXCLUSIVE")
			check(t, err)

			done := make(chan error, 1)
			go func() { done <- store.Copy(ctx, srcDir, dst) }()

			deadline := time.Now().Add(2 * time.Second)
			for {
				if _, ok := findStagingDir(dstDir); ok {
					break
				}
				if time.Now().After(deadline) {
					_, _ = src.Exec("ROLLBACK")
					t.Fatal("timed out waiting for staging directory")
				}
				time.Sleep(time.Millisecond)
			}
			// Now Copy has passed the upfront Lstat check and is waiting in VACUUM INTO.
			switch kind {
			case "file":
				check(t, os.WriteFile(dst, []byte("competitor"), 0o600))
			case "dangling_symlink":
				if err := os.Symlink(target, dst); err != nil {
					_, _ = src.Exec("ROLLBACK")
					if runtime.GOOS == "windows" {
						t.Skipf("symlinks unavailable: %v", err)
					}
					t.Fatal(err)
				}
			}
			_, err = src.Exec("ROLLBACK")
			check(t, err)
			if err := <-done; !errors.Is(err, os.ErrExist) {
				t.Fatalf("Copy = %v, want os.ErrExist", err)
			}
			switch kind {
			case "file":
				got, err := os.ReadFile(dst)
				check(t, err)
				if string(got) != "competitor" {
					t.Fatalf("racing file overwritten with %q", got)
				}
			case "dangling_symlink":
				info, err := os.Lstat(dst)
				check(t, err)
				if info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("racing symlink replaced with %v", info.Mode())
				}
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("racing symlink target exists: %v", err)
				}
			}
			assertNoStagingDirs(t, dstDir)
		})
	}
}

func TestCopyFailuresAndCleanup(t *testing.T) {
	srcDir, dstDir := t.TempDir(), t.TempDir()
	src := seedSQLite(t, srcDir)

	t.Run("canceled_before_start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		dst := filepath.Join(dstDir, "canceled.db")
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, context.Canceled) {
			t.Fatalf("Copy = %v, want context.Canceled", err)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dst exists: %v", err)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("canceled_while_locked", func(t *testing.T) {
		_, err := src.Exec("BEGIN EXCLUSIVE")
		check(t, err)
		defer src.Exec("ROLLBACK")
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		dst := filepath.Join(dstDir, "locked-cancel.db")
		if err := store.Copy(ctx, srcDir, dst); err == nil {
			t.Fatal("Copy succeeded despite timeout while source was locked")
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dst exists: %v", err)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("invalid_dest", func(t *testing.T) {
		sep := string(os.PathSeparator)
		for _, dst := range []string{
			"",
			".",
			"..",
			sep,
			dstDir + sep,
			dstDir + sep + ".",
			dstDir + sep + "..",
		} {
			if err := store.Copy(t.Context(), srcDir, dst); !errors.Is(err, os.ErrInvalid) {
				t.Errorf("Copy(%q) = %v, want os.ErrInvalid", dst, err)
			}
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("missing_and_dir_source", func(t *testing.T) {
		missingDir := t.TempDir()
		if err := store.Copy(t.Context(), missingDir, filepath.Join(dstDir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing source: %v", err)
		}
		dirSrc := t.TempDir()
		check(t, os.Mkdir(filepath.Join(dirSrc, store.File), 0o700))
		if err := store.Copy(t.Context(), dirSrc, filepath.Join(dstDir, "dirsrc.db")); err == nil {
			t.Fatal("Copy succeeded when source is a directory")
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("missing_parent_dir", func(t *testing.T) {
		dst := filepath.Join(dstDir, "no-such-parent", "snap.db")
		if err := store.Copy(t.Context(), srcDir, dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing parent: %v", err)
		}
	})

	t.Run("corrupt_source_mid_copy", func(t *testing.T) {
		badSrcDir, badDstDir := t.TempDir(), t.TempDir()
		badPath := filepath.Join(badSrcDir, store.File)
		db, err := sql.Open("sqlite", badPath)
		check(t, err)
		_, err = db.Exec("CREATE TABLE filler (id INTEGER PRIMARY KEY, data BLOB NOT NULL)")
		check(t, err)
		blob := strings.Repeat("x", 4000)
		for i := range 80 {
			_, err = db.Exec("INSERT INTO filler (id, data) VALUES (?, ?)", i, fmt.Sprintf("%04d-%s", i, blob))
			check(t, err)
		}
		check(t, db.Close())

		raw, err := os.ReadFile(badPath)
		check(t, err)
		if len(raw) < 32768 {
			t.Fatalf("expected multi-page sqlite db, got %d bytes", len(raw))
		}
		// Corrupt a data page past the header so stat passes and VACUUM INTO fails partway.
		for i := len(raw) / 2; i < len(raw)/2+4096 && i < len(raw); i++ {
			raw[i] ^= 0xff
		}
		check(t, os.WriteFile(badPath, raw, 0o600))

		dst := filepath.Join(badDstDir, "corrupt.db")
		if err := store.Copy(t.Context(), badSrcDir, dst); err == nil {
			t.Fatal("Copy succeeded on corrupt SQLite source")
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dst published on corrupt backup: %v", err)
		}
		assertNoStagingDirs(t, badDstDir)
	})
}

func TestCopyWhileActiveWAL(t *testing.T) {
	ctx := t.Context()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	s, err := store.Open(ctx, "", filepath.Join(srcDir, store.File))
	check(t, err)
	defer s.Close()
	for i := range 20 {
		check(t, s.Set(ctx, fmt.Sprintf("k-%d", i), fmt.Appendf(nil, "v-%d", i)))
	}
	dst := filepath.Join(dstDir, "wal.db")
	check(t, store.Copy(ctx, srcDir, dst))
	assertNoStagingDirs(t, dstDir)
	info, err := os.Lstat(dst)
	check(t, err)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %o, want 600", info.Mode().Perm())
	}
	copied, err := store.Open(ctx, "", dst)
	check(t, err)
	defer copied.Close()
	for i := range 20 {
		got, err := copied.Get(ctx, fmt.Sprintf("k-%d", i))
		check(t, err)
		if string(got) != fmt.Sprintf("v-%d", i) {
			t.Fatalf("k-%d = %q", i, got)
		}
	}
}
