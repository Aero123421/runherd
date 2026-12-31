//go:build linux

package guest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWriteBoundEnvironmentFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "environment")
	if err := os.WriteFile(target, []byte("OLD=123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeBoundEnvironmentFile(target, []byte("NEW=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "NEW=1\n" {
		t.Errorf("got %q, %v; want %q", got, err, "NEW=1\n")
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", info.Mode().Perm(), err)
	}

	// Refuse symlink targets.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeBoundEnvironmentFile(link, []byte("PWN=1\n"), 0o644); err == nil {
		t.Error("expected symlink refusal")
	}
	if got, _ := os.ReadFile(target); string(got) != "NEW=1\n" {
		t.Errorf("symlink write modified target: %q", got)
	}

	// Refuse missing files (must not create).
	missing := filepath.Join(dir, "missing")
	if err := writeBoundEnvironmentFile(missing, []byte("X=1\n"), 0o644); err == nil {
		t.Error("expected missing file error")
	}

	// Refuse non-regular files (FIFO and directory).
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeBoundEnvironmentFile(fifo, []byte("X=1\n"), 0o644); err == nil {
		t.Error("expected FIFO refusal")
	}
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeBoundEnvironmentFile(subDir, []byte("X=1\n"), 0o644); err == nil {
		t.Error("expected directory refusal")
	}
}
