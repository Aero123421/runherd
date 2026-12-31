package secrets

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/Aero123421/runherd/internal/config"
)

func testKeyBytes() []byte {
	return []byte(base64.StdEncoding.EncodeToString(make([]byte, keySize)) + "\n")
}

func currentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return me.User.Sid
}

func setProtectedFileDACL(t *testing.T, path, sddl string) {
	t.Helper()
	var acl *windows.ACL
	if sddl != "" {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err = sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestOpenValidatesKeyDACLAndReparsePoints(t *testing.T) {
	me := currentUserSID(t)
	base := t.TempDir()

	// Generated key inside an existing unprotected directory gets a protected private DACL.
	unprot := filepath.Join(base, "unprot")
	if err := os.Mkdir(unprot, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedFileDACL(t, unprot, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;"+me.String()+")(A;OICI;FRFX;;;BU)")
	probe := filepath.Join(unprot, "probe.txt")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sdProbe, err := windows.GetNamedSecurityInfo(probe, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil || !strings.Contains(sdProbe.String(), ";;;BU)") {
		t.Skip("this file system does not keep rights")
	}

	genKey := filepath.Join(unprot, "master.key")
	if _, err := Open(t.Context(), config.KeySource{File: genKey}, true); err != nil {
		t.Fatalf("Open(create) in broad parent: %v", err)
	}
	sd, err := windows.GetNamedSecurityInfo(genKey, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := sd.String(); !strings.Contains(got, "D:P(") || strings.Contains(got, ";;;BU)") {
		t.Errorf("generated key in broad parent does not have protected private DACL: %s", got)
	}

	// Reject broad ACEs and null DACL.
	for _, tc := range []struct {
		name string
		sddl string
	}{
		{"users_read", keySDDL(me) + "(A;;FR;;;BU)"},
		{"everyone_read", keySDDL(me) + "(A;;FR;;;WD)"},
		{"auth_users_read", keySDDL(me) + "(A;;FR;;;AU)"},
		{"unrelated_user", keySDDL(me) + "(A;;FA;;;S-1-5-21-111111111-222222222-333333333-1002)"},
		{"deny_ace", keySDDL(me) + "(D;;FW;;;BU)"},
		{"null_dacl", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(base, tc.name+".key")
			if err := os.WriteFile(p, testKeyBytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			setProtectedFileDACL(t, p, tc.sddl)
			if _, err := Open(t.Context(), config.KeySource{File: p}, false); err == nil {
				t.Errorf("Open accepted key with %s (%s)", tc.name, tc.sddl)
			}
		})
	}

	// Accept virtual service account ACE on existing key (for admin recovery/verify).
	svcSID := virtualServiceSID(serverService)
	svcKey := filepath.Join(base, "svc.key")
	if err := os.WriteFile(svcKey, testKeyBytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedFileDACL(t, svcKey, keySDDL(me)+"(A;;FR;;;"+svcSID.String()+")")
	if _, err := Open(t.Context(), config.KeySource{File: svcKey}, false); err != nil {
		t.Errorf("Open rejected key with service read ACE: %v", err)
	}

	// Reject junction parent.
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realKey := filepath.Join(realDir, "master.key")
	if err := os.WriteFile(realKey, testKeyBytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedFileDACL(t, realKey, keySDDL(me))
	junction := filepath.Join(base, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, realDir).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	defer os.Remove(junction)
	if _, err := Open(t.Context(), config.KeySource{File: filepath.Join(junction, "master.key")}, false); err == nil {
		t.Error("Open accepted key through junction")
	}
	if _, err := Open(t.Context(), config.KeySource{File: filepath.Join(junction, "new.key")}, true); err == nil {
		t.Error("Open created key through junction")
	}
}
