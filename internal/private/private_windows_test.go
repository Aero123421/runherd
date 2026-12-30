package private

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// rights returns who owns a file or directory and who may use it, in Windows'
// notation, where ID marks what is inherited.
func rights(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd.String()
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
}

func TestOwn(t *testing.T) {
	dir, file := open(t)
	if err := Own(dir); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, file} {
		if got := rights(t, p); strings.Count(got, "(") != 3 || strings.Contains(got, ";;;BU)") {
			t.Errorf("%s: %s", p, got)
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
