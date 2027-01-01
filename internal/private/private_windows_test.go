package private

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// securityDescriptor returns who owns a file or directory and its DACL.
func securityDescriptor(t *testing.T, path string) *windows.SECURITY_DESCRIPTOR {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd
}

// rights returns who owns a file or directory and who may use it, in Windows'
// notation, where ID marks what is inherited.
func rights(t *testing.T, path string) string {
	t.Helper()
	return securityDescriptor(t, path).String()
}

func currentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return me.User.Sid
}

func wantOwnACEs(me *windows.SID) int {
	if windows.GetCurrentProcessToken().IsElevated() ||
		me.IsWellKnown(windows.WinLocalSystemSid) ||
		me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return 2
	}
	return 3
}

func setProtectedDACL(t *testing.T, path, sddl string) {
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

func assertOwnRights(t *testing.T, path string, me *windows.SID, wantProtected bool) {
	t.Helper()
	sd := securityDescriptor(t, path)
	got := sd.String()
	// SDDL may include additional control flags between P and the first ACE.
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if wantProtected && control&windows.SE_DACL_PROTECTED == 0 {
		t.Errorf("%s is not protected: %s", path, got)
	}
	if strings.Count(got, "(") != wantOwnACEs(me) {
		t.Errorf("%s has %d ACEs, want %d: %s", path, strings.Count(got, "("), wantOwnACEs(me), got)
	}
	for _, bad := range []string{";;;BU)", ";;;OW)", "(D;"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s still contains %q: %s", path, bad, got)
		}
	}
	if !strings.Contains(got, ";;;SY)") || !strings.Contains(got, ";;;BA)") {
		t.Errorf("%s missing SY or BA: %s", path, got)
	}
	elevated := windows.GetCurrentProcessToken().IsElevated()
	if elevated && !me.IsWellKnown(windows.WinLocalSystemSid) && !me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		if !strings.HasPrefix(got, "O:BA") {
			t.Errorf("%s elevated dir not owned by BA: %s", path, got)
		}
		if strings.Contains(got, ";;;"+me.String()+")") {
			t.Errorf("%s elevated dir unexpectedly grants personal SID %s: %s", path, me.String(), got)
		}
	} else if !me.IsWellKnown(windows.WinLocalSystemSid) && !me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		if !strings.Contains(got, ";;;"+me.String()+")") {
			t.Errorf("%s missing current user %s: %s", path, me.String(), got)
		}
	}
}

// open makes a directory with a file that everybody can read, like below ProgramData.
func open(t *testing.T) (dir, file string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "dir")
	if err := mkdir(dir, admins+also("OW")+"(A;OICI;FRFX;;;BU)"); err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "Runherd")
	file = filepath.Join(dir, "agent.yaml")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rights(t, file), ";;;BU)") {
		t.Skip("this file system does not keep rights")
	}
	return dir, file
}

func TestWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanner, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { scanner.Close() })
	if err := Write(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "new" {
		t.Errorf("%q, %v", b, err)
	}
}

func TestDir(t *testing.T) {
	shared, _ := open(t)
	if err := Dir(shared); err != nil || !strings.Contains(rights(t, shared), ";;;BU)") {
		t.Errorf("the rights of a directory that exists are changed: %s, %v", rights(t, shared), err)
	}
	dir := filepath.Join(t.TempDir(), "above", "dir")
	for range 2 {
		if err := Dir(dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if got := rights(t, d); !strings.Contains(got, "D:P") || strings.Count(got, "(") != 3 {
			t.Errorf("%s: %s", d, got)
		}
	}
	if err := Dir(`X:\is\not\there`); err == nil {
		t.Error("a drive that is missing cannot have directories")
	}
	// Reject regular file, empty path, volume root, and parent traversal.
	file := filepath.Join(filepath.Dir(shared), "plain.txt")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", file, filepath.Join(file, "sub"), `C:\`, shared + `\..\other`} {
		if err := Dir(bad); err == nil {
			t.Errorf("Dir(%q) succeeded, want error", bad)
		}
	}
	// Reject junction and path through junction without modifying target.
	base := filepath.Dir(shared)
	junction := filepath.Join(base, "dir-junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, shared).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	defer os.Remove(junction)
	if err := Dir(junction); err == nil {
		t.Error("Dir succeeded on a junction")
	}
	if err := Dir(filepath.Join(junction, "missing")); err == nil {
		t.Error("Dir succeeded through a junction")
	}
	if _, err := os.Lstat(filepath.Join(shared, "missing")); err == nil {
		t.Error("Dir created a directory through a junction")
	}
	// Reject null DACL on existing directory.
	nullDir := filepath.Join(t.TempDir(), "null-dacl")
	if err := os.Mkdir(nullDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, nullDir, "")
	if err := Dir(nullDir); err == nil {
		t.Error("Dir succeeded on a directory with a null DACL")
	}
	// Reject untrusted owner on existing directory (when elevated).
	if windows.GetCurrentProcessToken().IsElevated() {
		untrusted := filepath.Join(t.TempDir(), "untrusted")
		if err := os.Mkdir(untrusted, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("icacls", untrusted, "/setowner", "*S-1-5-19").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if err := Dir(untrusted); err == nil || !strings.Contains(err.Error(), untrusted+" belongs to ") {
			t.Errorf("Dir(untrusted) = %v, want untrusted owner error", err)
		}
	}
}

func TestOwn(t *testing.T) {
	me := currentUserSID(t)
	dir, file := open(t)
	parent := filepath.Dir(dir)
	sibling := filepath.Join(parent, "unrelated.txt")
	if err := os.WriteFile(sibling, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Own(dir); err != nil {
			t.Fatal(err)
		}
		assertOwnRights(t, dir, me, true)
		assertOwnRights(t, file, me, false)
	}
	// Parent directory and unrelated sibling must not be altered.
	for _, p := range []string{parent, sibling} {
		if got := rights(t, p); !strings.Contains(got, ";;;BU)") {
			t.Errorf("unrelated path %s changed: %s", p, got)
		}
	}
	// Fresh nested directory with trailing slash and forward slashes.
	fresh := filepath.Join(t.TempDir(), "above", "data")
	if err := Own(filepath.ToSlash(fresh) + "/"); err != nil {
		t.Fatal(err)
	}
	assertOwnRights(t, fresh, me, true)

	// Invalid paths must fail without modifying existing files.
	for _, bad := range []string{"", `X:\is\not\there`, sibling} {
		if err := Own(bad); err == nil {
			t.Errorf("Own(%q) succeeded, want error", bad)
		}
	}
	if got := rights(t, sibling); !strings.Contains(got, ";;;BU)") {
		t.Errorf("file %s changed after rejected Own: %s", sibling, got)
	}
}

func TestOwnProtectedACL(t *testing.T) {
	me := currentUserSID(t)
	// Skip on filesystems that do not persist ACLs.
	probe, _ := open(t)
	if !strings.Contains(rights(t, probe), ";;;BU)") {
		t.Skip("this file system does not keep rights")
	}
	base := ownSDDL(me)
	cases := []struct {
		name string
		sddl string
	}{
		{name: "extra_users", sddl: base + "(A;OICI;FRFX;;;BU)"},
		{name: "owner_rights", sddl: admins + also("OW")},
		{name: "reduced_rights", sddl: "D:P(A;OICI;FA;;;SY)(A;OICI;FRFX;;;BA)" + func() string {
			if me.IsWellKnown(windows.WinLocalSystemSid) || me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
				return ""
			}
			return "(A;OICI;FRFX;;;" + me.String() + ")"
		}()},
		{name: "extra_deny", sddl: base + "(D;;FW;;;BU)"},
		{name: "null_dacl", sddl: ""},
	}
	if !me.IsWellKnown(windows.WinLocalSystemSid) && !me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		cases = append(cases, struct {
			name string
			sddl string
		}{name: "missing_admin", sddl: "D:P(A;OICI;FA;;;SY)" + also(me.String())})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "state.db")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			setProtectedDACL(t, dir, tc.sddl)
			if err := Own(dir); err != nil {
				t.Fatal(err)
			}
			assertOwnRights(t, dir, me, true)
			assertOwnRights(t, file, me, false)
		})
	}
}

