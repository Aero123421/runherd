package presence

import (
	"bufio"
	"context"
	"crypto/rand"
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
	lines := bufio.NewScanner(&helper{pipe, windows.CurrentProcess()})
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
