package hyperv

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/vm"
)

type pipeOverrideSystem struct {
	system
	openPipe func(path string) (io.ReadCloser, error)
}

func (p pipeOverrideSystem) pipe(path string) (io.ReadCloser, error) {
	return p.openPipe(path)
}

func TestFollowPreservesTailPastMaxConsole(t *testing.T) {
	marker := []byte("runherd-image img-1 ok runner=2.330.0 done=1\n")
	var served atomic.Int32
	b, _ := testBackend(t)
	done := make(chan struct{})
	b.sys = pipeOverrideSystem{
		system: b.sys,
		openPipe: func(string) (io.ReadCloser, error) {
			switch served.Add(1) {
			case 1:
				r, w := io.Pipe()
				go func() {
					chunk := bytes.Repeat([]byte("A"), 1<<20)
					for range 40 {
						if _, err := w.Write(chunk); err != nil {
							return
						}
					}
					_ = w.Close()
				}()
				return r, nil
			case 2:
				r, w := io.Pipe()
				go func() {
					defer close(done)
					chunk := bytes.Repeat([]byte("B"), 1<<20)
					for range 25 {
						if _, err := w.Write(chunk); err != nil {
							return
						}
					}
					_, _ = w.Write(marker)
					_ = w.Close()
				}()
				return r, nil
			default:
				return nil, os.ErrNotExist
			}
		},
	}

	path := filepath.Join(t.TempDir(), "console.log")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		b.follow(ctx, `\\.\pipe\test`, out)
	}()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		cancel()
		<-finished
		t.Fatal("timed out waiting for pipe streams")
	}
	// Let follow observe EOF and enter its wait, then cancel.
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-finished

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != maxConsole {
		t.Fatalf("console size=%d, want %d", info.Size(), maxConsole)
	}
	if _, err := f.Seek(-vm.DefaultConsoleTail, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(tail, marker) {
		t.Fatalf("tail missing completion marker: end=%q", tail[max(0, len(tail)-128):])
	}
}
