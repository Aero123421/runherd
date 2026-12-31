//go:build windows

package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	trustedInstallerSID = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
	allServicesSID      = "S-1-5-80-0"
	serviceGroupSID     = "S-1-5-6"
	creatorOwnerSID     = "S-1-3-0"

	placeFileDeleteChild           = 0x00000040 // Win32 FILE_DELETE_CHILD
	placeAccessDeniedObjectAceType = 6          // Win32 ACCESS_DENIED_OBJECT_ACE_TYPE

	dangerousPlaceMask = windows.FILE_WRITE_DATA |
		windows.FILE_APPEND_DATA |
		windows.FILE_WRITE_EA |
		windows.FILE_WRITE_ATTRIBUTES |
		placeFileDeleteChild |
		windows.DELETE |
		windows.WRITE_DAC |
		windows.WRITE_OWNER |
		windows.GENERIC_WRITE |
		windows.GENERIC_ALL
)

// placeSDDLs defines protected DACLs for staging and final executables. When
// elevated, non-admin accounts (including a UAC-filtered copy of the invoking
// admin's user SID) never receive write/modify/delete/DACL rights.
type placeSDDLs struct {
	elevated   bool
	trustedDir string
	trustedTmp string
	execDir    string
	execFile   string
}

func buildPlaceSDDLs() (placeSDDLs, error) {
	tok := windows.GetCurrentProcessToken()
	if tok.IsElevated() {
		return placeSDDLsFor(true, ""), nil
	}
	me, err := tok.GetTokenUser()
	if err != nil {
		return placeSDDLs{}, err
	}
	return placeSDDLsFor(false, me.User.Sid.String()), nil
}

func placeSDDLsFor(elevated bool, meSID string) placeSDDLs {
	if elevated {
		return placeSDDLs{
			elevated:   true,
			trustedDir: "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)",
			trustedTmp: "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)",
			execDir:    "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FRFX;;;BU)(A;OICI;FRFX;;;" + serviceGroupSID + ")(A;OICI;FRFX;;;" + allServicesSID + ")",
			execFile:   "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FRFX;;;BU)(A;;FRFX;;;" + serviceGroupSID + ")(A;;FRFX;;;" + allServicesSID + ")",
		}
	}
	return placeSDDLs{
		elevated:   false,
		trustedDir: "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + meSID + ")",
		trustedTmp: "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + meSID + ")",
		execDir:    "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + meSID + ")(A;OICI;FRFX;;;BU)(A;OICI;FRFX;;;" + serviceGroupSID + ")(A;OICI;FRFX;;;" + allServicesSID + ")",
		execFile:   "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + meSID + ")(A;;FRFX;;;BU)(A;;FRFX;;;" + serviceGroupSID + ")(A;;FRFX;;;" + allServicesSID + ")",
	}
}

// placedBinary tracks a binary placed by placeManaged so a later install
// failure can restore the previous binary (or remove a newly created one)
// only if the target file still matches what this call placed.
type placedBinary struct {
	path          string
	backupPath    string
	volSerial     uint32
	fileIndexHigh uint32
	fileIndexLow  uint32
	managed       bool
}

func (p *placedBinary) commit() error {
	if p == nil || !p.managed {
		return nil
	}
	if p.backupPath != "" {
		// Best-effort cleanup; if the previous version is still running it stays until next update.
		_ = os.Remove(p.backupPath)
		p.backupPath = ""
	}
	p.managed = false
	return nil
}

