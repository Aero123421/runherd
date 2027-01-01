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
	for _, forbidden := range []string{"LimitMEMLOCK=", "/dev/iommu", "char-vfio-dev"} {
		if strings.Contains(u, forbidden) {
			t.Errorf("non-GPU agent unit unexpectedly contains %q:\n%s", forbidden, u)
		}
	}
	gpuUnit := unit("/bin/true", Definition{Role: Agent, GPU: true, Writable: []string{"/srv/my data"}})
	for _, want := range []string{"LimitMEMLOCK=infinity\n", "DeviceAllow=/dev/iommu rw\n", "DeviceAllow=char-vfio-dev rw\n"} {
		if !strings.Contains(gpuUnit, want) {
			t.Errorf("GPU agent unit missing %q:\n%s", want, gpuUnit)
		}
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

func TestLetReadSkipsSymlinkAndOutside(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	outside := filepath.Join(other, "secret")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "server.yaml")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := letRead(dir, os.Getegid(), []string{link, outside, missing, fifo}); err != nil {
		t.Fatalf("letRead: %v", err)
	}
	st, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("outside symlink target mode changed: %#o", st.Mode().Perm())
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

func TestCheckLinuxRestartAllowed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		out     string
		err     error
		wantErr string
	}{
		{"enabled", "enabled\n", nil, ""},
		{"disabled allowed", "disabled\n", errors.New("exit 1"), ""},
		{"disabled-runtime allowed", "disabled-runtime\n", errors.New("exit 1"), ""},
		{"masked refused", "masked\n", errors.New("exit 1"), "masked"},
		{"masked-runtime refused", "masked-runtime\n", errors.New("exit 1"), "masked-runtime"},
		{"empty with error propagated", "", errors.New("dbus down"), "dbus down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLinuxRestartAllowed(t.Context(), Server, "runherd-server.service", func(context.Context, ...string) (string, error) {
				return tc.out, tc.err
			})
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestInstallLinuxWithRollbackAndPrechecks(t *testing.T) {
	makeBins := func(t *testing.T) (binDir, v1, v2 string) {
		t.Helper()
		tmp := t.TempDir()
		binDir = filepath.Join(tmp, "bin")
		if err := os.Mkdir(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		v1 = filepath.Join(tmp, "v1")
		v2 = filepath.Join(tmp, "v2")
		if err := os.WriteFile(v1, []byte("old-payload"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v2, []byte("new-payload-v2"), 0o755); err != nil {
			t.Fatal(err)
		}
		return binDir, v1, v2
	}

	t.Run("invalid writable dir fails before checkStart, prepServer, and place", func(t *testing.T) {
		called := false
		err := installLinuxWith(t.Context(), Definition{Role: Agent, Writable: []string{"/etc"}, keepStart: true}, linuxInstallDeps{
			unitDir:    t.TempDir(),
			checkStart: func(context.Context, Role, string) error { called = true; return nil },
			prepServer: func(context.Context, Definition) error { called = true; return nil },
			place:      func() (*placedBinary, error) { called = true; return nil, errors.New("should not run") },
			run:        func(context.Context, ...string) error { called = true; return nil },
		})
		if err == nil || called {
			t.Fatalf("got err=%v called=%v, want precheck error without side effects", err, called)
		}
	})

	t.Run("masked restart fails before prepServer and place", func(t *testing.T) {
		called := false
		err := installLinuxWith(t.Context(), Definition{Role: Server, keepStart: true}, linuxInstallDeps{
			unitDir:    t.TempDir(),
			checkStart: func(context.Context, Role, string) error { return errors.New("masked") },
			prepServer: func(context.Context, Definition) error { called = true; return nil },
			place:      func() (*placedBinary, error) { called = true; return nil, errors.New("should not run") },
			run:        func(context.Context, ...string) error { called = true; return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "masked") || called {
			t.Fatalf("got err=%v called=%v", err, called)
		}
	})

	t.Run("prepServer failure stops before place", func(t *testing.T) {
		placed := false
		err := installLinuxWith(t.Context(), Definition{Role: Server}, linuxInstallDeps{
			unitDir:    t.TempDir(),
			prepServer: func(context.Context, Definition) error { return errors.New("acl failed") },
			place:      func() (*placedBinary, error) { placed = true; return nil, nil },
			run:        func(context.Context, ...string) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "acl failed") || placed {
			t.Fatalf("got err=%v placed=%v", err, placed)
		}
	})

	t.Run("restart failure rolls back binary, unit, and slice", func(t *testing.T) {
		binDir, v1, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		slicePath := filepath.Join(unitDir, sliceName)
		if err := os.WriteFile(unitPath, []byte("old-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(slicePath, []byte("old-slice"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		err := installLinuxWith(t.Context(), Definition{Role: Agent, keepStart: true}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(_ context.Context, args ...string) error {
				cmd := strings.Join(args, " ")
				calls = append(calls, cmd)
				if args[0] == "restart" {
					return errors.New("restart failed")
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "restart failed") {
			t.Fatalf("got err=%v", err)
		}
		if got, _ := os.ReadFile(target); string(got) != "old-binary" {
			t.Fatalf("binary not rolled back: %q", got)
		}
		if got, _ := os.ReadFile(unitPath); string(got) != "old-unit" {
			t.Fatalf("unit not rolled back: %q", got)
		}
		if got, _ := os.ReadFile(slicePath); string(got) != "old-slice" {
			t.Fatalf("slice not rolled back: %q", got)
		}
		wantCalls := []string{"daemon-reload", "restart runherd-agent.service", "stop runherd-agent.service", "daemon-reload"}
		if !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
		_ = v1
	})

	t.Run("upgrade restart failure stops, restores previous binary, unit, slice, and restarts active service", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		slicePath := filepath.Join(unitDir, sliceName)
		if err := os.WriteFile(unitPath, []byte("old-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(slicePath, []byte("old-slice"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		restartAttempts := 0
		err := installLinuxWith(t.Context(), Definition{Role: Agent, keepStart: true}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			status: func(context.Context, Role) (State, error) {
				return State{Installed: true, Running: true}, nil
			},
			run: func(_ context.Context, args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == "restart" {
					restartAttempts++
					if restartAttempts == 1 {
						return errors.New("restart failed")
					}
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "restart failed") {
			t.Fatalf("got err=%v", err)
		}
		if got, _ := os.ReadFile(target); string(got) != "old-binary" {
			t.Fatalf("binary = %q, want old-binary", got)
		}
		if got, _ := os.ReadFile(unitPath); string(got) != "old-unit" {
			t.Fatalf("unit = %q, want old-unit", got)
		}
		if got, _ := os.ReadFile(slicePath); string(got) != "old-slice" {
			t.Fatalf("slice = %q, want old-slice", got)
		}
		wantCalls := []string{
			"daemon-reload",
			"restart runherd-agent.service",
			"stop runherd-agent.service",
			"daemon-reload",
			"restart runherd-agent.service",
		}
		if !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
	})

	t.Run("upgrade restart failure with stop error skips destructive rollback and retains backup", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		if err := os.WriteFile(unitPath, []byte("old-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := installLinuxWith(t.Context(), Definition{Role: Agent, keepStart: true}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			status: func(context.Context, Role) (State, error) {
				return State{Installed: true, Running: true}, nil
			},
			run: func(_ context.Context, args ...string) error {
				switch args[0] {
				case "restart":
					return errors.New("restart failed")
				case "stop":
					return errors.New("stop hung")
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "stop hung") || !strings.Contains(err.Error(), "backup retained") {
			t.Fatalf("got err=%v", err)
		}
		if got, _ := os.ReadFile(target); string(got) != "new-payload-v2" {
			t.Fatalf("binary overwritten despite stop failure: %q", got)
		}
		foundBak := false
		entries, _ := os.ReadDir(binDir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".bak") {
				foundBak = true
			}
		}
		if !foundBak {
			t.Error("expected previous binary backup to be retained")
		}
	})

	t.Run("happy path commits binary and drops backup", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := installLinuxWith(t.Context(), Definition{Role: Agent}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(context.Context, ...string) error { return nil },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, _ := os.ReadFile(target); string(got) != "new-payload-v2" {
			t.Fatalf("binary = %q, want new-payload-v2", got)
		}
		entries, err := os.ReadDir(binDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".bak") {
				t.Errorf("leftover backup file: %s", e.Name())
			}
		}
	})

	t.Run("external unit edit is not clobbered during rollback", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		if err := os.WriteFile(unitPath, []byte("old-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := installLinuxWith(t.Context(), Definition{Role: Agent, keepStart: true}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(_ context.Context, args ...string) error {
				if args[0] == "daemon-reload" {
					if werr := os.WriteFile(unitPath, []byte("external-edit"), 0o644); werr != nil {
						return werr
					}
					return errors.New("reload failed")
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "changed externally") {
			t.Fatalf("got err=%v, want external change notice", err)
		}
		if got, _ := os.ReadFile(unitPath); string(got) != "external-edit" {
			t.Fatalf("external unit edit clobbered: %q", got)
		}
	})

	t.Run("happy path commits backup only after settle succeeds", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		var bakDuringSettle bool
		err := installLinuxWith(t.Context(), Definition{Role: Agent}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(context.Context, ...string) error { return nil },
			settle: func(context.Context, Role) error {
				entries, _ := os.ReadDir(binDir)
				for _, e := range entries {
					if strings.HasSuffix(e.Name(), ".bak") {
						bakDuringSettle = true
					}
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bakDuringSettle {
			t.Fatal("backup was deleted before settle ran")
		}
		entries, err := os.ReadDir(binDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".bak") {
				t.Errorf("leftover backup file after settle succeeded: %s", e.Name())
			}
		}
	})

	t.Run("fresh install settle failure stops, removes dangling wants link, unit, slice, and binary", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		wantsDir := filepath.Join(unitDir, "multi-user.target.wants")
		if err := os.MkdirAll(wantsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		slicePath := filepath.Join(unitDir, sliceName)
		wantsPath := filepath.Join(wantsDir, "runherd-agent.service")
		var calls []string
		err := installLinuxWith(t.Context(), Definition{Role: Agent}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(_ context.Context, args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == "enable" {
					return os.Symlink(unitPath, wantsPath)
				}
				// Intentionally do not remove wantsPath on disable to exercise dangling link cleanup.
				return nil
			},
			settle: func(context.Context, Role) error {
				return fmt.Errorf("%w: crashed on init", errDidNotStayUp)
			},
		})
		if !errors.Is(err, errDidNotStayUp) {
			t.Fatalf("got err=%v, want errDidNotStayUp", err)
		}
		wantCalls := []string{
			"daemon-reload",
			"enable runherd-agent.service",
			"restart runherd-agent.service",
			"stop runherd-agent.service",
			"disable runherd-agent.service",
			"daemon-reload",
		}
		if !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
		for _, p := range []string{filepath.Join(binDir, "runherd"), unitPath, slicePath, wantsPath} {
			if _, statErr := os.Lstat(p); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("%s still exists after fresh rollback: %v", p, statErr)
			}
		}
	})

	t.Run("fresh install stop failure skips destructive rollback", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		wantsDir := filepath.Join(unitDir, "multi-user.target.wants")
		if err := os.MkdirAll(wantsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		wantsPath := filepath.Join(wantsDir, "runherd-agent.service")
		err := installLinuxWith(t.Context(), Definition{Role: Agent}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(_ context.Context, args ...string) error {
				if args[0] == "enable" {
					return os.Symlink(unitPath, wantsPath)
				}
				if args[0] == "stop" {
					return errors.New("stop hung")
				}
				return nil
			},
			settle: func(context.Context, Role) error {
				return fmt.Errorf("%w: crashed", errDidNotStayUp)
			},
		})
		if err == nil || !strings.Contains(err.Error(), "stop hung") || !strings.Contains(err.Error(), "left as-is") {
			t.Fatalf("got err=%v", err)
		}
		for _, p := range []string{filepath.Join(binDir, "runherd"), unitPath, wantsPath} {
			if _, statErr := os.Lstat(p); statErr != nil {
				t.Errorf("%s removed despite stop failure: %v", p, statErr)
			}
		}
	})

	t.Run("upgrade settle failure restores previous binary, unit, slice, and restarts active service", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		slicePath := filepath.Join(unitDir, sliceName)
		if err := os.WriteFile(unitPath, []byte("old-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(slicePath, []byte("old-slice"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		err := installLinuxWith(t.Context(), Definition{Role: Agent, keepStart: true}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			status: func(context.Context, Role) (State, error) {
				return State{Installed: true, Running: true}, nil
			},
			run: func(_ context.Context, args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				return nil
			},
			settle: func(context.Context, Role) error {
				return fmt.Errorf("%w: db failed", errDidNotStayUp)
			},
		})
		if !errors.Is(err, errDidNotStayUp) {
			t.Fatalf("got err=%v", err)
		}
		if got, _ := os.ReadFile(target); string(got) != "old-binary" {
			t.Fatalf("binary = %q, want old-binary", got)
		}
		if got, _ := os.ReadFile(unitPath); string(got) != "old-unit" {
			t.Fatalf("unit = %q, want old-unit", got)
		}
		if got, _ := os.ReadFile(slicePath); string(got) != "old-slice" {
			t.Fatalf("slice = %q, want old-slice", got)
		}
		wantCalls := []string{
			"daemon-reload",
			"restart runherd-agent.service",
			"stop runherd-agent.service",
			"daemon-reload",
			"restart runherd-agent.service",
		}
		if !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
	})

	t.Run("upgrade settle status error skips destructive rollback and retains backup", func(t *testing.T) {
		binDir, _, v2 := makeBins(t)
		unitDir := t.TempDir()
		target := filepath.Join(binDir, "runherd")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "runherd-agent.service")
		if err := os.WriteFile(unitPath, []byte("old-unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		err := installLinuxWith(t.Context(), Definition{Role: Agent, keepStart: true}, linuxInstallDeps{
			unitDir: unitDir,
			place: func() (*placedBinary, error) {
				return placeFileManaged(v2, binDir, "runherd", false, 0, true)
			},
			run: func(_ context.Context, args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				return nil
			},
			settle: func(context.Context, Role) error {
				return errors.New("could not check whether the service stayed up: dbus timeout")
			},
		})
		if err == nil || !strings.Contains(err.Error(), "backup retained") {
			t.Fatalf("got err=%v, want backup retained notice", err)
		}
		wantCalls := []string{"daemon-reload", "restart runherd-agent.service"}
		if !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
		if got, _ := os.ReadFile(target); string(got) != "new-payload-v2" {
			t.Fatalf("new binary overwritten on unknown status: %q", got)
		}
		foundBak := false
		entries, _ := os.ReadDir(binDir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".bak") {
				foundBak = true
			}
		}
		if !foundBak {
			t.Error("expected previous binary backup to be retained")
		}
	})

	t.Run("removeDanglingWantsLink ignores unrelated symlink and regular file", func(t *testing.T) {
		dir := t.TempDir()
		unitPath := filepath.Join(dir, "runherd-server.service")
		otherPath := filepath.Join(dir, "other.service")
		wantsDir := filepath.Join(dir, "multi-user.target.wants")
		if err := os.MkdirAll(wantsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(otherPath, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		unrelatedLink := filepath.Join(wantsDir, "unrelated.service")
		if err := os.Symlink(otherPath, unrelatedLink); err != nil {
			t.Fatal(err)
		}
		if err := removeDanglingWantsLink(unrelatedLink, unitPath); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(unrelatedLink); err != nil {
			t.Errorf("unrelated symlink removed: %v", err)
		}
		relLink := filepath.Join(wantsDir, "runherd-server.service")
		if err := os.Symlink("../runherd-server.service", relLink); err != nil {
			t.Fatal(err)
		}
		if err := removeDanglingWantsLink(relLink, unitPath); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(relLink); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("relative dangling wants link not removed: %v", err)
		}
	})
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
