//go:build windows

package server

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/private"
)

func mustSID(t *testing.T, s string) *windows.SID {
	t.Helper()
	sid, err := windows.StringToSid(s)
	if err != nil {
		t.Fatalf("StringToSid(%q): %v", s, err)
	}
	return sid
}

func mustSD(t *testing.T, sddl string) *windows.SECURITY_DESCRIPTOR {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
	}
	return sd
}

func TestAdminSocketWindowsFailClosed(t *testing.T) {
	me := mustSID(t, "S-1-5-21-1000-2000-3000-1001")
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := adminVerifyPeer(a, `C:\nonexistent\admin.sock`, windows.ByHandleFileInformation{}, me); err == nil {
		t.Fatal("expected non-unix connection to fail closed")
	}

	called := false
	h := adminSocketHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("code=%d called=%v; want 401 and handler not called", rec.Code, called)
	}
}

func TestAdminSocketWindowsPeerPID(t *testing.T) {
	dir := clienttest.SocketDir(t)
	if err := private.Own(dir); err != nil {
		t.Fatal(err)
	}
	l, err := adminListen(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a := l.(*adminListener)
	unix := a.Listener.(*net.UnixListener)
	if err := unix.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	client, err := net.DialTimeout("unix", filepath.Join(dir, adminSocketName), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c, err := unix.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if pid, err := adminWindowsPeerPID(c); err != nil || pid != uint32(os.Getpid()) {
		t.Fatalf("peer PID = %d, want %d, error = %v", pid, os.Getpid(), err)
	}
	if name, err := a.verify(c); err != nil || name == "" {
		t.Fatalf("local peer = %q, error = %v", name, err)
	}
}

func TestAdminSocketWindowsPeerPIDResult(t *testing.T) {
	for _, tc := range []struct {
		pid, returned uint32
		err           error
		want          uint32
	}{
		{42, 4, nil, 42},
		{42, 0, nil, 42},
		{0, 0, nil, 0},
		{0, 4, nil, 0},
		{42, 2, nil, 0},
		{42, 8, nil, 0},
		{42, 0, windows.ERROR_ACCESS_DENIED, 0},
		{42, 4, windows.ERROR_INVALID_HANDLE, 0},
	} {
		got, err := adminWindowsPeerPIDResult(tc.pid, tc.returned, tc.err)
		if got != tc.want || (err != nil) != (tc.want == 0) || (tc.err != nil && !errors.Is(err, tc.err)) {
			t.Errorf("pid=%d bytes=%d err=%v: got (%d, %v), want pid %d", tc.pid, tc.returned, tc.err, got, err, tc.want)
		}
	}
}

func TestAdminSocketWindowsPeerVerification(t *testing.T) {
	svcSID := adminWindowsVirtualServiceSID(adminWindowsServiceName)
	otherSID := mustSID(t, "S-1-5-21-1000-2000-3000-1002")
	adminUserSID := mustSID(t, "S-1-5-21-1000-2000-3000-500")
	systemSID := mustSID(t, "S-1-5-18")

	baseOps := func(pid uint32) adminWindowsPeerOps {
		return adminWindowsPeerOps{
			getPeerPID:      func(net.Conn) (uint32, error) { return pid, nil },
			openProcess:     func(uint32) (windows.Handle, error) { return windows.Handle(1), nil },
			openToken:       func(windows.Handle) (windows.Token, error) { return windows.Token(1), nil },
			closeHandle:     func(windows.Handle) error { return nil },
			closeToken:      func(windows.Token) error { return nil },
			getTokenUser:    func(windows.Token) (*windows.SID, error) { return svcSID, nil },
			hasEnabledAdmin: func(windows.Token) (bool, error) { return false, nil },
			accountName:     func(sid *windows.SID) string { return "acct:" + sid.String() },
			verifyACL:       func() error { return nil },
		}
	}

	t.Run("same service account allowed", func(t *testing.T) {
		ops := baseOps(42)
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err != nil || peer != "acct:"+svcSID.String() {
			t.Fatalf("peer=%q err=%v; want service account", peer, err)
		}
	})

	t.Run("SYSTEM allowed", func(t *testing.T) {
		ops := baseOps(42)
		ops.getTokenUser = func(windows.Token) (*windows.SID, error) { return systemSID, nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err != nil || peer != "acct:"+systemSID.String() {
			t.Fatalf("peer=%q err=%v; want SYSTEM", peer, err)
		}
	})

	t.Run("enabled Administrators group allowed", func(t *testing.T) {
		ops := baseOps(42)
		ops.getTokenUser = func(windows.Token) (*windows.SID, error) { return adminUserSID, nil }
		ops.hasEnabledAdmin = func(windows.Token) (bool, error) { return true, nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err != nil || peer != "acct:"+adminUserSID.String() {
			t.Fatalf("peer=%q err=%v; want elevated admin", peer, err)
		}
	})

	t.Run("untrusted peer rejected without ACL fallback", func(t *testing.T) {
		aclCalled := false
		ops := baseOps(42)
		ops.getTokenUser = func(windows.Token) (*windows.SID, error) { return otherSID, nil }
		ops.hasEnabledAdmin = func(windows.Token) (bool, error) { return false, nil }
		ops.verifyACL = func() error { aclCalled = true; return nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err == nil || peer != "" || aclCalled {
			t.Fatalf("peer=%q err=%v aclCalled=%v; want rejection without ACL fallback", peer, err, aclCalled)
		}
	})

	t.Run("OpenProcess ACCESS_DENIED accepted when socket ACL re-verified", func(t *testing.T) {
		aclCalled := false
		ops := baseOps(777)
		ops.openProcess = func(uint32) (windows.Handle, error) { return 0, windows.ERROR_ACCESS_DENIED }
		ops.verifyACL = func() error { aclCalled = true; return nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err != nil || peer != "acl-verified:pid=777" || !aclCalled {
			t.Fatalf("peer=%q err=%v aclCalled=%v; want acl-verified:pid=777", peer, err, aclCalled)
		}
	})

	t.Run("OpenProcessToken ACCESS_DENIED accepted when socket ACL re-verified", func(t *testing.T) {
		aclCalled := false
		ops := baseOps(888)
		ops.openToken = func(windows.Handle) (windows.Token, error) { return 0, windows.ERROR_ACCESS_DENIED }
		ops.verifyACL = func() error { aclCalled = true; return nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err != nil || peer != "acl-verified:pid=888" || !aclCalled {
			t.Fatalf("peer=%q err=%v aclCalled=%v; want acl-verified:pid=888", peer, err, aclCalled)
		}
	})

	t.Run("OpenProcess ACCESS_DENIED fails closed when socket ACL widened", func(t *testing.T) {
		ops := baseOps(777)
		ops.openProcess = func(uint32) (windows.Handle, error) { return 0, windows.ERROR_ACCESS_DENIED }
		ops.verifyACL = func() error { return errors.New("grants access to an untrusted account") }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err == nil || peer != "" || !strings.Contains(err.Error(), "socket ACL re-verification failed") {
			t.Fatalf("peer=%q err=%v; want ACL re-verification failure", peer, err)
		}
	})

	t.Run("OpenProcessToken ACCESS_DENIED fails closed when socket ACL fails", func(t *testing.T) {
		ops := baseOps(888)
		ops.openToken = func(windows.Handle) (windows.Token, error) { return 0, windows.ERROR_ACCESS_DENIED }
		ops.verifyACL = func() error { return errors.New("identity changed") }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err == nil || peer != "" || !strings.Contains(err.Error(), "socket ACL re-verification failed") {
			t.Fatalf("peer=%q err=%v; want ACL re-verification failure", peer, err)
		}
	})

	t.Run("OpenProcess non-ACCESS_DENIED error fails closed without ACL fallback", func(t *testing.T) {
		aclCalled := false
		ops := baseOps(42)
		ops.openProcess = func(uint32) (windows.Handle, error) { return 0, windows.ERROR_INVALID_PARAMETER }
		ops.verifyACL = func() error { aclCalled = true; return nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err == nil || peer != "" || aclCalled {
			t.Fatalf("peer=%q err=%v aclCalled=%v; want rejection without ACL fallback", peer, err, aclCalled)
		}
	})

	t.Run("OpenProcessToken non-ACCESS_DENIED error fails closed without ACL fallback", func(t *testing.T) {
		aclCalled := false
		ops := baseOps(42)
		ops.openToken = func(windows.Handle) (windows.Token, error) { return 0, windows.ERROR_INVALID_HANDLE }
		ops.verifyACL = func() error { aclCalled = true; return nil }
		peer, err := adminVerifyPeerWindowsWith(nil, svcSID, ops)
		if err == nil || peer != "" || aclCalled {
			t.Fatalf("peer=%q err=%v aclCalled=%v; want rejection without ACL fallback", peer, err, aclCalled)
		}
	})

	t.Run("peer PID failure or zero PID fails closed without fallback", func(t *testing.T) {
		aclCalled := false
		ops := baseOps(0)
		ops.verifyACL = func() error { aclCalled = true; return nil }
		if _, err := adminVerifyPeerWindowsWith(nil, svcSID, ops); err == nil || aclCalled {
			t.Fatalf("zero PID: err=%v aclCalled=%v; want rejection", err, aclCalled)
		}
		ops.getPeerPID = func(net.Conn) (uint32, error) { return 0, errors.New("ioctl failed") }
		if _, err := adminVerifyPeerWindowsWith(nil, svcSID, ops); err == nil || aclCalled {
			t.Fatalf("pid error: err=%v aclCalled=%v; want rejection", err, aclCalled)
		}
	})

	t.Run("token user and group inspection errors fail closed", func(t *testing.T) {
		ops := baseOps(42)
		ops.getTokenUser = func(windows.Token) (*windows.SID, error) { return nil, errors.New("boom") }
		if _, err := adminVerifyPeerWindowsWith(nil, svcSID, ops); err == nil {
			t.Fatal("expected error when getTokenUser fails")
		}
		ops = baseOps(42)
		ops.getTokenUser = func(windows.Token) (*windows.SID, error) { return otherSID, nil }
		ops.hasEnabledAdmin = func(windows.Token) (bool, error) { return false, errors.New("groups boom") }
		if _, err := adminVerifyPeerWindowsWith(nil, svcSID, ops); err == nil {
			t.Fatal("expected error when hasEnabledAdmin fails")
		}
	})
}

func TestAdminSocketWindowsDACLAndIdentity(t *testing.T) {
	me := mustSID(t, "S-1-5-21-1000-2000-3000-500")
	svcSID := adminWindowsVirtualServiceSID(adminWindowsServiceName)
	other := "S-1-5-21-1000-2000-3000-1009"

	ownOwners, err := adminWindowsAllowedSIDs(me, false, nil)
	if err != nil {
		t.Fatalf("adminWindowsAllowedSIDs: %v", err)
	}
	dirOwners, err := adminWindowsAllowedSIDs(me, false, []*windows.SID{svcSID})
	if err != nil {
		t.Fatalf("adminWindowsAllowedSIDs(dir owners): %v", err)
	}
	dirAllowed, err := adminWindowsAllowedSIDs(me, true, []*windows.SID{svcSID})
	if err != nil {
		t.Fatalf("adminWindowsAllowedSIDs(dir): %v", err)
	}

	t.Run("socket ACL accepts strictly protected SY BA me", func(t *testing.T) {
		sd := mustSD(t, "O:BA"+adminSocketAdminsSDDL+"(A;;FA;;;"+me.String()+")")
		if err := adminWindowsCheckProtectedDACL(sd, `C:\test\admin.sock`, ownOwners, ownOwners); err != nil {
			t.Fatalf("expected valid socket DACL, got %v", err)
		}
	})

	t.Run("socket ACL rejects widened, unprotected, empty, null, deny, and untrusted owner", func(t *testing.T) {
		cases := []struct {
			name string
			sddl string
		}{
			{"everyone", "O:BA" + adminSocketAdminsSDDL + "(A;;FA;;;WD)"},
			{"authenticated users", "O:BA" + adminSocketAdminsSDDL + "(A;;FA;;;AU)"},
			{"extra user", "O:BA" + adminSocketAdminsSDDL + "(A;;FA;;;" + other + ")"},
			{"creator owner rights on socket", "O:BA" + adminSocketAdminsSDDL + "(A;;FA;;;OW)"},
			{"service SID when me is admin", "O:BA" + adminSocketAdminsSDDL + "(A;;FA;;;" + svcSID.String() + ")"},
			{"unprotected", "O:BAD:(A;;FA;;;SY)(A;;FA;;;BA)"},
			{"empty", "O:BAD:P"},
			{"null", "O:BAD:"},
			{"deny ACE", "O:BAD:P(D;;FA;;;WD)(A;;FA;;;SY)(A;;FA;;;BA)"},
			{"untrusted owner", "O:" + other + adminSocketAdminsSDDL},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sd := mustSD(t, tc.sddl)
				if err := adminWindowsCheckProtectedDACL(sd, `C:\test\admin.sock`, ownOwners, ownOwners); err == nil {
					t.Fatalf("case %s (%s): expected error, got nil", tc.name, tc.sddl)
				}
			})
		}
	})

	t.Run("directory ACL accepts service account owner and ACE plus OW", func(t *testing.T) {
		sd := mustSD(t, "O:"+svcSID.String()+"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;FA;;;"+svcSID.String()+")")
		if err := adminWindowsCheckProtectedDACL(sd, `C:\test`, dirAllowed, dirOwners); err != nil {
			t.Fatalf("expected valid service DataDir DACL, got %v", err)
		}
	})

	t.Run("fresh elevated setup directory accepted by service identity, personal SID rejected", func(t *testing.T) {
		svcDirOwners, err := adminWindowsAllowedSIDs(svcSID, false, []*windows.SID{svcSID})
		if err != nil {
			t.Fatalf("adminWindowsAllowedSIDs(svc dir owners): %v", err)
		}
		svcDirAllowed, err := adminWindowsAllowedSIDs(svcSID, true, []*windows.SID{svcSID})
		if err != nil {
			t.Fatalf("adminWindowsAllowedSIDs(svc dir allowed): %v", err)
		}
		fresh := mustSD(t, "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;"+svcSID.String()+")")
		if err := adminWindowsCheckProtectedDACL(fresh, `C:\test`, svcDirAllowed, svcDirOwners); err != nil {
			t.Fatalf("fresh elevated setup dir rejected by service identity: %v", err)
		}
		legacyOW := mustSD(t, "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;FA;;;"+svcSID.String()+")")
		if err := adminWindowsCheckProtectedDACL(legacyOW, `C:\test`, svcDirAllowed, svcDirOwners); err != nil {
			t.Fatalf("legacy OW dir rejected by service identity: %v", err)
		}
		legacyPersonal := mustSD(t, "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;"+me.String()+")(A;OICI;FA;;;"+svcSID.String()+")")
		if err := adminWindowsCheckProtectedDACL(legacyPersonal, `C:\test`, svcDirAllowed, svcDirOwners); err == nil {
			t.Fatal("service identity accepted dir granting elevated admin personal SID")
		}
		owOwner := mustSD(t, "O:S-1-3-4D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)")
		if err := adminWindowsCheckProtectedDACL(owOwner, `C:\test`, svcDirAllowed, svcDirOwners); err == nil {
			t.Fatal("service identity accepted dir owned by OWNER RIGHTS")
		}
	})

	t.Run("elevated socket SDDL omits personal SID while unprivileged preserves it", func(t *testing.T) {
		elevSDDL := adminSocketSDDLFor(me, true)
		if elevSDDL != "O:BA"+adminSocketAdminsSDDL {
			t.Fatalf("adminSocketSDDLFor(admin, elevated) = %q, want %q", elevSDDL, "O:BA"+adminSocketAdminsSDDL)
		}
		if strings.Contains(elevSDDL, me.String()) {
			t.Fatalf("elevated socket SDDL leaked personal SID: %s", elevSDDL)
		}
		elevOwners, err := adminWindowsSocketAllowedSIDs(me, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(elevOwners) != 2 || adminWindowsHasSID(elevOwners, me) {
			t.Fatalf("elevated socket allowed SIDs leaked personal SID: %v", elevOwners)
		}
		unelevSDDL := adminSocketSDDLFor(me, false)
		if unelevSDDL != adminSocketAdminsSDDL+"(A;;FA;;;"+me.String()+")" {
			t.Fatalf("adminSocketSDDLFor(user, unprivileged) = %q", unelevSDDL)
		}
		unelevOwners, err := adminWindowsSocketAllowedSIDs(me, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(unelevOwners) != 3 || !adminWindowsHasSID(unelevOwners, me) {
			t.Fatalf("unprivileged socket allowed SIDs missing user SID: %v", unelevOwners)
		}
	})

	t.Run("file identity checks", func(t *testing.T) {
		var zero windows.ByHandleFileInformation
		if adminWindowsHasFileID(zero) {
			t.Fatal("zero identity should be invalid")
		}
		id := windows.ByHandleFileInformation{VolumeSerialNumber: 1, FileIndexHigh: 2, FileIndexLow: 3}
		if !adminWindowsSameFileID(id, id) {
			t.Fatal("identical file IDs should match")
		}
		for _, otherID := range []windows.ByHandleFileInformation{
			{VolumeSerialNumber: 9, FileIndexHigh: 2, FileIndexLow: 3},
			{VolumeSerialNumber: 1, FileIndexHigh: 9, FileIndexLow: 3},
			{VolumeSerialNumber: 1, FileIndexHigh: 2, FileIndexLow: 9},
		} {
			if adminWindowsSameFileID(id, otherID) {
				t.Fatalf("expected mismatch for %+v", otherID)
			}
		}
	})
}

func TestAdminSocketWindowsListenSafeguards(t *testing.T) {
	dir := clienttest.SocketDir(t)
	if err := private.Own(dir); err != nil {
		t.Fatalf("private.Own: %v", err)
	}
	p := filepath.Join(dir, adminSocketName)

	t.Run("rejects regular file without deleting it", func(t *testing.T) {
		if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		defer os.Remove(p)
		if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "not an AF_UNIX socket") {
			t.Fatalf("regular file err = %v; want not an AF_UNIX socket", err)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != "keep" {
			t.Fatalf("regular file changed: %q, %v", b, err)
		}
	})

	t.Run("rejects directory with clear message without deleting it", func(t *testing.T) {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		defer os.Remove(p)
		if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "is a directory, not a socket") {
			t.Fatalf("directory err = %v; want is a directory, not a socket", err)
		}
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			t.Fatalf("directory removed or changed: %v, %v", info, err)
		}
	})

	t.Run("close preserves replaced file", func(t *testing.T) {
		l, err := adminListen(t.Context(), dir)
		if err != nil {
			t.Fatalf("adminListen: %v", err)
		}
		if err := os.Remove(p); err != nil {
			_ = l.Close()
			t.Fatalf("Remove: %v", err)
		}
		if err := os.WriteFile(p, []byte("replacement"), 0o600); err != nil {
			_ = l.Close()
			t.Fatalf("WriteFile: %v", err)
		}
		defer os.Remove(p)
		if err := l.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != "replacement" {
			t.Fatalf("Close removed replaced file: %q, %v", b, err)
		}
	})
}
