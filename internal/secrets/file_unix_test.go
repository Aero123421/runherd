//go:build unix

package secrets

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/config"
)

func testKeyBytes() []byte {
	return []byte(base64.StdEncoding.EncodeToString(make([]byte, keySize)) + "\n")
}

func TestOpenRejectsInsecureKeyFiles(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	if err := os.WriteFile(keyPath, testKeyBytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// Loose permissions rejected.
	for _, mode := range []os.FileMode{0o644, 0o640, 0o660, 0o604, 0o650, 0o620, 0o602} {
		if err := os.Chmod(keyPath, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(t.Context(), config.KeySource{File: keyPath}, false); err == nil {
			t.Errorf("Open accepted key with mode %04o", mode)
		}
	}
	// Restore 0600 and verify it opens.
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: keyPath}, false); err != nil {
		t.Fatalf("Open(0600) failed: %v", err)
	}
	// Read-only owner mode 0400 also accepted.
	if err := os.Chmod(keyPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: keyPath}, false); err != nil {
		t.Fatalf("Open(0400) failed: %v", err)
	}

	// Symlink to key rejected on read and on create.
	link := filepath.Join(dir, "key.link")
	if err := os.Symlink(keyPath, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: link}, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("Open(symlink) = %v, want symlink refusal", err)
	}
	dangling := filepath.Join(dir, "dangling.link")
	missingTarget := filepath.Join(dir, "missing.key")
	if err := os.Symlink(missingTarget, dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: dangling}, true); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("Open(dangling, create=true) = %v, want symlink refusal", err)
	}
	if _, err := os.Lstat(missingTarget); !os.IsNotExist(err) {
		t.Errorf("Open created dangling symlink target: %v", err)
	}

	// Symlinked parent directory rejected.
	realSub := filepath.Join(dir, "real")
	if err := os.Mkdir(realSub, 0o700); err != nil {
		t.Fatal(err)
	}
	subKey := filepath.Join(realSub, "master.key")
	if err := os.WriteFile(subKey, testKeyBytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(dir, "sublink")
	if err := os.Symlink(realSub, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: filepath.Join(dirLink, "master.key")}, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("Open(symlink parent) = %v, want symlink refusal", err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: filepath.Join(dirLink, "new.key")}, true); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("Open(symlink parent, create=true) = %v, want symlink refusal", err)
	}

	// Non-regular files (directory, FIFO) rejected without blocking.
	if _, err := Open(t.Context(), config.KeySource{File: realSub}, false); err == nil {
		t.Error("Open(directory) succeeded, want error")
	}
	fifo := filepath.Join(dir, "key.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), config.KeySource{File: fifo}, false); err == nil {
		t.Error("Open(fifo) succeeded, want error")
	}

	// Invalid trailing slash and empty path rejected.
	for _, bad := range []string{"", dir + "/", filepath.Join(dir, ".")} {
		if _, err := Open(t.Context(), config.KeySource{File: bad}, true); err == nil {
			t.Errorf("Open(%q, create=true) succeeded, want error", bad)
		}
	}
}

func TestGenerateCreates0600RegardlessOfUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o000))
	keyPath := filepath.Join(t.TempDir(), "sub", "master.key")
	if _, err := Open(t.Context(), config.KeySource{File: keyPath}, true); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("generated key mode = %04o, want 0600", st.Mode().Perm())
	}
}

func TestRootGroupReadPolicy(t *testing.T) {
	rootDir := unix.Stat_t{Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o750}
	writableDir := unix.Stat_t{Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o770}
	worldWritableDir := unix.Stat_t{Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o755 | 0o002}
	userDir := unix.Stat_t{Uid: 1000, Gid: 1000, Mode: unix.S_IFDIR | 0o750}

	rootSvcKey := unix.Stat_t{Uid: 0, Gid: 999, Mode: unix.S_IFREG | 0o640}
	rootSvcROKey := unix.Stat_t{Uid: 0, Gid: 999, Mode: unix.S_IFREG | 0o440}
	rootRootKey := unix.Stat_t{Uid: 0, Gid: 0, Mode: unix.S_IFREG | 0o640}
	worldKey := unix.Stat_t{Uid: 0, Gid: 999, Mode: unix.S_IFREG | 0o644}
	groupWriteKey := unix.Stat_t{Uid: 0, Gid: 999, Mode: unix.S_IFREG | 0o660}
	groupExecKey := unix.Stat_t{Uid: 0, Gid: 999, Mode: unix.S_IFREG | 0o650}
	userKey := unix.Stat_t{Uid: 1000, Gid: 999, Mode: unix.S_IFREG | 0o640}

	cases := []struct {
		name     string
		goos     string
		parent   unix.Stat_t
		file     unix.Stat_t
		euid     uint32
		inGroup  bool
		wantPass bool
	}{
		{"linux service member reads 0640", "linux", rootDir, rootSvcKey, 999, true, true},
		{"linux service member reads 0440", "linux", rootDir, rootSvcROKey, 999, true, true},
		{"linux root reads 0640", "linux", rootDir, rootSvcKey, 0, false, true},
		{"linux non-member rejected", "linux", rootDir, rootSvcKey, 1000, false, false},
		{"linux root:root 0640 rejected", "linux", rootDir, rootRootKey, 0, true, false},
		{"linux 0644 rejected", "linux", rootDir, worldKey, 999, true, false},
		{"linux 0660 rejected", "linux", rootDir, groupWriteKey, 999, true, false},
		{"linux 0650 rejected", "linux", rootDir, groupExecKey, 999, true, false},
		{"linux user-owned 0640 rejected", "linux", rootDir, userKey, 999, true, false},
		{"linux group-writable parent rejected", "linux", writableDir, rootSvcKey, 999, true, false},
		{"linux world-writable parent rejected", "linux", worldWritableDir, rootSvcKey, 999, true, false},
		{"linux user-owned parent rejected", "linux", userDir, rootSvcKey, 999, true, false},
		{"darwin does not allow root group read", "darwin", rootDir, rootSvcKey, 999, true, false},
	}
	for _, tc := range cases {
		if got := isPermittedRootGroupRead(tc.goos, tc.parent, tc.file, tc.euid, tc.inGroup); got != tc.wantPass {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.wantPass)
		}
	}
}

func TestSecretsAllowedRootAlias(t *testing.T) {
	for _, tc := range []struct {
		goos, cur, seg, target string
		want                   bool
	}{
		{"darwin", "/", "var", "private/var", true},
		{"darwin", "/", "var", "/private/var", true},
		{"darwin", "/", "tmp", "private/tmp", true},
		{"darwin", "/", "tmp", "/private/tmp", true},
		{"darwin", "/", "etc", "private/etc", false},
		{"linux", "/", "var", "private/var", false},
		{"linux", "/", "tmp", "private/tmp", false},
	} {
		if got := isAllowedRootAlias(tc.goos, tc.cur, tc.seg, tc.target); got != tc.want {
			t.Errorf("isAllowedRootAlias(%q, %q, %q, %q) = %v, want %v", tc.goos, tc.cur, tc.seg, tc.target, got, tc.want)
		}
	}
}
