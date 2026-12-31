// Package guest is the helper inside every VM. It tells the agent that the VM is
// up, receives one assignment, runs it, and reports the end.
//
// Once a job runs, everything in the VM belongs to whoever wrote the job. The
// helper therefore keeps nothing that would be worth stealing.
package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if a.Proxy != nil {
		if err := h.useProxy(ctx, *a.Proxy); err != nil {
			h.problem("set the proxy", err)
		}
	}
	switch {
	case a.Assignment.GitHub != nil:
		go h.watchMemory(ctx)
		out := &runnerOutput{listening: func() { go h.listening(ctx) }}
		code := h.runGitHub(ctx, a.Assignment.GitHub.JITConfig, out)
		return h.retry(ctx, "report the end", func() error {
			_, err := h.agent.Do(ctx, http.MethodPost, "/guest/v1/exited", api.RunnerExitedRequest{ExitCode: code, PeakMemoryMiB: h.peak.Load(), Output: string(out.last)}, nil)
			return err
		})
	case a.Assignment.GitLab != nil:
		return h.runGitLab(ctx, a.Assignment.GitLab)
	}
	return errors.New("the assignment is of an unknown kind, this image is too old")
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
			program, err := h.installLauncher(f.forwarding)
			if err == nil && program != "" {
				h.program = program
			}
			return err
		})
	}
	steps.Wait()
}

// useProxy tells jobs how to reach the internet. The helper itself does not need it.
func (h *Helper) useProxy(ctx context.Context, p api.Proxy) error {
	env := p.Environment()
	if h.account != nil {
		return h.account.setEnvironment(ctx, env)
	}
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		if err := os.Setenv(name, value); err != nil { // the runner inherits it
			return err
		}
	}
	return nil
}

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
		h.Log.Warn("trying again", "what", what, "error", err)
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
	cmd.Env = append(cmd.Env,
		"ACTIONS_RUNNER_INPUT_JITCONFIG="+config.Reveal(),
		"ACTIONS_RUNNER_HOOK_JOB_STARTED="+hooks.started,
		"ACTIONS_RUNNER_HOOK_JOB_COMPLETED="+hooks.completed,
	)
	err = cmd.Run()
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
type runnerOutput struct {
	listening func() // nil once they came
	last      []byte // the end of what it said
}

func (o *runnerOutput) Write(b []byte) (int, error) {
	o.last = append(o.last, b...)
	if o.listening != nil && bytes.Contains(o.last, []byte("Listening for Jobs")) {
		o.listening()
		o.listening = nil
	}
	o.last = o.last[max(0, len(o.last)-1000):]
	_, _ = os.Stdout.Write(b)
	return len(b), nil // the runner must not get stuck when nobody takes our output
}
