package service

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	p := plist("/Users/a & b/runherd", Definition{Role: Agent, Args: []string{"--config", "<x>"}}, "/logs")
	for d := xml.NewDecoder(strings.NewReader(p)); ; {
		if _, err := d.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(p, "<string>/Users/a &amp; b/runherd</string>") || !strings.Contains(p, "<string>&lt;x&gt;</string>") {
		t.Errorf("arguments are missing:\n%s", p)
	}
	if !strings.Contains(p, "<key>Umask</key>\n\t<integer>63</integer>") {
		t.Errorf("Umask 63 is missing:\n%s", p)
	}
}

// TestLoad has a stand-in for launchctl that refuses what launchd refuses.
func TestLoad(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
cd '` + dir + `' || exit
case $1 in
enable) rm -f disabled ;;
print) [ -e loaded ] ;;
bootout) mv loaded busy ;;
bootstrap)
	if [ -e disabled ] || [ -e loaded ] || rm busy 2>/dev/null; then
		echo "Bootstrap failed: 5: Input/output error" >&2
		exit 5
	fi
	touch loaded ;;
esac
`
	bin := filepath.Join(dir, "launchctl")
	if err := errors.Join(os.WriteFile(bin, []byte(script), 0o700), os.WriteFile(dir+"/disabled", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, args ...string) error {
		return exec.CommandContext(ctx, bin, args...).Run()
	}
	p := location{domain: "gui/501", plist: "/agent.plist"}
	for _, before := range []string{"switched off", "loaded"} {
		if err := loadWith(t.Context(), p, Agent, true, run); err != nil {
			t.Errorf("start what is %s: %v", before, err)
		}
	}
	if err := errors.Join(bootoutWith(t.Context(), p, Agent, run), loadWith(t.Context(), p, Agent, true, run)); err != nil {
		t.Errorf("start again: %v", err)
	}

	var calls []string
	record := func(_ context.Context, args ...string) error {
		calls = append(calls, args[0])
		if args[0] == "print" {
			return errors.New("not loaded")
		}
		return nil
	}
	if err := loadWith(t.Context(), p, Agent, false, record); err != nil {
		t.Fatalf("load with enable=false failed: %v", err)
	}
	if slices.Contains(calls, "enable") {
		t.Fatalf("enable was called when preserving start mode: %v", calls)
	}
}

func TestRemoveWith(t *testing.T) {
	loc := location{domain: "gui/501", plist: "/tmp/dev.runherd.agent.plist"}
	removed := false
	err := removeWith(t.Context(), Agent,
		func(Role) (location, error) { return loc, nil },
		func(context.Context, location, Role) error { return errors.New("still running") },
		func(string) error { removed = true; return nil },
	)
	if err == nil || removed {
		t.Fatalf("got err=%v removed=%v", err, removed)
	}
	err = removeWith(t.Context(), Agent,
		func(Role) (location, error) { return loc, nil },
		func(context.Context, location, Role) error { return nil },
		func(string) error { removed = true; return nil },
	)
	if err != nil || !removed {
		t.Fatalf("got err=%v removed=%v", err, removed)
	}
}

func TestIsLaunchdDisabledAndRestartCheck(t *testing.T) {
	sample := `disabled services = {
	"dev.runherd.agent" => disabled
	"dev.runherd.server" => enabled
	"com.example.old.disabled" => true
	"com.example.old.enabled" => false
}`
	for _, tc := range []struct {
		label string
		want  bool
	}{
		{"dev.runherd.agent", true},
		{"dev.runherd.server", false},
		{"com.example.old.disabled", true},
		{"com.example.old.enabled", false},
		{"dev.runherd.missing", false},
	} {
		if got := isLaunchdDisabled(sample, tc.label); got != tc.want {
			t.Errorf("isLaunchdDisabled(%q) = %v, want %v", tc.label, got, tc.want)
		}
	}

	loc := location{domain: "gui/501", plist: "/tmp/dev.runherd.agent.plist"}
	if err := checkLaunchdRestartAllowed(t.Context(), loc, Agent, func(context.Context, ...string) (string, error) {
		return sample, nil
	}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("disabled agent got %v, want disabled error", err)
	}
	if err := checkLaunchdRestartAllowed(t.Context(), loc, Server, func(context.Context, ...string) (string, error) {
		return sample, nil
	}); err != nil {
		t.Fatalf("enabled server got unexpected error: %v", err)
	}
	wantErr := errors.New("print-disabled failed")
	if err := checkLaunchdRestartAllowed(t.Context(), loc, Agent, func(context.Context, ...string) (string, error) {
		return "", wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("print-disabled error got %v, want %v", err, wantErr)
	}
}

func TestParsePrint(t *testing.T) {
	if s := parsePrint("gui/501/dev.runherd.agent = {\n\tactive count = 1\n\tstate = running\n\tprogram = /x\n}\n"); !s.Running || !s.Installed {
		t.Errorf("got %+v", s)
	}
	if s := parsePrint("\tstate = not running\n"); s.Running {
		t.Errorf("got %+v", s)
	}
}
