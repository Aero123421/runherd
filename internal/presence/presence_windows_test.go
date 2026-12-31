package presence

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestHelper(t *testing.T) {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	name := `\\.\pipe\runherd-test-` + rand.Text()
	pipe, err := newPipe(name, me.User.Sid)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	time.AfterFunc(200*time.Millisecond, func() { ended <- Helper(ctx, name) }) // a program takes a moment to start
	lines := bufio.NewScanner(&helper{File: pipe, process: windows.CurrentProcess()})
	if !lines.Scan() {
		t.Fatal("heard nothing:", lines.Err())
	}
	if n, err := strconv.ParseUint(lines.Text(), 10, 32); err != nil {
		t.Errorf("idle for %d s, %v", n, err)
	}
	stop()
	if err := <-ended; err != nil {
		t.Error(err)
	}
	if lines.Scan() || lines.Err() != nil {
		t.Errorf("after its end: %q, %v", lines.Text(), lines.Err())
	}
}

func TestHelperTimeout(t *testing.T) {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	name := `\\.\pipe\runherd-test-` + rand.Text()
	pipe, err := newPipe(name, me.User.Sid)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	client, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h := &helper{
		File:     pipe,
		process:  windows.CurrentProcess(),
		ctx:      t.Context(),
		deadline: time.Now().Add(150 * time.Millisecond),
	}
	lines := bufio.NewScanner(h)
	if lines.Scan() {
		t.Fatalf("unexpected line %q", lines.Text())
	}
	if !errors.Is(lines.Err(), errHelperTimeout) {
		t.Fatalf("err = %v, want %v", lines.Err(), errHelperTimeout)
	}
}

func TestReadHelperEOFIsError(t *testing.T) {
	t.Run("eof before any line fails", func(t *testing.T) {
		w := newWatched(nil)
		err := w.readHelper(t.Context(), strings.NewReader(""), func() (uint32, error) { return 0, nil }, nil)
		if !errors.Is(err, errHelperEnded) {
			t.Fatalf("err = %v, want %v", err, errHelperEnded)
		}
	})

	t.Run("eof after valid line with exit code 0 fails", func(t *testing.T) {
		w := newWatched(nil)
		okCalls := 0
		err := w.readHelper(t.Context(), strings.NewReader("12\n"), func() (uint32, error) { return 0, nil }, func() { okCalls++ })
		if okCalls != 1 {
			t.Fatalf("onOK calls = %d, want 1", okCalls)
		}
		if !errors.Is(err, errHelperEnded) {
			t.Fatalf("err = %v, want %v", err, errHelperEnded)
		}
	})

	t.Run("eof after valid line with nonzero exit code includes code", func(t *testing.T) {
		w := newWatched(nil)
		err := w.readHelper(t.Context(), strings.NewReader("5\n"), func() (uint32, error) { return 42, nil }, nil)
		if !errors.Is(err, errHelperEnded) || !strings.Contains(err.Error(), "42") {
			t.Fatalf("err = %v, want errHelperEnded with exit code 42", err)
		}
	})

	t.Run("canceled context returns nil", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w := newWatched(nil)
		if err := w.readHelper(ctx, strings.NewReader(""), func() (uint32, error) { return 1, nil }, nil); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})
}

func TestHelperEndCloseIdempotent(t *testing.T) {
	var h helper
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			h.end()
		}()
		go func() {
			defer wg.Done()
			_ = h.Close()
		}()
	}
	wg.Wait()
	if _, err := h.exitCode(); err == nil {
		t.Fatal("expected error from exitCode after Close")
	}
}
