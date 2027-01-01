//go:build unix

package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCopyReadOnlyDestinationDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	srcDir, dstDir := t.TempDir(), t.TempDir()
	s, err := Open(t.Context(), "", filepath.Join(srcDir, File))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := os.Chmod(dstDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dstDir, 0o700) })

	dst := filepath.Join(dstDir, "ro.db")
	if err := Copy(t.Context(), srcDir, dst); err == nil {
		t.Fatal("Copy succeeded in read-only directory")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dst exists: %v", err)
	}
}

func TestLinkNoReplace(t *testing.T) {
	t.Run("success_and_cleanup", func(t *testing.T) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		to := filepath.Join(dir, "to")
		if err := createPrivateFile(from); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(from, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := linkNoReplace(from, to); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(from); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("from still exists: %v", err)
		}
		got, err := os.ReadFile(to)
		if err != nil || string(got) != "snapshot" {
			t.Fatalf("to = %q, %v", got, err)
		}
		info, err := os.Lstat(to)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("to mode = %o, want 600", info.Mode().Perm())
		}
	})

	t.Run("refuses_existing_and_dangling_symlink", func(t *testing.T) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		if err := os.WriteFile(from, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		existing := filepath.Join(dir, "existing")
		if err := os.WriteFile(existing, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := linkNoReplace(from, existing); !errors.Is(err, os.ErrExist) {
			t.Fatalf("existing: %v, want os.ErrExist", err)
		}
		dangling := filepath.Join(dir, "dangling")
		target := filepath.Join(dir, "target")
		if err := os.Symlink(target, dangling); err != nil {
			t.Fatal(err)
		}
		if err := linkNoReplace(from, dangling); !errors.Is(err, os.ErrExist) {
			t.Fatalf("dangling symlink: %v, want os.ErrExist", err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dangling symlink target exists: %v", err)
		}
		if got, err := os.ReadFile(from); err != nil || string(got) != "new" {
			t.Fatalf("from lost after rejected link: %q, %v", got, err)
		}
	})

	t.Run("reports_cleanup_error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permissions")
		}
		dir := t.TempDir()
		sub := filepath.Join(dir, "stage")
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		from := filepath.Join(sub, "from")
		if err := os.WriteFile(from, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sub, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })

		to := filepath.Join(dir, "to")
		err := linkNoReplace(from, to)
		if err == nil {
			t.Fatal("expected error when staging link cannot be removed")
		}
		if !strings.Contains(err.Error(), "rolled back") {
			t.Errorf("error = %q, want mention of rollback", err.Error())
		}
		if _, lerr := os.Lstat(to); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("published destination %s was left behind: %v", to, lerr)
		}
	})
}
