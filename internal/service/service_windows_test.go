package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/secrets"
)

func withFakeProtectedDirs(t *testing.T, set protectedDirSet) {
	t.Helper()
	prev := systemProtectedDirs
	systemProtectedDirs = func() (protectedDirSet, error) { return set, nil }
	t.Cleanup(func() { systemProtectedDirs = prev })
}

func setProtectedSDDL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("DACL(%q): %v", sddl, err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatalf("SetNamedSecurityInfo(%s): %v", path, err)
	}
}

func aclMaskForSID(t *testing.T, acl *windows.ACL, target *windows.SID) (windows.ACCESS_MASK, bool) {
	t.Helper()
	if acl == nil || target == nil {
		return 0, false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sid, ok := aceSID(ace)
		if ok && sid.Equals(target) {
			return ace.Mask, true
		}
	}
	return 0, false
}

func TestDefaultMasterKeyMatchingAndGrantLogic(t *testing.T) {
	const dataDir = `C:\Runherd\data`
	for _, tc := range []struct {
		name string
		file string
		want bool
	}{
		{"exact", `C:\Runherd\data\master.key`, true},
		{"case_insensitive", `c:\runherd\data\MASTER.KEY`, true},
		{"forward_slashes", `C:/Runherd/data/master.key`, true},
		{"extended_prefix", `\\?\C:\Runherd\data\master.key`, true},
		{"trailing_slash_dir", `C:\Runherd\data\master.key`, true},
		{"other_file_in_data", `C:\Runherd\data\other.key`, false},
		{"nested_master_key", `C:\Runherd\data\sub\master.key`, false},
		{"other_dir", `C:\Runherd\data2\master.key`, false},
		{"traversal", `C:\Runherd\data\sub\..\master.key`, false},
		{"relative", `master.key`, false},
		{"ads", `C:\Runherd\data\master.key:$DATA`, false},
		{"trailing_dot", `C:\Runherd\data\master.key.`, false},
		{"empty", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := dataDir
			if tc.name == "trailing_slash_dir" {
				dir = dataDir + `\`
			}
			if got := isDefaultMasterKeyFile(tc.file, dir); got != tc.want {
				t.Errorf("isDefaultMasterKeyFile(%q, %q) = %v, want %v", tc.file, dir, got, tc.want)
			}
		})
	}
	if !isFileInDir(`\\?\C:\ProgramData\Runherd\ui.key`, `C:\ProgramData\Runherd`) {
		t.Error("isFileInDir rejected extended prefix file in settings dir")
	}
	if isFileInDir(`C:\ProgramData\Runherd\sub\..\ui.key`, `C:\ProgramData\Runherd`) {
		t.Error("isFileInDir accepted traversal path")
	}
	if err := checkMasterKeyFinalPath(`C:\Runherd\data\master.key`, `c:\runherd\data`); err != nil {
		t.Errorf("checkMasterKeyFinalPath rejected valid key: %v", err)
	}
	for _, bad := range []string{
		`C:\Runherd\other\master.key`,
		`C:\Runherd\data\sub\master.key`,
		`C:\Runherd\data\other.key`,
		`C:\Runherd\data\master.key:$DATA`,
	} {
		if err := checkMasterKeyFinalPath(bad, `C:\Runherd\data`); err == nil {
			t.Errorf("checkMasterKeyFinalPath(%q) succeeded, want error", bad)
		}
	}

	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID("runherd-server")
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}
	mustSD := func(sddl string) *windows.SECURITY_DESCRIPTOR {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
		}
		return sd
	}

	// Protected BA+SY setup key always needs explicit grant.
	protSD := mustSD("O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)")
	_, protACL, protCtl, err := checkServiceSD(protSD, `C:\Runherd\data\master.key`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD(protected key): %v", err)
	}
	if !needsMasterKeyGrant(protCtl, protACL, svcSID) {
		t.Error("expected needsMasterKeyGrant=true for protected BA+SY key")
	}
	// Granting svcSID preserves SY/BA and gives FILE_GENERIC_READ to svcSID.
	granted, err := buildServiceACL(protACL, svcSID, windows.FILE_GENERIC_READ, 0, nil, true)
	if err != nil {
		t.Fatalf("buildServiceACL(protected key): %v", err)
	}
	if mask, ok := aclMaskForSID(t, granted, svcSID); !ok || mask != windows.FILE_GENERIC_READ {
		t.Errorf("granted svcSID mask = 0x%x (ok=%v), want 0x%x", mask, ok, windows.FILE_GENERIC_READ)
	}
	if !aclHasFullAdmin(granted, false) {
		t.Error("granted key dropped BA full access")
	}

	// Protected key containing elevated admin personal SID revokes personal SID on grant.
	personalSD := mustSD("O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + adminSID.String() + ")")
	_, personalACL, personalCtl, err := checkServiceSD(personalSD, `C:\Runherd\data\master.key`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD(personal key): %v", err)
	}
	if !needsMasterKeyGrant(personalCtl, personalACL, svcSID) {
		t.Error("expected needsMasterKeyGrant=true for protected key with personal SID")
	}
	upgraded, err := buildServiceACL(personalACL, svcSID, windows.FILE_GENERIC_READ, 0, adminSID, true)
	if err != nil {
		t.Fatalf("buildServiceACL(personal key): %v", err)
	}
	if aclHasSID(upgraded, adminSID) {
		t.Error("upgraded key kept elevated admin personal SID")
	}
	if mask, ok := aclMaskForSID(t, upgraded, svcSID); !ok || mask != windows.FILE_GENERIC_READ {
		t.Errorf("upgraded svcSID mask = 0x%x (ok=%v), want 0x%x", mask, ok, windows.FILE_GENERIC_READ)
	}

	// Unprotected key that already inherited svcSID does not need modification.
	inhSD := mustSD("O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;" + svcSID.String() + ")")
	_, inhACL, inhCtl, err := checkServiceSD(inhSD, `C:\Runherd\data\master.key`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD(inherited key): %v", err)
	}
	if needsMasterKeyGrant(inhCtl, inhACL, svcSID) {
		t.Error("expected needsMasterKeyGrant=false for unprotected key with inherited svcSID")
	}

	partial := mustSD("O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;0x80;;;" + svcSID.String() + ")")
	_, partialACL, partialCtl, err := checkServiceSD(partial, `C:\Runherd\data\master.key`, adminSID, svcSID, svcSID)
	if err != nil || !needsMasterKeyGrant(partialCtl, partialACL, svcSID) {
		t.Fatalf("reading attributes alone must not count as file read access: %v", err)
	}

	// Unprotected key missing svcSID still needs a grant.
	inhMissingSD := mustSD("O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)")
	_, inhMissingACL, inhMissingCtl, err := checkServiceSD(inhMissingSD, `C:\Runherd\data\master.key`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD(inherited key missing svc): %v", err)
	}
	if !needsMasterKeyGrant(inhMissingCtl, inhMissingACL, svcSID) {
		t.Error("expected needsMasterKeyGrant=true for unprotected key missing svcSID")
	}
}

func TestLetUseProtectedMasterKeyInElevatedPersonalDir(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	fakeRoot := t.TempDir()
	withFakeProtectedDirs(t, protectedDirSet{
		subtrees: []string{
			filepath.Join(fakeRoot, "Windows"),
			filepath.Join(fakeRoot, "Program Files"),
			filepath.Join(fakeRoot, "Users"),
		},
		exactOrAncestors: []string{filepath.Join(fakeRoot, "ProgramData")},
	})
	if err := Allowed(); errors.Is(err, errElevate) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if me.User.Sid.IsWellKnown(windows.WinLocalSystemSid) || me.User.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		t.Skip("needs personal elevated administrator SID")
	}

	elsewhere := t.TempDir()
	data := filepath.Join(elsewhere, "data")
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	// Existing empty data_dir with SY/BA plus caller's elevated admin personal SID.
	setProtectedSDDL(t, data, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;"+me.User.Sid.String()+")")
	dataSD, err := windows.GetNamedSecurityInfo(data, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil || !strings.Contains(dataSD.String(), ";;;"+me.User.Sid.String()+")") {
		t.Skip("this file system does not keep rights")
	}
	if err := private.Ensure(data, "runherd-server"); err != nil {
		t.Fatalf("private.Ensure rejected existing SY+BA+personal data_dir: %v", err)
	}

	masterKey := filepath.Join(data, "master.key")
	if _, err := secrets.Open(t.Context(), config.KeySource{File: masterKey}, true); err != nil {
		t.Fatalf("secrets.Open(create): %v", err)
	}
	keyBefore, err := windows.GetNamedSecurityInfo(masterKey, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := keyBefore.String(); !strings.Contains(got, "D:P(") || strings.Contains(got, ";;;"+me.User.Sid.String()+")") {
		t.Fatalf("setup master.key unexpected SDDL before letUse: %s", got)
	}

	// Non-default keys must remain untouched.
	otherKey := filepath.Join(data, "other.key")
	foreignKey := filepath.Join(elsewhere, "master.key")
	subDir := filepath.Join(data, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedKey := filepath.Join(subDir, "master.key")
	for _, f := range []string{otherKey, foreignKey, nestedKey} {
		if err := os.WriteFile(f, []byte("test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		setProtectedSDDL(t, f, "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
	}

	lsSID, _, _, err := windows.LookupSID("", `NT AUTHORITY\LOCAL SERVICE`)
	if err != nil {
		t.Fatal(err)
	}
	d := Definition{
		Role:     Server,
		Writable: []string{data},
		Files:    []string{masterKey, otherKey, foreignKey, nestedKey, subDir + `\..\master.key`},
	}
	for range 2 {
		if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, d); err != nil {
			t.Fatalf("letUse: %v", err)
		}
	}

	afterData, err := windows.GetNamedSecurityInfo(data, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := afterData.String(); !strings.HasPrefix(got, "O:BA") || !strings.Contains(got, "D:P(") || !strings.Contains(got, ";;;LS)") || strings.Contains(got, ";;;"+me.User.Sid.String()+")") {
		t.Errorf("data_dir unexpected SDDL after letUse: %s", got)
	}

	afterKey, err := windows.GetNamedSecurityInfo(masterKey, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := afterKey.String(); !strings.HasPrefix(got, "O:BA") || !strings.Contains(got, "D:P(") || strings.Contains(got, ";;;"+me.User.Sid.String()+")") {
		t.Errorf("master.key unexpected SDDL after letUse: %s", got)
	}
	keyACL, _, err := afterKey.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if mask, ok := aclMaskForSID(t, keyACL, lsSID); !ok || mask != windows.FILE_GENERIC_READ {
		t.Errorf("master.key LS mask = 0x%x (ok=%v), want 0x%x", mask, ok, windows.FILE_GENERIC_READ)
	}

	for _, f := range []string{otherKey, foreignKey, nestedKey} {
		sd, err := windows.GetNamedSecurityInfo(f, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(sd.String(), ";;;LS)") {
			t.Errorf("non-default key %s unexpectedly granted LS: %s", f, sd.String())
		}
	}

	// Traversal path referencing a protected master.key must be skipped without granting access.
	travDir := filepath.Join(elsewhere, "travdata")
	travSub := filepath.Join(travDir, "sub")
	if err := os.MkdirAll(travSub, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, travDir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	travKey := filepath.Join(travDir, "master.key")
	if err := os.WriteFile(travKey, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, travKey, "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
	if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, Definition{Role: Server, Writable: []string{travDir}, Files: []string{travSub + `\..\master.key`}}); err != nil {
		t.Fatalf("letUse traversal skip: %v", err)
	}
	if sd, err := windows.GetNamedSecurityInfo(travKey, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION); err != nil {
		t.Fatal(err)
	} else if strings.Contains(sd.String(), ";;;LS)") {
		t.Errorf("traversal master.key unexpectedly granted LS: %s", sd.String())
	}

	// Inherited (unprotected) master.key keeps inheriting from clean data_dir.
	inhDir := filepath.Join(elsewhere, "inhdata")
	if err := os.Mkdir(inhDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, inhDir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	inhKey := filepath.Join(inhDir, "master.key")
	if _, err := secrets.Open(t.Context(), config.KeySource{File: inhKey}, true); err != nil {
		t.Fatalf("secrets.Open(create inherited): %v", err)
	}
	if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, Definition{Role: Server, Writable: []string{inhDir}, Files: []string{inhKey}}); err != nil {
		t.Fatalf("letUse inherited: %v", err)
	}
	if sd, err := windows.GetNamedSecurityInfo(inhKey, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION); err != nil {
		t.Fatal(err)
	} else if got := sd.String(); strings.Contains(got, "D:P(") || !strings.Contains(got, ";;;LS)") {
		t.Errorf("inherited master.key unexpected SDDL after letUse: %s", got)
	}

	// Reject hard-linked master.key without mutating either link's ACL.
	linkDir := filepath.Join(elsewhere, "linkdata")
	if err := os.Mkdir(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, linkDir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	targetFile := filepath.Join(elsewhere, "link-target.key")
	if err := os.WriteFile(targetFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, targetFile, "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
	linkedKey := filepath.Join(linkDir, "master.key")
	if err := os.Link(targetFile, linkedKey); err == nil {
		dLink := Definition{Role: Server, Writable: []string{linkDir}, Files: []string{linkedKey}}
		if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, dLink); err == nil {
			t.Error("letUse accepted hard-linked master.key")
		}
		if sd, serr := windows.GetNamedSecurityInfo(targetFile, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION); serr == nil && strings.Contains(sd.String(), ";;;LS)") {
			t.Errorf("hard-link target mutated: %s", sd.String())
		}
	}

	// Reject protected master.key with an unexpected SID without mutating it.
	badDir := filepath.Join(elsewhere, "baddata")
	if err := os.Mkdir(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, badDir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	badKey := filepath.Join(badDir, "master.key")
	if err := os.WriteFile(badKey, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, badKey, "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;BU)")
	beforeBad, err := windows.GetNamedSecurityInfo(badKey, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, Definition{Role: Server, Writable: []string{badDir}, Files: []string{badKey}}); err == nil {
		t.Error("letUse accepted master.key granting BUILTIN\\Users")
	}
	afterBad, err := windows.GetNamedSecurityInfo(badKey, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if afterBad.String() != beforeBad.String() {
		t.Errorf("rejected master.key mutated:\n before: %s\n after:  %s", beforeBad.String(), afterBad.String())
	}

	// Reject symlink master.key when the environment permits creating symlinks.
	symDir := filepath.Join(elsewhere, "symdata")
	if err := os.Mkdir(symDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, symDir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	symTarget := filepath.Join(elsewhere, "sym-target.key")
	if err := os.WriteFile(symTarget, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedSDDL(t, symTarget, "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
	symKey := filepath.Join(symDir, "master.key")
	if err := os.Symlink(symTarget, symKey); err == nil {
		if err := letUse(t.Context(), `NT AUTHORITY\LOCAL SERVICE`, Definition{Role: Server, Writable: []string{symDir}, Files: []string{symKey}}); err == nil {
			t.Error("letUse accepted symlink master.key")
		}
		if sd, serr := windows.GetNamedSecurityInfo(symTarget, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION); serr == nil && strings.Contains(sd.String(), ";;;LS)") {
			t.Errorf("symlink target mutated: %s", sd.String())
		}
	}
}

func TestLetUse(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	fakeRoot := t.TempDir()
	withFakeProtectedDirs(t, protectedDirSet{
		subtrees: []string{
			filepath.Join(fakeRoot, "Windows"),
			filepath.Join(fakeRoot, "Program Files"),
			filepath.Join(fakeRoot, "Users"),
		},
		exactOrAncestors: []string{filepath.Join(fakeRoot, "ProgramData")},
	})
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
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if !me.User.Sid.IsWellKnown(windows.WinLocalSystemSid) && !me.User.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		for _, path := range []string{config.DefaultDir("server"), data, logs} {
			sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
			if err != nil {
				t.Fatal(err)
			}
			got := sd.String()
			if !strings.HasPrefix(got, "O:BA") {
				t.Errorf("%s not owned by BA after elevated letUse: %s", path, got)
			}
			if strings.Contains(got, ";;;"+me.User.Sid.String()+")") {
				t.Errorf("%s unexpectedly grants elevated user personal SID %s: %s", path, me.User.Sid, got)
			}
		}
	}
	// LOCAL SERVICE is only a resolvable stand-in for letUse here; Allowed()
	// must refuse files owned by extra system users in production and strip
	// non-runherd-server ACEs once the foreign-owned file is removed.
	log := filepath.Join(logs, "server.log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := systemOutput(t.Context(), "icacls.exe", log, "/setowner", "*S-1-5-19"); err != nil {
		t.Fatal(err)
	}
	if err := Allowed(); err == nil || !strings.Contains(err.Error(), "belongs to ") {
		t.Errorf("Allowed() accepted file owned by unconfigured LOCAL SERVICE: %v", err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := Allowed(); err != nil {
		t.Errorf("Allowed() failed after removing LOCAL SERVICE file: %v", err)
	}
	for _, path := range []string{config.DefaultDir("server"), logs, named} {
		if got := rights(path); strings.Contains(got, ";;;LS)") {
			t.Errorf("%s retained unconfigured LS ACE after Allowed(): %s", path, got)
		}
	}
}

func TestCheckServiceSDAndUpgradeACL(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	otherSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1002")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID("runherd-server")
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}

	mustSD := func(sddl string) *windows.SECURITY_DESCRIPTOR {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
		}
		return sd
	}

	for _, tc := range []struct {
		name    string
		sddl    string
		wantErr bool
	}{
		{"fresh_ba_sy", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", false},
		{"legacy_ow_ba_owner", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)", false},
		{"legacy_personal_sid_upgrade", "O:" + adminSID.String() + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + adminSID.String() + ")", false},
		{"existing_service_sid", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + svcSID.String() + ")", false},
		{"untrusted_users_ace", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FRFX;;;BU)", true},
		{"untrusted_everyone_ace", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FR;;;WD)", true},
		{"unrelated_user_ace", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + otherSID.String() + ")", true},
		{"deny_ace", "O:BAD:P(D;;FW;;;WD)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", true},
		{"untrusted_owner", "O:" + otherSID.String() + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", true},
		{"ow_owner", "O:S-1-3-4D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)", true},
		{"empty_dacl", "O:BAD:P", true},
		{"null_dacl", "O:BAD:", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := checkServiceSD(mustSD(tc.sddl), `C:\Runherd\data`, adminSID, svcSID, svcSID)
			if (err != nil) != tc.wantErr {
				t.Errorf("checkServiceSD(%s) err = %v, wantErr = %v", tc.sddl, err, tc.wantErr)
			}
		})
	}

	// Verify upgrade ACL revokes the elevated admin's personal SID while preserving SY, BA, OW and granting svcSID.
	upgradeSD := mustSD("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;FA;;;" + adminSID.String() + ")")
	_, oldACL, _, err := checkServiceSD(upgradeSD, `C:\Runherd\data`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD upgrade: %v", err)
	}
	if !aclHasFullAdmin(oldACL, true) {
		t.Fatal("expected aclHasFullAdmin(true) on upgrade ACL")
	}
	newACL, err := buildServiceACL(oldACL, svcSID, fileAllAccess, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE, adminSID, true)
	if err != nil {
		t.Fatalf("buildServiceACL: %v", err)
	}
	if aclHasSID(newACL, adminSID) {
		t.Error("buildServiceACL kept elevated admin personal SID")
	}
	if !aclHasSID(newACL, svcSID) {
		t.Error("buildServiceACL missing service SID")
	}
	if !aclHasFullAdmin(newACL, true) {
		t.Error("buildServiceACL dropped BA full inherited access")
	}
	// GENERIC_ALL is equivalent to full admin access; read/modify-only masks are not.
	gaSD := mustSD("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;GA;;;BA)")
	_, gaACL, _, err := checkServiceSD(gaSD, `C:\Runherd\data`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD GENERIC_ALL: %v", err)
	}
	if !aclHasFullAdmin(gaACL, true) {
		t.Error("expected aclHasFullAdmin(true) for BA GENERIC_ALL ACE")
	}
	modSD := mustSD("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BA)")
	_, modACL, _, err := checkServiceSD(modSD, `C:\Runherd\data`, adminSID, svcSID, svcSID)
	if err != nil {
		t.Fatalf("checkServiceSD modify: %v", err)
	}
	if aclHasFullAdmin(modACL, true) {
		t.Error("expected aclHasFullAdmin(true) = false for modify-only BA ACE")
	}
}

func TestGrantHandleWithFallbackWriteOwner(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID("runherd-server")
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}
	baSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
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
	const (
		origH   windows.Handle = 10
		reopenH windows.Handle = 20
		fileP                  = `C:\ProgramData\Runherd\ui.key`
	)
	id1 := windows.ByHandleFileInformation{VolumeSerialNumber: 1, FileIndexHigh: 2, FileIndexLow: 3}
	id2 := windows.ByHandleFileInformation{VolumeSerialNumber: 1, FileIndexHigh: 2, FileIndexLow: 9}

	t.Run("helpers_match_expected_rights", func(t *testing.T) {
		roSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		_, roACL, _, err := checkServiceSD(roSD, fileP, adminSID, svcSID, svcSID)
		if err != nil {
			t.Fatal(err)
		}
		if aclHasWriteOwnerForAdmin(roACL) {
			t.Error("read-only BA ACE unexpectedly reported WRITE_OWNER")
		}
		faSD := mustSD("O:" + adminSID.String() + "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
		_, faACL, _, err := checkServiceSD(faSD, fileP, adminSID, svcSID, svcSID)
		if err != nil {
			t.Fatal(err)
		}
		if !aclHasWriteOwnerForAdmin(faACL) {
			t.Error("full-access BA ACE did not report WRITE_OWNER")
		}
		ioSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;OICIIO;FA;;;BA)")
		_, ioACL, _, err := checkServiceSD(ioSD, fileP, adminSID, svcSID, svcSID)
		if err != nil {
			t.Fatal(err)
		}
		if aclHasWriteOwnerForAdmin(ioACL) {
			t.Error("inherit-only BA FA ACE unexpectedly reported WRITE_OWNER")
		}
		finalOK := mustSD("O:BAD:P(A;;FR;;;SY)(A;;FR;;;BA)(A;;0x120089;;;" + svcSID.String() + ")")
		if err := verifyGrantedSD(finalOK, fileP, adminSID, svcSID, svcSID, nil, windows.FILE_GENERIC_READ, true, true); err != nil {
			t.Errorf("verifyGrantedSD rejected valid read-only final SD: %v", err)
		}
		finalTempWO := mustSD("O:BAD:P(A;;FR;;;SY)(A;;FR;;;BA)(A;;WO;;;BA)(A;;0x120089;;;" + svcSID.String() + ")")
		if err := verifyGrantedSD(finalTempWO, fileP, adminSID, svcSID, svcSID, nil, windows.FILE_GENERIC_READ, true, true); err == nil {
			t.Error("verifyGrantedSD accepted retained temporary WRITE_OWNER")
		}
		finalBadOwner := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)(A;;0x120089;;;" + svcSID.String() + ")")
		if err := verifyGrantedSD(finalBadOwner, fileP, adminSID, svcSID, svcSID, nil, windows.FILE_GENERIC_READ, true, true); err == nil {
			t.Error("verifyGrantedSD accepted unclaimed owner")
		}
	})

	t.Run("protected_readonly_dacl_uses_temp_write_owner_and_restores", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		ownerSetSD := mustSD("O:BAD:P(A;;FR;;;SY)(A;;FR;;;BA)(A;;WO;;;BA)")
		finalSD := mustSD("O:BAD:P(A;;FR;;;SY)(A;;FR;;;BA)(A;;0x120089;;;" + svcSID.String() + ")")
		curSD := initSD
		var calls []string
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, false, grantOps{
			getSD: func(h windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) {
				calls = append(calls, "getSD:"+handleName(h, origH, reopenH))
				return curSD, nil
			},
			setSecurity: func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				calls = append(calls, "set:"+handleName(h, origH, reopenH))
				if secInfo&windows.OWNER_SECURITY_INFORMATION != 0 {
					if h != reopenH || owner == nil || !owner.Equals(baSID) || secInfo&windows.DACL_SECURITY_INFORMATION != 0 {
						t.Fatalf("unexpected owner update: h=%v secInfo=0x%x owner=%v", h, secInfo, owner)
					}
					curSD = ownerSetSD
					return nil
				}
				if h != origH || secInfo != windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION {
					t.Fatalf("unexpected DACL update: h=%v secInfo=0x%x", h, secInfo)
				}
				if curSD == initSD {
					if !aclHasWriteOwnerForAdmin(acl) {
						t.Fatal("temporary ACL missing WRITE_OWNER for BA")
					}
					if aclHasGrant(acl, svcSID, windows.FILE_GENERIC_READ) {
						t.Fatal("temporary ACL unexpectedly granted service SID before owner change")
					}
					return nil
				}
				if aclHasWriteOwnerForAdmin(acl) {
					t.Fatal("restored ACL retained temporary WRITE_OWNER for BA")
				}
				if !aclHasGrant(acl, svcSID, windows.FILE_GENERIC_READ) {
					t.Fatal("restored ACL missing service read grant")
				}
				curSD = finalSD
				return nil
			},
			fileID: func(h windows.Handle) (windows.ByHandleFileInformation, error) {
				return id1, nil
			},
			finalPath: func(h windows.Handle) (string, error) {
				return fileP, nil
			},
			reopen: func(p string) (windows.Handle, error) {
				if p != fileP {
					t.Fatalf("reopen path = %q, want %q", p, fileP)
				}
				calls = append(calls, "reopen")
				return reopenH, nil
			},
			close: func(h windows.Handle) {
				if h == reopenH {
					calls = append(calls, "close")
				}
			},
		})
		if err != nil {
			t.Fatalf("grantHandleWith: %v", err)
		}
		want := []string{"getSD:orig", "set:orig", "reopen", "getSD:reopen", "set:reopen", "set:orig", "getSD:reopen", "close"}
		if !slices.Equal(calls, want) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
	})

	t.Run("full_admin_dacl_reopens_without_temp_write_owner", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FA;;;SY)(A;;FA;;;BA)")
		daclDoneSD := mustSD("O:" + adminSID.String() + "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;" + svcSID.String() + ")")
		finalSD := mustSD("O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;" + svcSID.String() + ")")
		curSD := initSD
		var calls []string
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, false, grantOps{
			getSD: func(h windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) {
				calls = append(calls, "getSD:"+handleName(h, origH, reopenH))
				return curSD, nil
			},
			setSecurity: func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				calls = append(calls, "set:"+handleName(h, origH, reopenH))
				if secInfo&windows.OWNER_SECURITY_INFORMATION != 0 {
					curSD = finalSD
					return nil
				}
				if !aclHasGrant(acl, svcSID, windows.FILE_GENERIC_READ) {
					t.Fatal("expected direct DACL update to grant service read access")
				}
				curSD = daclDoneSD
				return nil
			},
			fileID:    func(windows.Handle) (windows.ByHandleFileInformation, error) { return id1, nil },
			finalPath: func(windows.Handle) (string, error) { return fileP, nil },
			reopen: func(string) (windows.Handle, error) {
				calls = append(calls, "reopen")
				return reopenH, nil
			},
			close: func(h windows.Handle) {
				if h == reopenH {
					calls = append(calls, "close")
				}
			},
		})
		if err != nil {
			t.Fatalf("grantHandleWith: %v", err)
		}
		want := []string{"getSD:orig", "set:orig", "reopen", "getSD:reopen", "set:reopen", "getSD:reopen", "close"}
		if !slices.Equal(calls, want) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
	})

	t.Run("rejects_file_id_change_and_rolls_back_temp_acl", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		setCalls := 0
		rolledBack := false
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, false, grantOps{
			getSD: func(windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) { return initSD, nil },
			setSecurity: func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				setCalls++
				if secInfo&windows.OWNER_SECURITY_INFORMATION != 0 {
					t.Fatal("owner must not be modified after file ID mismatch")
				}
				if setCalls == 2 {
					if h != origH || secInfo != windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION || aclHasWriteOwnerForAdmin(acl) {
						t.Fatalf("unexpected rollback: h=%v secInfo=0x%x hasWO=%v", h, secInfo, aclHasWriteOwnerForAdmin(acl))
					}
					rolledBack = true
				}
				return nil
			},
			fileID: func(h windows.Handle) (windows.ByHandleFileInformation, error) {
				if h == origH {
					return id1, nil
				}
				return id2, nil
			},
			finalPath: func(windows.Handle) (string, error) { return fileP, nil },
			reopen:    func(string) (windows.Handle, error) { return reopenH, nil },
			close:     func(windows.Handle) {},
		})
		if err == nil || !strings.Contains(err.Error(), "changed while claiming ownership") {
			t.Fatalf("err = %v, want file ID change error", err)
		}
		if !rolledBack {
			t.Fatal("temporary ACL was not rolled back")
		}
	})

	t.Run("rejects_final_path_change_and_rolls_back_temp_acl", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		setCalls := 0
		rolledBack := false
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, false, grantOps{
			getSD: func(windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) { return initSD, nil },
			setSecurity: func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				setCalls++
				if secInfo&windows.OWNER_SECURITY_INFORMATION != 0 {
					t.Fatal("owner must not be modified after path mismatch")
				}
				if setCalls == 2 {
					rolledBack = !aclHasWriteOwnerForAdmin(acl)
				}
				return nil
			},
			fileID: func(windows.Handle) (windows.ByHandleFileInformation, error) { return id1, nil },
			finalPath: func(h windows.Handle) (string, error) {
				if h == origH {
					return fileP, nil
				}
				return `C:\ProgramData\Runherd\other.key`, nil
			},
			reopen: func(string) (windows.Handle, error) { return reopenH, nil },
			close:  func(windows.Handle) {},
		})
		if err == nil || !strings.Contains(err.Error(), "path changed while claiming ownership") {
			t.Fatalf("err = %v, want path change error", err)
		}
		if !rolledBack {
			t.Fatal("temporary ACL was not rolled back")
		}
	})

	t.Run("failed_final_grant_restores_original_acl", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		failGrant := errors.New("final grant failed")
		var daclWrites int
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, false, grantOps{
			getSD: func(windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) { return initSD, nil },
			setSecurity: func(h windows.Handle, info windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				if info&windows.DACL_SECURITY_INFORMATION == 0 {
					return nil
				}
				daclWrites++
				switch daclWrites {
				case 2:
					return failGrant
				case 3:
					if h != origH || aclHasWriteOwnerForAdmin(acl) || aclHasGrant(acl, svcSID, windows.FILE_GENERIC_READ) {
						t.Fatal("failed to restore the original ACL on the pinned handle")
					}
				}
				return nil
			},
			fileID:    func(windows.Handle) (windows.ByHandleFileInformation, error) { return id1, nil },
			finalPath: func(windows.Handle) (string, error) { return fileP, nil },
			reopen:    func(string) (windows.Handle, error) { return reopenH, nil },
			close:     func(windows.Handle) {},
		})
		if !errors.Is(err, failGrant) || daclWrites != 3 {
			t.Fatalf("err = %v, DACL writes = %d, want grant error and rollback", err, daclWrites)
		}
	})

	t.Run("rejects_final_sd_retaining_temp_write_owner", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		ownerSetSD := mustSD("O:BAD:P(A;;FR;;;SY)(A;;FR;;;BA)(A;;WO;;;BA)")
		curSD := initSD
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, false, grantOps{
			getSD: func(windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) { return curSD, nil },
			setSecurity: func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				if secInfo&windows.OWNER_SECURITY_INFORMATION != 0 {
					curSD = ownerSetSD
				}
				return nil
			},
			fileID:    func(windows.Handle) (windows.ByHandleFileInformation, error) { return id1, nil },
			finalPath: func(windows.Handle) (string, error) { return fileP, nil },
			reopen:    func(string) (windows.Handle, error) { return reopenH, nil },
			close:     func(windows.Handle) {},
		})
		if err == nil {
			t.Fatal("expected final verification failure when temporary WRITE_OWNER remains")
		}
	})

	t.Run("direct_apply_when_has_write_owner", func(t *testing.T) {
		initSD := mustSD("O:" + adminSID.String() + "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
		reopened := false
		setCalls := 0
		err := grantHandleWith(origH, fileP, svcSID, adminSID, svcSID, windows.FILE_GENERIC_READ, 0, false, false, true, true, grantOps{
			getSD: func(windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) { return initSD, nil },
			setSecurity: func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
				setCalls++
				if h != origH || secInfo&windows.OWNER_SECURITY_INFORMATION == 0 || secInfo&windows.DACL_SECURITY_INFORMATION == 0 {
					t.Fatalf("unexpected direct setSecurity: h=%v secInfo=0x%x", h, secInfo)
				}
				return nil
			},
			reopen: func(string) (windows.Handle, error) {
				reopened = true
				return reopenH, nil
			},
		})
		if err != nil || reopened || setCalls != 1 {
			t.Fatalf("err=%v reopened=%v setCalls=%d", err, reopened, setCalls)
		}
	})
}

func handleName(h, origH, reopenH windows.Handle) string {
	switch h {
	case origH:
		return "orig"
	case reopenH:
		return "reopen"
	default:
		return "other"
	}
}

func TestValidateInstallDirsAndLetUseRejectBadPaths(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	fakeRoot := t.TempDir()
	fakeWin := filepath.Join(fakeRoot, "Windows")
	fakePF := filepath.Join(fakeRoot, "Program Files")
	fakeUsers := filepath.Join(fakeRoot, "Users")
	fakePD := filepath.Join(fakeRoot, "ProgramData")
	withFakeProtectedDirs(t, protectedDirSet{
		subtrees:         []string{fakeWin, fakePF, fakeUsers},
		exactOrAncestors: []string{fakePD},
	})
	base := t.TempDir()
	good := filepath.Join(base, "data")
	missing := filepath.Join(base, "never-created")
	if err := validateInstallDirs(Definition{Role: Server, Writable: []string{good}}); err != nil {
		t.Fatalf("valid dir rejected: %v", err)
	}
	// A dedicated subdirectory under ProgramData remains allowed.
	pdSub := filepath.Join(fakePD, "RunherdData")
	if err := validateInstallDirs(Definition{Role: Server, Writable: []string{pdSub}}); err != nil {
		t.Fatalf("ProgramData subdirectory rejected: %v", err)
	}
	badPaths := []string{
		`D:\`,
		`D:\foo\..`,
		`\\server\share\`,
		`\\?\C:\`,
		`\\?\UNC\server\share\`,
		`C:\a\b\..`,
		filepath.Join(base, "child") + `\..`,
		fakeWin,
		filepath.Join(fakeWin, "Temp", "runherd"),
		fakePF,
		filepath.Join(fakePF, "Runherd", "data"),
		fakeUsers,
		filepath.Join(fakeUsers, "alice", "data"),
		fakePD,
		fakeRoot, // ancestor of protected dirs
		config.DefaultDir(""),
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

func TestLookupProtectedDirsRealKnownFolders(t *testing.T) {
	set, err := lookupProtectedDirs()
	if err != nil {
		t.Fatalf("lookupProtectedDirs: %v", err)
	}
	if len(set.subtrees) < 4 || len(set.exactOrAncestors) < 1 {
		t.Fatalf("unexpected protected dir set: %+v", set)
	}
	for _, p := range append(slices.Clone(set.subtrees), set.exactOrAncestors...) {
		if err := rejectProtectedDir(p, set); err == nil {
			t.Errorf("rejectProtectedDir(%q) succeeded, want error", p)
		}
	}
	// Subdirectory under Windows/ProgramFiles/Users must be rejected.
	for _, p := range set.subtrees {
		sub := filepath.Join(p, "runherd-test-nonexistent")
		if err := rejectProtectedDir(sub, set); err == nil {
			t.Errorf("rejectProtectedDir(%q) succeeded, want error", sub)
		}
	}
	// Dedicated subdirectory under ProgramData must stay allowed.
	pdSub := filepath.Join(set.exactOrAncestors[0], "Runherd", "logs")
	if err := rejectProtectedDir(pdSub, set); err != nil {
		t.Errorf("rejectProtectedDir(%q) returned unexpected error: %v", pdSub, err)
	}
}

func TestCheckTrustedSD(t *testing.T) {
	const ti = trustedInstallerSIDString
	cases := []struct {
		name    string
		sddl    string
		wantErr bool
	}{
		{
			name: "default Program Files ACL",
			sddl: "O:" + ti + "D:PAI" +
				"(A;ID;FA;;;" + ti + ")" +
				"(A;CIIOID;GA;;;" + ti + ")" +
				"(A;ID;0x1301bf;;;SY)" +
				"(A;OICIIOID;GA;;;SY)" +
				"(A;ID;0x1301bf;;;BA)" +
				"(A;OICIIOID;GA;;;BA)" +
				"(A;ID;0x1200a9;;;BU)" +
				"(A;OICIIOID;GXGR;;;BU)" +
				"(A;OICIIOID;GA;;;CO)" +
				"(A;ID;0x1200a9;;;AC)" +
				"(A;OICIIOID;GXGR;;;AC)",
			wantErr: false,
		},
		{
			name:    "Administrators owner with read-only Users",
			sddl:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)",
			wantErr: false,
		},
		{
			name:    "Users owner rejected",
			sddl:    "O:BUD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)",
			wantErr: true,
		},
		{
			name:    "Authenticated Users modify rejected",
			sddl:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;AU)",
			wantErr: true,
		},
		{
			name:    "Everyone write data rejected",
			sddl:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;0x2;;;WD)",
			wantErr: true,
		},
		{
			name:    "Users WRITE_DAC rejected",
			sddl:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;WD;;;BU)",
			wantErr: true,
		},
		{
			name:    "non-inherit-only CREATOR OWNER write rejected",
			sddl:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;FA;;;CO)",
			wantErr: true,
		},
		{
			name:    "missing DACL rejected",
			sddl:    "O:BA",
			wantErr: true,
		},
		{
			name:    "null DACL rejected",
			sddl:    "O:BAD:NO_ACCESS_CONTROL",
			wantErr: true,
		},
		{
			name:    "deny ACE for Everyone with safe allow ACEs accepted",
			sddl:    "O:BAD:P(D;;FA;;;WD)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)",
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.sddl)
			if err != nil {
				t.Fatalf("SecurityDescriptorFromString(%q): %v", tc.sddl, err)
			}
			err = checkTrustedSD(sd, `C:\Program Files\Runherd\runherd.exe`)
			if (err != nil) != tc.wantErr {
				t.Errorf("checkTrustedSD() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestWithinAndWithinStrict(t *testing.T) {
	const settings = `C:\ProgramData\Runherd`
	for dir, want := range map[string]bool{
		settings: true, `c:/programdata/runherd/`: true, `C:\ProgramData`: true, `C:\`: true,
		settings + `\logs`: false, settings + `2`: false, `D:\`: false,
	} {
		if within(dir, settings) != want {
			t.Errorf("the settings are in %s: %v", dir, !want)
		}
	}
	if withinStrict(settings, settings) {
		t.Errorf("withinStrict matched identical directory")
	}
	if !withinStrict(settings, settings+`\runherd.exe`) {
		t.Errorf("withinStrict rejected child path")
	}
	if withinStrict(settings, settings+`2\runherd.exe`) {
		t.Errorf("withinStrict matched sibling prefix")
	}
}

func TestNormalizeDOSPath(t *testing.T) {
	cases := map[string]string{
		`\\?\C:\Program Files\Runherd`: `C:\Program Files\Runherd`,
		`\\?\UNC\server\share\data`:    `\\server\share\data`,
		`C:\Program Files\Runherd`:     `C:\Program Files\Runherd`,
		`\\?\Volume{1234}\foo`:         `\\?\Volume{1234}\foo`,
	}
	for in, want := range cases {
		if got := normalizeDOSPath(in); got != want {
			t.Errorf("normalizeDOSPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFirewallPortsAndRuleArgs(t *testing.T) {
	if got := configArg([]string{"--service", "--config", `C:\cfg\server.yaml`}); got != `C:\cfg\server.yaml` {
		t.Errorf("configArg separate = %q", got)
	}
	if got := configArg([]string{"--service", `--config=C:\cfg\agent.yaml`}); got != `C:\cfg\agent.yaml` {
		t.Errorf("configArg equals = %q", got)
	}
	sPorts := serverFirewallPorts(config.Server{
		Listen:  ":8443",
		UI:      config.UI{Listen: "127.0.0.1:7480"},
		Metrics: config.Metrics{Listen: "0.0.0.0:9090"},
	})
	if !slices.Equal(sPorts, []string{"8443", "9090"}) {
		t.Errorf("serverFirewallPorts = %v, want [8443 9090]", sPorts)
	}
	sLoopback := serverFirewallPorts(config.Server{
		Listen:  "127.0.0.1:7443",
		UI:      config.UI{Listen: "localhost:7480"},
		Metrics: config.Metrics{Listen: "[::1]:9090"},
	})
	if len(sLoopback) != 0 {
		t.Errorf("serverFirewallPorts loopback = %v, want empty", sLoopback)
	}
	if got := agentFirewallPorts(config.Agent{Peer: config.Peer{Listen: ":7444"}}); !slices.Equal(got, []string{"7444"}) {
		t.Errorf("agentFirewallPorts default = %v", got)
	}
	if got := agentFirewallPorts(config.Agent{Peer: config.Peer{Listen: "off"}}); len(got) != 0 {
		t.Errorf("agentFirewallPorts off = %v, want empty", got)
	}
	for _, bad := range []string{"", "off", "7443", ":0", ":65536", ":07443", ":abc", "127.0.0.1:7443"} {
		if _, ok := parseListenPort(bad); ok {
			t.Errorf("parseListenPort(%q) accepted, want rejected", bad)
		}
	}
	args := netshAddRuleArgs(`C:\Program Files\Runherd\runherd.exe`, []string{"7443", "9090"})
	want := []string{
		"dir=in", "action=allow", "protocol=TCP",
		"profile=domain,private",
		"localport=7443,9090",
		`program=C:\Program Files\Runherd\runherd.exe`,
	}
	if !slices.Equal(args, want) {
		t.Errorf("netshAddRuleArgs = %v, want %v", args, want)
	}
}

func TestMergeStartConfig(t *testing.T) {
	base := mgr.Config{StartType: mgr.StartAutomatic, DelayedAutoStart: false, BinaryPathName: `C:\Program Files\Runherd\runherd.exe`}
	got := mergeStartConfig(base, mgr.Config{StartType: mgr.StartManual, DelayedAutoStart: true})
	if got.StartType != mgr.StartManual || !got.DelayedAutoStart {
		t.Errorf("mergeStartConfig did not preserve StartManual/DelayedAutoStart: %+v", got)
	}
	if got.BinaryPathName != base.BinaryPathName {
		t.Errorf("mergeStartConfig altered BinaryPathName: %q", got.BinaryPathName)
	}
	gotDisabled := mergeStartConfig(base, mgr.Config{StartType: mgr.StartDisabled})
	if gotDisabled.StartType != mgr.StartDisabled {
		t.Errorf("mergeStartConfig did not preserve StartDisabled: %+v", gotDisabled)
	}
}

func TestApplyExistingStartConfig(t *testing.T) {
	base := mgr.Config{StartType: mgr.StartAutomatic, DelayedAutoStart: false, BinaryPathName: `C:\Program Files\Runherd\runherd.exe`}

	// keepStart=false (service.Install) must not read existing config and must keep StartAutomatic.
	called := false
	got, err := applyExistingStartConfig(base, false, func() (mgr.Config, error) {
		called = true
		return mgr.Config{StartType: mgr.StartDisabled, DelayedAutoStart: true}, nil
	})
	if err != nil || called || got.StartType != mgr.StartAutomatic || got.DelayedAutoStart {
		t.Errorf("keepStart=false: got=%+v err=%v called=%v", got, err, called)
	}

	// keepStart=true (service.Restart) preserves existing StartType and DelayedAutoStart.
	for _, existing := range []mgr.Config{
		{StartType: mgr.StartManual, DelayedAutoStart: true},
		{StartType: mgr.StartDisabled, DelayedAutoStart: false},
	} {
		got, err := applyExistingStartConfig(base, true, func() (mgr.Config, error) {
			return existing, nil
		})
		if err != nil || got.StartType != existing.StartType || got.DelayedAutoStart != existing.DelayedAutoStart {
			t.Errorf("keepStart=true existing=%+v: got=%+v err=%v", existing, got, err)
		}
		if got.BinaryPathName != base.BinaryPathName {
			t.Errorf("keepStart=true altered BinaryPathName: %q", got.BinaryPathName)
		}
	}

	// keepStart=true propagates readConfig errors.
	wantErr := errors.New("read failed")
	if _, err := applyExistingStartConfig(base, true, func() (mgr.Config, error) { return mgr.Config{}, wantErr }); !errors.Is(err, wantErr) {
		t.Errorf("keepStart=true error = %v, want %v", err, wantErr)
	}
}

func TestRemoveSequential(t *testing.T) {
	t.Run("stop failure aborts delete and rule removal", func(t *testing.T) {
		var calls []string
		err := removeSequential(removeOps{
			name:       "runherd-agent",
			stop:       func() error { calls = append(calls, "stop"); return errors.New("timeout") },
			del:        func() error { calls = append(calls, "delete"); return nil },
			ruleExists: func() bool { calls = append(calls, "ruleExists"); return true },
			ruleDelete: func() error { calls = append(calls, "ruleDelete"); return nil },
		})
		if err == nil || !slices.Equal(calls, []string{"stop"}) {
			t.Fatalf("err=%v calls=%v, want error and only [stop]", err, calls)
		}
	})
	t.Run("delete failure skips rule removal", func(t *testing.T) {
		var calls []string
		err := removeSequential(removeOps{
			name:       "runherd-agent",
			stop:       func() error { calls = append(calls, "stop"); return nil },
			del:        func() error { calls = append(calls, "delete"); return errors.New("marked") },
			ruleExists: func() bool { calls = append(calls, "ruleExists"); return true },
			ruleDelete: func() error { calls = append(calls, "ruleDelete"); return nil },
		})
		if err == nil || !slices.Equal(calls, []string{"stop", "delete"}) {
			t.Fatalf("err=%v calls=%v, want error and [stop delete]", err, calls)
		}
	})
	t.Run("success removes service then rule", func(t *testing.T) {
		var calls []string
		err := removeSequential(removeOps{
			name:       "runherd-agent",
			stop:       func() error { calls = append(calls, "stop"); return nil },
			del:        func() error { calls = append(calls, "delete"); return nil },
			ruleExists: func() bool { calls = append(calls, "ruleExists"); return true },
			ruleDelete: func() error { calls = append(calls, "ruleDelete"); return nil },
		})
		if err != nil || !slices.Equal(calls, []string{"stop", "delete", "ruleExists", "ruleDelete"}) {
			t.Fatalf("err=%v calls=%v", err, calls)
		}
	})
	t.Run("success without rule", func(t *testing.T) {
		var calls []string
		err := removeSequential(removeOps{
			name:       "runherd-agent",
			stop:       func() error { calls = append(calls, "stop"); return nil },
			del:        func() error { calls = append(calls, "delete"); return nil },
			ruleExists: func() bool { calls = append(calls, "ruleExists"); return false },
			ruleDelete: func() error { calls = append(calls, "ruleDelete"); return nil },
		})
		if err != nil || !slices.Equal(calls, []string{"stop", "delete", "ruleExists"}) {
			t.Fatalf("err=%v calls=%v", err, calls)
		}
	})
}

func TestWaitTimeout(t *testing.T) {
	if got := waitTimeout(svc.Stopped); got < 2*time.Minute {
		t.Errorf("stop wait timeout = %v, want >= 2m for VM teardown", got)
	}
	if got := waitTimeout(svc.Running); got != startWaitTimeout {
		t.Errorf("start wait timeout = %v, want %v", got, startWaitTimeout)
	}
}

func TestHandlerExecuteAdvancesCheckPointWhileStopping(t *testing.T) {
	release := make(chan struct{})
	h := &handler{
		waitHint: 120 * time.Millisecond,
		tick:     15 * time.Millisecond,
		fn: func(ctx context.Context) error {
			<-ctx.Done()
			<-release
			return nil
		},
	}
	reqs := make(chan svc.ChangeRequest, 4)
	statuses := make(chan svc.Status, 32)
	done := make(chan struct {
		svcErr bool
		code   uint32
	}, 1)
	go func() {
		s, c := h.Execute(nil, reqs, statuses)
		done <- struct {
			svcErr bool
			code   uint32
		}{s, c}
	}()

	if st := <-statuses; st.State != svc.Running {
		t.Fatalf("initial status = %+v, want Running", st)
	}
	reqs <- svc.ChangeRequest{Cmd: svc.Stop}
	// Duplicate Stop while stopping must not reset CheckPoint.
	reqs <- svc.ChangeRequest{Cmd: svc.Shutdown}

	first := <-statuses
	if first.State != svc.StopPending || first.CheckPoint != 1 || first.WaitHint != 120 {
		t.Fatalf("first StopPending = %+v", first)
	}
	var last svc.Status = first
	for last.CheckPoint < 3 {
		select {
		case st := <-statuses:
			if st.State != svc.StopPending || st.CheckPoint <= last.CheckPoint || st.WaitHint != 120 {
				t.Fatalf("unexpected progress status = %+v after %+v", st, last)
			}
			last = st
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for CheckPoint >= 3, last = %+v", last)
		}
	}
	// Interrogate during StopPending reports current StopPending status.
	reqs <- svc.ChangeRequest{Cmd: svc.Interrogate, CurrentStatus: svc.Status{State: svc.Running}}
	interrogated := <-statuses
	if interrogated.State != svc.StopPending || interrogated.CheckPoint < last.CheckPoint {
		t.Fatalf("interrogated status = %+v, want StopPending >= %d", interrogated, last.CheckPoint)
	}
	close(release)
	res := <-done
	if res.svcErr || res.code != 0 || h.err != nil {
		t.Fatalf("Execute result = %+v err=%v", res, h.err)
	}
}

func TestCheckRestartStartConfig(t *testing.T) {
	base := mgr.Config{StartType: mgr.StartAutomatic, DelayedAutoStart: false, BinaryPathName: `C:\Program Files\Runherd\runherd.exe`}

	got, err := checkRestartStartConfig(base, false, Server, func() (mgr.Config, error) {
		return mgr.Config{StartType: mgr.StartDisabled}, nil
	})
	if err != nil || got.StartType != mgr.StartAutomatic {
		t.Fatalf("keepStart=false: got=%+v err=%v", got, err)
	}

	got, err = checkRestartStartConfig(base, true, Server, func() (mgr.Config, error) {
		return mgr.Config{StartType: mgr.StartManual, DelayedAutoStart: true}, nil
	})
	if err != nil || got.StartType != mgr.StartManual || !got.DelayedAutoStart {
		t.Fatalf("keepStart=true manual: got=%+v err=%v", got, err)
	}

	if _, err := checkRestartStartConfig(base, true, Agent, func() (mgr.Config, error) {
		return mgr.Config{StartType: mgr.StartDisabled}, nil
	}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("keepStart=true disabled: got err=%v, want disabled error", err)
	}

	wantErr := errors.New("read failed")
	if _, err := checkRestartStartConfig(base, true, Server, func() (mgr.Config, error) {
		return mgr.Config{}, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("keepStart=true read error: got %v, want %v", err, wantErr)
	}
}

func TestLetInPortsWith(t *testing.T) {
	t.Run("existing rule with zero ports deletes rule", func(t *testing.T) {
		var calls []string
		err := letInPortsWith(
			func() bool { return true },
			func(verb string, args ...string) error {
				calls = append(calls, strings.TrimSpace(verb+" "+strings.Join(args, " ")))
				return nil
			},
			`C:\Program Files\Runherd\runherd.exe`,
			nil,
		)
		if err != nil || !slices.Equal(calls, []string{"delete"}) {
			t.Fatalf("got err=%v calls=%v, want [delete]", err, calls)
		}
	})

	t.Run("existing rule with ports updates program and localport", func(t *testing.T) {
		var calls []string
		err := letInPortsWith(
			func() bool { return true },
			func(verb string, args ...string) error {
				calls = append(calls, verb+" "+strings.Join(args, " "))
				return nil
			},
			`C:\Program Files\Runherd\runherd.exe`,
			[]string{"7443"},
		)
		want := []string{`set new program=C:\Program Files\Runherd\runherd.exe localport=7443`}
		if err != nil || !slices.Equal(calls, want) {
			t.Fatalf("got err=%v calls=%v, want %v", err, calls, want)
		}
	})

	t.Run("missing rule with zero ports is a no-op", func(t *testing.T) {
		called := false
		err := letInPortsWith(
			func() bool { return false },
			func(string, ...string) error { called = true; return nil },
			`C:\Program Files\Runherd\runherd.exe`,
			nil,
		)
		if err != nil || called {
			t.Fatalf("got err=%v called=%v", err, called)
		}
	})

	t.Run("missing rule with ports adds rule", func(t *testing.T) {
		var calls []string
		err := letInPortsWith(
			func() bool { return false },
			func(verb string, args ...string) error {
				calls = append(calls, verb+" "+strings.Join(args, " "))
				return nil
			},
			`C:\Program Files\Runherd\runherd.exe`,
			[]string{"7443", "9090"},
		)
		if err != nil || len(calls) != 1 || !strings.HasPrefix(calls[0], "add ") || !strings.Contains(calls[0], "localport=7443,9090") {
			t.Fatalf("got err=%v calls=%v", err, calls)
		}
	})
}

func TestStopWith(t *testing.T) {
	t.Run("retries stop after StartPending rejects control", func(t *testing.T) {
		controls := 0
		polls := 0
		states := []svc.State{svc.StartPending, svc.Running, svc.StopPending, svc.Stopped}
		err := stopWith(
			t.Context(),
			"runherd-agent",
			func() error {
				controls++
				if controls == 1 {
					return windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL
				}
				return nil
			},
			func() (svc.State, error) {
				s := states[min(polls, len(states)-1)]
				polls++
				return s, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if err != nil || controls != 2 {
			t.Fatalf("got err=%v controls=%d polls=%d, want nil and 2 controls", err, controls, polls)
		}
	})

	t.Run("does not resend when service enters StopPending", func(t *testing.T) {
		controls := 0
		polls := 0
		states := []svc.State{svc.StopPending, svc.Stopped}
		err := stopWith(
			t.Context(),
			"runherd-agent",
			func() error {
				controls++
				return windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL
			},
			func() (svc.State, error) {
				s := states[min(polls, len(states)-1)]
				polls++
				return s, nil
			},
			time.Second,
			5*time.Millisecond,
		)
		if err != nil || controls != 1 {
			t.Fatalf("got err=%v controls=%d, want nil and 1 control", err, controls)
		}
	})

	t.Run("propagates non-retryable control error", func(t *testing.T) {
		err := stopWith(
			t.Context(),
			"runherd-agent",
			func() error { return windows.ERROR_ACCESS_DENIED },
			func() (svc.State, error) { return svc.Running, nil },
			time.Second,
			5*time.Millisecond,
		)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("got %v, want ERROR_ACCESS_DENIED", err)
		}
	})

	t.Run("times out if service never stops", func(t *testing.T) {
		err := stopWith(
			t.Context(),
			"runherd-agent",
			func() error { return windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL },
			func() (svc.State, error) { return svc.StartPending, nil },
			30*time.Millisecond,
			5*time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "does not react") {
			t.Fatalf("got %v, want timeout error", err)
		}
	})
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
		if err := letInPorts(t.Context(), r, program, []string{"7443"}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := systemOutput(t.Context(), "netsh.exe", "advfirewall", "firewall", "show", "rule", "name="+r.name(), "verbose")
	if err != nil || !strings.Contains(out, `C:\Program Files\Runherd\new.exe`) || strings.Contains(out, "old.exe") {
		t.Errorf("%v: %s", err, out)
	}
	if !strings.Contains(out, "7443") || strings.Contains(out, "Public") {
		t.Errorf("unexpected firewall scope: %s", out)
	}
}