func TestOwnRejectsReparsePoints(t *testing.T) {
	target, _ := open(t)
	existing := filepath.Join(target, "existing")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	base := filepath.Dir(target)
	sibling := filepath.Join(base, "sibling")
	if err := os.Mkdir(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(base, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	defer os.Remove(junction)

	missing := filepath.Join(junction, "missing")
	for _, p := range []string{junction, filepath.Join(junction, "existing"), missing, junction + `\..\sibling`} {
		if err := Own(p); err == nil {
			t.Errorf("Own(%q) succeeded, want error for reparse point", p)
		}
	}
	if _, err := os.Lstat(filepath.Join(target, "missing")); err == nil {
		t.Error("Own created a directory through a junction")
	}
	for _, p := range []string{target, existing, sibling} {
		if got := rights(t, p); !strings.Contains(got, ";;;BU)") {
			t.Errorf("%s ACL changed through junction: %s", p, got)
		}
	}

	// Dangling junction must also be rejected.
	gone := filepath.Join(base, "gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(base, "dangling")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", dangling, gone).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J dangling: %v: %s", err, out)
	}
	defer os.Remove(dangling)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if err := Own(dangling); err == nil {
		t.Error("Own succeeded on a dangling junction")
	}

	// Also cover directory symlink when the environment allows creating one.
	sym := filepath.Join(base, "symlink")
	if err := os.Symlink(target, sym); err == nil {
		defer os.Remove(sym)
		if err := Own(sym); err == nil {
			t.Error("Own succeeded on a directory symlink")
		}
		if got := rights(t, target); !strings.Contains(got, ";;;BU)") {
			t.Errorf("target ACL changed through symlink: %s", got)
		}
	}
}

func TestOwnRejectsUnsuitableOwner(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}
	me := currentUserSID(t)
	for _, protect := range []bool{false, true} {
		dir, _ := open(t)
		if protect {
			setProtectedDACL(t, dir, ownSDDL(me)+"(A;OICI;FRFX;;;BU)")
		}
		if out, err := exec.Command("icacls", dir, "/setowner", "*S-1-5-19").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		err := Own(dir)
		if err == nil || !strings.Contains(err.Error(), dir+" belongs to ") {
			t.Errorf("protect=%v: want untrusted owner error for %s, got %v", protect, dir, err)
		}
		if got := rights(t, dir); !strings.Contains(got, ";;;BU)") || !strings.Contains(got, "O:LS") {
			t.Errorf("protect=%v: rejected dir was modified: %s", protect, got)
		}
	}
}

func TestOwnAllowsAdminOwner(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}
	me := currentUserSID(t)
	dir, file := open(t)
	setProtectedDACL(t, dir, ownSDDL(me)+"(A;OICI;FRFX;;;BU)")
	if out, err := exec.Command("icacls", dir, "/setowner", "*S-1-5-32-544").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := Own(dir); err != nil {
		t.Fatal(err)
	}
	assertOwnRights(t, dir, me, true)
	assertOwnRights(t, file, me, false)
	if got := rights(t, dir); !strings.HasPrefix(got, "O:BA") {
		t.Errorf("owner changed unexpectedly: %s", got)
	}
}

