package secrets

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
)

func TestBox(t *testing.T) {
	src := config.KeySource{File: filepath.Join(t.TempDir(), "sub", "key")}
	if _, err := Open(t.Context(), src, false); err == nil {
		t.Fatal("a missing key must be an error unless it may be created")
	}
	a, err := Open(t.Context(), src, true)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(src.File); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Errorf("key file: %v, %v", st.Mode(), err)
	}
	b, err := Open(t.Context(), src, true)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := a.Seal("app/1", []byte("pem"))
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := b.Open("app/1", sealed); err != nil || string(plain) != "pem" {
		t.Errorf("open = %q, %v", plain, err)
	}
	if _, err := b.Open("app/2", sealed); err == nil {
		t.Error("a secret must not open for another purpose")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := b.Open("app/1", sealed); err == nil {
		t.Error("a changed secret must not open")
	}
	if _, err := b.Open("app/1", nil); err == nil {
		t.Error("an empty secret must not open")
	}
}

func TestKeyCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix command")
	}
	if _, err := Open(t.Context(), config.KeySource{Command: []string{"echo", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}, false); err != nil {
		t.Error(err)
	}
	for _, cmd := range [][]string{{"echo", "short"}, {"false"}} {
		if _, err := Open(t.Context(), config.KeySource{Command: cmd}, false); err == nil {
			t.Errorf("%v: want an error", cmd)
		}
	}
}
