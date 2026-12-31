package presence

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strconv"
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