func TestSplitPath(t *testing.T) {
	cases := []struct {
		in    string
		root  string
		parts []string
	}{
		{in: `C:\a\b\c`, root: `C:\`, parts: []string{"a", "b", "c"}},
		{in: `C:\a\b\c\`, root: `C:\`, parts: []string{"a", "b", "c"}},
		{in: `C:/a/./b`, root: `C:\`, parts: []string{"a", "b"}},
		{in: `C:\a\junction\..\b`, root: `C:\`, parts: []string{"a", "junction", "..", "b"}},
		{in: `C:\`, root: `C:\`, parts: nil},
		{in: `\\server\share\dir\data`, root: `\\server\share\`, parts: []string{"dir", "data"}},
		{in: `\\?\C:\a\b`, root: `\\?\C:\`, parts: []string{"a", "b"}},
		{in: `\\?\C:\a\.\b`, root: `\\?\C:\`, parts: []string{"a", "b"}},
		{in: `\\?\UNC\server\share\a\b`, root: `\\?\UNC\server\share\`, parts: []string{"a", "b"}},
	}
	for _, tc := range cases {
		root, parts, err := splitPath(tc.in)
		if err != nil {
			t.Errorf("splitPath(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if root != tc.root || !reflect.DeepEqual(parts, tc.parts) {
			t.Errorf("splitPath(%q) = (%q, %v), want (%q, %v)", tc.in, root, parts, tc.root, tc.parts)
		}
	}
	if _, _, err := splitPath(""); err == nil {
		t.Error("splitPath(\"\") succeeded, want error")
	}
	for _, bad := range []string{`D:sub`, `D:sub\dir`, `D:`, `c:foo`, `D:a\b\..`, `D:..`} {
		if _, _, err := splitPath(bad); err == nil || !strings.Contains(err.Error(), "drive-relative") {
			t.Errorf("splitPath(%q) = %v, want drive-relative refusal", bad, err)
		}
	}
}

func TestResolvesToRoot(t *testing.T) {
	for _, tc := range []struct {
		parts []string
		want  bool
	}{
		{nil, true},
		{[]string{"."}, true},
		{[]string{".."}, true},
		{[]string{"a", ".."}, true},
		{[]string{"a", "b", "..", ".."}, true},
		{[]string{"a", "..", ".."}, true},
		{[]string{"a", ".", ".."}, true},
		{[]string{"a"}, false},
		{[]string{"a", "..", "b"}, false},
		{[]string{"a", "b", ".."}, false},
	} {
		if got := resolvesToRoot(tc.parts); got != tc.want {
			t.Errorf("resolvesToRoot(%v) = %v, want %v", tc.parts, got, tc.want)
		}
	}
}

func TestOwnAndAdminsRejectVolumeAndUNCRoots(t *testing.T) {
	roots := []string{
		`C:\`,
		`C:/`,
		`D:\`,
		`D:\foo\..`,
		`D:\foo\bar\..\..`,
		`\\server\share`,
		`\\server\share\`,
		`//server/share/`,
		`\\server\share\foo\..`,
		`\\?\C:\`,
		`\\?\C:\.`,
		`\\?\C:\foo\..`,
		`\\?\UNC\server\share`,
		`\\?\UNC\server\share\`,
		`\\?\UNC\server\share\foo\..`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\`,
		`\\.\C:\`,
	}
	for _, p := range roots {
		if err := CheckDir(p); err == nil || !strings.Contains(err.Error(), "volume or share root") {
			t.Errorf("CheckDir(%q) = %v, want volume or share root refusal", p, err)
		}
		if err := Own(p); err == nil || !strings.Contains(err.Error(), "volume or share root") {
			t.Errorf("Own(%q) = %v, want volume or share root refusal", p, err)
		}
		if err := Admins(p); err == nil || !strings.Contains(err.Error(), "volume or share root") {
			t.Errorf("Admins(%q) = %v, want volume or share root refusal", p, err)
		}
		if err := Ensure(p, "runherd-server"); err == nil || !strings.Contains(err.Error(), "volume or share root") {
			t.Errorf("Ensure(%q) = %v, want volume or share root refusal", p, err)
		}
	}
}

func TestCheckDirAndRejectDotDot(t *testing.T) {
	// Valid paths are accepted without creating directories.
	missing := filepath.Join(t.TempDir(), "not-created", "data")
	for _, ok := range []string{
		missing,
		`C:\Runherd\data`,
		`\\server\share\runherd\data`,
		`\\?\C:\Runherd\data`,
		`\\?\UNC\server\share\runherd\data`,
		`C:\a..b\data`,
	} {
		if err := CheckDir(ok); err != nil {
			t.Errorf("CheckDir(%q) unexpected error: %v", ok, err)
		}
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("CheckDir created %s: %v", missing, err)
	}

	// Existing directory traversal a\b\.. must be rejected without modifying parent ACL.
	parent, _ := open(t)
	child := filepath.Join(parent, "child")
	sibling := filepath.Join(parent, "sibling")
	for _, d := range []string{child, sibling} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	beforeParent := rights(t, parent)
	beforeSibling := rights(t, sibling)
	for _, p := range []string{
		`D:sub`,
		`D:sub\dir`,
		`D:`,
		`D:a\b\..`,
		`D:..`,
	} {
		if err := CheckDir(p); err == nil || !strings.Contains(err.Error(), "drive-relative") {
			t.Errorf("CheckDir(%q) = %v, want drive-relative refusal", p, err)
		}
		if err := Own(p); err == nil || !strings.Contains(err.Error(), "drive-relative") {
			t.Errorf("Own(%q) = %v, want drive-relative refusal", p, err)
		}
		if err := Ensure(p, "runherd-server"); err == nil || !strings.Contains(err.Error(), "drive-relative") {
			t.Errorf("Ensure(%q) = %v, want drive-relative refusal", p, err)
		}
		if err := Admins(p); err == nil || !strings.Contains(err.Error(), "drive-relative") {
			t.Errorf("Admins(%q) = %v, want drive-relative refusal", p, err)
		}
	}
	for _, p := range []string{
		child + `\..`,
		child + `\..\sibling`,
		child + `\.. `,
		child + `\.. .`,
		`C:\a\b\..`,
		`C:\a\..\b`,
		`C:\a\b\.. .`,
		`C:\a\...\b`,
		`\a\b\..`,
		`..\sibling`,
		`\\server\share\a\b\..`,
		`\\?\C:\a\b\..`,
		`\\?\C:\a\.. .\b`,
		`\\?\UNC\server\share\a\b\..`,
	} {
		if err := CheckDir(p); err == nil || !strings.Contains(err.Error(), "..") {
			t.Errorf("CheckDir(%q) = %v, want '..' refusal", p, err)
		}
		if err := Own(p); err == nil || !strings.Contains(err.Error(), "..") {
			t.Errorf("Own(%q) = %v, want '..' refusal", p, err)
		}
		if err := Ensure(p, "runherd-server"); err == nil || !strings.Contains(err.Error(), "..") {
			t.Errorf("Ensure(%q) = %v, want '..' refusal", p, err)
		}
		if err := Admins(p); err == nil || !strings.Contains(err.Error(), "..") {
			t.Errorf("Admins(%q) = %v, want '..' refusal", p, err)
		}
	}
	if after := rights(t, parent); after != beforeParent {
		t.Errorf("parent ACL mutated:\n before: %s\n after:  %s", beforeParent, after)
	}
	if after := rights(t, sibling); after != beforeSibling {
		t.Errorf("sibling ACL mutated:\n before: %s\n after:  %s", beforeSibling, after)
	}
}

func TestVirtualServiceSID(t *testing.T) {
	lower := virtualServiceSID("runherd-server")
	upper := virtualServiceSID("RUNHERD-SERVER")
	if lower == nil || !lower.IsValid() || upper == nil || !lower.Equals(upper) {
		t.Fatalf("virtualServiceSID mismatch: lower=%v upper=%v", lower, upper)
	}
	if !strings.HasPrefix(lower.String(), "S-1-5-80-") {
		t.Errorf("virtualServiceSID = %s, want S-1-5-80- prefix", lower.String())
	}
	// Known test vector from Microsoft's service SID algorithm for "MSSQLSERVER".
	if got := virtualServiceSID("MSSQLSERVER"); got == nil || got.String() != "S-1-5-80-3880718306-3832830129-1677859214-2598158968-1052248003" {
		t.Errorf("virtualServiceSID(MSSQLSERVER) = %v, want S-1-5-80-3880718306-3832830129-1677859214-2598158968-1052248003", got)
	}
	if want := "S-1-5-80-546252684-1286282659-3882792849-419902692-4169243491"; lower.String() != want {
		t.Errorf("virtualServiceSID(runherd-server) = %s, want %s", lower.String(), want)
	}
}

func TestOwnSDDLAndElevatedSetupToService(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID("runherd-server")
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}

	// Elevated setup omits the admin's personal SID and assigns O:BA, matching place_windows.go.
	elevSDDL := ownSDDLFor(adminSID, true)
	if elevSDDL != "O:BA"+admins {
		t.Fatalf("ownSDDLFor(admin, elevated) = %q, want %q", elevSDDL, "O:BA"+admins)
	}
	if strings.Contains(elevSDDL, adminSID.String()) {
		t.Fatalf("elevated ownSDDL leaked personal SID: %s", elevSDDL)
	}
	elevDirSDDL := dirSDDLFor(adminSID, true)
	if elevDirSDDL != "O:BA"+admins+also("OW") {
		t.Fatalf("dirSDDLFor(admin, elevated) = %q, want %q", elevDirSDDL, "O:BA"+admins+also("OW"))
	}

	// Unprivileged per-user and service callers retain their own SID ACE.
	unelevSDDL := ownSDDLFor(adminSID, false)
	if unelevSDDL != admins+also(adminSID.String()) {
		t.Fatalf("ownSDDLFor(admin, unprivileged) = %q, want %q", unelevSDDL, admins+also(adminSID.String()))
	}
	svcOwnSDDL := ownSDDLFor(svcSID, false)
	if svcOwnSDDL != admins+also(svcSID.String()) {
		t.Fatalf("ownSDDLFor(service, unprivileged) = %q, want %q", svcOwnSDDL, admins+also(svcSID.String()))
	}

	// ownAllowedSIDsFor excludes personal SID when elevated.
	elevAllowed, err := ownAllowedSIDsFor(adminSID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(elevAllowed) != 2 || hasSID(elevAllowed, adminSID) {
		t.Fatalf("ownAllowedSIDsFor(admin, elevated) unexpectedly included personal SID: %v", elevAllowed)
	}
	unelevAllowed, err := ownAllowedSIDsFor(adminSID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(unelevAllowed) != 3 || !hasSID(unelevAllowed, adminSID) {
		t.Fatalf("ownAllowedSIDsFor(admin, unprivileged) missing personal SID: %v", unelevAllowed)
	}

	// Fresh elevated setup dir + service grant is accepted by NT SERVICE\runherd-server.
	freshSvcSD, err := windows.SecurityDescriptorFromString(elevSDDL + also(svcSID.String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspectExistingSD(freshSvcSD, `C:\Runherd\server`, svcSID, []*windows.SID{svcSID}); err != nil {
		t.Errorf("fresh elevated dir with service grant rejected by service identity: %v", err)
	}

	// Legacy dir with personal SID of elevated admin is rejected by service identity.
	legacyPersonalSD, err := windows.SecurityDescriptorFromString("O:" + adminSID.String() + admins + also(adminSID.String()) + also(svcSID.String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspectExistingSD(legacyPersonalSD, `C:\Runherd\server`, svcSID, []*windows.SID{svcSID}); err == nil {
		t.Error("service identity accepted dir owned by/granting elevated admin personal SID")
	}
	legacyBAWithPersonalSD, err := windows.SecurityDescriptorFromString("O:BA" + admins + also(adminSID.String()) + also(svcSID.String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspectExistingSD(legacyBAWithPersonalSD, `C:\Runherd\server`, svcSID, []*windows.SID{svcSID}); err == nil {
		t.Error("service identity accepted dir granting elevated admin personal SID")
	}
}

func TestEnsurePreservesServiceACEs(t *testing.T) {
	me := currentUserSID(t)
	probe, _ := open(t)
	if !strings.Contains(rights(t, probe), ";;;BU)") {
		t.Skip("this file system does not keep rights")
	}
	svcSID := virtualServiceSID("runherd-server")
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}

	// Existing protected service directory (with optional OW or Modify rights on service SID).
	for _, tc := range []struct {
		name string
		sddl string
	}{
		{name: "service_full", sddl: admins + also(svcSID.String())},
		{name: "install_with_ow", sddl: admins + also("OW") + also(svcSID.String())},
		{name: "service_modify", sddl: admins + "(A;OICI;0x1301bf;;;" + svcSID.String() + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			setProtectedDACL(t, dir, tc.sddl)
			before := rights(t, dir)
			if err := Ensure(dir, "runherd-server"); err != nil {
				t.Fatalf("Ensure(%s): %v", tc.name, err)
			}
			if after := rights(t, dir); after != before {
				t.Errorf("Ensure mutated DACL:\n before: %s\n after:  %s", before, after)
			}
		})
	}

	// Fresh missing directory (e.g. PostgreSQL --recovery with new data_dir).
	fresh := filepath.Join(t.TempDir(), "above", "data")
	if err := Ensure(fresh, "runherd-server"); err != nil {
		t.Fatalf("Ensure missing dir: %v", err)
	}
	assertOwnRights(t, fresh, me, true)

	// Inherited temp directory containing only SY, BA, and current user.
	inherited := filepath.Join(t.TempDir(), "inherited")
	if err := os.Mkdir(inherited, 0o755); err != nil {
		t.Fatal(err)
	}
	beforeInherited := rights(t, inherited)
	if !strings.Contains(beforeInherited, ";;;BU)") && !strings.Contains(beforeInherited, ";;;WD)") && !strings.Contains(beforeInherited, ";;;AU)") {
		if err := Ensure(inherited, "runherd-server"); err != nil {
			t.Errorf("Ensure inherited private dir failed: %v (%s)", err, beforeInherited)
		}
		if after := rights(t, inherited); after != beforeInherited {
			t.Errorf("Ensure mutated inherited dir:\n before: %s\n after:  %s", beforeInherited, after)
		}
	}

	// Synthetic configured service identity accepted when provided, rejected otherwise.
	customSID, err := windows.StringToSid("S-1-5-21-111111111-222222222-333333333-1001")
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("O:BA" + admins + also(customSID.String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspectExistingSD(sd, `C:\Runherd\server`, me, []*windows.SID{customSID}); err != nil {
		t.Errorf("configured service SID rejected: %v", err)
	}
	if err := inspectExistingSD(sd, `C:\Runherd\server`, me, nil); err == nil {
		t.Error("unexpected non-service SID accepted")
	}

	// Configured service identity accepted as owner when provided, rejected otherwise.
	ownedSD, err := windows.SecurityDescriptorFromString("O:" + customSID.String() + admins + also(customSID.String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspectExistingSD(ownedSD, `C:\Runherd\server`, me, []*windows.SID{customSID}); err != nil {
		t.Errorf("configured service SID owner rejected: %v", err)
	}
	if err := inspectExistingSD(ownedSD, `C:\Runherd\server`, me, nil); err == nil {
		t.Error("unexpected non-service owner accepted")
	}
}

func TestEnsureRejectsUntrustedDirectories(t *testing.T) {
	shared, _ := open(t)
	beforeShared := rights(t, shared)
	if err := Ensure(shared, "runherd-server"); err == nil {
		t.Error("Ensure accepted directory readable by BUILTIN\\Users")
	}
	if after := rights(t, shared); after != beforeShared {
		t.Errorf("Ensure mutated rejected dir:\n before: %s\n after:  %s", beforeShared, after)
	}

	sibling := filepath.Join(filepath.Dir(shared), "file.txt")
	if err := os.WriteFile(sibling, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", `X:\is\not\there`, sibling} {
		if err := Ensure(bad, "runherd-server"); err == nil {
			t.Errorf("Ensure(%q) succeeded, want error", bad)
		}
	}

	svcSID := virtualServiceSID("runherd-server")
	cases := []struct {
		name string
		sddl string
	}{
		{name: "extra_users", sddl: admins + also(svcSID.String()) + "(A;OICI;FRFX;;;BU)"},
		{name: "extra_everyone", sddl: admins + "(A;OICI;FRFX;;;WD)"},
		{name: "extra_auth_users", sddl: admins + "(A;OICI;FRFX;;;AU)"},
		{name: "extra_deny", sddl: admins + "(D;;FW;;;BU)"},
		{name: "null_dacl", sddl: ""},
		{name: "missing_admin", sddl: "D:P(A;OICI;FA;;;SY)" + also(svcSID.String())},
		{name: "reduced_admin", sddl: "D:P(A;OICI;FA;;;SY)(A;OICI;FRFX;;;BA)" + also(svcSID.String())},
		{name: "inherit_only_admin", sddl: "D:P(A;OICI;FA;;;SY)(A;OICIIO;FA;;;BA)" + also(svcSID.String())},
		{name: "unrelated_user", sddl: admins + "(A;OICI;FA;;;S-1-5-21-111111111-222222222-333333333-1002)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			setProtectedDACL(t, dir, tc.sddl)
			before := rights(t, dir)
			if err := Ensure(dir, "runherd-server"); err == nil {
				t.Errorf("Ensure(%s) succeeded, want error", tc.name)
			}
			if after := rights(t, dir); after != before {
				t.Errorf("Ensure(%s) mutated rejected dir:\n before: %s\n after:  %s", tc.name, before, after)
			}
		})
	}

	// Untrusted owner rejected without mutation (when elevated).
	if windows.GetCurrentProcessToken().IsElevated() {
		dir := filepath.Join(t.TempDir(), "owned")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		setProtectedDACL(t, dir, admins+also(svcSID.String()))
		if out, err := exec.Command("icacls", dir, "/setowner", "*S-1-5-19").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		before := rights(t, dir)
		if err := Ensure(dir, "runherd-server"); err == nil || !strings.Contains(err.Error(), dir+" belongs to ") {
			t.Errorf("want untrusted owner error, got %v", err)
		}
		if after := rights(t, dir); after != before {
			t.Errorf("Ensure mutated untrusted-owner dir:\n before: %s\n after:  %s", before, after)
		}
	}

	// Reparse point rejected without modifying target.
	base := filepath.Dir(shared)
	junction := filepath.Join(base, "ensure-junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, shared).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	defer os.Remove(junction)
	if err := Ensure(junction, "runherd-server"); err == nil {
		t.Error("Ensure succeeded on a junction")
	}
	if err := Ensure(filepath.Join(junction, "missing"), "runherd-server"); err == nil {
		t.Error("Ensure succeeded through a junction")
	}
	if _, err := os.Lstat(filepath.Join(shared, "missing")); err == nil {
		t.Error("Ensure created a directory through a junction")
	}
	if after := rights(t, shared); after != beforeShared {
		t.Errorf("Ensure mutated junction target:\n before: %s\n after:  %s", beforeShared, after)
	}
}

func TestAdminsSDClassification(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID(adminsServerService)
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}
	svcOwners := []*windows.SID{svcSID}
	allowedACEs, err := adminsAllowedACESIDs(svcOwners)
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

	for _, tc := range []struct {
		name      string
		sddl      string
		wantClean bool
	}{
		{"admins_only", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", true},
		{"restricted_read_only", "O:BAD:P(A;;FR;;;SY)(A;;FR;;;BA)", true},
		{"service_read_file", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;;FR;;;" + svcSID.String() + ")", true},
		{"service_protected_dir", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + svcSID.String() + ")", true},
		{"owner_rights_and_ti", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;FA;;;" + trustedInstallerSIDString + ")", true},
		{"explicit_users", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;FRFX;;;BU)", false},
		{"explicit_personal_sid", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;FA;;;" + adminSID.String() + ")", false},
		{"explicit_everyone", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;;FR;;;WD)", false},
		{"deny_ace", "O:BAD:P(D;;FW;;;BU)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", false},
		{"empty_dacl", "O:BAD:P", false},
		{"null_dacl", "O:BAD:NO_ACCESS_CONTROL", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clean, err := isCleanAdminsDACL(mustSD(tc.sddl), allowedACEs)
			if err != nil {
				t.Fatalf("isCleanAdminsDACL(%s): %v", tc.name, err)
			}
			if clean != tc.wantClean {
				t.Errorf("isCleanAdminsDACL(%s) = %v, want %v (%s)", tc.name, clean, tc.wantClean, tc.sddl)
			}
		})
	}

	// Owner classification.
	for _, tc := range []struct {
		name      string
		sddl      string
		wantClaim bool
		wantErr   bool
	}{
		{"system", "O:SYD:P(A;;FA;;;SY)", false, false},
		{"ba", "O:BAD:P(A;;FA;;;BA)", false, false},
		{"service", "O:" + svcSID.String() + "D:P(A;;FA;;;BA)", false, false},
		{"me", "O:" + adminSID.String() + "D:P(A;;FA;;;BA)", true, false},
		{"local_service_rejected", "O:LSD:P(A;;FA;;;BA)", false, true},
		{"hyperv_vm_owner_rejected", "O:S-1-5-83-0D:P(A;;FA;;;BA)", false, true},
		{"other_user_rejected", "O:S-1-5-21-1000-2000-3000-1002D:P(A;;FA;;;BA)", false, true},
	} {
		t.Run("owner_"+tc.name, func(t *testing.T) {
			claim, err := classifyAdminsOwner(mustSD(tc.sddl), `C:\ProgramData\Runherd\item`, adminSID, svcOwners)
			if (err != nil) != tc.wantErr {
				t.Fatalf("classifyAdminsOwner(%s) err=%v, wantErr=%v", tc.name, err, tc.wantErr)
			}
			if claim != tc.wantClaim {
				t.Errorf("classifyAdminsOwner(%s) claim=%v, want %v", tc.name, claim, tc.wantClaim)
			}
		})
	}
}

func TestAdminsLeafReparseTagValidation(t *testing.T) {
	afUnixTag := func() (fileAttributeTagInfo, error) {
		return fileAttributeTagInfo{
			FileAttributes: windows.FILE_ATTRIBUTE_REPARSE_POINT,
			ReparseTag:     ioReparseTagAFUnix,
		}, nil
	}
	reparseInfo := windows.ByHandleFileInformation{FileAttributes: windows.FILE_ATTRIBUTE_REPARSE_POINT}
	regularInfo := windows.ByHandleFileInformation{FileAttributes: windows.FILE_ATTRIBUTE_NORMAL}
	dirInfo := windows.ByHandleFileInformation{FileAttributes: windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT}

	// Regular non-reparse file passes without reading a reparse tag.
	if err := isAllowedLeafReparse("server.yaml", `C:\ProgramData\Runherd\server.yaml`, regularInfo, func() (fileAttributeTagInfo, error) {
		t.Fatal("getTag called for non-reparse file")
		return fileAttributeTagInfo{}, nil
	}); err != nil {
		t.Fatalf("regular file rejected: %v", err)
	}

	// Legitimate admin.sock AF_UNIX leaf reparse point (case-insensitive) passes.
	for _, name := range []string{"admin.sock", "ADMIN.SOCK"} {
		if err := isAllowedLeafReparse(name, `C:\ProgramData\Runherd\server\`+name, reparseInfo, afUnixTag); err != nil {
			t.Errorf("AF_UNIX leaf %q rejected: %v", name, err)
		}
	}

	// Non-admin.sock leaf, directories, non-AF_UNIX tags, and tag mismatches are rejected.
	cases := []struct {
		name   string
		leaf   string
		info   windows.ByHandleFileInformation
		getTag func() (fileAttributeTagInfo, error)
	}{
		{"other_name_af_unix", "other.sock", reparseInfo, afUnixTag},
		{"directory_admin_sock", "admin.sock", dirInfo, afUnixTag},
		{"symlink_tag", "admin.sock", reparseInfo, func() (fileAttributeTagInfo, error) {
			return fileAttributeTagInfo{FileAttributes: windows.FILE_ATTRIBUTE_REPARSE_POINT, ReparseTag: 0xA000000C}, nil
		}},
		{"mount_point_tag", "admin.sock", reparseInfo, func() (fileAttributeTagInfo, error) {
			return fileAttributeTagInfo{FileAttributes: windows.FILE_ATTRIBUTE_REPARSE_POINT, ReparseTag: 0xA0000003}, nil
		}},
		{"tag_reports_directory", "admin.sock", reparseInfo, func() (fileAttributeTagInfo, error) {
			return fileAttributeTagInfo{FileAttributes: windows.FILE_ATTRIBUTE_REPARSE_POINT | windows.FILE_ATTRIBUTE_DIRECTORY, ReparseTag: ioReparseTagAFUnix}, nil
		}},
		{"tag_missing_reparse", "admin.sock", reparseInfo, func() (fileAttributeTagInfo, error) {
			return fileAttributeTagInfo{FileAttributes: windows.FILE_ATTRIBUTE_NORMAL, ReparseTag: ioReparseTagAFUnix}, nil
		}},
		{"tag_error", "admin.sock", reparseInfo, func() (fileAttributeTagInfo, error) {
			return fileAttributeTagInfo{}, errors.New("boom")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := isAllowedLeafReparse(tc.leaf, `C:\ProgramData\Runherd\server\`+tc.leaf, tc.info, tc.getTag); err == nil {
				t.Errorf("%s unexpectedly accepted", tc.name)
			}
		})
	}
}

func TestAdminsHyperVDiskPermissionsAndSanitization(t *testing.T) {
	adminSID, err := windows.StringToSid("S-1-5-21-1000-2000-3000-1001")
	if err != nil {
		t.Fatal(err)
	}
	svcSID := virtualServiceSID(adminsServerService)
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}
	svcOwners := []*windows.SID{svcSID}
	allowedACEs, err := adminsAllowedACESIDs(svcOwners)
	if err != nil {
		t.Fatal(err)
	}
	const (
		vmSID  = "S-1-5-83-1-123456-234567-345678-456789"
		vmGUID = "12345678-90AB-CDEF-1234-567890ABCDEF"
	)
	mustSD := func(sddl string) *windows.SECURITY_DESCRIPTOR {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
		}
		return sd
	}
	ownerOf := func(sd *windows.SECURITY_DESCRIPTOR) *windows.SID {
		t.Helper()
		o, _, err := sd.Owner()
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	rel := func(p string) []string {
		if p == "" {
			return nil
		}
		return strings.Split(p, "/")
	}

	for _, tc := range []struct {
		name      string
		sddl      string
		isDir     bool
		path      string
		wantClean bool
	}{
		// Shared base image files under agent/vms/hyperv/images/.
		{"all_vms_gr_on_shared_vhdx_sy", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/images/base.vhdx", true},
		{"all_vms_fgr_on_shared_vhdx_ba", "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;S-1-5-83-0)", false, "AGENT/VMS/HYPERV/IMAGES/DISK.VHDX", true},
		{"per_vm_rw_on_shared_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x12019f;;;" + vmSID + ")", false, "agent/vms/hyperv/images/base.vhdx", true},
		{"per_vm_modify_on_shared_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/images/base.vhdx", false},
		{"per_vm_fa_on_shared_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/images/base.vhdx", false},
		{"all_vms_gw_on_shared_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GW;;;S-1-5-83-0)", false, "agent/vms/hyperv/images/base.vhdx", false},
		{"all_vms_fa_on_shared_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;S-1-5-83-0)", false, "agent/vms/hyperv/images/base.vhdx", false},
		{"all_vms_oici_on_shared_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;OICI;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/images/base.vhdx", false},
		{"all_vms_on_images_yaml_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/images/agent.yaml", false},
		{"all_vms_on_service_owned_vhdx_rejected", "O:" + svcSID.String() + "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/images/base.vhdx", false},

		// Per-VM disk and ISO files under agent/vms/hyperv/vms/<id>/.
		{"per_vm_rw_on_vm_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x12019f;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"per_vm_modify_on_vm_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"per_vm_fa_on_vm_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"per_vm_ga_on_vm_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GA;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"per_vm_inherited_modify_on_vm_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;ID;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"per_vm_rw_on_vm_avhdx", "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x12019f;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/snap.avhdx", true},
		{"per_vm_read_on_vm_iso", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/medium.iso", true},
		{"per_vm_rx_on_vm_iso", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1200a9;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/medium.iso", true},
		{"per_vm_oici_on_vm_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;OICI;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", false},
		{"per_vm_sacl_bit_on_vm_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x011f01ff;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", false},
		{"all_vms_gr_on_vm_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"all_vms_modify_on_vm_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1301bf;;;S-1-5-83-0)", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", false},
		{"all_vms_fa_on_vm_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;S-1-5-83-0)", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", false},

		// Managed Hyper-V Virtual Machines directories and config/state files.
		{"per_vm_modify_oici_on_vm_dir", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", true},
		{"per_vm_fa_oici_on_vm_dir", "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", true},
		{"per_vm_oiciio_on_vm_dir", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;0x1301bf;;;" + vmSID + ")(A;OICIIO;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", true},
		{"per_vm_np_on_vm_dir", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICINP;0x1301bf;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", true},
		{"per_vm_case_insensitive_vm_dir", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "AGENT/VMS/HYPERV/VMS/VM-1/RUNHERD-VM-1/VIRTUAL MACHINES", true},
		{"per_vm_direct_vm_dir", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/Virtual Machines", true},
		{"per_vm_guid_subdir", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICIID;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID, true},
		{"per_vm_vmcx_modify", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmcx", true},
		{"per_vm_vmrs_full", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".VMRS", true},
		{"per_vm_vmgs_inherited_full", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;ID;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmgs", true},
		{"per_vm_guid_subdir_vmrs", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;ID;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + "/" + vmGUID + ".vmrs", true},
		{"per_vm_direct_layout_vmcx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/Virtual Machines/" + vmGUID + ".vmcx", true},
		{"per_vm_oici_on_vmcx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;OICI;0x1301bf;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmcx", false},
		{"all_vms_gr_on_vm_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;GR;;;S-1-5-83-0)", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", false},
		{"all_vms_gr_on_vmcx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmcx", false},
		{"all_vms_gr_on_vmrs_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmrs", false},
		{"all_vms_gr_on_vmgs_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmgs", false},
		{"per_vm_on_service_owned_vm_dir_rejected", "O:" + svcSID.String() + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", false},
		{"per_vm_on_vm_dir_as_file_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines", false},

		// Unrelated, config, mismatched, and arbitrary locations must remain rejected.
		{"per_vm_on_vm_json_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/vm.json", false},
		{"per_vm_on_vm_root_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1", false},
		{"per_vm_on_runherd_wrapper_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1", false},
		{"per_vm_on_mismatched_runherd_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-other/Virtual Machines", false},
		{"per_vm_on_non_guid_vm_subdir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/not-a-guid", false},
		{"per_vm_on_yaml_in_vm_dir_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/server.yaml", false},
		{"per_vm_on_non_hyperv_vm_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "agent/vms/runherd-vm-1/Virtual Machines", false},
		{"per_vm_on_non_hyperv_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x12019f;;;" + vmSID + ")", false, "agent/vms/disk.vhdx", false},
		{"per_vm_on_custom_prefix_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "custom/agent/vms/hyperv/vms/vm-1/disk.vhdx", true},
		{"all_vms_gr_on_custom_shared_vhdx", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "custom-vms/hyperv/images/base.vhdx", true},
		{"per_vm_vmcx_under_root_hyperv", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1301bf;;;" + vmSID + ")", false, "hyperv/vms/vm-1/Virtual Machines/" + vmGUID + ".vmcx", true},
		{"per_vm_on_hyperv_named_vmdir", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "hyperv/hyperv/vms/vm-1/disk.vhdx", true},
		{"per_vm_on_server_hyperv_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "server/hyperv/vms/vm-1/disk.vhdx", false},
		{"all_vms_on_server_agent_hyperv_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "server/agent/vms/hyperv/images/base.vhdx", false},
		{"per_vm_nested_under_images_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")", false, "agent/vms/hyperv/images/hyperv/vms/vm-1/disk.vhdx", false},
		{"all_vms_on_custom_images_yaml_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "custom-vms/hyperv/images/agent.yaml", false},
		{"all_vms_on_custom_non_hyperv_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "custom/vms/disk.vhdx", false},
		{"all_vms_on_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;GR;;;S-1-5-83-0)", true, "agent/vms", false},
		{"all_vms_on_server_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "server/disk.vhdx", false},
		{"all_vms_on_yaml_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "agent.yaml", false},
		{"all_vms_on_key_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "master.key", false},
		{"all_vms_on_server_vm_dir_rejected", "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")", true, "server/Virtual Machines", false},
		{"all_vms_on_root_vhdx_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-0)", false, "base.vhdx", false},
		{"invalid_vm_sid_prefix_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-2-1-2-3-4)", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", false},
		{"invalid_vm_sid_length_rejected", "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GR;;;S-1-5-83-1-1-2-3)", false, "agent/vms/hyperv/vms/vm-1/disk.vhdx", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd := mustSD(tc.sddl)
			got, err := isCleanAdminsDACLFor(sd, allowedACEs, tc.isDir, rel(tc.path), ownerOf(sd), adminSID)
			if err != nil {
				t.Fatalf("isCleanAdminsDACLFor: %v", err)
			}
			if got != tc.wantClean {
				t.Errorf("isCleanAdminsDACLFor(%s) = %v, want %v (%s)", tc.path, got, tc.wantClean, tc.sddl)
			}
		})
	}

	// Sanitization of mixed ACLs preserves narrow service and appropriate Hyper-V ACEs while dropping untrusted/wide entries.
	sanitizeCases := []struct {
		name    string
		base    string
		sddl    string
		isDir   bool
		path    string
		wantSub []string
		forbid  []string
	}{
		{
			name:    "mixed_service_file_preserves_read",
			base:    adminsFile,
			sddl:    "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;0x120089;;;" + svcSID.String() + ")(A;;FR;;;BU)",
			isDir:   false,
			path:    "server/server.yaml",
			wantSub: []string{"(A;;0x120089;;;" + svcSID.String() + ")"},
			forbid:  []string{";;;BU)", ";ID;", "OICI"},
		},
		{
			name:    "mixed_service_dir_preserves_modify_oici",
			base:    admins,
			sddl:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + svcSID.String() + ")(A;OICI;FRFX;;;BU)",
			isDir:   true,
			path:    "server/logs",
			wantSub: []string{"(A;OICI;0x1301bf;;;" + svcSID.String() + ")"},
			forbid:  []string{";;;BU)"},
		},
		{
			name:    "mixed_service_owned_file_with_ow",
			base:    adminsFile,
			sddl:    "O:" + svcSID.String() + "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;OW)(A;;FR;;;WD)",
			isDir:   false,
			path:    "server/admin.sock",
			wantSub: []string{"(A;;0x120089;;;" + svcSID.String() + ")"},
			forbid:  []string{";;;WD)", ";;;OW)"},
		},
		{
			name:    "mixed_shared_vhdx_preserves_all_vms_read_drops_bu",
			base:    adminsFile,
			sddl:    "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;S-1-5-83-0)(A;;FR;;;BU)",
			isDir:   false,
			path:    "agent/vms/hyperv/images/base.vhdx",
			wantSub: []string{"(A;;0x120089;;;S-1-5-83-0)"},
			forbid:  []string{";;;BU)"},
		},
		{
			name:    "mixed_shared_vhdx_drops_wide_hyperv_and_bu",
			base:    adminsFile,
			sddl:    "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;S-1-5-83-0)(A;;FA;;;" + vmSID + ")(A;;FR;;;BU)",
			isDir:   false,
			path:    "agent/vms/hyperv/images/base.vhdx",
			wantSub: nil,
			forbid:  []string{";;;S-1-5-83-0)", ";;;" + vmSID + ")", ";;;BU)"},
		},
		{
			name:    "mixed_vm_dir_preserves_per_vm_oici_drops_all_vms_and_bu",
			base:    admins,
			sddl:    "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1f01ff;;;" + vmSID + ")(A;OICIIO;0x1301bf;;;" + vmSID + ")(A;;GR;;;S-1-5-83-0)(A;OICI;FRFX;;;BU)",
			isDir:   true,
			path:    "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines",
			wantSub: []string{"(A;OICI;0x1f01ff;;;" + vmSID + ")", "(A;OICIIO;0x1301bf;;;" + vmSID + ")"},
			forbid:  []string{";;;S-1-5-83-0)", ";;;BU)"},
		},
		{
			name:    "mixed_vmcx_preserves_per_vm_modify_drops_all_vms_and_bu",
			base:    adminsFile,
			sddl:    "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;ID;0x1301bf;;;" + vmSID + ")(A;;GR;;;S-1-5-83-0)(A;;FR;;;BU)",
			isDir:   false,
			path:    "agent/vms/hyperv/vms/vm-1/runherd-vm-1/Virtual Machines/" + vmGUID + ".vmcx",
			wantSub: []string{"(A;;0x1301bf;;;" + vmSID + ")"},
			forbid:  []string{";;;S-1-5-83-0)", ";;;BU)", ";ID;"},
		},
		{
			name:    "mixed_vm_vhdx_preserves_per_vm_full_drops_bu",
			base:    adminsFile,
			sddl:    "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1f01ff;;;" + vmSID + ")(A;;FR;;;BU)",
			isDir:   false,
			path:    "agent/vms/hyperv/vms/vm-1/disk.vhdx",
			wantSub: []string{"(A;;0x1f01ff;;;" + vmSID + ")"},
			forbid:  []string{";;;BU)"},
		},
		{
			name:    "mixed_vm_json_drops_per_vm_and_all_vms",
			base:    adminsFile,
			sddl:    "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + vmSID + ")(A;;GR;;;S-1-5-83-0)(A;;FR;;;BU)",
			isDir:   false,
			path:    "agent/vms/hyperv/vms/vm-1/vm.json",
			wantSub: nil,
			forbid:  []string{";;;" + vmSID + ")", ";;;S-1-5-83-0)", ";;;BU)"},
		},
		{
			name:    "mixed_non_hyperv_vm_dir_drops_per_vm",
			base:    admins,
			sddl:    "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + vmSID + ")(A;OICI;FRFX;;;BU)",
			isDir:   true,
			path:    "agent/vms/runherd-vm-1/Virtual Machines",
			wantSub: nil,
			forbid:  []string{";;;" + vmSID + ")", ";;;BU)"},
		},
		{
			name:    "mixed_yaml_drops_hyperv_keeps_service",
			base:    adminsFile,
			sddl:    "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;S-1-5-83-0)(A;;0x120089;;;" + svcSID.String() + ")(A;;FR;;;BU)",
			isDir:   false,
			path:    "server/server.yaml",
			wantSub: []string{"(A;;0x120089;;;" + svcSID.String() + ")"},
			forbid:  []string{";;;S-1-5-83-0)", ";;;BU)"},
		},
		{
			name:    "deny_and_duplicate_service_aces",
			base:    adminsFile,
			sddl:    "O:BAD:P(D;;FW;;;WD)(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x120089;;;" + svcSID.String() + ")(A;;0x120089;;;" + svcSID.String() + ")",
			isDir:   false,
			path:    "server/ui.key",
			wantSub: []string{"(A;;0x120089;;;" + svcSID.String() + ")"},
			forbid:  []string{"(D;", ";;;WD)"},
		},
	}
	for _, tc := range sanitizeCases {
		t.Run(tc.name, func(t *testing.T) {
			sd := mustSD(tc.sddl)
			got, err := buildSanitizedAdminsSDDL(tc.base, sd, ownerOf(sd), tc.isDir, rel(tc.path), adminSID, svcOwners)
			if err != nil {
				t.Fatalf("buildSanitizedAdminsSDDL: %v", err)
			}
			// Must parse cleanly as a valid Windows security descriptor.
			if _, err := windows.SecurityDescriptorFromString(got); err != nil {
				t.Fatalf("produced invalid SDDL %q: %v", got, err)
			}
			if !strings.HasPrefix(got, tc.base) {
				t.Errorf("got %q, missing baseline %q", got, tc.base)
			}
			for _, sub := range tc.wantSub {
				if strings.Count(got, sub) != 1 {
					t.Errorf("got %q, want single occurrence of %q", got, sub)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Errorf("got %q, unexpectedly contains %q", got, bad)
				}
			}
		})
	}
}

func TestProtectPinnedWithFallbackWriteOwner(t *testing.T) {
	id1 := windows.ByHandleFileInformation{VolumeSerialNumber: 1, FileIndexHigh: 2, FileIndexLow: 3}
	id2 := windows.ByHandleFileInformation{VolumeSerialNumber: 1, FileIndexHigh: 2, FileIndexLow: 9}

	t.Run("tightens_dacl_then_reopens_and_claims_owner", func(t *testing.T) {
		var calls []string
		err := protectPinnedWith(10, `C:\data\item`, true, true, windows.READ_CONTROL|windows.WRITE_DAC, pinnedProtectOps{
			apply: func(h windows.Handle, setDACL, setOwner bool) error {
				calls = append(calls, strings.TrimSpace(
					"apply:"+func() string {
						if setDACL && setOwner {
							return "both"
						}
						if setDACL {
							return "dacl"
						}
						return "owner"
					}()+":"+func() string {
						if h == 10 {
							return "orig"
						}
						return "reopen"
					}(),
				))
				return nil
			},
			fileID: func(h windows.Handle) (windows.ByHandleFileInformation, error) {
				return id1, nil
			},
			reopen: func() (windows.Handle, error) {
				calls = append(calls, "reopen")
				return 20, nil
			},
			close: func(h windows.Handle) {
				if h == 20 {
					calls = append(calls, "close")
				}
			},
			checkClaim: func(h windows.Handle) (bool, error) {
				calls = append(calls, "check")
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"apply:dacl:orig", "reopen", "check", "apply:owner:reopen", "close"}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
	})

	t.Run("rejects_file_id_change_on_reopen", func(t *testing.T) {
		ownerSet := false
		err := protectPinnedWith(10, `C:\data\item`, true, true, windows.READ_CONTROL|windows.WRITE_DAC, pinnedProtectOps{
			apply: func(h windows.Handle, setDACL, setOwner bool) error {
				if setOwner {
					ownerSet = true
				}
				return nil
			},
			fileID: func(h windows.Handle) (windows.ByHandleFileInformation, error) {
				if h == 10 {
					return id1, nil
				}
				return id2, nil
			},
			reopen:     func() (windows.Handle, error) { return 20, nil },
			close:      func(windows.Handle) {},
			checkClaim: func(windows.Handle) (bool, error) { return true, nil },
		})
		if err == nil || !strings.Contains(err.Error(), "changed while claiming ownership") {
			t.Fatalf("err = %v, want file ID change error", err)
		}
		if ownerSet {
			t.Fatal("ownership was claimed despite file ID mismatch")
		}
	})

	t.Run("direct_apply_when_write_owner_present", func(t *testing.T) {
		reopened := false
		var gotDACL, gotOwner bool
		err := protectPinnedWith(10, `C:\data\item`, true, true, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER, pinnedProtectOps{
			apply: func(h windows.Handle, setDACL, setOwner bool) error {
				gotDACL, gotOwner = setDACL, setOwner
				return nil
			},
			reopen: func() (windows.Handle, error) {
				reopened = true
				return 20, nil
			},
		})
		if err != nil || reopened || !gotDACL || !gotOwner {
			t.Fatalf("err=%v reopened=%v dacl=%v owner=%v", err, reopened, gotDACL, gotOwner)
		}
	})

	t.Run("refuses_dacl_update_without_write_dac", func(t *testing.T) {
		err := protectPinnedWith(10, `C:\data\item`, true, false, windows.READ_CONTROL, pinnedProtectOps{
			apply: func(windows.Handle, bool, bool) error {
				t.Fatal("apply should not be called without WRITE_DAC")
				return nil
			},
		})
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("err = %v, want ERROR_ACCESS_DENIED", err)
		}
	})
}

func TestSettingsDirServerLookup(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}
	server := virtualServiceSID(adminsServerService)
	if server == nil {
		t.Fatal("missing server SID")
	}
	dir := filepath.Join(t.TempDir(), "Runherd")
	for _, phase := range []string{"create", "upgrade", "repeat"} {
		if phase == "upgrade" {
			// Earlier releases restricted the root to SYSTEM and Administrators.
			setProtectedDACL(t, dir, admins)
		}
		if err := SettingsDir(dir); err != nil {
			t.Fatal(phase, err)
		}
		acl, _, err := securityDescriptor(t, dir).DACL()
		if err != nil {
			t.Fatal(err)
		}
		var grants int
		for i := uint32(0); i < uint32(acl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(acl, i, &ace); err != nil {
				t.Fatal(err)
			}
			if sid, ok := aceSID(ace); ok && sid.Equals(server) {
				grants++
				const want = windows.FILE_LIST_DIRECTORY | windows.FILE_READ_ATTRIBUTES | windows.FILE_TRAVERSE | windows.SYNCHRONIZE
				if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask != want || ace.Header.AceFlags != 0 {
					t.Fatalf("%s: unexpected lookup rights: %s", phase, rights(t, dir))
				}
			}
		}
		if grants != 1 || acl.AceCount != 3 {
			t.Fatalf("%s: unexpected grants: %s", phase, rights(t, dir))
		}
		file := filepath.Join(dir, "agent.yaml")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rights(t, file), server.String()) {
			t.Fatalf("%s: server lookup permission inherited by agent configuration", phase)
		}
	}
}

func TestAdmins(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}
	dir, file := open(t)
	inner := filepath.Join(dir, "server")
	if err := Dir(inner); err != nil {
		t.Fatal(err)
	}
	// Protected child dir with explicit untrusted ACE and planted grandchild inside it.
	protChild := filepath.Join(dir, "protected-dirty")
	if err := os.Mkdir(protChild, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, protChild, admins+"(A;OICI;FRFX;;;BU)")
	planted := filepath.Join(protChild, "planted.yaml")
	if err := os.WriteFile(planted, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, planted, adminsFile+"(A;;FRFX;;;BU)")

	// Child file with restricted legitimate read-only DACL must not be widened.
	readOnly := filepath.Join(dir, "readonly.txt")
	if err := os.WriteFile(readOnly, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, readOnly, "D:P(A;;FR;;;SY)(A;;FR;;;BA)")
	beforeReadOnly := rights(t, readOnly)

	// Child file with legitimate service read ACE must be preserved.
	svcSID := virtualServiceSID(adminsServerService)
	if svcSID == nil {
		t.Fatal("virtualServiceSID returned nil")
	}
	svcFile := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(svcFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, svcFile, adminsFile+"(A;;FR;;;"+svcSID.String()+")")
	beforeSvcFile := rights(t, svcFile)

	// Child file and dir with mixed ACL (service ACE + untrusted BU ACE) must
	// drop BU while preserving the narrow runherd-server ACE.
	mixedSvcFile := filepath.Join(dir, "ui.key")
	if err := os.WriteFile(mixedSvcFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, mixedSvcFile, adminsFile+"(A;;FR;;;"+svcSID.String()+")(A;;FR;;;BU)")
	mixedSvcDir := filepath.Join(dir, "logs")
	if err := os.Mkdir(mixedSvcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, mixedSvcDir, admins+"(A;OICI;0x1301bf;;;"+svcSID.String()+")(A;OICI;FRFX;;;BU)")

	// Managed Hyper-V VM subtree preserves per-VM SID Modify/Full Control (with
	// standard directory inheritance on Virtual Machines/), while stripping BU
	// and dropping per-VM SID ACEs from vm.json and server files.
	const (
		vmSID  = "S-1-5-83-1-123456-234567-345678-456789"
		vmGUID = "12345678-90AB-CDEF-1234-567890ABCDEF"
	)
	vmRoot := filepath.Join(dir, "agent", "vms", "hyperv", "vms", "vm-1")
	vmConfigDir := filepath.Join(vmRoot, "runherd-vm-1", "Virtual Machines")
	if err := os.MkdirAll(vmConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, vmConfigDir, admins+"(A;OICI;0x1f01ff;;;"+vmSID+")(A;OICI;FRFX;;;BU)")
	vmcx := filepath.Join(vmConfigDir, vmGUID+".vmcx")
	if err := os.WriteFile(vmcx, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, vmcx, adminsFile+"(A;;0x1301bf;;;"+vmSID+")")
	vmDisk := filepath.Join(vmRoot, "disk.vhdx")
	if err := os.WriteFile(vmDisk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, vmDisk, adminsFile+"(A;;0x1f01ff;;;"+vmSID+")(A;;FR;;;BU)")
	vmJSON := filepath.Join(vmRoot, "vm.json")
	if err := os.WriteFile(vmJSON, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, vmJSON, adminsFile+"(A;;FA;;;"+vmSID+")")
	serverYAML := filepath.Join(inner, "server.yaml")
	if err := os.WriteFile(serverYAML, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, serverYAML, adminsFile+"(A;;FA;;;"+vmSID+")")

	fresh := filepath.Join(t.TempDir(), "fresh")
	for range 2 {
		for _, d := range []string{fresh, dir} {
			if err := Admins(d); err != nil {
				t.Fatal(err)
			}
			if got := rights(t, d); !strings.HasPrefix(got, "O:BAD:P") || strings.Count(got, "(") != 2 {
				t.Errorf("%s: %s", d, got)
			}
		}
	}
	if got := rights(t, file); !strings.HasPrefix(got, "O:BA") || strings.Count(got, "ID;FA;;;") != 2 || strings.Count(got, "(") != 2 {
		t.Errorf("the file in it: %s", got)
	}
	for _, sanitized := range []string{protChild, planted} {
		if got := rights(t, sanitized); !strings.HasPrefix(got, "O:BAD:P") || strings.Count(got, "(") != 2 || strings.Contains(got, ";;;BU)") {
			t.Errorf("%s not sanitized: %s", sanitized, got)
		}
	}
	if got := rights(t, planted); strings.Contains(got, "OICI") {
		t.Errorf("sanitized file %s unexpectedly got inheritance flags: %s", planted, got)
	}
	if got := rights(t, readOnly); !strings.HasPrefix(got, "O:BA") || strings.Contains(got, ";FA;;;") || !strings.Contains(got, ";FR;;;SY)") || !strings.Contains(got, ";FR;;;BA)") {
		t.Errorf("restricted read-only child changed/widened: before=%s after=%s", beforeReadOnly, got)
	}
	if got := rights(t, svcFile); !strings.Contains(got, ";;;"+svcSID.String()+")") || strings.Contains(got, ";FA;;;"+svcSID.String()+")") {
		t.Errorf("service read-only child changed: before=%s after=%s", beforeSvcFile, got)
	}
	if got := rights(t, mixedSvcFile); strings.Contains(got, ";;;BU)") || !strings.Contains(got, ";;;"+svcSID.String()+")") || strings.Contains(got, ";FA;;;"+svcSID.String()+")") {
		t.Errorf("mixed service file did not drop BU and keep narrow service ACE: %s", got)
	}
	if got := rights(t, mixedSvcDir); strings.Contains(got, ";;;BU)") || !strings.Contains(got, ";;;"+svcSID.String()+")") || strings.Contains(got, ";FA;;;"+svcSID.String()+")") {
		t.Errorf("mixed service dir did not drop BU and keep narrow service ACE: %s", got)
	}
	if got := rights(t, vmConfigDir); strings.Contains(got, ";;;BU)") || !strings.Contains(got, "(A;OICI;FA;;;"+vmSID+")") && !strings.Contains(got, "(A;OICI;0x1f01ff;;;"+vmSID+")") {
		t.Errorf("Virtual Machines dir did not preserve per-VM SID with OICI and drop BU: %s", got)
	}
	if got := rights(t, vmcx); !strings.Contains(got, ";;;"+vmSID+")") {
		t.Errorf("vmcx did not preserve per-VM SID ACE: %s", got)
	}
	if got := rights(t, vmDisk); strings.Contains(got, ";;;BU)") || !strings.Contains(got, ";;;"+vmSID+")") {
		t.Errorf("VM disk did not preserve per-VM SID ACE and drop BU: %s", got)
	}
	for _, stripped := range []string{vmJSON, serverYAML} {
		if got := rights(t, stripped); strings.Contains(got, ";;;"+vmSID+")") {
			t.Errorf("%s unexpectedly retained per-VM SID ACE: %s", stripped, got)
		}
	}
	// Reparse point child must be rejected without modifying its target.
	outside, _ := open(t)
	beforeOutside := rights(t, outside)
	junction := filepath.Join(dir, "child-junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	defer os.Remove(junction)
	if err := Admins(dir); err == nil || !strings.Contains(err.Error(), "reparse point") {
		t.Errorf("Admins accepted child junction: %v", err)
	}
	if after := rights(t, outside); after != beforeOutside {
		t.Errorf("junction target mutated: before=%s after=%s", beforeOutside, after)
	}
	if err := os.Remove(junction); err != nil {
		t.Fatal(err)
	}
	// Somebody without administrator rights was here first.
	for _, p := range []string{file, dir} {
		if out, err := exec.Command("icacls", p, "/setowner", "*S-1-5-19").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if err := Admins(dir); err == nil || !strings.Contains(err.Error(), p+" belongs to ") {
			t.Errorf("%s belongs to somebody else: %v", p, err)
		}
	}
}
