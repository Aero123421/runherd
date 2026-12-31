package guest

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEnvironmentFile(t *testing.T) {
	const file = `# a comment
PATH="/usr/local/bin:/usr/bin"
export LANG=C.UTF-8
INLINE=ok # trailing comment
	SPACES = a b
EMPTY=
=noname
QUOTED='it is "so"'
HASH="a#b"
nonsense
`
	want := []string{"PATH=/usr/local/bin:/usr/bin", "LANG=C.UTF-8", "INLINE=ok", "EMPTY=", `QUOTED=it is "so"`, `HASH="a`}
	if got := parseEnvironment(file); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestResolvedDropIn(t *testing.T) {
	if got, want := string(resolvedDropIn([]string{"10.0.2.3", "10.0.2.4"})), "[Resolve]\nDNS=\nDNS=10.0.2.3 10.0.2.4\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := string(resolvedDropIn(nil)), "[Resolve]\nDNS=\n"; got != want {
		t.Errorf("empty DNS got %q, want %q", got, want)
	}
}

func TestEnvironmentFileRedirected(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "environment")
	unrelatedNew := envFile + ".new"
	if err := os.WriteFile(envFile, []byte("NO_PROXY=corp.lan # existing\nKEEP=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedNew, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := linuxEnvironmentFile
	linuxEnvironmentFile = envFile
	t.Cleanup(func() { linuxEnvironmentFile = old })

	h := &Helper{account: &account{}}
	if got := h.existingGuestNoProxy(); !slices.Equal(got, []string{"corp.lan"}) {
		t.Errorf("existingGuestNoProxy = %q, want [corp.lan]", got)
	}
	before, err := os.Stat(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.account.setEnvironmentWithRestore(t.Context(), []string{"http_proxy=http://proxy/#invalid"}); err == nil {
		t.Fatal("accepted a value that PAM would truncate")
	}
	if after, err := os.Stat(envFile); err != nil || !os.SameFile(before, after) {
		t.Fatalf("invalid settings replaced the environment file: %v", err)
	}
	if err := writeEnvironmentFile(envFile, []byte("KEEP=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(unrelatedNew); err != nil || string(got) != "keep me" {
		t.Errorf("unrelated %s = %q, %v; want %q", unrelatedNew, got, err, "keep me")
	}
	if got, err := os.ReadFile(envFile); err != nil || string(got) != "KEEP=2\n" {
		t.Errorf("envFile = %q, %v; want %q", got, err, "KEEP=2\n")
	}
}

// The mounts of a VM and of a job container in it, shortened.
func TestMounts(t *testing.T) {
	host := mounts{
		{"8:1", "/", "/", "ext4"},
		{"0:22", "/", "/run", "tmpfs"},
		{"8:1", "/srv/work", "/opt/runner/_work", "ext4"},
		{"0:70", "/", "/opt/runner/_work/a/b", "overlay"},
	}
	container := mounts{
		{"0:60", "/", "/", "overlay"},
		{"8:1", "/srv/work", "/__w", "ext4"},
		{"8:1", "/srv/work/_temp/_github_home", "/github/home", "ext4"},
	}
	for path, want := range map[string]place{
		"/etc":                     {"8:1", "/etc"},
		"/runner":                  {"8:1", "/runner"},
		"/opt/runner/_work/r":      {"8:1", "/srv/work/r"},
		"/opt/runner/_work/a/b":    {"0:70", "/"},
		"/opt/runner/_work/a/b/cc": {"0:70", "/cc"},
		"/opt/runner/_work/a/bc":   {"8:1", "/srv/work/a/bc"},
	} {
		if got, ok := host.at(path); got != want || !ok {
			t.Errorf("%s is at %v, want %v", path, got, want)
		}
	}
	p, _ := container.at("/github/home/.npm")
	if got := host.paths(p); !slices.Equal(got, []string{"/srv/work/_temp/_github_home/.npm", "/opt/runner/_work/_temp/_github_home/.npm"}) {
		t.Errorf("the container's home directory is seen at %v", got)
	}
	p, _ = container.at("/usr/lib")
	if got := host.paths(p); got != nil {
		t.Errorf("a directory of the container's own is seen at %v", got)
	}
	// Something else covers it.
	if got := host.paths(place{"8:1", "/srv/work/a/b"}); !slices.Equal(got, []string{"/srv/work/a/b"}) {
		t.Errorf("a covered directory is seen at %v", got)
	}
}

// Only for Linux, where the home directory is the only place for keys.
func TestGitLabKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := filepath.Join(home, ".ssh", "authorized_keys")
	if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o700), os.WriteFile(file, []byte("ssh-ed25519 OLD\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	h := &Helper{}
	for _, bad := range []string{"", "ssh-ed25519 A\nssh-ed25519 B"} {
		if h.authorize(bad) == nil {
			t.Errorf("%q was accepted as a key", bad)
		}
	}
	if err := h.authorize("ssh-ed25519 NEW runherd\n"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); string(b) != "ssh-ed25519 NEW runherd\n" || info.Mode().Perm() != 0o600 {
		t.Errorf("the file has %q, %v", b, info.Mode())
	}
}

func TestNetworkdAndResolvedParsers(t *testing.T) {
	for _, tc := range []struct {
		state          string
		running, known bool
	}{
		{"active\n", true, true},
		{"activating\n", true, true},
		{"reloading\n", true, true},
		{"inactive\n", false, true},
		{"failed\n", false, true},
		{"", false, false},
		{"unknown\n", false, false},
		{"deactivating\n", false, false},
	} {
		if running, known := parseNetworkdState(tc.state); running != tc.running || known != tc.known {
			t.Errorf("parseNetworkdState(%q) = (%v, %v); want (%v, %v)", tc.state, running, known, tc.running, tc.known)
		}
	}

	if got, err := parseLinkSetupState(" 12 ens30 ether degraded unmanaged\n  2 ens3 ether routable configured\n", "ens3"); err != nil || got != "configured" {
		t.Errorf("got %q, %v; want %q", got, err, "configured")
	}
	if got, err := parseLinkSetupState("  2 ens3 ether routable unmanaged\n", "ens3"); err != nil || got != "unmanaged" {
		t.Errorf("got %q, %v; want %q", got, err, "unmanaged")
	}
	for _, bad := range []string{
		"",
		"  2 ens3 ether routable\n",
		"  2 ens3 ether routable unmanaged extra\n",
		"  2 ens3 ether routable unmanaged\n  3 ens3 ether routable configured\n",
	} {
		if got, err := parseLinkSetupState(bad, "ens3"); err == nil {
			t.Errorf("parseLinkSetupState(%q) = %q; want error", bad, got)
		}
	}

	want := []netip.Addr{netip.MustParseAddr("10.0.2.3"), netip.MustParseAddr("2001:db8::1")}
	const dnsOut = "Link 12 (ens30): 10.0.2.9\nLink 2 (ens3): 10.0.2.3#dns.example 2001:0db8::1\n"
	if got, ok := parseResolvedDNS(dnsOut, "ens3"); !ok || !slices.Equal(got, want) {
		t.Errorf("got %v, %v; want %v, true", got, ok, want)
	}
	if !resolvedDNSMatches(dnsOut, "ens3", []string{"10.0.2.3", "2001:db8::1"}) {
		t.Error("expected exact DNS match")
	}
	for _, bad := range []struct {
		out  string
		want []string
	}{
		{dnsOut, []string{"10.0.2.3"}},
		{dnsOut, []string{"2001:db8::1", "10.0.2.3"}},
		{"", nil},
		{"Link 2 (ens3): 10.0.2.3 bogus\n", []string{"10.0.2.3"}},
		{"Link 2 (ens3): 10.0.2.3\nLink 3 (ens3): 10.0.2.3\n", []string{"10.0.2.3"}},
	} {
		if resolvedDNSMatches(bad.out, "ens3", bad.want) {
			t.Errorf("resolvedDNSMatches(%q, %q) = true; want false", bad.out, bad.want)
		}
	}
	if got, ok := parseResolvedDNS("Link 2 (ens3): \n", "ens3"); !ok || len(got) != 0 {
		t.Errorf("got %v, %v; want empty, true", got, ok)
	}
}

func TestParseSystemdEnvironment(t *testing.T) {
	const raw = `PATH=/usr/local/bin:/usr/bin
UNRELATED=$'not\xZZparsed'
http_proxy=http://user:p#ss@proxy:3128
https_proxy='http://user:a'\''b#c@proxy:3128'
HTTP_PROXY="http://user:p\"#s\\s@proxy:3128"
NO_PROXY=localhost,127.0.0.1,#tag
no_proxy=a\ b\#c
HTTPS_PROXY=$'http://user:p\t#s\'s@proxy:3128'
`
	got, err := parseSystemdEnvironment(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		"http_proxy":  "http://user:p#ss@proxy:3128",
		"https_proxy": "http://user:a'b#c@proxy:3128",
		"HTTP_PROXY":  `http://user:p"#s\s@proxy:3128`,
		"NO_PROXY":    "localhost,127.0.0.1,#tag",
		"no_proxy":    "a b#c",
		"HTTPS_PROXY": "http://user:p\t#s's@proxy:3128",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d entries (%v), want %d", len(got), got, len(want))
	}

	// Empty value and empty output are valid.
	if m, err := parseSystemdEnvironment(""); err != nil || len(m) != 0 {
		t.Errorf("empty output = %v, %v; want empty map, nil", m, err)
	}
	if m, err := parseSystemdEnvironment("http_proxy=\n"); err != nil || m["http_proxy"] != "" {
		t.Errorf("empty value = %v, %v", m, err)
	}

	// Malformed lines and unterminated quotes fail without leaking secrets.
	for _, bad := range []string{
		"http_proxy=\"http://user:supersecret@proxy:3128\n",
		"http_proxy='http://user:supersecret@proxy:3128\n",
		"http_proxy=$'http://user:supersecret\\q@proxy:3128'\n",
		"not-an-assignment\n",
	} {
		if _, err := parseSystemdEnvironment(bad); err == nil {
			t.Errorf("parseSystemdEnvironment(%q) succeeded, want error", bad)
		} else if strings.Contains(err.Error(), "supersecret") {
			t.Errorf("error leaked secret: %v", err)
		}
	}
}

func TestSetEnvironmentWithRestoreSystemd(t *testing.T) {
	writeFakeSystemctl := func(t *testing.T, script string) (logFile string) {
		t.Helper()
		binDir := t.TempDir()
		logFile = filepath.Join(t.TempDir(), "systemctl.log")
		path := filepath.Join(binDir, "systemctl")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SYSTEMCTL_LOG", logFile)
		oldBins := systemBinDirs
		systemBinDirs = []string{binDir}
		t.Cleanup(func() { systemBinDirs = oldBins })
		return logFile
	}
	setupPaths := func(t *testing.T, origEnv string) string {
		t.Helper()
		dir := t.TempDir()
		envFile := filepath.Join(dir, "environment")
		if err := os.WriteFile(envFile, []byte(origEnv), 0o644); err != nil {
			t.Fatal(err)
		}
		systemdDir := filepath.Join(dir, "systemd")
		if err := os.Mkdir(systemdDir, 0o755); err != nil {
			t.Fatal(err)
		}
		oldEnv, oldSys := linuxEnvironmentFile, linuxSystemdDir
		linuxEnvironmentFile, linuxSystemdDir = envFile, systemdDir
		t.Cleanup(func() {
			linuxEnvironmentFile, linuxSystemdDir = oldEnv, oldSys
		})
		return envFile
	}

	env := []string{"http_proxy=http://new-proxy:3128", "NO_PROXY=localhost"}

	t.Run("show-environment failure aborts before mutation", func(t *testing.T) {
		const orig = "KEEP=1\n"
		envFile := setupPaths(t, orig)
		logFile := writeFakeSystemctl(t, `
printf '%s\n' "$*" >> "$SYSTEMCTL_LOG"
if [ "$1" = "show-environment" ]; then
  echo "secret=do-not-leak" >&2
  exit 1
fi
exit 0`)
		a := &account{}
		if _, err := a.setEnvironmentWithRestore(t.Context(), env); err == nil {
			t.Fatal("expected error when systemctl show-environment fails")
		} else if strings.Contains(err.Error(), "do-not-leak") {
			t.Errorf("error leaked stderr: %v", err)
		}
		if got, _ := os.ReadFile(envFile); string(got) != orig {
			t.Errorf("environment file mutated: got %q, want %q", got, orig)
		}
		log, _ := os.ReadFile(logFile)
		if string(log) != "show-environment\n" {
			t.Errorf("unexpected systemctl calls:\n%s", log)
		}
	})

	t.Run("malformed show-environment aborts before mutation", func(t *testing.T) {
		const orig = "KEEP=1\n"
		envFile := setupPaths(t, orig)
		logFile := writeFakeSystemctl(t, `
printf '%s\n' "$*" >> "$SYSTEMCTL_LOG"
if [ "$1" = "show-environment" ]; then
  printf 'http_proxy="unterminated-secret\n'
  exit 0
fi
exit 0`)
		a := &account{}
		if _, err := a.setEnvironmentWithRestore(t.Context(), env); err == nil {
			t.Fatal("expected error on malformed show-environment")
		}
		if got, _ := os.ReadFile(envFile); string(got) != orig {
			t.Errorf("environment file mutated: got %q, want %q", got, orig)
		}
		log, _ := os.ReadFile(logFile)
		if string(log) != "show-environment\n" {
			t.Errorf("unexpected systemctl calls:\n%s", log)
		}
	})

	t.Run("preserves hash in restored systemd value", func(t *testing.T) {
		const orig = "KEEP=1\n"
		envFile := setupPaths(t, orig)
		logFile := writeFakeSystemctl(t, `
printf '%s\n' "$*" >> "$SYSTEMCTL_LOG"
if [ "$1" = "show-environment" ]; then
  printf "http_proxy=http://user:p#ss@orig:3128\n"
  printf "NO_PROXY='orig.lan,a#b'\n"
  exit 0
fi
exit 0`)
		a := &account{}
		cleanup, err := a.setEnvironmentWithRestore(t.Context(), env)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cleanup()
		if got, _ := os.ReadFile(envFile); string(got) != orig {
			t.Errorf("environment file not restored: got %q, want %q", got, orig)
		}
		log, _ := os.ReadFile(logFile)
		wantLines := []string{
			"show-environment",
			"set-environment http_proxy=http://new-proxy:3128 NO_PROXY=localhost",
			"set-environment http_proxy=http://user:p#ss@orig:3128 NO_PROXY=orig.lan,a#b",
			"unset-environment https_proxy no_proxy HTTP_PROXY HTTPS_PROXY",
		}
		gotLines := strings.Split(strings.TrimSuffix(string(log), "\n"), "\n")
		if !slices.Equal(gotLines, wantLines) {
			t.Errorf("systemctl calls:\n got %q\nwant %q", gotLines, wantLines)
		}
	})

	t.Run("set-environment failure restores file and systemd", func(t *testing.T) {
		const orig = "KEEP=1\n"
		envFile := setupPaths(t, orig)
		logFile := writeFakeSystemctl(t, `
printf '%s\n' "$*" >> "$SYSTEMCTL_LOG"
case "$*" in
  show-environment)
    printf "http_proxy=http://user:p#ss@orig:3128\n"
    exit 0
    ;;
  *"http://new-proxy:3128"*)
    exit 1
    ;;
esac
exit 0`)
		a := &account{}
		if _, err := a.setEnvironmentWithRestore(t.Context(), env); err == nil {
			t.Fatal("expected error when systemctl set-environment fails")
		}
		if got, _ := os.ReadFile(envFile); string(got) != orig {
			t.Errorf("environment file not restored: got %q, want %q", got, orig)
		}
		log, _ := os.ReadFile(logFile)
		got := string(log)
		for _, want := range []string{
			"set-environment http_proxy=http://user:p#ss@orig:3128",
			"unset-environment https_proxy no_proxy HTTP_PROXY HTTPS_PROXY NO_PROXY",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing restore call %q in log:\n%s", want, got)
			}
		}
	})
}
