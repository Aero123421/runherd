//go:build darwin

package cli

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func checkPreflightPrivilege(ctx context.Context, mode string) []preflightCheck {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := exec.CommandContext(cCtx, "launchctl", "print", domain).Run(); err != nil {
		return []preflightCheck{{
			Check:   "GUI session",
			Status:  statusWarn,
			Problem: "not logged in at the screen of this Mac (SSH alone is not enough)",
			Hint:    hostPrivilegeHint("darwin", preflightCommandHint(mode)),
		}}
	}
	return []preflightCheck{{
		Check:  "GUI session",
		Status: statusOK,
		Detail: "logged in (" + domain + ")",
	}}
}

func lookMacTool(name string) (string, bool) {
	if p, err := exec.LookPath(name); err == nil {
		return p, true
	}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode().Perm()&0o111 != 0 {
			return cand, true
		}
	}
	return "", false
}

func macToolVersion(ctx context.Context, path string) string {
	vCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vCtx, path, "--version").Output()
	words := strings.Fields(string(out))
	if err != nil || len(words) == 0 {
		return "unknown"
	}
	return words[len(words)-1]
}

func macSoftnetRoot(ctx context.Context, path string) bool {
	if st, err := os.Stat(path); err == nil && st.Mode()&fs.ModeSetuid != 0 {
		if owner, ok := st.Sys().(*syscall.Stat_t); ok && owner.Uid == 0 {
			return true
		}
	}
	cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(cCtx, "sudo", "--non-interactive", path, "--help").Run() == nil
}

func checkPreflightVirt(ctx context.Context, cfg config.Agent, _ preflightEnv) ([]preflightCheck, []api.Platform) {
	arm64, _ := unix.SysctlUint32("hw.optional.arm64")
	macOSVer, _ := unix.Sysctl("kern.osproductversion")
	f := macOSFacts{
		appleSilicon: arm64 == 1,
		macOS:        macOSVer,
		unprotected:  cfg.Network.Unprotected,
	}
	if p, ok := lookMacTool("tart"); ok {
		f.tart = macToolVersion(ctx, p)
	}
	if p, ok := lookMacTool("softnet"); ok {
		f.softnetPath = p
		f.softnet = macToolVersion(ctx, p)
		f.softnetRoot = macSoftnetRoot(ctx, p)
	}
	return evaluateMacOSFacts(f)
}
