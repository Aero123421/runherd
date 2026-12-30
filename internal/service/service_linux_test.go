package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnit(t *testing.T) {
	d := Definition{Role: Agent, Args: []string{"--config", "/etc/100%/a.yaml"}}
	if u := unit("/opt/my tools/runherd", d); !strings.Contains(u, `ExecStart="/opt/my tools/runherd" agent --config /etc/100%%/a.yaml`+"\n") || !strings.Contains(u, "KillMode=process\n") {
		t.Errorf("the agent's unit is wrong:\n%s", u)
	}
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Skip(err)
	}
	for _, r := range Roles {
		path := filepath.Join(t.TempDir(), r.name()+".service")
		if err := os.WriteFile(path, []byte(unit("/bin/true", Definition{Role: r, Writable: []string{"/srv/my data"}})), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("systemd-analyze", "verify", "--recursive-errors=no", path).CombinedOutput()
		if err != nil || strings.Contains(string(out), path) {
			t.Errorf("%s: %v: %s", r, err, out)
		}
	}
}

// TestPlace copies this test's own program.
func TestPlace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	for range 2 {
		path, err := place(dir, "runherd", private)
		if err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(path); err != nil || st.Size() == 0 || st.Mode()&0o111 == 0 || filepath.Dir(path) != dir {
			t.Errorf("got %s, %v, %v", path, st, err)
		}
	}
	if path, err := place(dir, "runherd", func(string) bool { return true }); err != nil || filepath.Dir(path) == dir {
		t.Errorf("a program in a safe place was copied: %s, %v", path, err)
	}
}

func TestParseShow(t *testing.T) {
	if s := parseShow("LoadState=loaded\nActiveState=active\nSubState=running\n"); !s.Installed || !s.Running || s.Detail != "active (running)" {
		t.Errorf("got %+v", s)
	}
	if s := parseShow("LoadState=not-found\nActiveState=inactive\nSubState=dead\n"); s.Installed || s.Running {
		t.Errorf("got %+v", s)
	}
}
