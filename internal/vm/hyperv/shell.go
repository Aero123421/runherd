package hyperv

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// script holds the functions that shell can call.
//
//go:embed script.ps1
var script string

// shell runs the functions of the script in a few long-lived Windows PowerShell
// processes. Starting one takes a second or two, calling a function in it only as
// long as Hyper-V needs.
//
// A request is one line of JSON with the name of a function and its argument, the
// answer is another one. Values are data all the way and never become code.
type shell struct {
	command  func() *exec.Cmd
	bind     func(*os.Process) (func() error, error) // makes a process end with the agent; optional per-session terminator
	log      *slog.Logger
	slots    chan struct{} // one per process that may run
	killWait time.Duration // bounded wait when killing a hung worker or closing its pipes

	mu   sync.Mutex
	idle []*session // the last one was used most recently
}

const (
	sessions = 4
	// PowerShell never gives back all the memory it takes.
	sessionLife     = 6 * time.Hour
	sessionIdle     = 5 * time.Minute
	defaultKillWait = 5 * time.Second
	maxAnswer       = 4 << 20
)

func newShell(command func() *exec.Cmd, bind func(*os.Process) (func() error, error), log *slog.Logger) *shell {
	return &shell{command: command, bind: bind, log: log, slots: make(chan struct{}, sessions), killWait: defaultKillWait}
}

func (s *shell) close() {
	s.mu.Lock()
	idle := s.idle
	s.idle = nil
	s.mu.Unlock()
	for _, p := range idle {
		p.kill()
	}
}

// call runs a function of the script with in as its argument and stores what it
// returns in out, which may be nil. When the time is over or ctx ends, the process
// is given up, but Hyper-V may still finish what it was told to do.
func (s *shell) call(ctx context.Context, timeout time.Duration, function string, in, out any) error {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("no answer from Hyper-V within %v", timeout))
	defer cancel()
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", function, context.Cause(ctx))
	}
	defer func() { <-s.slots }()
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", function, context.Cause(ctx))
	}
	p, err := s.take(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", function, context.Cause(ctx))
		}
		return fmt.Errorf("cannot start Windows PowerShell: %w", err)
	}
	if ctx.Err() != nil {
		if !p.gone() {
			s.mu.Lock()
			p.used = time.Now()
			s.idle = append(s.idle, p)
			s.mu.Unlock()
		} else {
			p.kill()
		}
		return fmt.Errorf("%s: %w", function, context.Cause(ctx))
	}
	type result struct {
		answer
		err error
	}
	done := make(chan result, 1)
	go func() {
		a, err := p.ask(function, in)
		done <- result{a, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		deadline := time.Now().Add(s.killTimeout())
		p.kill() // closes pipes and kills the worker (tree) with bounded wait
		if !waitUntil(done, deadline) {
			s.log.Warn("PowerShell request reader did not stop in time", "function", function, "wait", s.killTimeout())
		}
		r.err = context.Cause(ctx)
	}
	if r.err != nil {
		p.kill()
		return fmt.Errorf("%s: %w%s", function, r.err, p.stderr.text())
	}
	s.mu.Lock()
	p.used = time.Now()
	s.idle = append(s.idle, p)
	s.mu.Unlock()
	if r.Error != "" {
		return errors.New(r.Error)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		return fmt.Errorf("%s: unexpected answer: %w", function, err)
	}
	return nil
}

