package guestbin

import (
	"os"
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
