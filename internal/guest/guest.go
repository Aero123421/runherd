// Package guest is the helper inside every VM. It tells the agent that the VM is
// up, receives one assignment, runs it, and reports the end.
//
// Once a job runs, everything in the VM belongs to whoever wrote the job. The
// helper therefore keeps nothing that would be worth stealing.
package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"runherd/internal/api"
	"runherd/internal/httpjson"
	"runherd/internal/version"
)

// Helper runs in one VM.
type Helper struct {
	Boot      api.Bootstrap
	RunnerDir string // where GitHub's runner is unpacked
	StateDir  string // for files that hooks need
	Log       *slog.Logger

	agent *httpjson.Client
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
	h.agent = newClient(h.Boot)
	if err := h.saveState(); err != nil {
		return err
	}
	hello := api.HelloRequest{GuestVersion: version.Version, Platform: api.HostPlatform(), RunnerVersion: h.runnerVersion(ctx)}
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
	switch {
	case a.Assignment.GitHub != nil:
		code := h.runGitHub(ctx, a)
		return h.retry(ctx, "report the end", func() error {
			_, err := h.agent.Do(ctx, http.MethodPost, "/guest/v1/exited", api.RunnerExitedRequest{ExitCode: code}, nil)
			return err
		})
	}
	return errors.New("the assignment is of an unknown kind, this image is too old")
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

func (h *Helper) runnerVersion(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b, err := os.ReadFile(filepath.Join(h.RunnerDir, "runherd-version"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (h *Helper) statePath() string { return filepath.Join(h.StateDir, "bootstrap.json") }

// saveState leaves the agent's address for the hooks, which run as separate
// processes.
func (h *Helper) saveState() error {
	b, err := json.Marshal(h.Boot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.StateDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(h.statePath(), b, 0o600)
}

// runGitHub runs GitHub's runner for one job.
func (h *Helper) runGitHub(ctx context.Context, a api.GuestAssignment) int {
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
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(),
		"ACTIONS_RUNNER_INPUT_JITCONFIG="+a.Assignment.GitHub.JITConfig.Reveal(),
		"ACTIONS_RUNNER_HOOK_JOB_STARTED="+hooks.started,
		"ACTIONS_RUNNER_HOOK_JOB_COMPLETED="+hooks.completed,
	)
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	h.Log.Error("could not run the runner", "error", err)
	return 1
}
