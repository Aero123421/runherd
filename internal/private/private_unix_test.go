//go:build unix

package private

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDir(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077)) // some companies ask for that
	lib := filepath.Join(t.TempDir(), "lib")
	agent, server := filepath.Join(lib, "runherd", "agent"), filepath.Join(lib, "runherd", "server")
	if err := Dir(agent); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(server, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(server, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := Dir(server); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]fs.FileMode{agent: 0o700, server: 0o711, filepath.Dir(agent): 0o755, lib: 0o755} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v: %v", path, st.Mode().Perm(), want, err)
		}
	}
	for _, dir := range []string{agent, server} {
		if err := Own(dir); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
			t.Errorf("%s has mode %v although it is ours: %v", dir, st.Mode().Perm(), err)
		}
	}
	file := filepath.Join(lib, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if Dir(file) == nil || Own(file) == nil || Ensure(file, "runherd-server") == nil || Dir(filepath.Join(file, "x")) == nil {
		t.Error("a file cannot be a directory")
	}
}

func TestEnsure(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	base := t.TempDir()
	missing := filepath.Join(base, "sub", "data")
	if err := Ensure(missing, "runherd-server"); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(missing); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("%s has mode %v, want 0700: %v", missing, st.Mode().Perm(), err)
	}
	if st, err := os.Stat(filepath.Dir(missing)); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("%s has mode %v, want 0755: %v", filepath.Dir(missing), st.Mode().Perm(), err)
	}
	existing := filepath.Join(base, "existing")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(existing, "runherd-server"); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(existing); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("%s has mode %v, want 0700: %v", existing, st.Mode().Perm(), err)
	}
}

func TestOwnAndEnsureRejectRootAliases(t *testing.T) {
	base := t.TempDir()
	rootLink := filepath.Join(base, "rootlink")
	if err := os.Symlink("/", rootLink); err != nil {
		t.Fatal(err)
	}
	chainLink := filepath.Join(base, "chainlink")
	if err := os.Symlink(rootLink, chainLink); err != nil {
		t.Fatal(err)
	}
	// Pick a real non-symlink directory directly under "/" whose parent is "/"
	// (on macOS, /var symlinks to /private/var, so /var/.. resolves to /private
	// rather than /).
	rootInfo, err := os.Stat("/")
	if err != nil {
		t.Fatal(err)
	}
	candidates := []string{"usr", "bin", "lib", "etc", "var", "tmp"}
	existingTop := ""
	for _, cand := range candidates {
		info, err := os.Lstat("/" + cand)
		if err != nil || !info.IsDir() {
			continue
		}
		parent, err := os.Stat("/" + cand + "/..")
		if err != nil || !os.SameFile(parent, rootInfo) {
			continue
		}
		existingTop = cand
		break
	}
	if existingTop == "" {
		t.Fatal("no real non-symlink top-level directory found under /")
	}

	missingChild := "runherd-does-not-exist-check"
	aliases := []string{
		"/",
		"//",
		"/.",
		"/..",
		"/" + existingTop + "/..",
		"/runherd-missing-dir-for-root-check/..",
		rootLink,
		rootLink + "/",
		rootLink + "/.",
		rootLink + "/" + existingTop + "/..",
		rootLink + "/" + missingChild + "/..",
		chainLink,
		chainLink + "/" + existingTop + "/..",
	}
	for _, p := range aliases {
		if err := CheckDir(p); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("CheckDir(%q) = %v, want filesystem root refusal", p, err)
		}
		if err := CheckDirCreation(p); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("CheckDirCreation(%q) = %v, want filesystem root refusal", p, err)
		}
		if err := Dir(p); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("Dir(%q) = %v, want filesystem root refusal", p, err)
		}
		if err := Own(p); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("Own(%q) = %v, want filesystem root refusal", p, err)
		}
		if err := Ensure(p, "runherd-server"); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("Ensure(%q) = %v, want filesystem root refusal", p, err)
		}
	}
	if _, err := os.Lstat("/" + missingChild); !os.IsNotExist(err) {
		t.Errorf("unexpected side effect at /%s: %v", missingChild, err)
	}
	if _, err := os.Lstat("/runherd-missing-dir-for-root-check"); !os.IsNotExist(err) {
		t.Errorf("unexpected side effect at /runherd-missing-dir-for-root-check: %v", err)
	}

	// Relative symlink alias to root.
	t.Chdir(base)
	for _, rel := range []string{"rootlink", "rootlink/.", "rootlink/" + existingTop + "/..", "rootlink/" + missingChild + "/.."} {
		if err := CheckDir(rel); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("CheckDir(%q) = %v, want filesystem root refusal", rel, err)
		}
		if err := CheckDirCreation(rel); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("CheckDirCreation(%q) = %v, want filesystem root refusal", rel, err)
		}
		if err := Dir(rel); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("Dir(%q) = %v, want filesystem root refusal", rel, err)
		}
		if err := Own(rel); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("Own(%q) = %v, want filesystem root refusal", rel, err)
		}
		if err := Ensure(rel, "runherd-server"); err == nil || !strings.Contains(err.Error(), "filesystem root") {
			t.Errorf("Ensure(%q) = %v, want filesystem root refusal", rel, err)
		}
	}

	// Empty path rejected by CheckDir and Own.
	if err := CheckDir(""); err == nil {
		t.Error("CheckDir(\"\") succeeded, want error")
	}

	// Valid missing subdirectory passes CheckDir without creating it.
	validMissing := filepath.Join(base, "not-created", "server")
	if err := CheckDir(validMissing); err != nil {
		t.Fatalf("CheckDir(%q) unexpected error: %v", validMissing, err)
	}
	if _, err := os.Stat(validMissing); !os.IsNotExist(err) {
		t.Errorf("CheckDir created %s: %v", validMissing, err)
	}
}

