package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestUnit(t *testing.T) {
	d := Definition{Role: Agent, Args: []string{"--config", "/etc/100%/a.yaml"}, Writable: []string{"/srv/my data"}}
	u := unit("/opt/my tools/runherd", d)
	for _, want := range []string{
		`ExecStart="/opt/my tools/runherd" agent --config /etc/100%%/a.yaml` + "\n",
		"KillMode=process\n",
		`RequiresMountsFor="/srv/my data"` + "\n",
		`ReadWritePaths="-/srv/my data"` + "\n",
		"ProtectSystem=strict\n",
		"ProtectHome=yes\n",
		"PrivateTmp=yes\n",
		"NoNewPrivileges=yes\n",
		"CapabilityBoundingSet=",
		"DevicePolicy=closed\n",
		"DeviceAllow=/dev/kvm rw\n",
		"DeviceAllow=/dev/vhost-net rw\n",
		"DeviceAllow=/dev/net/tun rw\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("agent unit missing %q:\n%s", want, u)
		}
	}
	if home := unit("/bin/true", Definition{Role: Agent, Writable: []string{"/home/alice/vms"}}); strings.Contains(home, "ProtectHome=yes") {
		t.Errorf("agent unit hid /home when writable path is in /home:\n%s", home)
	}
	for _, bad := range []Definition{
		{Role: Agent, Args: []string{"--config\nUser=root"}},
		{Role: Server, Writable: []string{"/srv/data\r\nExecStart=/bin/sh"}},
		{Role: Server, Files: []string{"/etc/runherd/a\x00b"}},
	} {
		if _, err := renderUnit("/bin/true", bad); err == nil {
			t.Errorf("expected control-character rejection for %+v", bad)
		}
	}
	if _, err := renderUnit("/bin/true\nX=1", Definition{Role: Server}); err == nil {
		t.Errorf("expected control-character rejection for executable path")
	}
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Skip(err)
	}
	files := map[string]string{sliceName: slice}
	for _, r := range Roles {
		files[r.name()+".service"] = unit("/bin/true", Definition{Role: r, Writable: []string{"/srv/my data"}})
	}
	if u := files["runherd-server.service"]; !strings.Contains(u, `ReadWritePaths="-/srv/my data"`+"\n") || !strings.Contains(u, `RequiresMountsFor="/srv/my data"`+"\n") {
		t.Errorf("server unit missing writable or mount requirement:\n%s", u)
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

func TestRootOnly(t *testing.T) {
	if rootOnly("/tmp") || rootOnly("relative/bin") || rootOnly("/usr/bin/../bin/true") {
		t.Error("unsafe path accepted by rootOnly")
	}
	for _, bin := range []string{systemctlBin(), useraddBin(), testBin(), journalctlBin()} {
		if !filepath.IsAbs(bin) {
			t.Errorf("system binary is not absolute: %q", bin)
		}
	}
	uid := uint32(os.Geteuid())
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "runherd")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/usr/bin/env"); err == nil && !rootOnly("/usr/bin/env") {
		t.Error("expected /usr/bin/env to pass rootOnly")
	}
	if _, err := os.Stat("/bin/sh"); err == nil && !rootOnly("/bin/sh") {
		t.Error("expected /bin/sh to pass rootOnly")
	}
	if uid != 0 && rootOnlyFor(bin, uid) {
		t.Errorf("file under world-writable /tmp passed rootOnlyFor: %s", bin)
	}
	if uid != 0 && rootOnly(bin) {
		t.Errorf("user-owned file passed rootOnly: %s", bin)
	}
	if rootOnlyFor(filepath.Join(tmp, "a", "..", "runherd"), uid) {
		t.Error("path containing .. passed rootOnlyFor")
	}
	if rootOnlyFor(bin+"\x00", uid) {
		t.Error("path containing NUL passed rootOnlyFor")
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(link, link); err != nil {
		t.Fatal(err)
	}
	if rootOnlyFor(link, uid) {
		t.Error("symlink loop passed rootOnlyFor")
	}
}

