package guest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// Files next to the state file, by which the helper talks to its hooks.
const (
	peakFile     = "peak-memory-mib"
	problemsFile = "problems"
	lostFile     = "cache-lost"
)

type hookPaths struct{ started, completed string }

// writeHooks writes the scripts GitHub's runner calls around the job. The runner
// only accepts scripts, so they just call this program.
func (h *Helper) writeHooks() (hookPaths, error) {
	h.mu.Lock()
	problems := strings.Join(h.problems, "\n")
	h.mu.Unlock()
	if err := replaceFile(filepath.Join(h.StateDir, problemsFile), []byte(problems), 0o644); err != nil {
		return hookPaths{}, err
	}
	name, body := "%s.sh", "#!/bin/sh\nexec '%s' hook %s --state '%s'\n"
	if api.HostPlatform().OS == api.Windows {
		name, body = "%s.ps1", "& '%s' hook %s --state '%s'\r\nexit $LASTEXITCODE\r\n"
	}
	write := func(event string) (string, error) {
		path := filepath.Join(h.StateDir, fmt.Sprintf(name, event))
		return path, replaceFile(path, fmt.Appendf(nil, body, h.program, event, h.statePath()), 0o755)
	}
	var p hookPaths
	var err error
	p.started, err = write("started")
	if err == nil {
		p.completed, err = write("completed")
	}
	return p, err
}

// Hook is the other end of the scripts. An error fails the job; see also Refuse.
func Hook(ctx context.Context, event, statePath string, out io.Writer) error {
	b, err := ReadBootstrap(statePath)
	if err != nil {
		return err
	}
	agent := newClient(b)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch event {
	case "started":
		if problems, _ := os.ReadFile(filepath.Join(filepath.Dir(statePath), problemsFile)); len(problems) > 0 {
			fmt.Fprintln(out, string(problems))
		}
		// The agent may be in the middle of an update, which takes a few seconds.
		var resp api.JobStartedResponse
		for report := jobReport(); ; {
			_, err := agent.Do(ctx, http.MethodPost, "/guest/v1/job-started", report, &resp)
			if err == nil {
				break
			}
			select {
			case <-time.After(500 * time.Millisecond):
			case <-ctx.Done():
			}
			if httpjson.Decided(err) || ctx.Err() != nil {
				return fmt.Errorf("Runherd could not check whether this job may run: %w", err)
			}
		}
		for _, l := range resp.Lines {
			fmt.Fprintln(out, l)
		}
		if !resp.Allow {
			return errors.New(resp.Message)
		}
	case "completed":
		if _, err := os.Stat(filepath.Join(filepath.Dir(statePath), lostFile)); err == nil {
			fmt.Fprintln(out, "Runherd: a build could not save all of its cache, because this machine's cache was not available.")
		}
		peak, _ := os.ReadFile(filepath.Join(filepath.Dir(statePath), peakFile))
		mib, _ := strconv.ParseInt(string(peak), 10, 64) // 0 means unknown
		var resp api.JobCompletedResponse
		if _, err := agent.Do(ctx, http.MethodPost, "/guest/v1/job-completed", api.JobCompletedRequest{PeakMemoryMiB: mib}, &resp); err != nil {
			return nil // nothing here is worth failing a finished job
		}
		for _, l := range resp.Lines {
			fmt.Fprintln(out, l)
		}
	default:
		return fmt.Errorf("unknown hook %q", event)
	}
	return nil
}

// jobReport reads what the runner tells hooks about the job.
func jobReport() api.JobReport {
	r := api.JobReport{
		Repository: os.Getenv("GITHUB_REPOSITORY"), RepositoryID: os.Getenv("GITHUB_REPOSITORY_ID"),
		Event: os.Getenv("GITHUB_EVENT_NAME"), Ref: os.Getenv("GITHUB_REF"), RunID: os.Getenv("GITHUB_RUN_ID"),
		RunAttempt: os.Getenv("GITHUB_RUN_ATTEMPT"), Job: os.Getenv("GITHUB_JOB"), Workflow: os.Getenv("GITHUB_WORKFLOW"),
		StartedAt: time.Now().UTC(),
	}
	var event struct {
		Repository struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
		PullRequest *struct {
			Head struct {
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		} `json:"pull_request"`
	}
	if data, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH")); err == nil && json.Unmarshal(data, &event) == nil {
		r.DefaultBranch = event.Repository.DefaultBranch
		if event.PullRequest != nil {
			// There is no repository when somebody has deleted their fork since.
			r.HeadRepository = cmp.Or(event.PullRequest.Head.Repo.FullName, "unknown")
		}
	}
	return r
}
