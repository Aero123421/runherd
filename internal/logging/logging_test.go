package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
)

func TestOpen(t *testing.T) {
	// Nobody closes a log, and Windows does not remove open files, about which
	// t.TempDir would complain.
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "logs", "a.log")
	for i := range 2 { // a restart goes on in the same file
		if i == 1 {
			if err := os.WriteFile(path+".crash", []byte("panic: why"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		log, err := Open(config.Log{Level: "warn", Format: "json", File: path})
		if err != nil {
			t.Fatal(err)
		}
		log.Info("hidden")
		log.Warn("shown", "n", 1)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Count(string(b), `"msg":"shown","n":1}`) != 2 || strings.Contains(string(b), "hidden") || strings.Count(string(b), "crashed before") != 1 {
		t.Errorf("got %s, %v", b, err)
	}
	if b, err := os.ReadFile(path + ".crash"); string(b) != "panic: why" {
		t.Errorf("the reason of the last crash is %q, %v", b, err)
	}
}

func TestFileStaysSmall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	f, err := openFile(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { f.f.Close() }()
	for range 50 {
		if _, err := f.Write([]byte("nine chars\n")); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + ".old"} {
		if st, err := os.Stat(p); err != nil || st.Size() == 0 || st.Size() > 100 {
			t.Errorf("%s: %v, %v", p, st, err)
		}
	}
}
