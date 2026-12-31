package hyperv

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

func TestShellCancelHelperProcess(t *testing.T) {
	if os.Getenv("RUNHERD_SHELL_CANCEL_HELPER") != "1" {
		return
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, maxAnswer)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var raw map[string]json.RawMessage
		if json.Unmarshal(in.Bytes(), &raw) != nil {
			continue
		}
		if _, ok := raw["script"]; ok {
			continue
		}
		var req request
		if json.Unmarshal(in.Bytes(), &req) != nil {
			continue
		}
		if marker := os.Getenv("RUNHERD_SHELL_CANCEL_MARKER"); marker != "" {
			_ = os.WriteFile(marker, []byte(req.Function), 0o600)
		}
		_ = out.Encode(answer{ID: req.ID, Result: json.RawMessage(`"ok"`)})
	}
	os.Exit(0)
}

func cancelHelperCommand(marker string) func() *exec.Cmd {
	return func() *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestShellCancelHelperProcess$")
		cmd.Env = append(os.Environ(),
			"RUNHERD_SHELL_CANCEL_HELPER=1",
			"RUNHERD_SHELL_CANCEL_MARKER="+marker,
		)
		return cmd
	}
}

func TestShellCallDoesNotDispatchAfterCancelDuringTake(t *testing.T) {
	marker := t.TempDir() + string(os.PathSeparator) + "called"
	var starts atomic.Int32
	s := newShell(func() *exec.Cmd {
		starts.Add(1)
		return cancelHelperCommand(marker)()
	}, func(*os.Process) (func() error, error) { return nil, nil }, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Seed an idle live session plus an expired idle session whose kill cancels ctx.
	live, err := s.start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.kill)
	live.used = time.Now()
	live.started = time.Now()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := make(chan struct{})
	expired := &session{
		log:      s.log,
		ended:    make(chan struct{}),
		started:  time.Now().Add(-sessionLife - time.Minute),
		used:     time.Now().Add(-sessionIdle - time.Minute),
		killWait: time.Second,
		terminate: func() error {
			cancel()
			close(canceled)
			return nil
		},
	}
	close(expired.ended)
	s.mu.Lock()
	s.idle = []*session{expired, live}
	s.mu.Unlock()

	err = s.call(ctx, 5*time.Second, "mutating", nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("expired session terminator did not run during take")
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("call dispatched command after context was canceled during take")
	}
	s.mu.Lock()
	idleLen := len(s.idle)
	var kept *session
	if idleLen == 1 {
		kept = s.idle[0]
	}
	s.mu.Unlock()
	if idleLen != 1 || kept != live {
		t.Fatalf("expected unused live session returned to idle pool, got %d sessions", idleLen)
	}
	live.kill()

	// Already-canceled context must not even start a new worker process.
	startsBefore := starts.Load()
	s.mu.Lock()
	s.idle = nil
	s.mu.Unlock()
	if err := s.call(ctx, 5*time.Second, "never", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled call, got %v", err)
	}
	if starts.Load() != startsBefore {
		t.Fatalf("pre-canceled call spawned a worker process (%d -> %d)", startsBefore, starts.Load())
	}
}
