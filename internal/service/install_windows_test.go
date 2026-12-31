//go:build windows

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func TestWaitWith(t *testing.T) {
	t.Run("stopped while expecting running returns error", func(t *testing.T) {
		err := waitWith(
			t.Context(),
			"runherd-agent",
			svc.Running,
			func() (svc.Status, error) {
				return svc.Status{State: svc.Stopped, Win32ExitCode: 1067, ServiceSpecificExitCode: 42}, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "stopped before reaching running") || !strings.Contains(err.Error(), "1067") || !strings.Contains(err.Error(), "42") {
			t.Fatalf("got err=%v, want stopped-before-running error with exit codes", err)
		}
	})

	t.Run("StartPending then Stopped returns error", func(t *testing.T) {
		states := []svc.Status{
			{State: svc.StartPending},
			{State: svc.Stopped, Win32ExitCode: 1},
		}
		i := 0
		err := waitWith(
			t.Context(),
			"runherd-server",
			svc.Running,
			func() (svc.Status, error) {
				st := states[min(i, len(states)-1)]
				i++
				return st, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "stopped before reaching running") {
			t.Fatalf("got err=%v", err)
		}
	})

	t.Run("StartPending then Running succeeds", func(t *testing.T) {
		states := []svc.State{svc.StartPending, svc.StartPending, svc.Running}
		i := 0
		err := waitWith(
			t.Context(),
			"runherd-agent",
			svc.Running,
			func() (svc.Status, error) {
				st := svc.Status{State: states[min(i, len(states)-1)]}
				i++
				return st, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("waiting for Stopped succeeds on Stopped", func(t *testing.T) {
		err := waitWith(
			t.Context(),
			"runherd-agent",
			svc.Stopped,
			func() (svc.Status, error) {
				return svc.Status{State: svc.Stopped}, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("query error propagates", func(t *testing.T) {
		want := errors.New("query failed")
		err := waitWith(
			t.Context(),
			"runherd-agent",
			svc.Running,
			func() (svc.Status, error) { return svc.Status{}, want },
			time.Second,
			5*time.Millisecond,
		)
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	})

	t.Run("timeout waiting for Running", func(t *testing.T) {
		err := waitWith(
			t.Context(),
			"runherd-agent",
			svc.Running,
			func() (svc.Status, error) { return svc.Status{State: svc.StartPending}, nil },
			30*time.Millisecond,
			5*time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "does not react") {
			t.Fatalf("got %v, want timeout error", err)
		}
	})
}

type fakeWinMgr struct {
	events    *[]string
	createErr error
	created   *fakeWinSvc
}

func (f *fakeWinMgr) CreateService(name, _ string, _ mgr.Config, _ ...string) (windowsService, error) {
	*f.events = append(*f.events, "create:"+name)
	if f.createErr != nil {
		return nil, f.createErr
	}
	return f.created, nil
}

func (f *fakeWinMgr) Disconnect() error {
	*f.events = append(*f.events, "mgr.Disconnect")
	return nil
}

type fakeWinSvc struct {
	events    *[]string
	conf      mgr.Config
	state     svc.State
	closed    bool
	delErr    error
	recovErr  error
	updateErr error
	updated   []mgr.Config
}

func (s *fakeWinSvc) Config() (mgr.Config, error) { return s.conf, nil }
func (s *fakeWinSvc) Query() (svc.Status, error)  { return svc.Status{State: s.state}, nil }
func (s *fakeWinSvc) UpdateConfig(c mgr.Config) error {
	*s.events = append(*s.events, "update:"+c.BinaryPathName)
	if s.updateErr != nil {
		return s.updateErr
	}
	s.conf = c
	s.updated = append(s.updated, c)
	return nil
}
func (s *fakeWinSvc) SetRecoveryActions([]mgr.RecoveryAction, uint32) error {
	*s.events = append(*s.events, "setRecovery")
	return s.recovErr
}
func (s *fakeWinSvc) SetRecoveryActionsOnNonCrashFailures(bool) error {
	*s.events = append(*s.events, "setRecoveryNonCrash")
	return nil
}
func (s *fakeWinSvc) Delete() error {
	if s.closed {
		*s.events = append(*s.events, "delete:CLOSED")
		return errors.New("service handle already closed")
	}
	*s.events = append(*s.events, "delete")
	return s.delErr
}
func (s *fakeWinSvc) Close() error {
	s.closed = true
	*s.events = append(*s.events, "s.Close")
	return nil
}

func TestInstallWindowsWithLifecycle(t *testing.T) {
	newPlace := func(t *testing.T, existing bool) (string, *placedBinary, func() string) {
		t.Helper()
		dir := t.TempDir()
		sddls, err := buildPlaceSDDLs()
		if err != nil {
			t.Fatal(err)
		}
		v1 := filepath.Join(t.TempDir(), "v1.exe")
		v2 := filepath.Join(t.TempDir(), "v2.exe")
		if err := os.WriteFile(v1, []byte("old-win-bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v2, []byte("new-win-bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "runherd.exe")
		if existing {
			p1, err := placeFileManagedWithSDDLs(v1, dir, "runherd.exe", sddls, false, true)
			if err != nil {
				t.Fatal(err)
			}
			_ = p1.commit()
		}
		placed, err := placeFileManagedWithSDDLs(v2, dir, "runherd.exe", sddls, false, true)
		if err != nil {
			t.Fatal(err)
		}
		readTarget := func() string {
			b, err := os.ReadFile(target)
			if err != nil {
				return "<missing>"
			}
			return string(b)
		}
		return dir, placed, readTarget
	}

	baseOps := func(events *[]string, m *fakeWinMgr, s *fakeWinSvc, isNew bool, placed *placedBinary, rulePresent *bool) windowsInstallOps {
		return windowsInstallOps{
			validateDirs:     func(Definition, *windows.SID) error { return nil },
			programFiles:     func() (string, error) { return `C:\Program Files`, nil },
			verifyDir:        func(string, string) error { return nil },
			verifyFile:       func(string, string) error { return nil },
			isTrustedProgram: func(string, string) bool { return false },
			firewallPorts:    func(Definition) []string { return []string{"7444"} },
			letUse:           func(context.Context, string, Definition) error { return nil },
			place: func(string, string, func(string) bool) (*placedBinary, error) {
				return placed, nil
			},
			open: func(Role) (windowsMgr, windowsService, error) {
				if isNew {
					return m, nil, ErrNotInstalled
				}
				return m, s, nil
			},
			ruleExists: func(context.Context, Role) bool { return *rulePresent },
			letInPorts: func(_ context.Context, _ Role, _ string, ports []string) error {
				*events = append(*events, "letInPorts")
				if len(ports) > 0 {
					*rulePresent = true
				}
				return nil
			},
			deleteRule: func(context.Context, Role) error {
				*events = append(*events, "deleteRule")
				*rulePresent = false
				return nil
			},
			stop: func(_ context.Context, ws windowsService) error {
				fs := ws.(*fakeWinSvc)
				if fs.closed {
					*events = append(*events, "stop:CLOSED")
					return errors.New("service handle already closed")
				}
				*events = append(*events, "stop")
				return nil
			},
			begin: func(_ context.Context, ws windowsService) error {
				fs := ws.(*fakeWinSvc)
				if fs.closed {
					*events = append(*events, "begin:CLOSED")
					return errors.New("service handle already closed")
				}
				*events = append(*events, "begin")
				return nil
			},
		}
	}

	t.Run("fresh install settle failure stops, deletes service and firewall before s.Close", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, false)
		var events []string
		svcObj := &fakeWinSvc{events: &events}
		mgrObj := &fakeWinMgr{events: &events, created: svcObj}
		rulePresent := false
		ops := baseOps(&events, mgrObj, nil, true, placed, &rulePresent)
		ops.settle = func(context.Context, Role) error {
			events = append(events, "settle")
			return fmt.Errorf("%w: crashed", errDidNotStayUp)
		}

		err := installWindowsWith(t.Context(), Definition{Role: Agent}, ops)
		if !errors.Is(err, errDidNotStayUp) {
			t.Fatalf("got err=%v, want errDidNotStayUp", err)
		}
		want := []string{
			"create:runherd-agent",
			"setRecovery",
			"setRecoveryNonCrash",
			"letInPorts",
			"begin",
			"settle",
			"stop",
			"delete",
			"deleteRule",
			"s.Close",
			"mgr.Disconnect",
		}
		if !slices.Equal(events, want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
		if got := readTarget(); got != "<missing>" {
			t.Fatalf("new binary survived fresh rollback: %q", got)
		}
	})

	t.Run("fresh install preserves pre-existing firewall rule on rollback", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, false)
		var events []string
		svcObj := &fakeWinSvc{events: &events}
		mgrObj := &fakeWinMgr{events: &events, created: svcObj}
		rulePresent := true
		ops := baseOps(&events, mgrObj, nil, true, placed, &rulePresent)
		ops.begin = func(context.Context, windowsService) error {
			events = append(events, "begin:fail")
			return errors.New("stopped before reaching running")
		}

		err := installWindowsWith(t.Context(), Definition{Role: Agent}, ops)
		if err == nil {
			t.Fatal("expected error")
		}
		if slices.Contains(events, "deleteRule") {
			t.Fatalf("pre-existing firewall rule deleted: %v", events)
		}
		if !rulePresent {
			t.Fatal("pre-existing firewall rule cleared")
		}
		if got := readTarget(); got != "<missing>" {
			t.Fatalf("new binary survived fresh rollback: %q", got)
		}
	})

	t.Run("CreateService failure does not touch unrelated service or firewall", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, false)
		var events []string
		mgrObj := &fakeWinMgr{events: &events, createErr: windows.ERROR_SERVICE_EXISTS}
		rulePresent := false
		ops := baseOps(&events, mgrObj, nil, true, placed, &rulePresent)

		err := installWindowsWith(t.Context(), Definition{Role: Agent}, ops)
		if !errors.Is(err, windows.ERROR_SERVICE_EXISTS) {
			t.Fatalf("got err=%v", err)
		}
		want := []string{"create:runherd-agent", "mgr.Disconnect"}
		if !slices.Equal(events, want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
		if got := readTarget(); got != "<missing>" {
			t.Fatalf("new binary survived rollback: %q", got)
		}
	})

	t.Run("fresh install stop failure keeps service, firewall, and binary", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, false)
		var events []string
		svcObj := &fakeWinSvc{events: &events}
		mgrObj := &fakeWinMgr{events: &events, created: svcObj}
		rulePresent := false
		ops := baseOps(&events, mgrObj, nil, true, placed, &rulePresent)
		ops.stop = func(context.Context, windowsService) error {
			events = append(events, "stop:fail")
			return errors.New("stuck in StartPending")
		}
		ops.settle = func(context.Context, Role) error {
			return fmt.Errorf("%w: crashed", errDidNotStayUp)
		}

		err := installWindowsWith(t.Context(), Definition{Role: Agent}, ops)
		if err == nil || !strings.Contains(err.Error(), "stuck in StartPending") {
			t.Fatalf("got err=%v", err)
		}
		if slices.Contains(events, "delete") || slices.Contains(events, "deleteRule") {
			t.Fatalf("service or firewall deleted after stop failed: %v", events)
		}
		if got := readTarget(); got != "new-win-bin" {
			t.Fatalf("binary removed after stop failed: %q", got)
		}
	})

	t.Run("fresh install Delete failure keeps firewall and binary", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, false)
		var events []string
		svcObj := &fakeWinSvc{events: &events, delErr: errors.New("marked for delete")}
		mgrObj := &fakeWinMgr{events: &events, created: svcObj}
		rulePresent := false
		ops := baseOps(&events, mgrObj, nil, true, placed, &rulePresent)
		ops.settle = func(context.Context, Role) error {
			return fmt.Errorf("%w: crashed", errDidNotStayUp)
		}

		err := installWindowsWith(t.Context(), Definition{Role: Agent}, ops)
		if err == nil || !strings.Contains(err.Error(), "marked for delete") {
			t.Fatalf("got err=%v", err)
		}
		if slices.Contains(events, "deleteRule") {
			t.Fatalf("firewall deleted after Delete failed: %v", events)
		}
		if got := readTarget(); got != "new-win-bin" {
			t.Fatalf("binary removed while SCM service still exists: %q", got)
		}
	})

	t.Run("upgrade commits backup only after settle succeeds", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, true)
		backup := placed.backupPath
		var events []string
		svcObj := &fakeWinSvc{events: &events, state: svc.Running, conf: mgr.Config{BinaryPathName: `C:\old.exe`}}
		mgrObj := &fakeWinMgr{events: &events}
		rulePresent := true
		ops := baseOps(&events, mgrObj, svcObj, false, placed, &rulePresent)
		bakDuringSettle := false
		ops.settle = func(context.Context, Role) error {
			if _, err := os.Stat(backup); err == nil {
				bakDuringSettle = true
			}
			return nil
		}

		if err := installWindowsWith(t.Context(), Definition{Role: Agent, keepStart: true}, ops); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bakDuringSettle {
			t.Fatal("backup was deleted before settle ran")
		}
		if _, err := os.Stat(backup); !os.IsNotExist(err) {
			t.Errorf("backup still exists after settle succeeded: %v", err)
		}
		if got := readTarget(); got != "new-win-bin" {
			t.Fatalf("target = %q, want new-win-bin", got)
		}
	})

	t.Run("upgrade settle failure stops, restores binary and config, and restarts previous service", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, true)
		var events []string
		oldConf := mgr.Config{BinaryPathName: `C:\old\runherd.exe agent`, StartType: mgr.StartAutomatic}
		svcObj := &fakeWinSvc{events: &events, state: svc.Running, conf: oldConf}
		mgrObj := &fakeWinMgr{events: &events}
		rulePresent := true
		ops := baseOps(&events, mgrObj, svcObj, false, placed, &rulePresent)
		ops.settle = func(context.Context, Role) error {
			events = append(events, "settle")
			return fmt.Errorf("%w: db error", errDidNotStayUp)
		}

		err := installWindowsWith(t.Context(), Definition{Role: Agent, keepStart: true}, ops)
		if !errors.Is(err, errDidNotStayUp) {
			t.Fatalf("got err=%v", err)
		}
		if got := readTarget(); got != "old-win-bin" {
			t.Fatalf("binary not restored: %q", got)
		}
		if svcObj.conf.BinaryPathName != oldConf.BinaryPathName {
			t.Fatalf("config not restored: got %q, want %q", svcObj.conf.BinaryPathName, oldConf.BinaryPathName)
		}
		stopIdx := slices.IndexFunc(events[slices.Index(events, "settle"):], func(s string) bool { return s == "stop" })
		if stopIdx < 0 {
			t.Fatalf("expected rollback stop after settle failure: %v", events)
		}
		if events[len(events)-3] != "begin" || events[len(events)-2] != "s.Close" || events[len(events)-1] != "mgr.Disconnect" {
			t.Fatalf("unexpected rollback tail events: %v", events)
		}
	})

	t.Run("upgrade settle status error skips destructive rollback and retains backup", func(t *testing.T) {
		_, placed, readTarget := newPlace(t, true)
		backup := placed.backupPath
		var events []string
		oldConf := mgr.Config{BinaryPathName: `C:\old\runherd.exe agent`, StartType: mgr.StartAutomatic}
		svcObj := &fakeWinSvc{events: &events, state: svc.Running, conf: oldConf}
		mgrObj := &fakeWinMgr{events: &events}
		rulePresent := true
		ops := baseOps(&events, mgrObj, svcObj, false, placed, &rulePresent)
		ops.settle = func(context.Context, Role) error {
			return errors.New("could not check whether the service stayed up: scm busy")
		}

		err := installWindowsWith(t.Context(), Definition{Role: Agent, keepStart: true}, ops)
		if err == nil || !strings.Contains(err.Error(), "backup retained") {
			t.Fatalf("got err=%v", err)
		}
		if got := readTarget(); got != "new-win-bin" {
			t.Fatalf("binary overwritten despite unknown status: %q", got)
		}
		if _, statErr := os.Stat(backup); statErr != nil {
			t.Fatalf("backup removed despite unknown status: %v", statErr)
		}
	})
}

