//go:build unix

package tart

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

func TestBuildPreservesTailPastMaxConsole(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	marker := []byte("runherd-image bld_7 ok runner=2.330.0 done=1\n")
	b.console = func(out io.Writer) (string, func(), error) {
		return filepath.Join(t.TempDir(), "serial"), func() {
			chunk := bytes.Repeat([]byte("A"), 1<<20)
			for range 65 {
				if _, err := out.Write(chunk); err != nil {
					t.Error(err)
					return
				}
			}
			if _, err := out.Write(marker); err != nil {
				t.Error(err)
			}
		}, nil
	}

	dir := t.TempDir()
	job := vm.Build{
		ID:        "bld_7",
		Platform:  api.Platform{OS: api.Linux, Arch: api.ARM64},
		Resources: api.Resources{CPU: 2, MemoryMiB: 4096, DiskGiB: 64},
		Disk:      filepath.Join(dir, "disk.qcow2"),
		Seed:      filepath.Join(dir, "seed.iso"),
		Console:   filepath.Join(dir, "console.log"),
	}
	qcow2(t, job.Disk, "as it was before")
	b.tell(t, "guest-prints", "done")
	if err := b.Build(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	b.empty(t)

	file, err := os.Open(job.Console)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != vm.DefaultConsoleLimit {
		t.Fatalf("console size=%d, want %d", info.Size(), vm.DefaultConsoleLimit)
	}
	if _, err := file.Seek(-vm.DefaultConsoleTail, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	tail, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(tail, marker) {
		t.Fatalf("tail missing completion marker: end=%q", tail[max(0, len(tail)-128):])
	}
}
