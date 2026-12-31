package hyperv

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary stands in for PowerShell when it finds this variable, which names
// the directory of the test.
const (
	standInDir        = "RUNHERD_STANDIN"
	standInGrandchild = "RUNHERD_STANDIN_GRANDCHILD"
)

func TestMain(m *testing.M) {
	if addr := os.Getenv(standInGrandchild); addr != "" {
		standInHoldPipe(addr)
		return
	}
	if dir := os.Getenv(standInDir); dir != "" {
		standIn(dir)
		return
	}
	os.Exit(m.Run())
}

// The connection tells the test exactly when the grandchild holds stdout.
// Once the test releases us, close that pipe before acknowledging with EOF.
func standInHoldPipe(addr string) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	var stop [1]byte
	_, _ = conn.Read(stop[:])
	_ = os.Stdout.Close()
}

func standInCommand(dir string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), standInDir+"="+dir)
	return cmd
}

// standIn answers like the script, apart from some functions that misbehave. What
// others return is in a file of the directory with their name: JSON, or the text of
// an error after an exclamation mark. All requests go into the file requests.
func standIn(dir string) {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	var hello struct {
		Script string `json:"script"`
	}
	if !in.Scan() || json.Unmarshal(in.Bytes(), &hello) != nil || !strings.Contains(hello.Script, "$functions") {
		fmt.Fprintln(os.Stderr, "the first line is not the script")
		return
	}
	log, err := os.OpenFile(filepath.Join(dir, "requests"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	for in.Scan() {
		_, _ = log.Write(append(in.Bytes(), '\n'))
		var r struct {
			ID       uint64          `json:"id"`
			Function string          `json:"function"`
			Argument json.RawMessage `json:"argument"`
		}
		if err := json.Unmarshal(in.Bytes(), &r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return
		}
		a := map[string]any{"id": r.ID, "result": map[string]any{}}
		switch r.Function {
		case "echo":
			a["result"] = r.Argument
		case "pid":
			time.Sleep(50 * time.Millisecond)
			a["result"] = os.Getpid()
		case "noise":
			fmt.Print("WARNING: something\n{\"id\":0,\"result\":1}\n{broken\n\nno end of line")
			a["result"] = strings.Repeat("x", 1<<20)
		case "die":
			fmt.Printf(`{"id":%d,"res`, r.ID)
			fmt.Fprintln(os.Stderr, "out of memory")
			return
		case "hang":
			time.Sleep(time.Hour)
		case "grandchild_hang":
			// Spawn a grandchild holding stdout open, then sleep so Kill only hits the direct worker.
			var addr string
			if err := json.Unmarshal(r.Argument, &addr); err != nil {
				return
			}
			child := exec.Command(os.Args[0])
			child.Env = append(os.Environ(), standInGrandchild+"="+addr, "GORACE=atexit_sleep_ms=0")
			child.Stdout = os.Stdout
			if err := child.Start(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return
			}
			_ = child.Process.Release()
			time.Sleep(time.Hour)
		default:
			text, err := os.ReadFile(filepath.Join(dir, r.Function))
			if why, failed := strings.CutPrefix(string(text), "!"); failed {
				a["error"] = why
			} else if err == nil {
				a["result"] = json.RawMessage(text)
			}
		}
		b, err := json.Marshal(a)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return
		}
		fmt.Printf("\n%s\n", b)
	}
}

func testShell(t *testing.T) *shell {
	dir := t.TempDir()
	s := newShell(func() *exec.Cmd { return standInCommand(dir) }, func(*os.Process) (func() error, error) { return nil, nil }, slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		for _, p := range s.idle {
			p.kill()
		}
	})
	return s
}