func TestIsStalePlaceArtifactAndCleanup(t *testing.T) {
	yes := []string{
		"runherd.exe.1234567890.0123abcd.old",
		"runherd.exe.1234567890.0123abcd.failed",
		"RUNHERD.EXE.42.ABCDEF01.FAILED",
	}
	for _, name := range yes {
		if !isStalePlaceArtifact(name, "runherd.exe") {
			t.Errorf("isStalePlaceArtifact(%q) = false, want true", name)
		}
	}
	no := []string{
		"runherd.exe",
		"runherd.exe.new",
		"runherd.exe.custom.old",
		"runherd.exe.custom.failed",
		"runherd.exe.123.short.failed",
		"runherd.exe.abc.01234567.old",
		"runherd.exe.123.0123456g.failed",
		"other.exe.123.01234567.old",
	}
	for _, name := range no {
		if isStalePlaceArtifact(name, "runherd.exe") {
			t.Errorf("isStalePlaceArtifact(%q) = true, want false", name)
		}
	}

	dir := t.TempDir()
	staleOld := filepath.Join(dir, "runherd.exe.12345.deadbeef.old")
	staleFailed := filepath.Join(dir, "runherd.exe.12345.cafebabe.failed")
	keepNew := filepath.Join(dir, "runherd.exe.new")
	keepCustom := filepath.Join(dir, "runherd.exe.custom.failed")
	for _, p := range []string{staleOld, staleFailed, keepNew, keepCustom} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cleanupOldFiles(dir, "runherd.exe")
	for _, p := range []string{staleOld, staleFailed} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale artifact not cleaned: %s (%v)", p, err)
		}
	}
	for _, p := range []string{keepNew, keepCustom} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unrelated file removed: %s (%v)", p, err)
		}
	}
}