// take returns the session that was used last, or a new one. It also ends those
// that nobody needed for a while.
func (s *shell) take(ctx context.Context) (*session, error) {
	s.mu.Lock()
	var keep, end []*session
	for _, p := range s.idle {
		if p.gone() || time.Since(p.started) > sessionLife || time.Since(p.used) > sessionIdle {
			end = append(end, p)
		} else {
			keep = append(keep, p)
		}
	}
	var p *session
	if n := len(keep); n > 0 {
		p, keep = keep[n-1], keep[:n-1]
	}
	s.idle = keep
	s.mu.Unlock()
	if len(end) > 0 {
		var wg sync.WaitGroup
		for _, p := range end {
			wg.Go(p.kill)
		}
		wg.Wait()
	}
	if p != nil {
		return p, nil
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return s.start()
}

func (s *shell) killTimeout() time.Duration {
	if s.killWait > 0 {
		return s.killWait
	}
	return defaultKillWait
}

type request struct {
	ID       uint64 `json:"id"`
	Function string `json:"function"`
	Argument any    `json:"argument"`
}

type answer struct {
	ID     uint64          `json:"id"`
	Error  string          `json:"error"`
	Result json.RawMessage `json:"result"`
}

// session is one PowerShell process.
type session struct {
	log       *slog.Logger
	cmd       *exec.Cmd
	in        io.WriteCloser
	stdout    *os.File
	lines     *bufio.Scanner
	stderr    tail
	started   time.Time
	used      time.Time
	requests  uint64
	ended     chan struct{}
	terminate func() error
	killWait  time.Duration
	killOnce  sync.Once
}

func (s *shell) start() (*session, error) {
	p := &session{log: s.log, cmd: s.command(), started: time.Now(), ended: make(chan struct{}), killWait: s.killTimeout()}
	in, err := p.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, w, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	p.in, p.stdout, p.cmd.Stdout, p.cmd.Stderr = in, stdout, w, &p.stderr
	p.cmd.WaitDelay = time.Second
	p.lines = bufio.NewScanner(stdout)
	p.lines.Buffer(nil, maxAnswer)
	err = p.cmd.Start()
	w.Close()
	if err != nil {
		in.Close()
		stdout.Close()
		return nil, err
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.ended)
	}()
	terminate, err := s.bind(p.cmd.Process)
	p.terminate = terminate
	if err != nil {
		p.kill()
		return nil, err
	}
	return p, nil
}

// ask sends a request and reads until its answer. Other lines come from whatever
// else PowerShell and its modules print.
func (p *session) ask(function string, argument any) (answer, error) {
	to := json.NewEncoder(p.in) // one line for each value
	if p.requests == 0 {
		if err := to.Encode(map[string]string{"script": script}); err != nil {
			return answer{}, err
		}
	}
	p.requests++
	if err := to.Encode(request{p.requests, function, argument}); err != nil {
		return answer{}, err
	}
	for p.lines.Scan() {
		var a answer
		if json.Unmarshal(p.lines.Bytes(), &a) == nil && a.ID == p.requests {
			return a, nil
		}
		if line := bytes.TrimSpace(p.lines.Bytes()); len(line) > 0 {
			p.log.Debug("PowerShell printed something", "text", string(line[:min(len(line), 500)]))
		}
	}
	return answer{}, cmp.Or(p.lines.Err(), errors.New("PowerShell ended unexpectedly"))
}

func (p *session) gone() bool {
	select {
	case <-p.ended:
		return true
	default:
		return false
	}
}

func (p *session) kill() {
	p.killOnce.Do(func() {
		wait := p.killWait
		if wait <= 0 {
			wait = defaultKillWait
		}
		deadline := time.Now().Add(wait)
		if p.terminate != nil {
			_ = p.terminate()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		// Close stdin and stdout concurrently with waiting for exit so a stuck
		// Write/Read (for example when a descendant inherited a pipe) unblocks,
		// and bound the wait so a synchronous pipe close can never deadlock.
		pipesDone := make(chan struct{})
		var wg sync.WaitGroup
		for _, c := range []io.Closer{p.in, p.stdout} {
			if c == nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = c.Close()
			}()
		}
		go func() {
			wg.Wait()
			close(pipesDone)
		}()
		if !waitUntil(p.ended, deadline) {
			p.log.Warn("PowerShell worker did not exit in time", "wait", wait)
		}
		if !waitUntil(pipesDone, deadline) {
			p.log.Warn("PowerShell worker pipes did not close in time", "wait", wait)
		}
	})
}

func waitUntil[T any](done <-chan T, deadline time.Time) bool {
	select {
	case <-done:
		return true
	default:
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// tail keeps the end of what is written to it.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, b...)
	if drop := len(t.b) - 2000; drop > 0 {
		t.b = append(t.b[:0], t.b[drop:]...)
	}
	return len(b), nil
}

// text is ready to be added to an error message.
func (t *tail) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if b := bytes.TrimSpace(t.b); len(b) > 0 {
		return ": " + string(b)
	}
	return ""
}