func (s *shell) pid(t *testing.T) (pid int) {
	t.Helper()
	if err := s.call(t.Context(), time.Minute, "pid", nil, &pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestCall(t *testing.T) {
	s := testShell(t)
	in := map[string]string{"text": "Grüße, 日本 \"quoted\" $(Remove-Item x) `n '\\ \r\n and \u2028"}
	var out map[string]string
	if err := s.call(t.Context(), time.Minute, "echo", in, &out); err != nil || out["text"] != in["text"] {
		t.Fatalf("%q, %v", out, err)
	}
	pid := s.pid(t)

	var long string
	if err := s.call(t.Context(), time.Minute, "noise", nil, &long); err != nil || len(long) != 1<<20 {
		t.Fatalf("%d bytes, %v", len(long), err)
	}
	var wrong []int
	if err := s.call(t.Context(), time.Minute, "echo", in, &wrong); err == nil || !strings.Contains(err.Error(), "unexpected answer") {
		t.Errorf("a result of the wrong kind gives %v", err)
	}
	if again := s.pid(t); again != pid {
		t.Error("it did not go on with the same process")
	}
}

func TestCallFails(t *testing.T) {
	s := testShell(t)
	pid := s.pid(t)
	if err := os.WriteFile(filepath.Join(standInDirOf(s), "new"), []byte("!New-VM: there is no room"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.call(t.Context(), time.Minute, "new", nil, nil); err == nil || err.Error() != "New-VM: there is no room" {
		t.Errorf("error of a function: %v", err)
	}
	if again := s.pid(t); again != pid {
		t.Error("an error of a function cost the process")
	}

	err := s.call(t.Context(), time.Minute, "die", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "ended unexpectedly") || !strings.Contains(err.Error(), "out of memory") {
		t.Errorf("error of a process that died: %v", err)
	}
	next := s.pid(t)
	if next == pid {
		t.Error("a dead process answered")
	}

	start := time.Now()
	err = s.call(t.Context(), 200*time.Millisecond, "hang", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "no answer") || time.Since(start) > 10*time.Second {
		t.Errorf("error of a function that hangs: %v after %v", err, time.Since(start))
	}
	if s.pid(t) == next {
		t.Error("a process that hangs is still in use")
	}

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	if err := s.call(ctx, time.Minute, "hang", nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("error after the end of the context: %v", err)
	}

	s.command = func() *exec.Cmd { return exec.Command(filepath.Join(t.TempDir(), "missing")) }
	if err := s.call(t.Context(), time.Minute, "pid", nil, nil); err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Errorf("error without PowerShell: %v", err)
	}
}

func standInDirOf(s *shell) string {
	for _, v := range s.command().Env {
		if dir, ok := strings.CutPrefix(v, standInDir+"="); ok {
			return dir
		}
	}
	return ""
}

func TestSessions(t *testing.T) {
	s := testShell(t)
	var mu sync.Mutex
	pids := map[int]bool{}
	var wg sync.WaitGroup
	for range 4 * sessions {
		wg.Go(func() {
			var pid int
			if err := s.call(t.Context(), time.Minute, "pid", nil, &pid); err != nil {
				t.Error(err)
			}
			mu.Lock()
			pids[pid] = true
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(pids) > sessions {
		t.Errorf("%d processes worked", len(pids))
	}
	last := s.idle[len(s.idle)-1]
	for _, p := range s.idle[:len(s.idle)-1] {
		p.used = p.used.Add(-time.Hour)
	}
	if s.pid(t) != last.cmd.Process.Pid || len(s.idle) != 1 {
		t.Error("processes that nobody needs are still there")
	}
	last.started = last.started.Add(-24 * time.Hour)
	if s.pid(t) == last.cmd.Process.Pid || !last.gone() {
		t.Error("an old process is still in use")
	}
}

func TestTail(t *testing.T) {
	var s tail
	_, _ = io.WriteString(&s, strings.Repeat("a", 5000))
	_, _ = io.WriteString(&s, "the end\n")
	if text := s.text(); len(text) > 2100 || !strings.HasSuffix(text, "the end") {
		t.Errorf("%d bytes: %.20s", len(text), text)
	}
}

func TestHungWorkerWithInheritedPipe(t *testing.T) {
	s := testShell(t)
	s.killWait = 300 * time.Millisecond
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := ln.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.call(ctx, 20*time.Second, "grandchild_hang", ln.Addr().String(), nil) }()
	conn, err := ln.Accept()
	if err != nil {
		cancel()
		t.Fatalf("grandchild did not start: %v, call returned %v", err, <-done)
	}
	defer conn.Close()
	start := time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("hung worker with inherited stdout took %v to abort", took)
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatal(err)
	}
	if len(s.slots) != 0 || len(s.idle) != 0 {
		t.Fatal("hung worker or its slot was retained")
	}
	_ = s.pid(t)
}

type blockingCloser struct {
	block chan struct{}
}

func (b blockingCloser) Write(p []byte) (int, error) { return len(p), nil }
func (b blockingCloser) Close() error                { <-b.block; return nil }

func TestKillBoundedWaitAndIdempotent(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	p := &session{
		log:      slog.New(slog.DiscardHandler),
		in:       blockingCloser{block},
		ended:    make(chan struct{}), // never closes
		killWait: 100 * time.Millisecond,
	}
	start := time.Now()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(p.kill)
	}
	wg.Wait()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("kill() did not respect bounded wait: took %v", took)
	}
}

func TestBindFailureCleansUpWorker(t *testing.T) {
	s := testShell(t)
	bind := s.bind
	terminated := false
	s.bind = func(*os.Process) (func() error, error) {
		return func() error { terminated = true; return nil }, errors.New("job assignment refused")
	}
	err := s.call(t.Context(), 5*time.Second, "pid", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "job assignment refused") {
		t.Fatalf("expected bind error, got %v", err)
	}
	if !terminated || len(s.slots) != 0 || len(s.idle) != 0 {
		t.Fatalf("worker terminated=%v, occupied slots=%d, idle workers=%d", terminated, len(s.slots), len(s.idle))
	}
	s.bind = bind
	_ = s.pid(t)
}