func TestShouldDropPersonalSIDAndInheritedSID(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1-2-3-500")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID("runherd-server")
	mustACL := func(sddl string) *windows.ACL {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("parse %q: %v", sddl, err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatalf("dacl %q: %v", sddl, err)
		}
		return acl
	}

	// Unprotected file with SY, BA (full access), and explicit personal ACE drops personal SID.
	fileWithBA := mustACL("D:(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + adminSID.String() + ")")
	if !shouldDropPersonalSID(true, adminSID, svcSID, svcSID, fileWithBA, false) {
		t.Error("expected elevated personal SID to be dropped on unprotected file with BA full access")
	}
	if shouldDropPersonalSID(false, adminSID, svcSID, svcSID, fileWithBA, false) {
		t.Error("non-elevated call must not drop personal SID")
	}
	if aclHasInheritedSID(fileWithBA, adminSID) {
		t.Error("explicit personal ACE reported as inherited")
	}

	// Unprotected file without BA full access must not drop personal SID.
	fileNoBA := mustACL("D:(A;;FA;;;SY)(A;;FA;;;" + adminSID.String() + ")")
	if shouldDropPersonalSID(true, adminSID, svcSID, svcSID, fileNoBA, false) {
		t.Error("dropped personal SID without BA full access")
	}

	// Inherited personal ACE is detected so grantHandle protects the file DACL before revoking it.
	fileInherited := mustACL("D:(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;" + adminSID.String() + ")")
	if !aclHasInheritedSID(fileInherited, adminSID) {
		t.Error("expected inherited personal ACE to be detected")
	}
	if !shouldDropPersonalSID(true, adminSID, svcSID, svcSID, fileInherited, false) {
		t.Error("expected inherited personal SID on unprotected file with BA full access to be dropped")
	}

	// Well-known BA/SY or grantSID/serviceSID are never dropped.
	baSID, _ := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if shouldDropPersonalSID(true, baSID, svcSID, svcSID, fileWithBA, false) {
		t.Error("BA SID must not be dropped")
	}
	if shouldDropPersonalSID(true, svcSID, svcSID, svcSID, fileWithBA, false) {
		t.Error("grant SID must not be dropped")
	}
}

