package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Aero123421/runherd/internal/api"
)

func TestApplyJobEventAllowlistAndPayloads(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "event.json")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name      string
		event     string
		repo      string
		repoID    string
		ref       string
		eventPath func(t *testing.T) string
		wantHead  string
		wantFork  bool
	}{
		// Legitimate base-only events remain allowed even without event JSON.
		{
			name:      "schedule missing event file allowed",
			event:     "schedule",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return "" },
			wantHead:  "",
			wantFork:  false,
		},
		{
			name:  "release valid allowed",
			event: "release",
			repo:  "MyOrg/Repo",
			ref:   "refs/tags/v1.0.0",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"myorg/repo","default_branch":"main"}}`)
			},
			wantHead: "",
			wantFork: false,
		},
		{
			name:      "repository_dispatch allowed",
			event:     "repository_dispatch",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"full_name":"MyOrg/Repo"}}`) },
			wantHead:  "",
			wantFork:  false,
		},
		// Unknown/unlisted events fail closed unless payload proves base repo.
		{
			name:      "unknown event missing file fails closed",
			event:     "future_github_event",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return "" },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "unknown event empty object fails closed",
			event:     "future_github_event",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"full_name":"MyOrg/Repo"}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "merge_group without head proof fails closed",
			event:     "merge_group",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/gh-readonly-queue/main/pr-1",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"full_name":"MyOrg/Repo"}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		// issue_comment distinguishes plain issue vs PR comment.
		{
			name:  "issue_comment on plain issue allowed",
			event: "issue_comment",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"MyOrg/Repo"},"issue":{"number":12}}`)
			},
			wantHead: "",
			wantFork: false,
		},
		{
			name:  "issue_comment on PR without head repo fails closed",
			event: "issue_comment",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"MyOrg/Repo"},"issue":{"number":12,"pull_request":{"url":"https://api.github.com/repos/MyOrg/Repo/pulls/12"}}}`)
			},
			wantHead: "unknown",
			wantFork: true,
		},
		{
			name:      "issue_comment missing issue object fails closed",
			event:     "issue_comment",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"full_name":"MyOrg/Repo"}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "issue_comment invalid json fails closed",
			event:     "issue_comment",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{broken`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:  "issue_comment on PR with base pull_request head allowed",
			event: "issue_comment",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"MyOrg/Repo"},"issue":{"number":12,"pull_request":{}},"pull_request":{"head":{"repo":{"full_name":"myorg/repo"}}}}`)
			},
			wantHead: "myorg/repo",
			wantFork: false,
		},
		// workflow_run.pull_requests[] checks every entry.
		{
			name:  "workflow_run pull_requests fork detected despite base head_repository",
			event: "workflow_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"MyOrg/Repo"},"workflow_run":{"head_repository":{"full_name":"MyOrg/Repo"},"pull_requests":[{"head":{"repo":{"full_name":"MyOrg/Repo"}}},{"head":{"repo":{"full_name":"attacker/fork"}}}]}}`)
			},
			wantHead: "attacker/fork",
			wantFork: true,
		},
		{
			name:  "workflow_run pull_requests null entry fails closed",
			event: "workflow_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"workflow_run":{"head_repository":{"full_name":"MyOrg/Repo"},"pull_requests":[null]}}`)
			},
			wantHead: "unknown",
			wantFork: true,
		},
		{
			name:   "workflow_run pull_requests matching repo id allowed",
			event:  "workflow_run",
			repo:   "MyOrg/Repo",
			repoID: "42",
			ref:    "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"id":42,"full_name":"MyOrg/Repo"},"workflow_run":{"head_repository":{"id":42,"full_name":"MyOrg/Repo"},"pull_requests":[{"head":{"repo":{"id":42}}}]}}`)
			},
			wantHead: "MyOrg/Repo",
			wantFork: false,
		},
		{
			name:   "workflow_run pull_requests mismatched repo id fails closed",
			event:  "workflow_run",
			repo:   "MyOrg/Repo",
			repoID: "42",
			ref:    "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"id":42,"full_name":"MyOrg/Repo"},"workflow_run":{"head_repository":{"id":42,"full_name":"MyOrg/Repo"},"pull_requests":[{"head":{"repo":{"id":99}}}]}}`)
			},
			wantHead: "unknown",
			wantFork: true,
		},
		{
			name:   "pull_request matching name but mismatched id fails closed",
			event:  "pull_request",
			repo:   "MyOrg/Repo",
			repoID: "42",
			ref:    "refs/pull/1/merge",
			eventPath: func(t *testing.T) string {
				return write(t, `{"pull_request":{"head":{"repo":{"id":99,"full_name":"MyOrg/Repo"}}}}`)
			},
			wantHead: "unknown",
			wantFork: true,
		},
		// repository.full_name and repository.id consistency.
		{
			name:      "push with mismatched repository.full_name fails closed",
			event:     "push",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"full_name":"other/repo"}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "push with mismatched repository.id fails closed",
			event:     "push",
			repo:      "MyOrg/Repo",
			repoID:    "42",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"id":99,"full_name":"MyOrg/Repo"}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		// check_run / check_suite with pull_requests[].
		{
			name:      "check_run empty pull_requests fails closed",
			event:     "check_run",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"check_run":{"pull_requests":[]}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:  "check_run nested check_suite fork pull_request detected",
			event: "check_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"MyOrg/Repo"},"check_run":{"pull_requests":[],"check_suite":{"pull_requests":[{"head":{"repo":{"full_name":"fork/repo"}}}]}}}`)
			},
			wantHead: "fork/repo",
			wantFork: true,
		},
		{
			name:  "check_run nested check_suite base pull_request allowed",
			event: "check_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"full_name":"MyOrg/Repo"},"check_run":{"check_suite":{"pull_requests":[{"head":{"repo":{"full_name":"myorg/repo"}}}]}}}`)
			},
			wantHead: "myorg/repo",
			wantFork: false,
		},
		{
			name:  "check_suite fork pull_request detected",
			event: "check_suite",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"check_suite":{"pull_requests":[{"head":{"repo":{"full_name":"fork/repo"}}}]}}`)
			},
			wantHead: "fork/repo",
			wantFork: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := api.JobReport{Repository: tc.repo, RepositoryID: tc.repoID, Event: tc.event, Ref: tc.ref}
			applyJobEvent(&r, tc.eventPath(t))
			if r.HeadRepository != tc.wantHead || r.Fork() != tc.wantFork {
				t.Errorf("got head=%q fork=%v; want head=%q fork=%v", r.HeadRepository, r.Fork(), tc.wantHead, tc.wantFork)
			}
		})
	}
}

func TestWriteHooksAvoidsRunnerExternalsAndQuotesPaths(t *testing.T) {
	dir := t.TempDir()
	runnerDir := filepath.Join(dir, "runner")
	stateDir := filepath.Join(dir, "state'dir")
	externals := filepath.Join(runnerDir, "externals")
	if err := os.MkdirAll(filepath.Join(externals, "node24", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nodePath := filepath.Join(externals, "node24", "bin", exe("node"))
	if err := os.WriteFile(nodePath, []byte("node"), 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := &Helper{
		Boot:      api.Bootstrap{Version: 1, Instance: "i", AgentURL: "http://127.0.0.1:1", Token: "tok"},
		RunnerDir: runnerDir,
		StateDir:  stateDir,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		program:   self,
	}
	f := &forwarder{forwarding: forwarding{URL: "http://127.0.0.1:1", Key: "k"}}
	// Prepare must NOT point h.program at runner/externals.
	h.prepare(t.Context(), f)
	if h.program != self {
		t.Fatalf("prepare overwrote h.program to %q, want %q", h.program, self)
	}
	if pathWithin(h.program, externals) {
		t.Fatalf("hook program %q must not be under externals %q", h.program, externals)
	}
	hooks, err := h.writeHooks()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(hooks.started)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), externals) {
		t.Fatalf("started hook references runner/externals: %s", body)
	}
	if runtime.GOOS == "windows" {
		if !strings.Contains(string(body), "state''dir") {
			t.Fatalf("started hook did not escape single quote for PowerShell: %s", body)
		}
	} else {
		if !strings.Contains(string(body), `state'\''dir`) {
			t.Fatalf("started hook did not escape single quote for sh: %s", body)
		}
	}
}

func TestHookProgramCopiesWhenSeparateUserCannotTraverse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("separate job user is Linux-only")
	}
	dir := t.TempDir()
	privDir := filepath.Join(dir, "priv")
	stateDir := filepath.Join(dir, "state")
	runnerDir := filepath.Join(dir, "runner")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runnerDir, "externals"), 0o755); err != nil {
		t.Fatal(err)
	}
	privBin := filepath.Join(privDir, exe("runherd-guest"))
	if err := os.WriteFile(privBin, []byte("fake-bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	h := &Helper{
		RunnerDir: runnerDir,
		StateDir:  stateDir,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		program:   privBin,
		account:   &account{},
	}
	got, err := h.hookProgram()
	if err != nil {
		t.Fatalf("hookProgram() error: %v", err)
	}
	want := filepath.Join(stateDir, "bin", exe("runherd-guest"))
	if got != want {
		t.Fatalf("hookProgram() = %q, want %q", got, want)
	}
	if pathWithin(got, filepath.Join(runnerDir, "externals")) {
		t.Fatalf("hookProgram() returned path inside externals: %q", got)
	}
	info, err := os.Stat(got)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("copied hook binary mode = %o, want 0755", info.Mode().Perm())
	}

	// Reject a symlinked StateDir/bin directory and tolerate nil Log.
	symState := filepath.Join(dir, "symstate")
	targetDir := filepath.Join(dir, "target")
	if err := os.MkdirAll(symState, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetDir, filepath.Join(symState, "bin")); err != nil {
		t.Fatal(err)
	}
	hSym := &Helper{
		RunnerDir: runnerDir,
		StateDir:  symState,
		program:   privBin,
		account:   &account{},
	}
	if got, err := hSym.hookProgram(); err != nil || got != privBin {
		t.Fatalf("hookProgram() with symlinked bin = %q, %v; want %q, nil", got, err, privBin)
	}
	if _, err := os.Stat(filepath.Join(targetDir, exe("runherd-guest"))); err == nil {
		t.Fatal("hookProgram() followed symlinked StateDir/bin")
	}

	// Never return a path inside runner/externals even if account==nil or copy fails.
	extBin := filepath.Join(runnerDir, "externals", exe("runherd-guest"))
	if err := os.WriteFile(extBin, []byte("fake-ext-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	hExtNoState := &Helper{
		RunnerDir: runnerDir,
		program:   extBin,
	}
	if got, err := hExtNoState.hookProgram(); err == nil {
		t.Fatalf("hookProgram() inside externals with no state dir = %q, nil; want error", got)
	}
	hExtFail := &Helper{
		RunnerDir: runnerDir,
		StateDir:  symState,
		program:   extBin,
	}
	if got, err := hExtFail.hookProgram(); err == nil {
		t.Fatalf("hookProgram() inside externals with failed copy = %q, nil; want error", got)
	}
	extLink := filepath.Join(dir, "link-to-ext")
	if err := os.Symlink(extBin, extLink); err != nil {
		t.Fatal(err)
	}
	hExtLink := &Helper{
		RunnerDir: runnerDir,
		StateDir:  symState,
		program:   extLink,
	}
	if got, err := hExtLink.hookProgram(); err == nil {
		t.Fatalf("hookProgram() symlinked into externals with failed copy = %q, nil; want error", got)
	}
	hExtCopy := &Helper{
		RunnerDir: runnerDir,
		StateDir:  stateDir,
		program:   extBin,
	}
	if got, err := hExtCopy.hookProgram(); err != nil || got != want {
		t.Fatalf("hookProgram() copying out of externals = %q, %v; want %q, nil", got, err, want)
	}

	// Do not copy when program is already world-executable outside externals.
	pubDir := filepath.Join(dir, "pub")
	if err := os.MkdirAll(pubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pubBin := filepath.Join(pubDir, exe("runherd-guest"))
	if err := os.WriteFile(pubBin, []byte("fake-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	pubState := filepath.Join(dir, "pubstate")
	hPub := &Helper{
		RunnerDir: runnerDir,
		StateDir:  pubState,
		program:   pubBin,
		account:   &account{},
	}
	if worldExecutable(pubBin) {
		if got, err := hPub.hookProgram(); err != nil || got != pubBin {
			t.Fatalf("hookProgram() for world-exec = %q, %v; want %q, nil", got, err, pubBin)
		}
		if _, err := os.Stat(filepath.Join(pubState, "bin", exe("runherd-guest"))); err == nil {
			t.Fatal("hookProgram() unnecessarily copied world-executable binary")
		}
	}
}

type blockingWriter struct {
	block   chan struct{}
	entered chan struct{}
	once    atomic.Bool
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	if w.once.CompareAndSwap(false, true) {
		close(w.entered)
	}
	<-w.block
	return len(p), nil
}

func TestRunnerOutputNonBlockingWhenSinkStalls(t *testing.T) {
	bw := &blockingWriter{block: make(chan struct{}), entered: make(chan struct{})}
	defer close(bw.block)

	o := &runnerOutput{sink: bw}
	if _, err := o.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bw.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("background writer never started")
	}

	// Write well beyond maxRunnerOutBuf while sink is completely stalled; Write must not block.
	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := bytes.Repeat([]byte("a"), 64<<10)
		for range 8 {
			if _, err := o.Write(chunk); err != nil {
				t.Errorf("Write error: %v", err)
			}
		}
		_, _ = o.Write([]byte("final-words"))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runnerOutput.Write blocked while sink stalled")
	}
	if !strings.HasSuffix(o.tail(), "final-words") {
		t.Fatalf("tail missing final output: %q", o.tail())
	}

	// flush must return promptly once its timeout elapses.
	start := time.Now()
	o.flush(100 * time.Millisecond)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("flush blocked too long: %v", time.Since(start))
	}
}

func TestRefuseForStateNotifiesAgentWhenStopFails(t *testing.T) {
	var calls atomic.Int32
	exited := make(chan api.RunnerExitedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/guest/v1/exited" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var exit api.RunnerExitedRequest
		if err := json.NewDecoder(r.Body).Decode(&exit); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case exited <- exit:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "bootstrap.json")
	b, _ := json.Marshal(api.Bootstrap{Version: 1, Instance: "i", AgentURL: srv.URL, Token: "tok"})
	if err := os.WriteFile(statePath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var logBuf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- refuseWith(ctx, &logBuf, statePath, errors.New("agent timeout"), func(context.Context) error {
			return errors.New("no runner")
		})
	}()

	select {
	case gotExit := <-exited:
		if gotExit.ExitCode != 1 || !strings.Contains(gotExit.Output, "agent timeout") {
			t.Fatalf("unexpected exited payload: %+v", gotExit)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected retry on /guest/v1/exited, got %d calls", calls.Load())
	}
	// Still stays alive after reporting until ctx is canceled so always() steps do not run.
	select {
	case err := <-done:
		t.Fatalf("refuseWith exited early before ctx cancel: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refuseWith did not return after ctx cancel")
	}
}

func TestRefuseForStateWaitsWhenBootstrapUnreadable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var logBuf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- refuseWith(ctx, &logBuf, filepath.Join(t.TempDir(), "missing.json"), errors.New("boom"), func(context.Context) error {
			return errors.New("no runner")
		})
	}()
	// Even when stop fails and bootstrap cannot be read, refuseWith must stay
	// alive until ctx ends so the runner never executes always() steps.
	select {
	case err := <-done:
		t.Fatalf("refuseWith exited early on unreadable bootstrap before ctx cancel: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected non-nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refuseWith did not return after ctx cancel")
	}
}

func TestRefuseForStateEscalatesWhenRunnerHangsAfterStop(t *testing.T) {
	var exitedCalls atomic.Int32
	exited := make(chan api.RunnerExitedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/guest/v1/exited" {
			http.NotFound(w, r)
			return
		}
		exitedCalls.Add(1)
		var exit api.RunnerExitedRequest
		if err := json.NewDecoder(r.Body).Decode(&exit); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case exited <- exit:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "bootstrap.json")
	b, _ := json.Marshal(api.Bootstrap{Version: 1, Instance: "i", AgentURL: srv.URL, Token: "tok"})
	if err := os.WriteFile(statePath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	// Healthy path: stop succeeds and runner cancels ctx within the grace period.
	// No escalation to /guest/v1/exited should happen.
	t.Run("healthy stop does not escalate", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var logBuf bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- refuseWithGrace(ctx, &logBuf, statePath, errors.New("fork refused"), func(context.Context) error {
				go func() {
					time.Sleep(10 * time.Millisecond)
					cancel()
				}()
				return nil
			}, 250*time.Millisecond)
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected non-nil error")
			}
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("refuseWithGrace did not exit after runner canceled ctx")
		}
		if got := exitedCalls.Load(); got != 0 {
			t.Fatalf("healthy stop escalated to /guest/v1/exited %d times", got)
		}
		if strings.Contains(logBuf.String(), "did not stop within") {
			t.Fatalf("unexpected escalation log line: %q", logBuf.String())
		}
	})

	// Hung path: stop succeeds, runner ignores signal past grace period -> escalate
	// to /guest/v1/exited while still blocking until ctx ends.
	t.Run("hung runner escalates after grace", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var logBuf bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- refuseWithGrace(ctx, &logBuf, statePath, errors.New("agent timeout"), func(context.Context) error {
				return nil
			}, 60*time.Millisecond)
		}()
		select {
		case gotExit := <-exited:
			if gotExit.ExitCode != 1 || !strings.Contains(gotExit.Output, "agent timeout") || !strings.Contains(gotExit.Output, "did not stop within") {
				t.Fatalf("unexpected exited payload: %+v", gotExit)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("hung runner did not escalate to /guest/v1/exited")
		}
		select {
		case err := <-done:
			t.Fatalf("refuseWithGrace exited early before ctx cancel: %v", err)
		case <-time.After(80 * time.Millisecond):
		}
		if !strings.Contains(logBuf.String(), "did not stop within") {
			t.Fatalf("missing escalation log line: %q", logBuf.String())
		}
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected non-nil error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("refuseWithGrace did not return after ctx cancel")
		}
	})

	t.Run("long refusal message stays valid bounded UTF-8", func(t *testing.T) {
		msg := truncateRefusalMessage(strings.Repeat("あ", 500))
		if len(msg) > 1000 {
			t.Fatalf("len=%d, want <= 1000", len(msg))
		}
		if !utf8.ValidString(msg) {
			t.Fatal("truncated message is not valid UTF-8")
		}
	})
}

func TestSSHProbeAddressesAndWaitForSSHAddrs(t *testing.T) {
	h := &Helper{
		Boot: api.Bootstrap{
			AgentURL: "http://10.213.0.1:7470",
			Network:  &api.GuestNetwork{Address: "10.213.7.9/24"},
		},
	}
	if got := h.sshProbeAddresses(); len(got) != 1 || got[0] != "10.213.7.9:22" {
		t.Fatalf("static network probe = %v, want [10.213.7.9:22]", got)
	}

	h6 := &Helper{
		Boot: api.Bootstrap{
			AgentURL: "http://[fd00::1]:7470",
			Network:  &api.GuestNetwork{Address: "fd00::9/64"},
		},
	}
	if got := h6.sshProbeAddresses(); len(got) != 1 || got[0] != "[fd00::9]:22" {
		t.Fatalf("static ipv6 probe = %v, want [[fd00::9]:22]", got)
	}

	hLoop := &Helper{
		Boot: api.Bootstrap{AgentURL: "http://127.0.0.1:7470"},
	}
	gotLoop := hLoop.sshProbeAddresses()
	if len(gotLoop) != 2 || gotLoop[0] != "127.0.0.1:22" || gotLoop[1] != "[::1]:22" {
		t.Fatalf("loopback probe = %v, want [127.0.0.1:22 [::1]:22]", gotLoop)
	}

	// waitForSSHAddrs succeeds even when the first candidate is unreachable.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			_, _ = io.WriteString(c, "SSH-2.0-OpenSSH_9.8\r\n")
			_ = c.Close()
		}
	}()
	if err := waitForSSHAddrs(t.Context(), []string{"127.0.0.1:1", l.Addr().String()}); err != nil {
		t.Fatalf("waitForSSHAddrs failed: %v", err)
	}
}
