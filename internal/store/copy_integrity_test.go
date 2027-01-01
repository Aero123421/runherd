package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/store"
)

func seedRunherdStore(t *testing.T, dir string, key, val string) {
	t.Helper()
	ctx := t.Context()
	s, err := store.Open(ctx, "", filepath.Join(dir, store.File))
	check(t, err)
	check(t, s.Set(ctx, key, []byte(val)))
	check(t, s.Close())
}

func TestCopyReservesSourceSidecars(t *testing.T) {
	src := t.TempDir()
	seedRunherdStore(t, src, "k", "value")
	other := t.TempDir()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		name := store.File + suffix
		dst := filepath.Join(src, name)
		if err := store.Copy(t.Context(), src, dst); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("reserved %s: %v", dst, err)
		}
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected %s: %v", dst, err)
		}
		check(t, store.Copy(t.Context(), src, filepath.Join(other, name)))
	}
	check(t, store.Copy(t.Context(), src, filepath.Join(src, store.File+".bak")))
	if runtime.GOOS != "windows" {
		alias := filepath.Join(other, "alias")
		check(t, os.Symlink(src, alias))
		if err := store.Copy(t.Context(), src, filepath.Join(alias, store.File+"-wal")); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("reserved name through symlink: %v", err)
		}
	}
	assertNoStagingDirs(t, src)
}

func TestCopyRejectsConflictingSidecars(t *testing.T) {
	ctx := t.Context()
	srcDir := t.TempDir()
	seedSQLite(t, srcDir)

	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run("existing"+suffix, func(t *testing.T) {
			dstDir := t.TempDir()
			dst := filepath.Join(dstDir, "snap.db")
			side := dst + suffix
			check(t, os.WriteFile(side, []byte("stale-sidecar"), 0o600))

			err := store.Copy(ctx, srcDir, dst)
			if !errors.Is(err, os.ErrExist) {
				t.Fatalf("Copy with %s = %v, want os.ErrExist", suffix, err)
			}
			if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
				t.Fatalf("dst was published despite %s: %v", suffix, lerr)
			}
			if got, rerr := os.ReadFile(side); rerr != nil || string(got) != "stale-sidecar" {
				t.Fatalf("sidecar changed: %q, %v", got, rerr)
			}
			assertNoStagingDirs(t, dstDir)
		})
	}

	t.Run("dangling_symlink_sidecar", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks may require privileges on Windows")
		}
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "snap.db")
		side := dst + "-wal"
		if err := os.Symlink(filepath.Join(dstDir, "nowhere"), side); err != nil {
			t.Fatal(err)
		}
		err := store.Copy(ctx, srcDir, dst)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy with dangling symlink sidecar = %v, want os.ErrExist", err)
		}
		if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("dst was published despite dangling symlink sidecar: %v", lerr)
		}
		assertNoStagingDirs(t, dstDir)
	})

	t.Run("racing_sidecar_during_backup", func(t *testing.T) {
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "race.db")
		raceSrcDir := t.TempDir()
		raceSrc := seedSQLite(t, raceSrcDir)
		_, err := raceSrc.Exec("BEGIN EXCLUSIVE")
		check(t, err)

		done := make(chan error, 1)
		go func() { done <- store.Copy(ctx, raceSrcDir, dst) }()

		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, ok := findStagingDir(dstDir); ok {
				break
			}
			if time.Now().After(deadline) {
				_, _ = raceSrc.Exec("ROLLBACK")
				t.Fatal("timed out waiting for staging directory")
			}
			time.Sleep(time.Millisecond)
		}
		side := dst + "-wal"
		check(t, os.WriteFile(side, []byte("raced-wal"), 0o600))
		_, err = raceSrc.Exec("ROLLBACK")
		check(t, err)

		if err := <-done; !errors.Is(err, os.ErrExist) {
			t.Fatalf("Copy with racing sidecar = %v, want os.ErrExist", err)
		}
		if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("dst was published despite racing sidecar: %v", lerr)
		}
		if got, rerr := os.ReadFile(side); rerr != nil || string(got) != "raced-wal" {
			t.Fatalf("racing sidecar changed: %q, %v", got, rerr)
		}
		assertNoStagingDirs(t, dstDir)
	})
}

func TestCopyAndVerifySymlinkDotDotPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks may require privileges on Windows")
	}
	ctx := t.Context()

	root := t.TempDir()
	lexDir := filepath.Join(root, "lex")
	realParent := filepath.Join(root, "real")
	realSub := filepath.Join(realParent, "sub")
	check(t, os.MkdirAll(lexDir, 0o700))
	check(t, os.MkdirAll(realSub, 0o700))
	link := filepath.Join(lexDir, "link")
	check(t, os.Symlink(realSub, link))

	// Put a decoy snapshot (with a stale sidecar!) at the lexically cleaned path.
	decoyDir := t.TempDir()
	seedRunherdStore(t, decoyDir, "which", "decoy")
	decoyPath := filepath.Join(lexDir, "snap.db")
	check(t, store.Copy(ctx, decoyDir, decoyPath))
	check(t, os.WriteFile(decoyPath+"-wal", []byte("decoy-wal"), 0o600))

	// Real source lives in realParent.
	seedRunherdStore(t, realParent, "which", "real")
	seedRunherdStore(t, lexDir, "which", "decoy-src")

	// Copy using symlink+.. for both source dir and destination path.
	srcViaLink := link + string(os.PathSeparator) + ".."
	dstViaLink := link + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "snap.db"
	check(t, store.Copy(ctx, srcViaLink, dstViaLink))

	realSnap := filepath.Join(realParent, "snap.db")
	if _, err := os.Lstat(realSnap); err != nil {
		t.Fatalf("expected snapshot at %s: %v", realSnap, err)
	}
	assertNoStagingDirs(t, realParent)
	assertNoStagingDirs(t, lexDir)

	// VerifySnapshot via symlink+.. must inspect real/snap.db (not lex/snap.db which has -wal).
	var got string
	err := store.VerifySnapshot(ctx, dstViaLink, func(ctx context.Context, s *store.Store) error {
		b, gerr := s.Get(ctx, "which")
		got = string(b)
		return gerr
	})
	if err != nil {
		t.Fatalf("VerifySnapshot(%q) failed: %v", dstViaLink, err)
	}
	if got != "real" {
		t.Fatalf("VerifySnapshot read %q, want %q", got, "real")
	}

	restored, err := store.OpenExisting(ctx, "", dstViaLink)
	check(t, err)
	value, err := restored.Get(ctx, "which")
	check(t, restored.Close())
	check(t, err)
	if string(value) != "real" {
		t.Fatalf("OpenExisting read %q, want real", value)
	}

	// Copy again via symlink+.. must fail with os.ErrExist without touching real/snap.db.
	if err := store.Copy(ctx, srcViaLink, dstViaLink); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second Copy via symlink+.. = %v, want os.ErrExist", err)
	}

	// Conflicting sidecar in realParent must block Copy via symlink+.. even when lex/clean.db has none.
	cleanViaLink := link + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "clean.db"
	realCleanSidecar := filepath.Join(realParent, "clean.db-wal")
	check(t, os.WriteFile(realCleanSidecar, []byte("wal"), 0o600))
	if err := store.Copy(ctx, srcViaLink, cleanViaLink); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Copy with real sidecar via symlink+.. = %v, want os.ErrExist", err)
	}
	if _, err := os.Lstat(filepath.Join(realParent, "clean.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("real/clean.db was published despite sidecar: %v", err)
	}

	// Sidecar in realParent must also make VerifySnapshot via symlink+.. reject it.
	realSnapSidecar := realSnap + "-wal"
	check(t, os.WriteFile(realSnapSidecar, []byte("wal"), 0o600))
	if err := store.VerifySnapshot(ctx, dstViaLink, nil); err == nil || !strings.Contains(err.Error(), "not standalone") {
		t.Fatalf("VerifySnapshot with real sidecar via symlink+.. = %v, want not standalone", err)
	}
	check(t, os.Remove(realSnapSidecar))

	// Relative symlink+.. path must behave identically.
	t.Chdir(lexDir)
	// Explicit non-cleaned join preserves symlink/.. for OS resolution.
	relPath := "link" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "snap.db"
	var relGot string
	err = store.VerifySnapshot(ctx, relPath, func(ctx context.Context, s *store.Store) error {
		b, gerr := s.Get(ctx, "which")
		relGot = string(b)
		return gerr
	})
	if err != nil {
		t.Fatalf("VerifySnapshot(%q) failed: %v", relPath, err)
	}
	if relGot != "real" {
		t.Fatalf("relative VerifySnapshot read %q, want %q", relGot, "real")
	}

	// Ensure decoy DB was untouched.
	db, err := sql.Open("sqlite", decoyPath)
	check(t, err)
	_ = db.Close()
}

func TestSQLiteLeadershipFollowsDatabaseSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks may require privileges on Windows")
	}
	ctx := t.Context()
	real := t.TempDir()
	seedRunherdStore(t, real, "marker", "original")
	link := filepath.Join(t.TempDir(), store.File)
	check(t, os.Symlink(filepath.Join(real, store.File), link))
	a, err := store.Open(ctx, "", link)
	check(t, err)
	defer a.Close()
	b, err := store.OpenExisting(ctx, "", link)
	check(t, err)
	defer b.Close()
	_, release, err := a.Lead(ctx, func() {})
	check(t, err)
	defer release()
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, unlock, err := b.Lead(short, func() {}); err == nil {
		unlock()
		t.Fatal("server and recovery acquired different locks for the same database")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
