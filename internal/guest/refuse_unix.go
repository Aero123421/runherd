//go:build !windows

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

// stopRunner does to the runner what Ctrl-C does.
func stopRunner(ctx context.Context) error {
	for pid := os.Getppid(); pid > 1; {
		out, err := exec.CommandContext(ctx, "ps", "-o", "ppid=", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return fmt.Errorf("ask for process %d: %w", pid, err)
		}
		parent, name, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		if filepath.Base(strings.TrimSpace(name)) == listener {
			return syscall.Kill(pid, syscall.SIGINT)
		}
		if pid, err = strconv.Atoi(parent); err != nil {
			return err
		}
	}
	return errNoRunner
}

// ownConsole is only needed on Windows.
func ownConsole(*exec.Cmd) {}
