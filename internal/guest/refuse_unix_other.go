//go:build !windows && !linux

package guest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// stopRunnerPlatform walks the parent chain using an absolute ps path (never PATH)
// and verifies monotonic elapsed times to reject PID reuse.
func stopRunnerPlatform(ctx context.Context) error {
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
