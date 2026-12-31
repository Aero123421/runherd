package private

import (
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
		child + `\..`,
		child + `\..\sibling`,
		child + `\.. `,
		`C:\a\b\..`,
		`C:\a\..\b`,
		`\a\b\..`,
		`D:a\b\..`,
		`D:..`,
		`..\sibling`,
		`\\server\share\a\b\..`,
		`\\?\C:\a\b\..`,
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

func TestAdmins(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}
	dir, file := open(t)
	inner := filepath.Join(dir, "server")
	if err := Dir(inner); err != nil {
		t.Fatal(err)
	}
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
