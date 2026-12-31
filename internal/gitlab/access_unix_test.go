//go:build unix

package gitlab

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

func TestAccessFilePermissions(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)
	dir := t.TempDir()

	for _, mode := range []os.FileMode{0o644, 0o640, 0o660, 0o666} {
		path := filepath.Join(dir, "bad-"+mode.String())
		if err := os.WriteFile(path, []byte(f.access.String()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		g := &InstanceGroup{AccessFile: path, Group: "group", Size: "size"}
		_, err := g.Init(t.Context(), hclog.NewNullLogger(), provider.Settings{})
		if err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("mode %04o: got %v, want permission rejection", mode, err)
		}
	}

	for _, mode := range []os.FileMode{0o600, 0o400} {
		path := filepath.Join(dir, "ok-"+mode.String())
		if err := os.WriteFile(path, []byte(f.access.String()+"\n"), mode); err != nil {
			t.Fatal(err)
		}
		g := &InstanceGroup{AccessFile: path, Group: "group", Size: "size"}
		if _, err := g.Init(t.Context(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
			t.Errorf("mode %04o: unexpected error %v", mode, err)
		}
		_ = g.Shutdown(t.Context())
	}

	// Directory must be rejected.
	if _, err := readAccessFile(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("directory: got %v, want regular file error", err)
	}

	// FIFO must be rejected without blocking.
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAccessFile(fifo); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("fifo: got %v, want regular file error", err)
	}

	// Oversized file must be rejected.
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, maxAccessFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAccessFile(big); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized: got %v, want too large error", err)
	}
}
