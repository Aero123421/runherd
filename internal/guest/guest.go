// Package guest is the helper inside every VM. It tells the agent that the VM is
// up, receives one assignment, runs it, and reports the end.
//
// Once a job runs, everything in the VM belongs to whoever wrote the job. The
// helper therefore keeps nothing that would be worth stealing.
package guest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/version"
)

const (
	exitReportTimeout  = 10 * time.Second
	stdoutFlushTimeout = 2 * time.Second
	maxRunnerOutBuf    = 256 << 10
)

// Helper runs in one VM.
type Helper struct {
	Boot      api.Bootstrap
	RunnerDir string // where GitHub's runner is unpacked
	StateDir  string // for files that hooks need
	User      string // whom jobs run as; empty: the user who runs the helper
	Log       *slog.Logger

	agent   *httpjson.Client
	account *account // of User, or nil
	program string   // this program at a path where the job's user may run it
	peak    atomic.Int64
	avgCPU  atomic.Int64

	mu       sync.Mutex
	problems []string // for the top of the job's log
}

// ReadBootstrap reads bootstrap.json.
func ReadBootstrap(path string) (api.Bootstrap, error) {
	var b api.Bootstrap
	data, err := os.ReadFile(path)
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return b, err
	}
	if b.Version != 1 || b.Instance == "" || b.AgentURL == "" || b.Token == "" {
		return b, errors.New("the bootstrap file is not complete")
	}
	return b, nil
}

func newClient(b api.Bootstrap) *httpjson.Client {
	return &httpjson.Client{
		// The agent is on the other end of a virtual cable, never behind a proxy.
		HTTP: &http.Client{Timeout: 2 * api.MaxPoll, Transport: &http.Transport{Proxy: nil}},
		Base: b.AgentURL, Token: b.Token,
	}
}

// Run serves one assignment and returns once it is over.
func (h *Helper) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var err error
	if h.User != "" {
		if h.account, err = findAccount(h.User); err != nil {
			return err
		}
	}
	if h.program, err = os.Executable(); err != nil {
		return err
	}
	if err := h.connect(ctx); err != nil {
		return err
	}
	h.agent = newClient(h.Boot)
	if err := h.saveState(); err != nil {
		return err
	}
	hello := api.HelloRequest{GuestVersion: version.Version, Platform: api.HostPlatform(), RunnerVersion: h.runnerVersion()}
	forwarder, err := h.startForwarder(ctx)
	if err != nil {
		h.problem("start the cache forwarder", err)
	} else {
		hello.Volumes = forwarder.volumes.unusable == nil
	}

	// The agent may already find work for this VM while it finishes.
	prepared := make(chan struct{})
	go func() {
		defer close(prepared)
		h.prepare(ctx, forwarder)
	}()
	if err := h.retry(ctx, "say hello", func() error {
		_, err := h.agent.Do(ctx, http.MethodPost, "/guest/v1/hello", hello, nil)
		return err
	}); err != nil {
		return err
	}
	var a api.GuestAssignment
	for {
		var got bool
		if err := h.retry(ctx, "ask for work", func() (err error) {
			got, err = h.agent.Do(ctx, http.MethodGet, "/guest/v1/assignment", nil, &a)
			return err
		}); err != nil {
			return err
		}
		if got {
			break
		}
	}
	<-prepared
	existingNoProxy := h.existingGuestNoProxy()
	if a.Proxy != nil {
		cleanup, err := h.applyProxy(ctx, *a.Proxy, forwarder, a.Assignment.GitLab != nil)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			h.problem("set the proxy", err)
			if a.Assignment.GitLab != nil {
				setupErr := fmt.Errorf("set the proxy: %w", err)
				h.reportGitLabFailure(ctx, setupErr)
				return setupErr
			}
		}
	}
	switch {
	case a.Assignment.GitHub != nil:
		if forwarder != nil {
			if err := h.applyGitHubAssignment(forwarder, a.Assignment.GitHub, a.Proxy, existingNoProxy); err != nil {
				h.problem("set the cache forwarder's upstream", err)
			}
		}
		go h.watchMemory(ctx)
		finishCPU := h.startCPU(ctx)
		out := &runnerOutput{listening: func() { go h.listening(ctx) }}
		code := h.runGitHub(ctx, a.Assignment.GitHub.JITConfig, out)
		finishCPU()
		exitCtx, exitCancel := context.WithTimeout(context.WithoutCancel(ctx), exitReportTimeout)
		defer exitCancel()
		return h.retry(exitCtx, "report the end", func() error {
			_, err := h.agent.Do(exitCtx, http.MethodPost, "/guest/v1/exited", api.RunnerExitedRequest{
				ExitCode:      code,
				PeakMemoryMiB: h.peak.Load(),
				AvgCPUMilli:   int(h.avgCPU.Load()),
				Output:        out.tail(),
			}, nil)
			return err
		})
	case a.Assignment.GitLab != nil:
		return h.runGitLab(ctx, a.Assignment.GitLab)
	}
	return errors.New("the assignment is of an unknown kind, this image is too old")
}

