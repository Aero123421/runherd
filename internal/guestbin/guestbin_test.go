package guestbin

import (
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/Aero123421/runherd/internal/api"
)

func TestExtract(t *testing.T) {
	linux, mac := api.Platform{OS: api.Linux, Arch: api.X64}, api.Platform{OS: api.MacOS, Arch: api.ARM64}
	dir := t.TempDir()
	build := func(content string) fstest.MapFS {
		return fstest.MapFS{"bin/runherd-guest-linux-x64": {Data: []byte(content)}}
	}
	first, err := extract(build("one"), dir, linux)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := extract(build("one"), dir, linux); err != nil || again != first {
		t.Errorf("got %s, %v; want %s", again, err, first)
	}
	// Same-size corruption must be detected by full digest and repaired.
	if err := os.WriteFile(first, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if repaired, err := extract(build("one"), dir, linux); err != nil || repaired != first {
		t.Fatalf("repair failed: %s, %v", repaired, err)
	}
	if b, _ := os.ReadFile(first); string(b) != "one" {
		t.Errorf("corrupted file was reused: got %q, want %q", b, "one")
	}
	// Symlink to a same-size wrong file must be replaced with a regular file.
	other := filepath.Join(t.TempDir(), "wrong")
	if err := os.WriteFile(other, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, first); err != nil {
		t.Fatal(err)
	}
	if repaired, err := extract(build("one"), dir, linux); err != nil || repaired != first {
		t.Fatalf("symlink repair failed: %s, %v", repaired, err)
	}
	if st, err := os.Lstat(first); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("expected regular file after symlink repair, got st=%v err=%v", st, err)
	}
	if b, _ := os.ReadFile(first); string(b) != "one" {
		t.Errorf("symlink target content persisted: got %q, want %q", b, "one")
	}
	if b, _ := os.ReadFile(other); string(b) != "bad" {
		t.Errorf("symlink target was modified: got %q", b)
	}
	second, err := extract(build("two"), dir, linux)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(second); string(b) != "two" {
		t.Errorf("got %q", b)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("old versions stay: %v", left)
	}
	if _, err := extract(build("one"), dir, mac); err == nil {
		t.Error("want an error for a platform that is not in the build")
	}
}