func (p *placedBinary) rollback() error {
	if p == nil || !p.managed {
		return nil
	}
	match, err := fileMatchesPlaced(p.path, p.volSerial, p.fileIndexHigh, p.fileIndexLow)
	if err != nil {
		// Target disappeared or could not be opened/stated; keep the backup
		// intact instead of destroying the only copy of the previous binary.
		return err
	}
	if !match {
		// Another process replaced the binary; leave it alone and drop our backup.
		if p.backupPath != "" {
			_ = os.Remove(p.backupPath)
			p.backupPath = ""
		}
		p.managed = false
		return fmt.Errorf("%s changed externally; refusing to roll back", p.path)
	}
	if p.backupPath != "" {
		tok, terr := randomToken()
		if terr != nil {
			return terr
		}
		failedPath := fmt.Sprintf("%s.%d.%s.failed", p.path, time.Now().UnixNano(), tok[:8])
		if err := moveNoReplace(p.path, failedPath); err != nil {
			return fmt.Errorf("move failed binary %s aside: %w", p.path, err)
		}
		if err := moveNoReplace(p.backupPath, p.path); err != nil {
			if restoreErr := moveNoReplace(failedPath, p.path); restoreErr != nil {
				return fmt.Errorf("restore %s from %s: %w (moving %s back failed: %v)", p.path, p.backupPath, err, failedPath, restoreErr)
			}
			return fmt.Errorf("restore %s from %s: %w", p.path, p.backupPath, err)
		}
		_ = os.Remove(failedPath)
		p.backupPath = ""
	} else {
		if err := os.Remove(p.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	p.managed = false
	return nil
}

func fileMatchesPlaced(path string, volSerial, indexHigh, indexLow uint32) (bool, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	h, err := windows.CreateFile(
		p,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return false, nil
	}
	return fi.VolumeSerialNumber == volSerial &&
		fi.FileIndexHigh == indexHigh &&
		fi.FileIndexLow == indexLow, nil
}

func placeManaged(dir, name string, safe func(path string) bool) (*placedBinary, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if safe != nil && safe(self) {
		return &placedBinary{path: self}, nil
	}
	if err := validatePlaceTarget(dir, name); err != nil {
		return nil, err
	}
	sddls, err := buildPlaceSDDLs()
	if err != nil {
		return nil, err
	}
	return placeFileManagedWithSDDLs(self, dir, name, sddls, sddls.elevated, true)
}

func placeFile(self, dir, name string) (string, error) {
	sddls, err := buildPlaceSDDLs()
	if err != nil {
		return "", err
	}
	return placeFileWithSDDLs(self, dir, name, sddls, sddls.elevated)
}

func placeFileWithSDDLs(self, dir, name string, sddls placeSDDLs, verifyDirACL bool) (string, error) {
	placed, err := placeFileManagedWithSDDLs(self, dir, name, sddls, verifyDirACL, false)
	if err != nil {
		return "", err
	}
	return placed.path, nil
}

func placeFileManagedWithSDDLs(self, dir, name string, sddls placeSDDLs, verifyDirACL, keepBackup bool) (*placedBinary, error) {
	cleanDir, err := validateWindowsPlaceDir(dir)
	if err != nil {
		return nil, err
	}
	if err := ensureWindowsPlaceDir(cleanDir, sddls.execDir, verifyDirACL); err != nil {
		return nil, err
	}

	tok, err := randomToken()
	if err != nil {
		return nil, err
	}
	stageDir := filepath.Join(cleanDir, ".runherd-stage-"+tok)
	stageSD, err := windows.SecurityDescriptorFromString(sddls.trustedDir)
	if err != nil {
		return nil, err
	}
	stageSA := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: stageSD,
	}
	stageDirPtr, err := windows.UTF16PtrFromString(stageDir)
	if err != nil {
		return nil, err
	}
	if err := windows.CreateDirectory(stageDirPtr, &stageSA); err != nil {
		return nil, &os.PathError{Op: "mkdir", Path: stageDir, Err: err}
	}
	defer windows.RemoveDirectory(stageDirPtr)

	if err := verifyDirNoReparse(stageDir, verifyDirACL); err != nil {
		return nil, err
	}

	tmpPath := filepath.Join(stageDir, name)
	tmpSD, err := windows.SecurityDescriptorFromString(sddls.trustedTmp)
	if err != nil {
		return nil, err
	}
	tmpSA := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: tmpSD,
	}
	tmpPtr, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return nil, err
	}
	// CREATE_NEW with shareMode=0 keeps an exclusive handle until the binary is
	// copied, synced, verified, and given its final owner and DACL.
	tmpAccess := uint32(windows.GENERIC_READ | windows.GENERIC_WRITE | windows.WRITE_DAC)
	if sddls.elevated {
		tmpAccess |= windows.WRITE_OWNER
	}
	hTmp, err := windows.CreateFile(
		tmpPtr,
		tmpAccess,
		0,
		&tmpSA,
		windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "create", Path: tmpPath, Err: err}
	}
	tmp := os.NewFile(uintptr(hTmp), tmpPath)
	moved := false
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		if !moved {
			_ = windows.DeleteFile(tmpPtr)
		}
	}()

	src, err := os.Open(self)
	if err != nil {
		return nil, err
	}
	_, copyErr := copyVerified(tmp, src)
	_ = src.Close()
	if copyErr != nil {
		return nil, copyErr
	}

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(tmp.Fd()), &fi); err != nil {
		return nil, &os.PathError{Op: "stat", Path: tmpPath, Err: err}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return nil, fmt.Errorf("staged executable %s is not a regular file", tmpPath)
	}

	execSD, err := windows.SecurityDescriptorFromString(sddls.execFile)
	if err != nil {
		return nil, err
	}
	execDACL, _, err := execSD.DACL()
	if err != nil {
		return nil, err
	}
	var owner *windows.SID
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if sddls.elevated {
		owner, err = windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return nil, err
		}
		secInfo |= windows.OWNER_SECURITY_INFORMATION
	}
	if err := windows.SetSecurityInfo(
		windows.Handle(tmp.Fd()),
		windows.SE_FILE_OBJECT,
		secInfo,
		owner,
		nil,
		execDACL,
		nil,
	); err != nil {
		return nil, &os.PathError{Op: "set security", Path: tmpPath, Err: err}
	}

	if err := tmp.Close(); err != nil {
		tmp = nil
		return nil, err
	}
	tmp = nil

	path := filepath.Join(cleanDir, name)
	hadOld, err := inspectTargetFile(path)
	if err != nil {
		return nil, err
	}
	cleanupOldFiles(cleanDir, name)

	var backupPath string
	if hadOld {
		backupPath = fmt.Sprintf("%s.%d.%s.old", path, time.Now().UnixNano(), tok[:8])
		if err := moveNoReplace(path, backupPath); err != nil {
			return nil, &os.PathError{Op: "backup", Path: path, Err: err}
		}
	}
	if err := moveNoReplace(tmpPath, path); err != nil {
		if hadOld {
			if restoreErr := moveNoReplace(backupPath, path); restoreErr != nil {
				return nil, fmt.Errorf("replace %s: %w (rollback from %s failed: %v)", path, err, backupPath, restoreErr)
			}
			return nil, fmt.Errorf("replace %s: %w (previous binary restored)", path, err)
		}
		return nil, err
	}
	moved = true
	if keepBackup {
		return &placedBinary{
			path:          path,
			backupPath:    backupPath,
			volSerial:     fi.VolumeSerialNumber,
			fileIndexHigh: fi.FileIndexHigh,
			fileIndexLow:  fi.FileIndexLow,
			managed:       true,
		}, nil
	}
	if hadOld {
		// Best-effort cleanup; if the previous version is still running it stays until next update.
		_ = os.Remove(backupPath)
	}
	return &placedBinary{path: path}, nil
}

