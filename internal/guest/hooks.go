package guest

import (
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
	avgCPUFile   = "avg-cpu-milli"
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
	name, body, quote := "%s.sh", "#!/bin/sh\nexec '%s' hook %s --state '%s'\n", func(s string) string {
		return strings.ReplaceAll(s, "'", `'\''`)
	}
	if api.HostPlatform().OS == api.Windows {
		name, body, quote = "%s.ps1", "& '%s' hook %s --state '%s'\r\nexit $LASTEXITCODE\r\n", func(s string) string {
			return strings.ReplaceAll(s, "'", "''")
		}
	}
	program, err := h.hookProgram()
	if err != nil {
		return hookPaths{}, err
	}
	state := h.statePath()
	write := func(event string) (string, error) {
		path := filepath.Join(h.StateDir, fmt.Sprintf(name, event))
		return path, replaceFile(path, fmt.Appendf(nil, body, quote(program), event, quote(state)), 0o755)
	}
	var p hookPaths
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
		avgRaw, _ := os.ReadFile(filepath.Join(filepath.Dir(statePath), avgCPUFile))
		avgMilli, _ := strconv.Atoi(strings.TrimSpace(string(avgRaw))) // 0 means unknown/unsupported
		if avgMilli < 0 {
			avgMilli = 0
		}
		var resp api.JobCompletedResponse
		if _, err := agent.Do(ctx, http.MethodPost, "/guest/v1/job-completed", api.JobCompletedRequest{PeakMemoryMiB: mib, AvgCPUMilli: avgMilli}, &resp); err != nil {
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

const unknownRepository = "unknown"

// baseOnlyEvents lists GitHub Actions events that execute workflow code from
// the base repository and do not reference a pull request or fork head. All
// other events fail closed unless their payload proves the head repository
// matches the base repository.
var baseOnlyEvents = map[string]bool{
	"branch_protection_rule": true,
	"create":                 true,
	"delete":                 true,
	"deployment":             true,
	"deployment_status":      true,
	"discussion":             true,
	"discussion_comment":     true,
	"fork":                   true,
	"gollum":                 true,
	"issues":                 true,
	"label":                  true,
	"member":                 true,
	"membership":             true,
	"milestone":              true,
	"page_build":             true,
	"project":                true,
	"project_card":           true,
	"project_column":         true,
	"public":                 true,
	"push":                   true,
	"registry_package":       true,
	"release":                true,
	"repository_dispatch":    true,
	"schedule":               true,
	"watch":                  true,
	"workflow_dispatch":      true,
}

func isBaseOnlyEvent(event, ref string) bool {
	if strings.HasPrefix(ref, "refs/pull/") {
		return false
	}
	return baseOnlyEvents[strings.ToLower(strings.TrimSpace(event))]
}

type eventRepo struct {
	ID       *int64 `json:"id"`
	FullName string `json:"full_name"`
}

type eventPullRef struct {
	Head *struct {
		Repo *eventRepo `json:"repo"`
	} `json:"head"`
}

func repoIdentity(repo *eventRepo, r *api.JobReport) string {
	if repo == nil {
		return unknownRepository
	}
	baseName := strings.TrimSpace(r.Repository)
	baseID := strings.TrimSpace(r.RepositoryID)
	full := strings.TrimSpace(repo.FullName)
	var idMatch bool
	if repo.ID != nil {
		if *repo.ID <= 0 {
			return unknownRepository
		}
		if baseID != "" {
			if strconv.FormatInt(*repo.ID, 10) != baseID {
				return unknownRepository
			}
			idMatch = true
		} else if full == "" {
			return unknownRepository
		}
	}
	if full != "" {
		return full
	}
	if idMatch && baseName != "" {
		return baseName
	}
	return unknownRepository
}

func appendPullRefHeads(heads []string, prs []*eventPullRef, r *api.JobReport) []string {
	for _, pr := range prs {
		if pr == nil || pr.Head == nil {
			heads = append(heads, unknownRepository)
			continue
		}
		heads = append(heads, repoIdentity(pr.Head.Repo, r))
	}
	return heads
}

// jobReport reads what the runner tells hooks about the job.
func jobReport() api.JobReport {
	r := api.JobReport{
		Repository: os.Getenv("GITHUB_REPOSITORY"), RepositoryID: os.Getenv("GITHUB_REPOSITORY_ID"),
		Event: os.Getenv("GITHUB_EVENT_NAME"), Ref: os.Getenv("GITHUB_REF"), RunID: os.Getenv("GITHUB_RUN_ID"),
		RunAttempt: os.Getenv("GITHUB_RUN_ATTEMPT"), Job: os.Getenv("GITHUB_JOB"), Workflow: os.Getenv("GITHUB_WORKFLOW"),
		StartedAt: time.Now().UTC(),
	}
	applyJobEvent(&r, os.Getenv("GITHUB_EVENT_PATH"))
	return r
}

// maxEventBytes bounds how much of GITHUB_EVENT_PATH is read. GitHub webhook
// payloads are capped at 25 MiB; allow a small margin above that.
const maxEventBytes = 32 << 20

func readBoundedFile(path string, limit int64) ([]byte, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return data, nil
}

func applyJobEvent(r *api.JobReport, eventPath string) {
	applyJobEventLimit(r, eventPath, maxEventBytes)
}

func applyJobEventLimit(r *api.JobReport, eventPath string, limit int64) {
	var event struct {
		Repository struct {
			ID            *int64 `json:"id"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
		Issue *struct {
			PullRequest *json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		PullRequest  *eventPullRef   `json:"pull_request"`
		PullRequests []*eventPullRef `json:"pull_requests"`
		WorkflowRun  *struct {
			HeadRepository *eventRepo      `json:"head_repository"`
			PullRequests   []*eventPullRef `json:"pull_requests"`
		} `json:"workflow_run"`
		CheckRun *struct {
			PullRequests []*eventPullRef `json:"pull_requests"`
			CheckSuite   *struct {
				PullRequests []*eventPullRef `json:"pull_requests"`
			} `json:"check_suite"`
		} `json:"check_run"`
		CheckSuite *struct {
			PullRequests []*eventPullRef `json:"pull_requests"`
		} `json:"check_suite"`
	}
	name := strings.ToLower(strings.TrimSpace(r.Event))
	baseOnly := isBaseOnlyEvent(name, r.Ref)
	data, err := readBoundedFile(eventPath, limit)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(data)), "{") || json.Unmarshal(data, &event) != nil {
		if !baseOnly {
			r.HeadRepository = unknownRepository
		}
		return
	}
	r.DefaultBranch = event.Repository.DefaultBranch
	baseName := strings.TrimSpace(r.Repository)
	baseID := strings.TrimSpace(r.RepositoryID)
	if evRepo := strings.TrimSpace(event.Repository.FullName); evRepo != "" {
		if baseName == "" || !strings.EqualFold(evRepo, baseName) {
			r.HeadRepository = unknownRepository
			return
		}
	}
	if event.Repository.ID != nil {
		if *event.Repository.ID <= 0 || (baseID != "" && strconv.FormatInt(*event.Repository.ID, 10) != baseID) {
			r.HeadRepository = unknownRepository
			return
		}
	}
	var heads []string
	if event.PullRequest != nil {
		var repo *eventRepo
		if event.PullRequest.Head != nil {
			repo = event.PullRequest.Head.Repo
		}
		// There is no repository when somebody has deleted their fork since.
		heads = append(heads, repoIdentity(repo, r))
	}
	heads = appendPullRefHeads(heads, event.PullRequests, r)
	if event.WorkflowRun != nil {
		heads = append(heads, repoIdentity(event.WorkflowRun.HeadRepository, r))
		heads = appendPullRefHeads(heads, event.WorkflowRun.PullRequests, r)
	}
	if event.CheckRun != nil {
		heads = appendPullRefHeads(heads, event.CheckRun.PullRequests, r)
		if event.CheckRun.CheckSuite != nil {
			heads = appendPullRefHeads(heads, event.CheckRun.CheckSuite.PullRequests, r)
		}
	}
	if event.CheckSuite != nil {
		heads = appendPullRefHeads(heads, event.CheckSuite.PullRequests, r)
	}
	if (strings.HasPrefix(name, "pull_request") || strings.HasPrefix(r.Ref, "refs/pull/")) && event.PullRequest == nil {
		r.HeadRepository = unknownRepository
		return
	}
	if name == "workflow_run" && event.WorkflowRun == nil {
		r.HeadRepository = unknownRepository
		return
	}
	if name == "issue_comment" {
		if event.Issue == nil {
			r.HeadRepository = unknownRepository
			return
		}
		if event.Issue.PullRequest != nil && len(heads) == 0 {
			r.HeadRepository = unknownRepository
			return
		}
	}
	if len(heads) == 0 {
		if !baseOnly && name != "issue_comment" {
			r.HeadRepository = unknownRepository
		}
		return
	}
	r.HeadRepository = heads[0]
	for _, h := range heads[1:] {
		if strings.EqualFold(h, unknownRepository) || !strings.EqualFold(h, baseName) {
			r.HeadRepository = h
			break
		}
	}
}
