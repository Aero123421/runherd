package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/Aero123421/runherd/internal/config"
)

func TestLetUse(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	if err := Allowed(); errors.Is(err, errElevate) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	settings, elsewhere := config.DefaultDir(""), t.TempDir()
	named, unnamed, foreign := filepath.Join(settings, "ui.key"), filepath.Join(settings, "other"), filepath.Join(elsewhere, "ui.key")
	for _, f := range []string{named, unnamed, foreign} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, logs := filepath.Join(elsewhere, "data"), filepath.Join(settings, "logs")
	if err := os.Mkdir(logs, 0o755); err != nil { // somebody made it by hand
		t.Fatal(err)
	}
	d := Definition{Role: Server, Writable: []string{data, logs}, Files: []string{named, foreign, filepath.Join(settings, "missing")}}
	for range 2 {
		if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, d); err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(logs, "server.log")
		if err := os.WriteFile(log, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := output(t.Context(), "icacls", log, "/setowner", "*S-1-5-19"); err != nil {
			t.Fatal(err)
		}
		if err := Allowed(); err != nil {
			t.Error("what the server has written is in the way:", err)
		}
	}
	rights := func(path string) string {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		return sd.String()
	}
	if !strings.HasPrefix(rights(data), "D:P") {
		t.Skip("this file system does not keep rights")
	}
	for path, want := range map[string]bool{config.DefaultDir("server"): true, data: true, logs: true, named: true, unnamed: false, foreign: false} {
		if got := rights(path); strings.Contains(got, ";;;LS)") != want {
			t.Errorf("%s: %s", path, got)
		}
	}
}

func TestValidateInstallDirsAndLetUseRejectBadPaths(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	base := t.TempDir()
	good := filepath.Join(base, "data")
	missing := filepath.Join(base, "never-created")
	if err := validateInstallDirs(Definition{Role: Server, Writable: []string{good}}); err != nil {
		t.Fatalf("valid dir rejected: %v", err)
	}
	badPaths := []string{
		`D:\`,
		`D:\foo\..`,
		`\\server\share\`,
		`\\?\C:\`,
		`\\?\UNC\server\share\`,
		`C:\a\b\..`,
		filepath.Join(base, "child") + `\..`,
	}
	for _, bad := range badPaths {
		d := Definition{Role: Server, Writable: []string{missing, bad}}
		if err := validateInstallDirs(d); err == nil {
			t.Errorf("validateInstallDirs(%q) succeeded, want error", bad)
		}
		if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, d); err == nil {
			t.Errorf("letUse(%q) succeeded, want error", bad)
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Errorf("letUse(%q) had side effect creating %s: %v", bad, missing, err)
		}
	}
}

func TestWithin(t *testing.T) {
	const settings = `C:\ProgramData\Runherd`
	for dir, want := range map[string]bool{
		settings: true, `c:/programdata/runherd/`: true, `C:\ProgramData`: true, `C:\`: true,
		settings + `\logs`: false, settings + `2`: false, `D:\`: false,
	} {
		if within(dir, settings) != want {
			t.Errorf("the settings are in %s: %v", dir, !want)
		}
	}
}

func TestLetIn(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip(errElevate)
	}
	const r = Role("test")
	if err := rule(t.Context(), r, "show"); err == nil {
		t.Fatal("there is a rule before one was made")
	}
	defer rule(context.Background(), r, "delete")
	for _, program := range []string{`C:\Program Files\Runherd\old.exe`, `C:\Program Files\Runherd\new.exe`} {
		if err := letIn(t.Context(), r, program); err != nil {
			t.Fatal(err)
		}
	}
	out, err := output(t.Context(), "netsh", "advfirewall", "firewall", "show", "rule", "name="+r.name(), "verbose")
	if err != nil || !strings.Contains(out, `C:\Program Files\Runherd\new.exe`) || strings.Contains(out, "old.exe") {
		t.Errorf("%v: %s", err, out)
	}
}
