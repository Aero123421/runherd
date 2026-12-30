//go:build unix

package private

import (
	"io/fs"
	"os"
	"path/filepath"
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
	if Dir(file) == nil || Own(file) == nil || Dir(filepath.Join(file, "x")) == nil {
		t.Error("a file cannot be a directory")
	}
}
