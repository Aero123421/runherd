//go:build !windows

package guest

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestParsePSEtimeAndLine(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"00:05", 5},
		{"02:10", 130},
		{"01:02:03", 3723},
		{"2-03:04:05", 2*86400 + 3*3600 + 4*60 + 5},
	} {
		got, err := parsePSEtime(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parsePSEtime(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
	ppid, elapsed, comm, err := parsePSLine("  42   1-00:01:02 /opt/runner/Runner.Listener  ")
	if err != nil || ppid != 42 || elapsed != 86462 || comm != "/opt/runner/Runner.Listener" {
		t.Errorf("parsePSLine = (%d, %d, %q, %v)", ppid, elapsed, comm, err)
	}
	if _, _, _, err := parsePSLine("bad"); err == nil {
		t.Error("expected error for malformed ps line")
	}
}

func TestPSBinaryIsAbsolute(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p := psBinary()
	if !filepath.IsAbs(p) {
		t.Fatalf("psBinary() = %q, want absolute path", p)
	}
}

func TestRunGitHubCancelsProcessGroup(t *testing.T) {
	v := newVM(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "#!/bin/sh\n" +
		"sleep 30 &\n" +
		"echo $! > '" + pidFile + "'\n" +
		"wait\n"
	if err := os.WriteFile(filepath.Join(v.RunnerDir, "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.saveState(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- v.runGitHub(ctx, "jit", new(runnerOutput))
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			if p, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatal("grandchild did not write its PID")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runGitHub did not exit after cancel")
	}

	// Verify the grandchild sleep process was terminated as part of the process group.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived runner cancellation", childPID)
}

func TestRunGitHubKillsDescendantWhenLeaderExitsOnSIGTERM(t *testing.T) {
	v := newVM(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "#!/bin/sh\n" +
		"sh -c 'trap \"\" TERM; echo $$ > \"" + pidFile + "\"; exec sleep 30' </dev/null >/dev/null 2>&1 &\n" +
		"trap 'exit 0' TERM\n" +
		"sleep 30\n"
	if err := os.WriteFile(filepath.Join(v.RunnerDir, "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.saveState(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- v.runGitHub(ctx, "jit", new(runnerOutput))
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			if p, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatal("descendant did not write its PID")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runGitHub did not exit after cancel")
	}

	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("SIGTERM-ignoring descendant pid %d survived leader exit", childPID)
}

func TestHelperReportsExitedAfterContextCancel(t *testing.T) {
	exited := make(chan api.RunnerExitedRequest, 1)
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/guest/v1/hello":
			w.WriteHeader(http.StatusNoContent)
		case "/guest/v1/assignment":
			_ = json.NewEncoder(w).Encode(api.GuestAssignment{
				Assignment: api.Assignment{GitHub: &api.GitHubAssignment{JITConfig: "jit"}},
			})
		case "/guest/v1/exited":
			var req api.RunnerExitedRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			select {
			case exited <- req:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	started := filepath.Join(dir, "started")
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\necho ok > '"+started+"'\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &Helper{
		Boot:      api.Bootstrap{Version: 1, Instance: "i", AgentURL: srv.URL, Token: "tok"},
		RunnerDir: dir,
		StateDir:  filepath.Join(dir, "state"),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(started); err != nil {
		cancel()
		t.Fatal("runner script did not start")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Helper.Run returned error reporting exit after cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Helper.Run hung after cancel")
	}
	select {
	case <-exited:
	default:
		t.Fatal("Helper.Run did not send /guest/v1/exited after ctx cancel")
	}
}