// applyGitHubAssignment configures the forwarder from a trusted GitHub
// assignment, defaulting an empty ServerURL to github.com and merging any
// pre-existing guest NO_PROXY entries into the forwarder's proxy config.
func (h *Helper) applyGitHubAssignment(f *forwarder, gh *api.GitHubAssignment, proxy *api.Proxy, existingNoProxy []string) error {
	if proxy != nil {
		merged := h.guestProxy(*proxy, f, existingNoProxy...)
		proxy = &merged
	}
	return f.setAssignment(cmp.Or(gh.ServerURL, "https://github.com"), proxy)
}

// prepare does what has to be finished before a job starts, all at the same time.
// A job may well work without some of it, so problems only end up in its log.
func (h *Helper) prepare(ctx context.Context, f *forwarder) {
	var steps sync.WaitGroup
	step := func(what string, do func() error) {
		steps.Go(func() {
			if err := do(); err != nil {
				h.problem(what, err)
			}
		})
	}
	if n := h.Boot.Network; n != nil {
		step("finish the set-up of the network", func() error { return finishNetwork(ctx, *n) })
	}
	// If the agent is on a loopback address, this is no VM but a process on the
	// agent's own machine, as in tests. Then that machine has to stay as it is.
	if agent, err := url.Parse(h.Boot.AgentURL); err == nil && !isLoopback(agent.Hostname()) {
		step("add the agent to the hosts file", func() error { return nameAgent(ctx, agent.Hostname()) })
		step("use the whole disk", growDisk)
	}
	if f != nil {
		step("redirect the cache", func() error {
			// Hooks must keep running from the helper's own immutable path, never
			// from runner/externals (/__e), which jobs and containers can write to.
			return h.installLauncher(f.forwarding)
		})
	}
	steps.Wait()
}

// applyProxy is implemented in proxy.go and its platform companions.

// problem remembers something that went wrong, for the job's log.
func (h *Helper) problem(what string, err error) {
	h.Log.Error("could not "+what, "error", err)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.problems = append(h.problems, fmt.Sprintf("Runherd could not %s: %v", what, err))
}

