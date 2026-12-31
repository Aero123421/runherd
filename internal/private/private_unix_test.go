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
	// First segment of base (e.g. "tmp") exists directly under "/".
	parts := strings.Split(strings.TrimPrefix(base, "/"), "/")
	existingTop := parts[0]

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