func TestRejectSymlinks(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "missing-target"), dangling); err != nil {
		t.Fatal(err)
	}
	cases := []string{
		link,
		link + "/",
		filepath.Join(link, "child"),
		filepath.Join(link, "a", "b"),
		link + "/../target",
		dangling,
		filepath.Join(dangling, "child"),
	}
	for _, p := range cases {
		if err := Dir(p); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("Dir(%q) = %v, want symlink refusal", p, err)
		}
		if err := Own(p); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("Own(%q) = %v, want symlink refusal", p, err)
		}
		if err := Ensure(p, "runherd-server"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("Ensure(%q) = %v, want symlink refusal", p, err)
		}
	}
	if st, err := os.Stat(target); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("target modified through symlink: %v, %v", st, err)
	}
	if _, err := os.Lstat(filepath.Join(target, "child")); !os.IsNotExist(err) {
		t.Errorf("created child through symlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "missing-target")); !os.IsNotExist(err) {
		t.Errorf("created dangling symlink target: %v", err)
	}
}

func TestCheckDirCreation(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "missing")
	for _, dir := range []string{base, filepath.Join(missing, "child")} {
		if err := CheckDirCreation(dir); err != nil {
			t.Fatalf("check %s: %v", dir, err)
		}
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(link, "child"), missing + "/child/../sibling"} {
		if err := CheckDirCreation(dir); err == nil {
			t.Fatalf("accepted %s", dir)
		}
		if err := Dir(dir); err == nil {
			t.Fatalf("created %s", dir)
		}
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("expected no partial directory, got %v", err)
	}
}

func TestDirAndOwnRejectMissingDotDot(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "does-not-exist")
	p := missing + "/../sibling"
	if err := Dir(p); err == nil {
		t.Errorf("Dir(%q) succeeded, want error", p)
	}
	if err := Own(p); err == nil {
		t.Errorf("Own(%q) succeeded, want error", p)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("Dir/Own created %s for .. traversal: %v", missing, err)
	}
}

func TestAllowedRootAlias(t *testing.T) {
	for _, tc := range []struct {
		goos, cur, seg, target string
		want                   bool
	}{
		{"darwin", "/", "var", "private/var", true},
		{"darwin", "/", "var", "/private/var", true},
		{"darwin", "/", "tmp", "private/tmp", true},
		{"darwin", "/", "tmp", "/private/tmp", true},
		{"darwin", "/", "etc", "private/etc", false},
		{"darwin", "/", "var", "/other/var", false},
		{"darwin", "/tmp", "var", "private/var", false},
		{"linux", "/", "var", "private/var", false},
		{"linux", "/", "tmp", "private/tmp", false},
	} {
		if got := isAllowedRootAlias(tc.goos, tc.cur, tc.seg, tc.target); got != tc.want {
			t.Errorf("isAllowedRootAlias(%q, %q, %q, %q) = %v, want %v", tc.goos, tc.cur, tc.seg, tc.target, got, tc.want)
		}
	}
}

func TestVerifyDirFDRejectsUntrustedOwner(t *testing.T) {
	base := t.TempDir()
	if os.Geteuid() == 0 {
		other := filepath.Join(base, "other")
		if err := os.Mkdir(other, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(other, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		if err := Dir(other); err == nil || !strings.Contains(err.Error(), "untrusted user") {
			t.Errorf("Dir(other) = %v, want untrusted user error", err)
		}
		if err := Own(other); err == nil || !strings.Contains(err.Error(), "untrusted user") {
			t.Errorf("Own(other) = %v, want untrusted user error", err)
		}
		if err := Dir(filepath.Join(other, "sub")); err == nil || !strings.Contains(err.Error(), "untrusted user") {
			t.Errorf("Dir(other/sub) = %v, want untrusted user error", err)
		}
		if _, err := os.Lstat(filepath.Join(other, "sub")); !os.IsNotExist(err) {
			t.Errorf("Dir created directory inside untrusted parent: %v", err)
		}
		return
	}
	// When running unprivileged, verify Own rejects a root-owned directory (e.g. /tmp).
	if err := Own("/tmp"); err == nil || !strings.Contains(err.Error(), "untrusted user") {
		t.Errorf("Own(/tmp) = %v, want untrusted user error", err)
	}
	// While Dir accepts an existing root-owned directory without modifying it.
	if err := Dir("/tmp"); err != nil {
		t.Errorf("Dir(/tmp) = %v, want nil", err)
	}
}
