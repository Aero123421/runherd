//go:build !windows

package guest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

var systemBinDirs = []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"}

// systemBinaryPath resolves name only in standard system binary directories
// (never PATH or /usr/local) so root-executed helpers cannot be redirected by
// user-writable directories.
func systemBinaryPath(name string) (string, bool) {
	if filepath.IsAbs(name) {
		if info, err := os.Stat(name); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return name, true
		}
		return "", false
	}
	for _, dir := range systemBinDirs {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return p, true
		}
	}
	return "", false
}

// command runs a program of the system and makes an error of what it says.
func command(ctx context.Context, name string, args ...string) error {
	bin, ok := systemBinaryPath(name)
	if !ok {
		return fmt.Errorf("%s: not found in standard system directories", name)
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(out[:min(len(out), 500)]))
	}
	return nil
}
