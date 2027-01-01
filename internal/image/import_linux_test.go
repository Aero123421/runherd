//go:build linux

package image

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRestoreImportWithoutHardlinks(t *testing.T) {
	origLink := linkFile
	t.Cleanup(func() { linkFile = origLink })
	linkCalls := 0
	linkFile = func(_, _ string) error {
		linkCalls++
		return unix.EPERM
	}

	dir := t.TempDir()
	impDir := filepath.Join(dir, importDir)
	if err := os.MkdirAll(impDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(Options{Dir: dir, Log: slog.New(slog.DiscardHandler)})

	// Case 1: read-only staged file is restored without using hard links.
	claim, err := newClaimName("linux")
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(impDir, claim)
	orig := filepath.Join(impDir, "linux")
	want := []byte("staged image bytes")
	if err := os.WriteFile(staged, want, 0o444); err != nil {
		t.Fatal(err)
	}
	restored, err := m.restoreImport(staged, orig)
	if !restored || err != nil {
		t.Fatalf("restoreImport(read-only, no hardlink) = (%v, %v), want (true, nil)", restored, err)
	}
	if linkCalls != 0 {
		t.Fatalf("linkFile was called %d times, want 0", linkCalls)
	}
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged file still exists after restore: %v", err)
	}
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("restored file mismatch: err=%v got=%q want=%q", err, got, want)
	}

	// Case 2: existing regular file at orig is preserved, along with staged.
	claim2, err := newClaimName("linux")
	if err != nil {
		t.Fatal(err)
	}
	staged2 := filepath.Join(impDir, claim2)
	oldBytes := []byte("old staged bytes")
	if err := os.WriteFile(staged2, oldBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	restored, err = m.restoreImport(staged2, orig)
	if restored || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("restoreImport(existing regular) = (%v, %v), want (false, ErrExist)", restored, err)
	}
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("orig was overwritten: err=%v got=%q want=%q", err, got, want)
	}
	if got, err := os.ReadFile(staged2); err != nil || !bytes.Equal(got, oldBytes) {
		t.Fatalf("staged2 was lost: err=%v got=%q want=%q", err, got, oldBytes)
	}

	// Case 3: existing symlink at orig is preserved, along with staged.
	symOrig := filepath.Join(impDir, "sym")
	if err := os.Symlink(orig, symOrig); err != nil {
		t.Fatal(err)
	}
	restored, err = m.restoreImport(staged2, symOrig)
	if restored || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("restoreImport(existing symlink) = (%v, %v), want (false, ErrExist)", restored, err)
	}
	if fi, err := os.Lstat(symOrig); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was lost or replaced: fi=%v err=%v", fi, err)
	}
	if got, err := os.ReadFile(staged2); err != nil || !bytes.Equal(got, oldBytes) {
		t.Fatalf("staged2 was lost on symlink conflict: err=%v got=%q want=%q", err, got, oldBytes)
	}

	// Case 4: duplicate hard link to same inode removes only staged.
	claim3, err := newClaimName("linux")
	if err != nil {
		t.Fatal(err)
	}
	staged3 := filepath.Join(impDir, claim3)
	if err := os.Link(orig, staged3); err != nil {
		t.Fatal(err)
	}
	restored, err = m.restoreImport(staged3, orig)
	if !restored || err != nil {
		t.Fatalf("restoreImport(same inode) = (%v, %v), want (true, nil)", restored, err)
	}
	if _, err := os.Lstat(staged3); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("duplicate staged link still exists: %v", err)
	}
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("orig was damaged: err=%v got=%q want=%q", err, got, want)
	}
	if linkCalls != 0 {
		t.Fatalf("linkFile was called %d times, want 0", linkCalls)
	}
}

func TestRestoreImportFallbackOnNoSupport(t *testing.T) {
	origRename := renameat2NoReplace
	origLink := linkFile
	t.Cleanup(func() {
		renameat2NoReplace = origRename
		linkFile = origLink
	})
	renameat2NoReplace = func(_, _ string) error { return unix.ENOSYS }

	dir := t.TempDir()
	impDir := filepath.Join(dir, importDir)
	if err := os.MkdirAll(impDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(Options{Dir: dir, Log: slog.New(slog.DiscardHandler)})

	// Subcase 1: fallback succeeds via hard link when allowed.
	staged := filepath.Join(impDir, importClaimPrefix+"0123456789abcdef-linux")
	orig := filepath.Join(impDir, "linux")
	want := []byte("fallback bytes")
	if err := os.WriteFile(staged, want, 0o600); err != nil {
		t.Fatal(err)
	}
	if restored, err := m.restoreImport(staged, orig); !restored || err != nil {
		t.Fatalf("fallback restoreImport = (%v, %v), want (true, nil)", restored, err)
	}
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged link still exists after fallback restore: %v", err)
	}
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("restored bytes mismatch: err=%v got=%q want=%q", err, got, want)
	}

	// Subcase 2: fallback preserves staged when hard link fails with EPERM.
	staged2 := filepath.Join(impDir, importClaimPrefix+"fedcba9876543210-other")
	orig2 := filepath.Join(impDir, "other")
	if err := os.WriteFile(staged2, want, 0o644); err != nil {
		t.Fatal(err)
	}
	linkFile = func(_, _ string) error { return unix.EPERM }
	if restored, err := m.restoreImport(staged2, orig2); restored || !errors.Is(err, unix.EPERM) {
		t.Fatalf("fallback EPERM = (%v, %v), want (false, EPERM)", restored, err)
	}
	if got, err := os.ReadFile(staged2); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("staged2 lost on fallback EPERM: err=%v got=%q want=%q", err, got, want)
	}

	// Subcase 3: fallback preserves both when orig exists.
	linkFile = origLink
	other := []byte("replacement")
	if err := os.WriteFile(orig2, other, 0o600); err != nil {
		t.Fatal(err)
	}
	if restored, err := m.restoreImport(staged2, orig2); restored || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("fallback existing = (%v, %v), want (false, ErrExist)", restored, err)
	}
	if got, err := os.ReadFile(orig2); err != nil || !bytes.Equal(got, other) {
		t.Fatalf("orig2 overwritten: err=%v got=%q want=%q", err, got, other)
	}
	if got, err := os.ReadFile(staged2); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("staged2 lost on fallback conflict: err=%v got=%q want=%q", err, got, want)
	}
}

func TestPublishImportIgnoresUmask(t *testing.T) {
	old := unix.Umask(0o077)
	t.Cleanup(func() { unix.Umask(old) })

	dir := t.TempDir()
	dst := filepath.Join(dir, "linux")
	if err := publishImport(t.Context(), dst, bytes.NewReader([]byte("image-bytes"))); err != nil {
		t.Fatalf("publishImport failed: %v", err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o644 {
		t.Fatalf("publishImport mode = %o under umask 077, want 644", got)
	}
}
