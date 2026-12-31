//go:build windows

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestValidateWindowsPlaceDir(t *testing.T) {
	bad := []string{
		"",
		`relative\dir`,
		`\Program Files\Runherd`,
		`C:\`,
		`D:`,
		`D:.`,
		`D:sub\dir`,
		`C:\Program Files\..\Temp`,
		`\\?\C:\Program Files\Runherd`,
		`\\.\C:\Program Files\Runherd`,
	}
	for _, dir := range bad {
		if _, err := validateWindowsPlaceDir(dir); err == nil {
			t.Errorf("validateWindowsPlaceDir(%q) succeeded, want error", dir)
		}
	}
	if got, err := validateWindowsPlaceDir(`C:\Program Files\Runherd\`); err != nil || got != `C:\Program Files\Runherd` {
		t.Errorf("validateWindowsPlaceDir valid path = (%q, %v)", got, err)
	}
}

func TestPlaceSDDLsForOwnerAndACL(t *testing.T) {
	elev := placeSDDLsFor(true, "")
	for name, sddl := range map[string]string{
		"trustedDir": elev.trustedDir,
		"trustedTmp": elev.trustedTmp,
		"execDir":    elev.execDir,
		"execFile":   elev.execFile,
	} {
		if !strings.HasPrefix(sddl, "O:BAD:P") {
			t.Errorf("elevated %s = %q, want O:BAD:P prefix", name, sddl)
		}
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("parse elevated %s (%q): %v", name, sddl, err)
		}
		if name == "trustedDir" || name == "execDir" {
			if err := verifyTrustedDirSD(`C:\Program Files\Runherd`, sd); err != nil {
				t.Errorf("elevated %s rejected by verifyTrustedDirSD: %v", name, err)
			}
		}
	}

	const userSID = "S-1-5-21-1-2-3-1001"
	unelev := placeSDDLsFor(false, userSID)
	for name, sddl := range map[string]string{
		"trustedDir": unelev.trustedDir,
		"trustedTmp": unelev.trustedTmp,
		"execDir":    unelev.execDir,
		"execFile":   unelev.execFile,
	} {
		if strings.HasPrefix(sddl, "O:BA") {
			t.Errorf("non-elevated %s = %q, should not force O:BA", name, sddl)
		}
		if !strings.Contains(sddl, userSID) {
			t.Errorf("non-elevated %s = %q, missing %s", name, sddl, userSID)
		}
		if _, err := windows.SecurityDescriptorFromString(sddl); err != nil {
			t.Fatalf("parse non-elevated %s (%q): %v", name, sddl, err)
		}
	}
}

func TestVerifyTrustedDirSD(t *testing.T) {
	okSDDLs := []string{
		"O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FRFX;;;BU)",
		"O:" + trustedInstallerSID + "D:P(A;OICI;FA;;;" + trustedInstallerSID + ")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FRFX;;;BU)(A;OICIIO;GA;;;CO)(A;OICI;FRFX;;;S-1-15-2-1)",
	}
	for _, sddl := range okSDDLs {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("parse %q: %v", sddl, err)
		}
		if err := verifyTrustedDirSD(`C:\Program Files\Runherd`, sd); err != nil {
			t.Errorf("verifyTrustedDirSD(%q) failed: %v", sddl, err)
		}
	}

	badSDDLs := []string{
		"O:BUD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)",                       // untrusted owner
		"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;BU)", // Users modify
		"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;WD;;;WD)",       // Everyone write
		"O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;GA;;;CO)",       // CREATOR OWNER without inherit-only
		"O:BAD:P",                 // empty DACL
		"O:BAD:NO_ACCESS_CONTROL", // no DACL
	}
	for _, sddl := range badSDDLs {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatalf("parse %q: %v", sddl, err)
		}
		if err := verifyTrustedDirSD(`C:\Program Files\Runherd`, sd); err == nil {
			t.Errorf("verifyTrustedDirSD(%q) succeeded, want error", sddl)
		}
	}
}

func TestPlaceWindowsInstallUpgradeAndCleanup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runherd.exe.new"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	sddls, err := buildPlaceSDDLs()
	if err != nil {
		t.Fatal(err)
	}
	// Use current user's temp dir without requiring Program Files ACL when running unprivileged or in CI temp.
	v1 := filepath.Join(t.TempDir(), "v1.exe")
	v2 := filepath.Join(t.TempDir(), "v2.exe")
	if err := os.WriteFile(v1, []byte("version-1-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("version-2-binary-longer"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, src := range []string{v1, v2} {
		got, err := placeFileWithSDDLs(src, dir, "runherd.exe", sddls, false)
		if err != nil {
			t.Fatalf("placeFileWithSDDLs(%s): %v", src, err)
		}
		if got != filepath.Join(dir, "runherd.exe") {
			t.Fatalf("got %q", got)
		}
		assertNoStageDirs(t, dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, "runherd.exe"))
	if err != nil || string(data) != "version-2-binary-longer" {
		t.Fatalf("got %q, %v", data, err)
	}

	// Empty source fails and leaves existing binary intact.
	empty := filepath.Join(t.TempDir(), "empty.exe")
	if err := os.WriteFile(empty, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := placeFileWithSDDLs(empty, dir, "runherd.exe", sddls, false); err == nil {
		t.Fatal("empty source succeeded, want error")
	}
	data, err = os.ReadFile(filepath.Join(dir, "runherd.exe"))
	if err != nil || string(data) != "version-2-binary-longer" {
		t.Fatalf("existing binary changed after failed place: %q, %v", data, err)
	}
	assertNoStageDirs(t, dir)
}

func TestPlaceWindowsManagedRollbackAndCommit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sddls, err := buildPlaceSDDLs()
	if err != nil {
		t.Fatal(err)
	}
	v1 := filepath.Join(t.TempDir(), "v1.exe")
	v2 := filepath.Join(t.TempDir(), "v2.exe")
	if err := os.WriteFile(v1, []byte("version-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("version-2"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "runherd.exe")

	// Fresh install rollback removes newly created binary.
	placed, err := placeFileManagedWithSDDLs(v1, dir, "runherd.exe", sddls, false, true)
	if err != nil {
		t.Fatalf("fresh managed place: %v", err)
	}
	if err := placed.rollback(); err != nil {
		t.Fatalf("fresh rollback: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("fresh binary survived rollback: %v", err)
	}

	// Upgrade v1 -> v2, keep backup, rollback restores v1.
	placed, err = placeFileManagedWithSDDLs(v1, dir, "runherd.exe", sddls, false, true)
	if err != nil {
		t.Fatalf("install v1: %v", err)
	}
	_ = placed.commit()
	placed, err = placeFileManagedWithSDDLs(v2, dir, "runherd.exe", sddls, false, true)
	if err != nil {
		t.Fatalf("upgrade v2: %v", err)
	}
	if placed.backupPath == "" {
		t.Fatal("expected backupPath to be retained until commit")
	}
	if err := placed.rollback(); err != nil {
		t.Fatalf("upgrade rollback: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "version-1" {
		t.Fatalf("after rollback got %q, want version-1", got)
	}

	// External replacement must NOT be clobbered by rollback.
	placed, err = placeFileManagedWithSDDLs(v2, dir, "runherd.exe", sddls, false, true)
	if err != nil {
		t.Fatalf("upgrade v2 (2): %v", err)
	}
	ext := filepath.Join(dir, "ext.exe")
	if err := os.WriteFile(ext, []byte("external"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ext, target); err != nil {
		t.Fatal(err)
	}
	if err := placed.rollback(); err == nil || !strings.Contains(err.Error(), "changed externally") {
		t.Fatalf("rollback over external file got %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "external" {
		t.Fatalf("external binary clobbered: %q", got)
	}

	// Commit keeps v2 and removes backup.
	placed, err = placeFileManagedWithSDDLs(v2, dir, "runherd.exe", sddls, false, true)
	if err != nil {
		t.Fatalf("upgrade v2 (3): %v", err)
	}
	backup := placed.backupPath
	if err := placed.commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "version-2" {
		t.Fatalf("after commit got %q, want version-2", got)
	}
	if backup != "" {
		if _, err := os.Stat(backup); !os.IsNotExist(err) {
			t.Errorf("backup %s still exists after commit: %v", backup, err)
		}
	}
	assertNoStageDirs(t, dir)
}

func assertNoStageDirs(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".runherd-stage-") {
			t.Errorf("leftover staging directory in %s: %s", dir, e.Name())
		}
	}
}
