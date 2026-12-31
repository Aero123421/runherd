//go:build !windows

package guest

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestShellProxyBlockAndCleanup(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, ".zprofile")
	const orig = "export PATH=/opt/bin:$PATH\n"
	if err := os.WriteFile(profile, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make the initial mode independent of the caller's umask (e.g. 077).
	if err := os.Chmod(profile, 0o644); err != nil {
		t.Fatal(err)
	}
	// Include shell metacharacters to verify zero interpolation.
	nastyURL := "http://user:p'ss$HOME$(echo PWN)`echo PWN`@proxy.lan:3128"
	env := api.Proxy{URL: nastyURL, Direct: []string{"10.213.0.1", "a'b$c"}}.Environment()
	cleanup, err := applyShellProxyBlock(profile, env)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(profile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("profile mode = %o, want 0600", info.Mode().Perm())
	}
	cmd := exec.Command("/bin/sh", "-euc", `. "$1"; printf '%s\n%s\n%s\n%s\n' "$http_proxy" "$HTTPS_PROXY" "$no_proxy" "$NO_PROXY"`, "sh", profile)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	wantDirect := "localhost,127.0.0.1,::1,cache.runherd.internal,10.213.0.1,a'b$c"
	wantLines := []string{nastyURL, nastyURL, wantDirect, wantDirect}
	if !slices.Equal(lines, wantLines) {
		t.Errorf("shell evaluated:\n got %q\nwant %q", lines, wantLines)
	}

	// Re-applying replaces the existing managed block instead of duplicating it.
	env2 := api.Proxy{URL: "http://proxy2.lan:3128"}.Environment()
	cleanup2, err := applyShellProxyBlock(profile, env2)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(profile)
	if strings.Count(string(data), shellProxyBegin) != 1 || strings.Contains(string(data), "proxy.lan") {
		t.Errorf("re-apply did not replace block:\n%s", data)
	}
	cleanup2()
	cleanup()
	restored, err := os.ReadFile(profile)
	if err != nil || string(restored) != orig {
		t.Errorf("restored = %q, %v; want %q", restored, err, orig)
	}
	info, _ = os.Stat(profile)
	if info.Mode().Perm() != 0o644 {
		t.Errorf("restored mode = %o, want 0644", info.Mode().Perm())
	}

	// Non-existent file is removed by cleanup.
	created := filepath.Join(dir, "new.zprofile")
	cleanupNew, err := applyShellProxyBlock(created, env2)
	if err != nil {
		t.Fatal(err)
	}
	cleanupNew()
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Errorf("created profile still exists after cleanup: %v", err)
	}

	// Symlink target is refused.
	link := filepath.Join(dir, "link.zprofile")
	if err := os.Symlink(profile, link); err != nil {
		t.Fatal(err)
	}
	if _, err := applyShellProxyBlock(link, env2); err == nil {
		t.Error("expected symlink refusal")
	}

	// Control characters are rejected without leaking value.
	if _, err := renderShellProxyBlock([]string{"http_proxy=http://secret\nvalue@proxy"}); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("got err=%v; want error without secret", err)
	}
}