func TestRemoveService(t *testing.T) {
	setup := func(t *testing.T, r Role) (string, string, string) {
		t.Helper()
		dir := t.TempDir()
		u := filepath.Join(dir, r.name()+".service")
		if err := os.WriteFile(u, []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := filepath.Join(dir, sliceName)
		if r == Agent {
			if err := os.WriteFile(s, []byte("[Slice]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir, u, s
	}

	t.Run("stop failure keeps unit and slice", func(t *testing.T) {
		dir, u, s := setup(t, Agent)
		var calls []string
		err := removeService(t.Context(), Agent, dir, func(_ context.Context, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return errors.New("stop failed")
		}, func(context.Context, Role) (State, error) {
			return State{Detail: "inactive (dead)"}, nil
		})
		if err == nil || !slices.Equal(calls, []string{"stop runherd-agent.service"}) {
			t.Fatalf("got err=%v calls=%v", err, calls)
		}
		if _, statErr := os.Stat(u); statErr != nil {
			t.Errorf("unit removed after stop failure: %v", statErr)
		}
		if _, statErr := os.Stat(s); statErr != nil {
			t.Errorf("slice removed after stop failure: %v", statErr)
		}
	})

	t.Run("still active after stop keeps unit", func(t *testing.T) {
		dir, u, s := setup(t, Agent)
		var calls []string
		err := removeService(t.Context(), Agent, dir, func(_ context.Context, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return nil
		}, func(context.Context, Role) (State, error) {
			return State{Running: true, Detail: "active (running)"}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "still active") || !slices.Equal(calls, []string{"stop runherd-agent.service"}) {
			t.Fatalf("got err=%v calls=%v", err, calls)
		}
		if _, statErr := os.Stat(u); statErr != nil {
			t.Errorf("unit removed while active: %v", statErr)
		}
		if _, statErr := os.Stat(s); statErr != nil {
			t.Errorf("slice removed while active: %v", statErr)
		}
	})

	t.Run("deactivating after stop keeps unit", func(t *testing.T) {
		dir, u, _ := setup(t, Server)
		err := removeService(t.Context(), Server, dir, func(context.Context, ...string) error {
			return nil
		}, func(context.Context, Role) (State, error) {
			return State{Running: false, Detail: "deactivating (stop-sigterm)"}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "deactivating") {
			t.Fatalf("got %v", err)
		}
		if _, statErr := os.Stat(u); statErr != nil {
			t.Errorf("unit removed while deactivating: %v", statErr)
		}
	})

	t.Run("disable failure keeps unit", func(t *testing.T) {
		dir, u, _ := setup(t, Server)
		var calls []string
		err := removeService(t.Context(), Server, dir, func(_ context.Context, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			if args[0] == "disable" {
				return errors.New("disable failed")
			}
			return nil
		}, func(context.Context, Role) (State, error) {
			return State{Detail: "inactive (dead)"}, nil
		})
		if err == nil || !slices.Equal(calls, []string{"stop runherd-server.service", "disable runherd-server.service"}) {
			t.Fatalf("got err=%v calls=%v", err, calls)
		}
		if _, statErr := os.Stat(u); statErr != nil {
			t.Errorf("unit removed after disable failure: %v", statErr)
		}
	})

	t.Run("happy path order", func(t *testing.T) {
		dir, u, s := setup(t, Agent)
		var calls []string
		err := removeService(t.Context(), Agent, dir, func(_ context.Context, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return nil
		}, func(context.Context, Role) (State, error) {
			return State{Detail: "inactive (dead)"}, nil
		})
		want := []string{"stop runherd-agent.service", "disable runherd-agent.service", "daemon-reload"}
		if err != nil || !slices.Equal(calls, want) {
			t.Fatalf("got err=%v calls=%v, want %v", err, calls, want)
		}
		for _, p := range []string{u, s} {
			if _, statErr := os.Stat(p); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("%s still exists: %v", p, statErr)
			}
		}
	})
}

func TestWriteAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runherd-server.service")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(path, []byte("new-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "new-content" {
		t.Fatalf("got %q, %v", got, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("got mode %v, %v", st.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected temp files left behind: %v, %v", entries, err)
	}
}

func TestLetWriteModeNoCreateData(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "unmounted")
	as := &syscall.Credential{Uid: uint32(os.Geteuid()), Gid: uint32(os.Getegid())}
	err := letWriteMode(t.Context(), as, missing, []string{missing}, false)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want ErrNotExist", err)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("letWriteMode created missing data dir on restart: %v", statErr)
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

func TestValidateWritableDirAndAgentSystemDirs(t *testing.T) {
	for _, bad := range []string{
		"/", "/var", "/var/log", "/var/log/", "/var/lib", "/etc", "/home", "/root",
		"/tmp", "/srv", "/mnt", "/opt", "/usr", "/usr/local", "relative/dir",
	} {
		if err := ValidateWritableDir(bad); err == nil {
			t.Errorf("ValidateWritableDir(%q) = nil, want error", bad)
		}
		if _, err := renderUnit("/bin/true", Definition{Role: Agent, Writable: []string{bad}}); err == nil {
			t.Errorf("renderUnit(Agent, %q) = nil, want error", bad)
		}
	}
	good := []string{
		"/var/lib/runherd/agent",
		"/mnt/nvme/vms",
		"/mnt/hdd/cache",
		"/var/log/runherd-agent",
		"/home/alice/vms",
	}
	for _, dir := range good {
		if err := ValidateWritableDir(dir); err != nil {
			t.Errorf("ValidateWritableDir(%q) = %v, want nil", dir, err)
		}
	}
	u, err := renderUnit("/usr/local/bin/runherd", Definition{Role: Agent, Writable: good[:4]})
	if err != nil {
		t.Fatalf("renderUnit(Agent): %v", err)
	}
	if !strings.Contains(u, "ProtectSystem=strict\n") || !strings.Contains(u, "ProtectHome=yes\n") {
		t.Fatalf("expected strict and ProtectHome=yes:\n%s", u)
	}
	for _, dir := range good[:4] {
		if !strings.Contains(u, "RequiresMountsFor="+dir+"\n") || !strings.Contains(u, "ReadWritePaths=-"+dir+"\n") {
			t.Errorf("missing mount/writable entry for %s:\n%s", dir, u)
		}
	}
}

func TestServerSetupOwnerGuards(t *testing.T) {
	if _, _, _, _, ok, err := ServerSetupOwner(t.Context(), Definition{Role: Server}); err != nil || ok {
		t.Fatalf("empty writable: ok=%v err=%v", ok, err)
	}
	for _, dir := range []string{"/home/alice/runherd", "/root/runherd"} {
		if _, _, _, _, _, err := ServerSetupOwner(t.Context(), Definition{Role: Server, Writable: []string{dir}}); err == nil || !strings.Contains(err.Error(), "home directories") {
			t.Errorf("ServerSetupOwner(%q) = %v, want home directory refusal", dir, err)
		}
	}
	if !isDefaultStateDir(stateDir) || !isDefaultStateDir(stateDir+"/") {
		t.Error("expected default stateDir to allow adopt")
	}
	for _, dir := range []string{"/srv/custom", "/var/lib/runherd/../runherd/server", stateDir + "-other"} {
		if isDefaultStateDir(dir) {
			t.Errorf("isDefaultStateDir(%q) = true, want false", dir)
		}
	}
}
