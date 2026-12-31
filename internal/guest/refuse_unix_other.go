//go:build !windows && !linux

package guest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func readPSStart(ctx context.Context, ps string, pid int) (string, error) {
	cmd := exec.CommandContext(ctx, ps, "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	start := strings.TrimSpace(string(out))
	if start == "" {
		return "", fmt.Errorf("empty lstart for process %d", pid)
	}
	return start, nil
}

// stopRunnerPlatform walks the parent chain using an absolute ps path (never PATH)
// and verifies monotonic elapsed times plus exact start time before signaling to
// reduce PID reuse exposure.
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
			startBefore, err := readPSStart(ctx, ps, pid)
			if err != nil {
				return fmt.Errorf("confirm start time for process %d: %w", pid, err)
			}
			// Re-verify process identity right before signaling.
			checkCmd := exec.CommandContext(ctx, ps, "-o", "ppid=", "-o", "etime=", "-o", "comm=", "-p", strconv.Itoa(pid))
			checkCmd.Env = []string{"LC_ALL=C"}
			checkOut, err := checkCmd.Output()
			if err != nil {
				return errNoRunner
			}
			parent2, elapsed2, name2, err := parsePSLine(string(checkOut))
			if err != nil || parent2 != parent || elapsed2 < elapsed-1 || filepath.Base(name2) != listener {
				return errNoRunner
			}
			startAfter, err := readPSStart(ctx, ps, pid)
			if err != nil || startAfter != startBefore {
				return errNoRunner
			}
			return syscall.Kill(pid, syscall.SIGINT)
		}
		prevElapsed = elapsed
		pid = parent
	}
	return errNoRunner
}
