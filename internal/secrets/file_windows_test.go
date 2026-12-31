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

func TestKeySDDLAndServiceIdentityUpgrade(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	otherSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1002")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID(serverService)
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}

	// Elevated key creation sets O:BA and omits the elevated admin's personal SID.
	elevKey := keySDDLFor(adminSID, true)
	if elevKey != "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)" {
		t.Fatalf("keySDDLFor(admin, elevated) = %q, want O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)", elevKey)
	}
	if strings.Contains(elevKey, adminSID.String()) {
		t.Fatalf("elevated keySDDL leaked personal SID: %s", elevKey)
	}

	// Unprivileged per-user key creation preserves personal SID access.
	unelevKey := keySDDLFor(adminSID, false)
	if unelevKey != "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;"+adminSID.String()+")" {
		t.Fatalf("keySDDLFor(admin, unprivileged) = %q", unelevKey)
	}

	svcOwners, err := allowedKeyOwners(svcSID)
	if err != nil {
		t.Fatal(err)
	}
	svcAllowed, err := allowedKeyACEs(svcOwners, nil)
	if err != nil {
		t.Fatal(err)
	}

	mustSD := func(sddl string) *windows.SECURITY_DESCRIPTOR {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
		}
		return sd
	}

	// Fresh elevated setup key (inherited from data_dir after letUse grants svcSID).
	for _, tc := range []struct {
		name string
		sddl string
	}{
		{"fresh_elevated_inherited_with_service", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;" + svcSID.String() + ")"},
		{"legacy_inherited_owner_rights_with_ba_owner", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;OW)"},
		{"legacy_inherited_owner_rights_with_service_owner", "O:" + svcSID.String() + "D:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;OW)(A;ID;FA;;;" + svcSID.String() + ")"},
		{"legacy_inherited_owner_rights_with_sy_owner", "O:SYD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;OW)(A;ID;FA;;;" + svcSID.String() + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := inspectSD(mustSD(tc.sddl), `C:\Runherd\data\master.key`, svcOwners, svcAllowed, false); err != nil {
				t.Errorf("service identity rejected %s (%s): %v", tc.name, tc.sddl, err)
			}
		})
	}

	// Fail closed on untrusted owners (including OW itself) and elevated personal SID.
	for _, tc := range []struct {
		name string
		sddl string
	}{
		{"elevated_personal_sid_owner", "O:" + adminSID.String() + "D:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;" + svcSID.String() + ")"},
		{"elevated_personal_sid_ace", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;" + adminSID.String() + ")(A;ID;FA;;;" + svcSID.String() + ")"},
		{"untrusted_owner_with_ow", "O:" + otherSID.String() + "D:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;OW)"},
		{"ow_as_owner", "O:S-1-3-4D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)"},
		{"users_ace_with_ow", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;OW)(A;ID;FR;;;BU)"},
		{"deny_ace", "O:BAD:P(D;;FW;;;WD)(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + svcSID.String() + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := inspectSD(mustSD(tc.sddl), `C:\Runherd\data\master.key`, svcOwners, svcAllowed, false); err == nil {
				t.Errorf("service identity accepted %s (%s)", tc.name, tc.sddl)
			}
		})
	}

	// When elevated, parentIsProtectedPrivate rejects a parent containing the admin's personal SID
	// so writeKeyFile falls back to O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA).
	adminOwners, err := allowedKeyOwners(adminSID)
	if err != nil {
		t.Fatal(err)
	}
	elevParentACEs, err := allowedKeyACEs(adminOwners, adminSID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspectSD(mustSD("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;"+adminSID.String()+")"), `C:\Runherd\data`, adminOwners, elevParentACEs, true); err == nil {
		t.Error("elevated parent check unexpectedly allowed personal SID inheritance")
	}
	if _, err := inspectSD(mustSD("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"), `C:\Runherd\data`, adminOwners, elevParentACEs, true); err != nil {
		t.Errorf("elevated parent check rejected clean O:BA SY/BA parent: %v", err)
	}
	if _, err := inspectSD(mustSD("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)"), `C:\Runherd\data`, adminOwners, elevParentACEs, true); err != nil {
		t.Errorf("elevated parent check rejected legacy OW parent with BA owner: %v", err)
	}
}

func TestSplitPathAndDotDot(t *testing.T) {
	for _, tc := range []struct {
		in   string
		root string
		len  int
	}{
		{`C:\data\master.key`, `C:\`, 2},
		{`C:\a..b\master.key`, `C:\`, 2},
		{`C:\dir\foo..\master.key`, `C:\`, 3},
		{`\\?\C:\a\.\master.key`, `\\?\C:\`, 2},
		{`\\?\UNC\server\share\a\.\master.key`, `\\?\UNC\server\share\`, 2},
		{`\data\master.key`, filepath.VolumeName(mustAbs(t, `\data\master.key`)) + `\`, 2},
	} {
		root, parts, err := splitPath(tc.in)
		if err != nil {
			t.Errorf("splitPath(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if root != tc.root || len(parts) != tc.len {
			t.Errorf("splitPath(%q) = (%q, %v), want root %q and %d parts", tc.in, root, parts, tc.root, tc.len)
		}
	}
	for _, bad := range []string{
		`C:\data\sub\..\master.key`,
		`C:\data\sub\.. \master.key`,
		`C:\data\sub\.. .\master.key`,
		`C:\data\sub\...\master.key`,
		`C:\data\sub\ ..\master.key`,
		`\\?\C:\data\.. .\master.key`,
		`\data\sub\..\master.key`,
		`/data/sub/../master.key`,
		`\..\master.key`,
		`\data\.. \master.key`,
		`\data\...\master.key`,
		`..\master.key`,
	} {
		if _, _, err := splitPath(bad); err == nil || !strings.Contains(err.Error(), "..") {
			t.Errorf("splitPath(%q) = %v, want '..' refusal", bad, err)
		}
	}
	for _, bad := range []string{`D:master.key`, `D:sub\master.key`, `D:`, `D:..`} {
		if _, _, err := splitPath(bad); err == nil || !strings.Contains(err.Error(), "drive-relative") {
			t.Errorf("splitPath(%q) = %v, want drive-relative refusal", bad, err)
		}
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}