func TestBeginWithTimeoutAndLogonErrors(t *testing.T) {
	t.Run("1053 timeout directs to log and Event Viewer", func(t *testing.T) {
		err := beginWith(
			"runherd-server",
			func() error { return windows.ERROR_SERVICE_REQUEST_TIMEOUT },
			func() error { t.Fatal("waitFn called"); return nil },
		)
		if !errors.Is(err, windows.ERROR_SERVICE_REQUEST_TIMEOUT) {
			t.Fatalf("err = %v, want ERROR_SERVICE_REQUEST_TIMEOUT", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "Windows Event Viewer") || !strings.Contains(msg, LogFile(Server)) {
			t.Fatalf("unexpected 1053 hint: %q", msg)
		}
	})

	t.Run("1069 logon failed keeps ALL SERVICES guidance", func(t *testing.T) {
		err := beginWith(
			"runherd-server",
			func() error { return windows.ERROR_SERVICE_LOGON_FAILED },
			func() error { t.Fatal("waitFn called"); return nil },
		)
		if !errors.Is(err, windows.ERROR_SERVICE_LOGON_FAILED) || !strings.Contains(err.Error(), `NT SERVICE\ALL SERVICES`) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("waitWith wraps errStoppedBeforeRunning", func(t *testing.T) {
		err := waitWith(
			t.Context(),
			"runherd-server",
			svc.Running,
			func() (svc.Status, error) {
				return svc.Status{State: svc.Stopped, Win32ExitCode: 1066, ServiceSpecificExitCode: 1}, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if !errors.Is(err, errStoppedBeforeRunning) {
			t.Fatalf("err = %v, want errStoppedBeforeRunning", err)
		}
	})
}

func TestHandlerExecuteReportsFailure(t *testing.T) {
	t.Run("reports error before returning service failure", func(t *testing.T) {
		wantErr := errors.New("open service log failed")
		var gotName string
		var gotErr error
		h := &handler{
			name: "runherd-server",
			fn:   func(context.Context) error { return wantErr },
			report: func(name string, err error) {
				gotName = name
				gotErr = err
			},
		}
		reqs := make(chan svc.ChangeRequest)
		statuses := make(chan svc.Status, 4)
		svcErr, code := h.Execute(nil, reqs, statuses)
		if !svcErr || code != 1 {
			t.Fatalf("Execute = (%v, %d), want (true, 1)", svcErr, code)
		}
		if gotName != "runherd-server" || !errors.Is(gotErr, wantErr) {
			t.Fatalf("report(%q, %v), want (runherd-server, %v)", gotName, gotErr, wantErr)
		}
	})

	t.Run("does not report on clean exit", func(t *testing.T) {
		reported := false
		h := &handler{
			name:   "runherd-server",
			fn:     func(context.Context) error { return nil },
			report: func(string, error) { reported = true },
		}
		reqs := make(chan svc.ChangeRequest)
		statuses := make(chan svc.Status, 4)
		svcErr, code := h.Execute(nil, reqs, statuses)
		if svcErr || code != 0 || reported {
			t.Fatalf("Execute = (%v, %d) reported=%v", svcErr, code, reported)
		}
	})
}

func TestServiceEventSummary(t *testing.T) {
	err := fmt.Errorf("private setting: %w", &os.PathError{Op: "open", Path: LogFile(Server), Err: windows.ERROR_ACCESS_DENIED})
	if got := serviceEventSummary("runherd-server", err); got != "Runherd log file failure (Windows error 5)." {
		t.Fatal(got)
	}
	err = &os.PathError{Op: "open", Path: "private path", Err: errors.New("private detail")}
	if got := serviceEventSummary("runherd-server", err); got != "Runherd file system failure. Check the service log." {
		t.Fatal(got)
	}
}
