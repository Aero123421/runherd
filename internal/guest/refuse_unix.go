//go:build !windows

package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const runnerCancelGrace = 2 * time.Second

// stopRunner does to the runner what Ctrl-C does.
func stopRunner(ctx context.Context) error {
	return stopRunnerPlatform(ctx)
}

func psBinary() string {
	for _, path := range []string{"/bin/ps", "/usr/bin/ps"} {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return "/bin/ps"
}

// stopRunnerPS walks the parent chain using an absolute ps path (never PATH)
// and verifies monotonic elapsed times to reject PID reuse.
func stopRunnerPS(ctx context.Context) error {
	ps := psBinary()
	seen := map[int]bool{}
	prevElapsed := -1
	for pid := os.Getppid(); pid > 1; {
		if seen[pid] {
			return errNoRunner
		}
		seen[pid] = true
		cmd := exec.CommandContext(ctx, ps, "-o", "ppid=", "-o", "etime=", "-o", "comm=", "-p", strconv.Itoa(pid))
		cmd.Env = []string{"LC_ALL=C"}
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("ask for process %d: %w", pid, err)
		}
		parent, elapsed, name, err := parsePSLine(string(out))
		if err != nil {
			return fmt.Errorf("parse process %d: %w", pid, err)
		}
		// A parent cannot be younger than its child (allow 1s rounding jitter).
		if prevElapsed >= 0 && elapsed < prevElapsed-1 {
			return errNoRunner
		}
		if filepath.Base(name) == listener {
			return syscall.Kill(pid, syscall.SIGINT)
		}
		prevElapsed = elapsed
		pid = parent
	}
	return errNoRunner
}

// parsePSLine parses output of `ps -o ppid= -o etime= -o comm=`.
func parsePSLine(raw string) (ppid, elapsedSec int, comm string, err error) {
	line := strings.TrimSpace(raw)
	parentStr, rest, ok := strings.Cut(line, " ")
	if !ok {
		return 0, 0, "", fmt.Errorf("unexpected ps output %q", line)
	}
	ppid, err = strconv.Atoi(strings.TrimSpace(parentStr))
	if err != nil {
		return 0, 0, "", err
	}
	rest = strings.TrimSpace(rest)
	etimeStr, name, ok := strings.Cut(rest, " ")
	if !ok {
		return 0, 0, "", fmt.Errorf("unexpected ps output %q", line)
	}
	elapsedSec, err = parsePSEtime(etimeStr)
	if err != nil {
		return 0, 0, "", err
	}
	return ppid, elapsedSec, strings.TrimSpace(name), nil
}

// parsePSEtime parses POSIX ps etime format: [[dd-]hh:]mm:ss.
func parsePSEtime(s string) (int, error) {
	var days int
	if d, rest, ok := strings.Cut(s, "-"); ok {
		var err error
		if days, err = strconv.Atoi(d); err != nil || days < 0 {
			return 0, fmt.Errorf("invalid etime days %q", s)
		}
		s = rest
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, fmt.Errorf("invalid etime %q", s)
	}
	vals := make([]int, len(parts))
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("invalid etime %q", s)
		}
		vals[i] = v
	}
	if len(vals) == 2 {
		return days*86400 + vals[0]*60 + vals[1], nil
	}
	return days*86400 + vals[0]*3600 + vals[1]*60 + vals[2], nil
}

// ownConsole is only needed on Windows.
func ownConsole(*exec.Cmd) {}

// prepareRunnerCmd places the runner in its own process group so cancelling ctx
// terminates the runner and every descendant process in that group.
func prepareRunnerCmd(cmd *exec.Cmd) (cleanup func(), attach func(*os.Process)) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	done := make(chan struct{})
	var stopOnce sync.Once
	var canceled atomic.Bool
	cmd.Cancel = func() error {
		canceled.Store(true)
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		pgid := cmd.Process.Pid
		err := syscall.Kill(-pgid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		go func() {
			t := time.NewTimer(runnerCancelGrace)
			defer t.Stop()
			select {
			case <-done:
			case <-t.C:
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}()
		return err
	}
	return func() {
		if canceled.Load() && cmd.Process != nil && cmd.Process.Pid > 0 {
			pgid := cmd.Process.Pid
			if syscall.Kill(-pgid, 0) == nil {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}
		stopOnce.Do(func() { close(done) })
	}, func(*os.Process) {}
}