func validateWindowsPlaceDir(dir string) (string, error) {
	if strings.HasPrefix(dir, `\\?\`) || strings.HasPrefix(dir, `\\.\`) {
		return "", fmt.Errorf("install directory %q must not use a device path prefix", dir)
	}
	for _, seg := range strings.FieldsFunc(dir, func(r rune) bool { return r == '\\' || r == '/' }) {
		if seg == ".." {
			return "", fmt.Errorf("install directory %q must not contain '..'", dir)
		}
	}
	clean := filepath.Clean(dir)
	if strings.HasPrefix(clean, `\\?\`) || strings.HasPrefix(clean, `\\.\`) {
		return "", fmt.Errorf("install directory %q must not use a device path prefix", dir)
	}
	vol := filepath.VolumeName(clean)
	if vol == "" {
		return "", fmt.Errorf("install directory %q must include a volume name", dir)
	}
	if strings.EqualFold(clean, vol) || strings.EqualFold(clean, vol+`\`) {
		return "", fmt.Errorf("install directory %q must not be a volume root", dir)
	}
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("install directory %q must be an absolute path", dir)
	}
	return clean, nil
}

func ensureWindowsPlaceDir(cleanDir, dirSDDL string, verifyACL bool) error {
	vol := filepath.VolumeName(cleanDir)
	root := vol + `\`
	rel := strings.TrimPrefix(strings.TrimPrefix(cleanDir, root), `\`)
	if rel == "" {
		return fmt.Errorf("install directory %q must not be a volume root", cleanDir)
	}
	if err := verifyDirNoReparse(root, false); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(dirSDDL)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	cur := root
	for _, part := range strings.Split(rel, `\`) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		err := verifyDirNoReparse(cur, verifyACL)
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			p, perr := windows.UTF16PtrFromString(cur)
			if perr != nil {
				return perr
			}
			if merr := windows.CreateDirectory(p, &sa); merr != nil && !errors.Is(merr, windows.ERROR_ALREADY_EXISTS) {
				return &os.PathError{Op: "mkdir", Path: cur, Err: merr}
			}
			err = verifyDirNoReparse(cur, verifyACL)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func verifyDirNoReparse(path string, verifyACL bool) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	access := uint32(windows.FILE_READ_ATTRIBUTES)
	if verifyACL {
		access |= windows.READ_CONTROL
	}
	h, err := windows.CreateFile(
		p,
		access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s is a reparse point; refusing to use it", path)
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return fmt.Errorf("%s is not a directory", path)
	}
	if verifyACL {
		sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return &os.PathError{Op: "inspect security", Path: path, Err: err}
		}
		if err := verifyTrustedDirSD(path, sd); err != nil {
			return err
		}
	}
	return nil
}

func verifyTrustedDirSD(path string, sd *windows.SECURITY_DESCRIPTOR) error {
	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	ti, err := windows.StringToSid(trustedInstallerSID)
	if err != nil {
		return err
	}
	co, err := windows.StringToSid(creatorOwnerSID)
	if err != nil {
		return err
	}
	trusted := func(s *windows.SID) bool {
		return s != nil && s.IsValid() && (s.Equals(sy) || s.Equals(ba) || s.Equals(ti))
	}

	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if !trusted(owner) {
		return fmt.Errorf("%s has an untrusted owner (%s)", path, owner)
	}
	control, _, err := sd.Control()
	if err != nil {
		return &os.PathError{Op: "inspect control", Path: path, Err: err}
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return fmt.Errorf("%s has no DACL", path)
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && (dacl == nil || dacl.AceCount == 0)) {
		return fmt.Errorf("%s has a null or empty DACL", path)
	}
	if err != nil {
		return &os.PathError{Op: "inspect dacl", Path: path, Err: err}
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return &os.PathError{Op: "inspect ace", Path: path, Err: err}
		}
		if ace == nil {
			return fmt.Errorf("%s has a nil ACE", path)
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE || ace.Header.AceType == placeAccessDeniedObjectAceType {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("%s has an unsupported ACE type (%d)", path, ace.Header.AceType)
		}
		sid, ok := aceSIDForPlace(ace)
		if !ok {
			return fmt.Errorf("%s has an invalid ACE SID", path)
		}
		if trusted(sid) {
			continue
		}
		if sid.Equals(co) && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if ace.Mask&dangerousPlaceMask != 0 {
			return fmt.Errorf("%s grants write or administrative rights to untrusted SID %s", path, sid)
		}
	}
	return nil
}

func aceSIDForPlace(ace *windows.ACCESS_ALLOWED_ACE) (*windows.SID, bool) {
	sidOffset := unsafe.Offsetof(ace.SidStart)
	if int(ace.Header.AceSize) < int(sidOffset+unsafe.Sizeof(ace.SidStart)) {
		return nil, false
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.IsValid() {
		return nil, false
	}
	if int(sidOffset)+sid.Len() > int(ace.Header.AceSize) {
		return nil, false
	}
	return sid, true
}

func inspectTargetFile(path string) (bool, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	var data windows.Win32FileAttributeData
	err = windows.GetFileAttributesEx(p, windows.GetFileExInfoStandard, (*byte)(unsafe.Pointer(&data)))
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, fmt.Errorf("%s is a reparse point; refusing to replace it", path)
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return false, fmt.Errorf("%s exists and is a directory", path)
	}
	return true, nil
}

func cleanupOldFiles(dir, name string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || e.Type() != 0 {
			continue
		}
		if !isStalePlaceArtifact(e.Name(), name) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// isStalePlaceArtifact matches only backup/failed files created by this package
// (<name>.<digits>.<8-hex>.old or .failed).
func isStalePlaceArtifact(entryName, targetName string) bool {
	lower := strings.ToLower(entryName)
	prefix := strings.ToLower(targetName + ".")
	rest, ok := strings.CutPrefix(lower, prefix)
	if !ok {
		return false
	}
	switch {
	case strings.HasSuffix(rest, ".old"):
		rest = strings.TrimSuffix(rest, ".old")
	case strings.HasSuffix(rest, ".failed"):
		rest = strings.TrimSuffix(rest, ".failed")
	default:
		return false
	}
	ts, tok, ok := strings.Cut(rest, ".")
	if !ok || ts == "" || len(tok) != 8 {
		return false
	}
	for i := 0; i < len(ts); i++ {
		if ts[i] < '0' || ts[i] > '9' {
			return false
		}
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func moveNoReplace(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(fromPtr, toPtr, 0); err != nil {
		return &os.PathError{Op: "rename", Path: to, Err: err}
	}
	return nil
}
