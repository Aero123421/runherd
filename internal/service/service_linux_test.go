package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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
	files := map[string]string{sliceName: slice}
	for _, r := range Roles {
		files[r.name()+".service"] = unit("/bin/true", Definition{Role: r, Writable: []string{"/srv/my data"}})
	}
	if u := files["runherd-server.service"]; !strings.Contains(u, `ReadWritePaths="-/srv/my data"`+"\n") {
		t.Errorf("a directory that is gone keeps the server from starting:\n%s", u)
	}
	for name, text := range files {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("systemd-analyze", "verify", "--recursive-errors=no", path).CombinedOutput()
		if err != nil || strings.Contains(string(out), path) {
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
}

// TestPlace copies this test's own program.
func TestPlace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// What install.sh leaves there after a damaged download.
	if err := os.WriteFile(filepath.Join(dir, "runherd.new"), make([]byte, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		path, err := place(dir, "runherd", rootOnly)
		if err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(path); err != nil || st.Size() <= 1 || st.Mode() != 0o755 || filepath.Dir(path) != dir {
			t.Errorf("got %s, %v, %v", path, st, err)
		}
	}
	if path, err := place(dir, "runherd", func(string) bool { return true }); err != nil || filepath.Dir(path) == dir {
		t.Errorf("a program in a safe place was copied: %s, %v", path, err)
	}
}

func TestLetRead(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give files to a group")
	}
	const group = 12345
	dir, other := t.TempDir(), t.TempDir()
	for path, mode := range map[string]fs.FileMode{dir: 0o700, dir + "/server.yaml": 0o600, dir + "/world": 0o644, dir + "/unnamed": 0o600, other + "/key": 0o600} {
		if path != dir {
			if err := os.WriteFile(path, nil, mode); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.Chown(path, 0, 0), os.Chmod(path, mode)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := letRead(dir, group, []string{dir + "/server.yaml", dir + "/world", dir + "/missing", other + "/key"}); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{dir: "0750 12345", dir + "/server.yaml": "0640 12345", dir + "/world": "0644 0", dir + "/unnamed": "0600 0", other + "/key": "0600 0"} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%#o %d", st.Mode().Perm(), st.Sys().(*syscall.Stat_t).Gid); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
}

func TestLetWrite(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give directories to an account")
	}
	as := &syscall.Credential{Uid: 12345, Gid: 12345}
	dir := t.TempDir()
	data, usual, logs, shared, foreign := dir+"/data", dir+"/usual", dir+"/log/runherd", dir+"/shared", dir+"/foreign"
	if err := errors.Join(
		os.Chmod(filepath.Dir(dir), 0o755), // it is made for its owner only
		os.Mkdir(data, 0o700), os.Chown(data, 12345, 12345), os.Mkdir(usual, 0o700),
		os.Mkdir(shared, 0o777), os.Chmod(shared, 0o777), os.Mkdir(foreign, 0o755),
		os.WriteFile(data+"/runherd.db", nil, 0o600), os.WriteFile(dir+"/one", nil, 0o600), os.WriteFile(dir+"/two", nil, 0o600),
		os.Symlink(dir+"/one", data+"/link"), os.Link(dir+"/two", data+"/hard"),
	); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := letWrite(t.Context(), as, usual, []string{data, usual, logs, shared}); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{
		data + "/runherd.db": "0600 12345", dir + "/one": "0600 0", dir + "/two": "0600 0", shared: "0777 0",
		usual: "0700 12345", logs: "0700 12345", dir + "/log": "0755 0",
	} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%#o %d", st.Mode().Perm(), st.Sys().(*syscall.Stat_t).Uid); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
	for want, dirs := range map[string][]string{
		"does not own " + shared: {shared}, "`sudo chown runherd: " + foreign + "`": {data, foreign}, "home directories": {data, "/home"},
	} {
		if err := letWrite(t.Context(), as, usual, dirs); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", dirs, err)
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
