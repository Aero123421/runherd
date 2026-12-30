//go:build !windows

package guest

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
)

// command runs a program of the system and makes an error of what it says.
func command(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(out[:min(len(out), 500)]))
	}
	return nil
}
