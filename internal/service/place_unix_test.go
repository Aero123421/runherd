//go:build !darwin && !windows

package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestOpenDirChainUmaskAndVerification(t *testing.T) {
	// Ensure newly created directories receive exact 0755 regardless of umask.
	oldMask := syscall.Umask(0o077)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	nested := filepath.Join(base, "a", "b")
	fd, err := openDirChain(nested, 0o755, true, false, 0)
	if err != nil {
		t.Fatalf("openDirChain create failed: %v", err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(base, "a"), nested} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("%s mode = %#o, want 0755 (umask independent)", p, info.Mode().Perm())
		}
	}

	// Symlink in destination chain must be rejected.
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(base, "sym")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	if fd, err := openDirChain(filepath.Join(symDir, "bin"), 0o755, true, false, 0); err == nil {
		_ = syscall.Close(fd)
		t.Error("openDirChain followed symlink in destination chain")
	}

	// Traversal segment must be rejected.
	if fd, err := openDirChain(filepath.Join(base, "a", "..", "b"), 0o755, false, false, 0); err == nil {
		_ = syscall.Close(fd)
		t.Error("openDirChain accepted '..' segment")
	}

	// checkDirFD enforces owner and non-group/other-writable mode when verifyOwner=true.
	uid := uint32(os.Geteuid())
	groupWrite := filepath.Join(base, "gw")
	if err := os.Mkdir(groupWrite, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWrite, 0o775); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(groupWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := checkDirFD(int(f.Fd()), groupWrite, true, uid); err == nil {
		t.Error("checkDirFD accepted group-writable directory")
	}
	if err := checkDirFD(int(f.Fd()), groupWrite, true, uid+1); err == nil {
		t.Error("checkDirFD accepted owner mismatch")
	}
	goodDir := filepath.Join(base, "good")
	if err := os.Mkdir(goodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gf, err := os.Open(goodDir)
	if err != nil {
		t.Fatal(err)
	}
	defer gf.Close()
	if err := checkDirFD(int(gf.Fd()), goodDir, true, uid); err != nil {
		t.Errorf("checkDirFD rejected valid directory: %v", err)
	}
}

func TestPlaceFileManagedRollbackAndCommit(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	v1 := filepath.Join(tmp, "v1")
	v2 := filepath.Join(tmp, "v2")
	if err := os.WriteFile(v1, []byte("v1-old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("v2-new"), 0o755); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(binDir, "runherd")
	if err := os.WriteFile(target, []byte("v1-old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Upgrade and roll back restores v1 and removes backup.
	placed, err := placeFileManaged(v2, binDir, "runherd", false, 0, true)
	if err != nil {
		t.Fatalf("placeFileManaged upgrade: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "v2-new" {
		t.Fatalf("after upgrade got %q", got)
	}
	if err := placed.rollback(); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "v1-old" {
		t.Fatalf("after rollback got %q, want v1-old", got)
	}
	assertNoPlaceTempFiles(t, binDir)
	assertNoPlaceBackupFiles(t, binDir)

	// External replacement must NOT be clobbered by rollback.
	placed, err = placeFileManaged(v2, binDir, "runherd", false, 0, true)
	if err != nil {
		t.Fatalf("placeFileManaged upgrade 2: %v", err)
	}
	ext := filepath.Join(binDir, "runherd.ext")
	if err := os.WriteFile(ext, []byte("external-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ext, target); err != nil {
		t.Fatal(err)
	}
	if err := placed.rollback(); err == nil || !strings.Contains(err.Error(), "changed externally") {
		t.Fatalf("rollback over external file got %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "external-binary" {
		t.Fatalf("external binary clobbered: %q", got)
	}
	assertNoPlaceBackupFiles(t, binDir)

	// Commit keeps v2 and cleans up backup.
	placed, err = placeFileManaged(v2, binDir, "runherd", false, 0, true)
	if err != nil {
		t.Fatalf("placeFileManaged upgrade 3: %v", err)
	}
	if err := placed.commit(); err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "v2-new" {
		t.Fatalf("after commit got %q", got)
	}
	assertNoPlaceBackupFiles(t, binDir)

	// Missing target on rollback retains the backup instead of destroying it.
	placed, err = placeFileManaged(v2, binDir, "runherd", false, 0, true)
	if err != nil {
		t.Fatalf("placeFileManaged upgrade 4: %v", err)
	}
	bakPath := filepath.Join(binDir, placed.bakName)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := placed.rollback(); err == nil {
		t.Fatal("expected rollback error when target disappeared")
	}
	if _, err := os.Stat(bakPath); err != nil {
		t.Fatalf("backup removed on stat error: %v", err)
	}
	if err := os.Remove(bakPath); err != nil {
		t.Fatal(err)
	}

	// Fresh install rollback removes newly placed binary.
	freshDir := filepath.Join(tmp, "fresh")
	placed, err = placeFileManaged(v2, freshDir, "runherd", false, 0, true)
	if err != nil {
		t.Fatalf("placeFileManaged fresh: %v", err)
	}
	if err := placed.rollback(); err != nil {
		t.Fatalf("fresh rollback failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(freshDir, "runherd")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh binary not removed on rollback: %v", err)
	}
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

func assertNoPlaceBackupFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".runherd.") && strings.HasSuffix(e.Name(), ".bak") {
			t.Errorf("leftover backup file in %s: %s", dir, e.Name())
		}
	}
}
