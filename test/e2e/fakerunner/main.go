// Command fakerunner stands in for GitHub's runner in tests. It takes one job
// from the fake GitHub, calls the hooks the way the real one does, and runs the
// job's script. With arguments it stands in for the node of that runner instead,
// see cache.go.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"time"

	"crypto/tls"

	"github.com/Aero123421/runherd/internal/github/githubtest"
)

func main() {
	if len(os.Args) > 1 {
		node(os.Args[1], os.Args[2], os.Args[3:]...)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fakerunner:", err)
		os.Exit(1)
	}
}

func run() error {
	var conf struct {
		URL    string
		Runner int
		Secret string
	}
	b, err := base64.StdEncoding.DecodeString(os.Getenv("ACTIONS_RUNNER_INPUT_JITCONFIG"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &conf); err != nil {
		return err
	}
	os.Unsetenv("ACTIONS_RUNNER_INPUT_JITCONFIG")
	client := &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // only ever talks to the test
	call := func(path string, in, out any) (int, error) {
		body, _ := json.Marshal(in)
		req, err := http.NewRequest(http.MethodPost, conf.URL+path, bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("X-Runner", strconv.Itoa(conf.Runner))
		req.Header.Set("X-Secret", conf.Secret)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK && out != nil {
			return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}

	var job githubtest.JobMessage
	for listening := false; ; {
		status, err := call("/runner/job", nil, &job)
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if status == http.StatusUnauthorized {
			return fmt.Errorf("the runner registration has been deleted")
		}
		if !listening {
			fmt.Println("Listening for Jobs")
			listening = true
		}
		if status == http.StatusOK {
			break
		}
	}

	work, err := os.MkdirTemp("", "fakerunner")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	event := map[string]any{"repository": map[string]any{"default_branch": "main"}}
	if job.Head != "" {
		event["pull_request"] = map[string]any{"head": map[string]any{"repo": map[string]any{"full_name": job.Head}}}
	}
	eventPath := filepath.Join(work, "event.json")
	b, _ = json.Marshal(event)
	if err := os.WriteFile(eventPath, b, 0o600); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	env := append(os.Environ(),
		"GITHUB_ACTIONS=true", "GITHUB_REPOSITORY="+job.Repo, "GITHUB_REPOSITORY_ID="+strconv.Itoa(job.RepoID), "GITHUB_EVENT_NAME="+job.Event,
		"GITHUB_EVENT_PATH="+eventPath, "GITHUB_REF="+job.Ref, "GITHUB_RUN_ID="+job.RunID, "GITHUB_RUN_ATTEMPT=1",
		"GITHUB_JOB="+job.Name, "GITHUB_WORKFLOW="+job.Workflow, "GITHUB_WORKSPACE="+work,
		// The real one only tells actions.
		"ACTIONS_RUNTIME_TOKEN="+job.Token, "ACTIONS_RESULTS_URL="+conf.URL+"/", "ACTIONS_CACHE_URL="+conf.URL+"/",
		"NODE="+filepath.Join(filepath.Dir(self), "externals", "node24", "bin", "node"),
	)
	for k, v := range job.Env {
		env = append(env, k+"="+v)
	}
	// Like the real runner, this one ends the step at work when it gets Ctrl-C, and
	// then skips all others.
	running, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var log bytes.Buffer
	step := func(name string, args ...string) bool {
		if running.Err() != nil {
			return true
		}
		cmd := exec.CommandContext(running, name, args...)
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.Dir, cmd.Env = work, env
		cmd.Stdout, cmd.Stderr = &log, &log
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(&log, "##[error]%s: %v\n", name, err)
			return false
		}
		return true
	}
	// The real one has Bash read them, too. They may lie where nothing can be
	// executed.
	hook := func(event string) bool {
		path := os.Getenv("ACTIONS_RUNNER_HOOK_JOB_" + event)
		return path == "" || step("/bin/bash", "-e", path)
	}
	// A failed job-started hook is no more than a failed step for it.
	ok := hook("STARTED") && step("/bin/sh", "-ec", job.Script)
	ok = step("/bin/sh", "-ec", job.Always) && ok
	ok = hook("COMPLETED") && ok
	result := "succeeded"
	if !ok {
		result = "failed"
	}
	_, err = call("/runner/result", map[string]string{"Result": result, "Log": log.String()}, nil)
	return err
}
