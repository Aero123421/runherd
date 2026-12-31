//go:build !darwin && !windows

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlaceIgnoresPlantedNewSymlinkAndCleansUp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	const wantSentinel = "do-not-touch"
	if err := os.WriteFile(sentinel, []byte(wantSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(dir, "runherd.new")); err != nil {
		t.Fatal(err)
	}

	got, err := place(dir, "runherd", func(string) bool { return false })
	if err != nil {
		t.Fatalf("place failed: %v", err)
	}
	if got != filepath.Join(dir, "runherd") {
		t.Fatalf("got path %q, want %q", got, filepath.Join(dir, "runherd"))
	}
	info, err := os.Lstat(got)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o755 {
		t.Fatalf("placed file mode = %v, want regular 0755", info.Mode())
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	selfInfo, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != selfInfo.Size() {
		t.Fatalf("placed size = %d, want %d", info.Size(), selfInfo.Size())
	}
	data, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != wantSentinel {
		t.Fatalf("sentinel modified: got %q, want %q", data, wantSentinel)
	}
	assertNoPlaceTempFiles(t, dir)
}

func TestPlaceValidationAndFailurePreservesTarget(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	badTargets := [][2]string{
		{"", "runherd"},
		{"relative/dir", "runherd"},
		{"/tmp/bad\x00dir", "runherd"},
		{dir, ""},
		{dir, "."},
		{dir, ".."},
		{dir, "sub/runherd"},
		{dir, `sub\runherd`},
		{dir, "run\x00herd"},
	}
	for _, tc := range badTargets {
		if _, err := place(tc[0], tc[1], func(string) bool { return false }); err == nil {
			t.Errorf("place(%q, %q) succeeded, want error", tc[0], tc[1])
		}
	}

	// Existing target file survives when source is empty.
	target := filepath.Join(dir, "runherd")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	emptySrc := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(emptySrc, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := placeFile(emptySrc, dir, "runherd"); err == nil {
		t.Fatal("placeFile with empty source succeeded, want error")
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "old-binary" {
		t.Fatalf("existing target after failed copy: %q, %v", got, err)
	}
	assertNoPlaceTempFiles(t, dir)

	// Existing directory at target fails rename and cleans up temp file.
	dirTarget := filepath.Join(dir, "is-a-dir")
	if err := os.Mkdir(dirTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := place(dir, "is-a-dir", func(string) bool { return false }); err == nil {
		t.Fatal("place over directory succeeded, want error")
	}
	if info, err := os.Stat(dirTarget); err != nil || !info.IsDir() {
		t.Fatalf("target directory altered: %v, %v", info, err)
	}
	assertNoPlaceTempFiles(t, dir)
}

func TestPlaceUpgradeReplacesExistingBinaryAtomically(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "runherd")
	if err := os.WriteFile(target, []byte("v1"), 0o700); err != nil {
		t.Fatal(err)
	}
	newSrc := filepath.Join(t.TempDir(), "runherd-v2")
	if err := os.WriteFile(newSrc, []byte("v2-binary-payload"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotPath, err := placeFile(newSrc, dir, "runherd")
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if gotPath != target {
		t.Fatalf("got path %q, want %q", gotPath, target)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "v2-binary-payload" {
		t.Fatalf("got data %q, err %v", data, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("got mode %v, err %v", info.Mode(), err)
	}
	assertNoPlaceTempFiles(t, dir)
}

func assertNoPlaceTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".runherd.") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file in %s: %s", dir, e.Name())
		}
	}
}