// watchMemory notes once a second how much memory is in use, and keeps the most.
func (h *Helper) watchMemory(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		used, err := usedMiB()
		if err != nil {
			h.Log.Warn("could not find out how much memory is in use", "error", err)
			return
		}
		if used > h.peak.Load() {
			h.peak.Store(used)
			// The job-completed hook is another process.
			if err := replaceFile(filepath.Join(h.StateDir, peakFile), strconv.AppendInt(nil, used, 10), 0o644); err != nil {
				h.Log.Warn("could not write down how much memory was in use", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// startCPU samples aggregate guest CPU usage once a second over the runner
// execution window (matching watchMemory) and returns a function that stops
// sampling and records a final reading before /guest/v1/exited. On unsupported
// guests or unreadable /proc/stat it leaves avgCPU at 0 and writes no file.
func (h *Helper) startCPU(ctx context.Context) func() {
	start, err := readCPUSample()
	if err != nil {
		if h.Log != nil {
			h.Log.Debug("average CPU observation unavailable", "error", err)
		}
		return func() {}
	}
	watchCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	record := func() {
		cur, err := readCPUSample()
		if err != nil {
			return
		}
		milli, ok := avgCPUMilli(start, cur)
		if !ok {
			return
		}
		if prev := h.avgCPU.Load(); prev != int64(milli) {
			h.avgCPU.Store(int64(milli))
			if h.StateDir != "" {
				// The job-completed hook is another process.
				if err := replaceFile(filepath.Join(h.StateDir, avgCPUFile), strconv.AppendInt(nil, int64(milli), 10), 0o644); err != nil && h.Log != nil {
					h.Log.Warn("could not write down average CPU usage", "error", err)
				}
			}
		}
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-tick.C:
				record()
			}
		}
	}()
	return func() {
		stop()
		<-done
		record()
	}
}

// retry repeats fn until it works. The agent may be restarting. Only an answer
// that says no for good ends it.
func (h *Helper) retry(ctx context.Context, what string, fn func() error) error {
	pause := 100 * time.Millisecond
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if httpjson.IsCode(err, api.CodeUnauthorized) || httpjson.IsCode(err, api.CodeBadRequest) || httpjson.IsCode(err, api.CodeConflict) {
			return fmt.Errorf("%s: %w", what, err)
		}
		if h.Log != nil {
			h.Log.Warn("trying again", "what", what, "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		pause = min(pause*2, 5*time.Second)
	}
}

func (h *Helper) runnerVersion() string {
	b, err := os.ReadFile(filepath.Join(h.RunnerDir, "runherd-version"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (h *Helper) statePath() string { return filepath.Join(h.StateDir, "bootstrap.json") }

// hookProgram returns the path hooks invoke. It prefers the helper's own
// executable (read-only medium on VMs) and never selects runner/externals. When
// running as root for a separate job user whose executable lives in a directory
// that user cannot traverse, or when the executable lives inside externals, it
// installs a copy under StateDir/bin. If a path inside externals cannot be
// copied to a safe location, it fails closed with an error.
func (h *Helper) hookProgram() (string, error) {
	prog := h.program
	externals := filepath.Join(h.RunnerDir, "externals")
	inExternals := h.isUnderExternals(prog, externals)
	if !inExternals {
		if h.account == nil || h.StateDir == "" {
			return prog, nil
		}
		if worldExecutable(prog) {
			return prog, nil
		}
	}
	if h.StateDir == "" {
		return "", errors.New("hook binary is inside runner/externals and no state directory is configured")
	}
	dst, err := h.installHookProgram(prog)
	if err != nil {
		if inExternals {
			return "", fmt.Errorf("copy hook binary outside runner/externals: %w", err)
		}
		if h.Log != nil {
			h.Log.Warn("could not copy hook binary outside runner externals", "error", err)
		}
		return prog, nil
	}
	if h.isUnderExternals(dst, externals) {
		return "", errors.New("copied hook binary resolved inside runner/externals")
	}
	return dst, nil
}

func (h *Helper) isUnderExternals(path, externals string) bool {
	if path == "" || externals == "" {
		return false
	}
	path, errP := filepath.Abs(path)
	externals, errE := filepath.Abs(externals)
	if errP != nil || errE != nil || pathWithin(path, externals) {
		return true
	}
	evalPath, errP := filepath.EvalSymlinks(path)
	evalExt, errE := filepath.EvalSymlinks(externals)
	return errP == nil && errE == nil && pathWithin(evalPath, evalExt)
}

func pathWithin(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func worldExecutable(path string) bool {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return false
	}
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() || info.Mode().Perm()&0o001 == 0 {
		return false
	}
	for dir := filepath.Dir(clean); ; dir = filepath.Dir(dir) {
		di, err := os.Stat(dir)
		if err != nil || !di.IsDir() || di.Mode().Perm()&0o001 == 0 {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return true
}

// saveState leaves the agent's address and the VM's token for the hooks, which
// run as separate processes and as the job's user.
func (h *Helper) saveState() error {
	b, err := json.Marshal(h.Boot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.StateDir, 0o755); err != nil {
		return err
	}
	if err := replaceFile(h.statePath(), b, 0o600); err != nil {
		return err
	}
	if h.account != nil {
		return h.account.own(h.statePath())
	}
	return nil
}

// runGitHub runs GitHub's runner for one job.
func (h *Helper) runGitHub(ctx context.Context, config api.Secret, out *runnerOutput) int {
	hooks, err := h.writeHooks()
	if err != nil {
		h.Log.Error("could not write the hooks", "error", err)
		return 1
	}
	script := "run.sh"
	if api.HostPlatform().OS == api.Windows {
		script = "run.cmd"
	}
	cmd := exec.CommandContext(ctx, filepath.Join(h.RunnerDir, script))
	cmd.Dir = h.RunnerDir
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 5 * time.Second // what the job left behind may hold on to the output
	cmd.Env = os.Environ()
	ownConsole(cmd)
	if h.account != nil {
		h.account.use(cmd)
	}
	cleanup, attach, err := prepareRunnerCmd(cmd)
	if err != nil {
		h.Log.Error("could not prepare runner containment", "error", err)
		return 1
	}
	defer cleanup()
	cmd.Env = append(cmd.Env,
		"ACTIONS_RUNNER_INPUT_JITCONFIG="+config.Reveal(),
		"ACTIONS_RUNNER_HOOK_JOB_STARTED="+hooks.started,
		"ACTIONS_RUNNER_HOOK_JOB_COMPLETED="+hooks.completed,
	)
	if err = cmd.Start(); err != nil {
		h.Log.Error("could not run the runner", "error", err)
		return 1
	}
	if err = attach(cmd.Process); err != nil {
		h.Log.Error("could not contain the runner process", "error", err)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return 1
	}
	err = cmd.Wait()
	if out != nil {
		out.flush(stdoutFlushTimeout)
	}
	var exit *exec.ExitError
	switch {
	case err == nil || errors.Is(err, exec.ErrWaitDelay):
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	h.Log.Error("could not run the runner", "error", err)
	return 1
}

// listening tells the agent that a job could come.
func (h *Helper) listening(ctx context.Context) error {
	return h.retry(ctx, "report that the VM waits for its job", func() error {
		_, err := h.agent.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
		return err
	})
}

// runnerOutput passes on what the runner says and waits for the words that mean
// that GitHub has accepted it. Until then the runner tries without end.
// Forwarding to stdout happens asynchronously via a bounded buffer so a stalled
// console cannot block cmd.Run() from exiting and reporting /exited.
type runnerOutput struct {
	listening func() // nil once they came
	last      []byte // the end of what it said
	sink      io.Writer

	mu      sync.Mutex
	buf     []byte
	notify  chan struct{}
	done    chan struct{}
	closed  bool
	started bool
}

func (o *runnerOutput) Write(b []byte) (int, error) {
	o.mu.Lock()
	o.last = append(o.last, b...)
	var notifyListening func()
	if o.listening != nil && bytes.Contains(o.last, []byte("Listening for Jobs")) {
		notifyListening = o.listening
		o.listening = nil
	}
	if len(o.last) > 1000 {
		trimmed := make([]byte, 1000)
		copy(trimmed, o.last[len(o.last)-1000:])
		o.last = trimmed
	}
	if len(b) > 0 && !o.closed {
		if !o.started {
			o.started = true
			o.notify = make(chan struct{}, 1)
			o.done = make(chan struct{})
			sink := o.sink
			if sink == nil {
				sink = os.Stdout
			}
			go o.drain(sink, o.notify, o.done)
		}
		if len(o.buf) < maxRunnerOutBuf {
			n := min(len(b), maxRunnerOutBuf-len(o.buf))
			o.buf = append(o.buf, b[:n]...)
			select {
			case o.notify <- struct{}{}:
			default:
			}
		}
	}
	o.mu.Unlock()
	if notifyListening != nil {
		notifyListening()
	}
	return len(b), nil // the runner must not get stuck when nobody takes our output
}

func (o *runnerOutput) drain(sink io.Writer, notify <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		o.mu.Lock()
		if len(o.buf) == 0 {
			if o.closed {
				o.mu.Unlock()
				return
			}
			o.mu.Unlock()
			<-notify
			continue
		}
		chunk := make([]byte, len(o.buf))
		copy(chunk, o.buf)
		o.buf = o.buf[:0]
		o.mu.Unlock()
		_, _ = sink.Write(chunk)
	}
}

func (o *runnerOutput) flush(timeout time.Duration) {
	o.mu.Lock()
	if !o.started {
		o.closed = true
		o.mu.Unlock()
		return
	}
	o.closed = true
	notify := o.notify
	done := o.done
	o.mu.Unlock()
	select {
	case notify <- struct{}{}:
	default:
	}
	if timeout <= 0 {
		return
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

func (o *runnerOutput) tail() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.last)
}
