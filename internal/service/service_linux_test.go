package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnit(t *testing.T) {
	d := Definition{Role: Agent, Program: "/opt/my tools/runherd", Args: []string{"--config", "/etc/100%/a.yaml"}}
	if u := Unit(d); !strings.Contains(u, `ExecStart="/opt/my tools/runherd" agent --config /etc/100%%/a.yaml`+"\n") || !strings.Contains(u, "KillMode=process\n") {
		t.Errorf("the agent's unit is wrong:\n%s", u)
	}
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Skip(err)
	}
	for _, r := range Roles {
		path := filepath.Join(t.TempDir(), r.name()+".service")
		if err := os.WriteFile(path, []byte(Unit(Definition{Role: r, Program: "/bin/true"})), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("systemd-analyze", "verify", "--recursive-errors=no", path).CombinedOutput()
		if err != nil || strings.Contains(string(out), path) {
			t.Errorf("%s: %v: %s", r, err, out)
		}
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
