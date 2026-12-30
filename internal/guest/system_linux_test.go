package guest

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestEnvironmentFile(t *testing.T) {
	const file = `# a comment
PATH="/usr/local/bin:/usr/bin"
export LANG=C.UTF-8
	SPACES = a b
EMPTY=
QUOTED='it is "so"'
nonsense
`
	want := []string{"PATH=/usr/local/bin:/usr/bin", "LANG=C.UTF-8", "EMPTY=", `QUOTED=it is "so"`}
	if got := parseEnvironment(file); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// The mounts of a VM and of a job container in it, shortened.
func TestMounts(t *testing.T) {
	host := mounts{
		{"8:1", "/", "/", "ext4"},
		{"0:22", "/", "/run", "tmpfs"},
		{"8:1", "/srv/work", "/opt/runner/_work", "ext4"},
		{"0:70", "/", "/opt/runner/_work/a/b", "overlay"},
	}
	container := mounts{
		{"0:60", "/", "/", "overlay"},
		{"8:1", "/srv/work", "/__w", "ext4"},
		{"8:1", "/srv/work/_temp/_github_home", "/github/home", "ext4"},
	}
	for path, want := range map[string]place{
		"/etc":                     {"8:1", "/etc"},
		"/runner":                  {"8:1", "/runner"},
		"/opt/runner/_work/r":      {"8:1", "/srv/work/r"},
		"/opt/runner/_work/a/b":    {"0:70", "/"},
		"/opt/runner/_work/a/b/cc": {"0:70", "/cc"},
		"/opt/runner/_work/a/bc":   {"8:1", "/srv/work/a/bc"},
	} {
		if got, ok := host.at(path); got != want || !ok {
			t.Errorf("%s is at %v, want %v", path, got, want)
		}
	}
	p, _ := container.at("/github/home/.npm")
	if got := host.paths(p); !slices.Equal(got, []string{"/srv/work/_temp/_github_home/.npm", "/opt/runner/_work/_temp/_github_home/.npm"}) {
		t.Errorf("the container's home directory is seen at %v", got)
	}
	p, _ = container.at("/usr/lib")
	if got := host.paths(p); got != nil {
		t.Errorf("a directory of the container's own is seen at %v", got)
	}
	// Something else covers it.
	if got := host.paths(place{"8:1", "/srv/work/a/b"}); !slices.Equal(got, []string{"/srv/work/a/b"}) {
		t.Errorf("a covered directory is seen at %v", got)
	}
}

// Only for Linux, where the home directory is the only place for keys.
func TestGitLabKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := filepath.Join(home, ".ssh", "authorized_keys")
	if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o700), os.WriteFile(file, []byte("ssh-ed25519 OLD\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	h := &Helper{}
	for _, bad := range []string{"", "ssh-ed25519 A\nssh-ed25519 B"} {
		if h.authorize(bad) == nil {
			t.Errorf("%q was accepted as a key", bad)
		}
	}
	if err := h.authorize("ssh-ed25519 NEW runherd\n"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); string(b) != "ssh-ed25519 NEW runherd\n" || info.Mode().Perm() != 0o600 {
		t.Errorf("the file has %q, %v", b, info.Mode())
	}
}
