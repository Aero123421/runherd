package secrets

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	maxKeyFileSize = 64 << 10
	serverService  = "runherd-server"
)

func isDotDot(seg string) bool {
	return seg != "" && strings.Trim(seg, " .") == "" && strings.Count(seg, ".") >= 2
}

func hasRawDotDot(path string) bool {
	rest := path
	if vol := filepath.VolumeName(rest); vol != "" {
		rest = rest[len(vol):]
	}
	for _, seg := range strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' }) {
		if isDotDot(seg) {
			return true
		}
	}
	return false
}

func splitPath(path string) (root string, parts []string, err error) {
	if path == "" {
		return "", nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_INVALID_NAME}
	}
	full := path
	extended := strings.HasPrefix(full, `\\?\`) || strings.HasPrefix(full, `\\.\`)
	if !extended && !filepath.IsAbs(full) {
		if filepath.VolumeName(full) != "" {
			return "", nil, &os.PathError{Op: "open", Path: path, Err: fmt.Errorf("%w: drive-relative path is not allowed", windows.ERROR_INVALID_NAME)}
		}
	}
	if hasRawDotDot(path) {
		return "", nil, &os.PathError{Op: "open", Path: path, Err: errors.New("parent directory traversal (..) is not allowed")}
	}
	if !extended && !filepath.IsAbs(full) {
		if !strings.HasPrefix(full, `\`) && !strings.HasPrefix(full, `/`) {
			wd, err := os.Getwd()
			if err != nil {
				return "", nil, err
			}
			full = wd + `\` + full
		} else {
			full, err = filepath.Abs(full)
			if err != nil {
				return "", nil, err
			}
		}
		extended = strings.HasPrefix(full, `\\?\`) || strings.HasPrefix(full, `\\.\`)
	}
	vol := filepath.VolumeName(full)
	if vol == "" {
		return "", nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_INVALID_NAME}
	}
	rest := full[len(vol):]
	if extended {
		rest = strings.TrimLeft(rest, `\`)
		for _, seg := range strings.Split(rest, `\`) {
			if seg != "" && seg != "." {
				parts = append(parts, seg)
			}
		}
	} else {
		rest = strings.TrimLeft(rest, `\/`)
		for _, seg := range strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' }) {
			if seg != "" && seg != "." {
				parts = append(parts, seg)
			}
		}
	}
	for _, seg := range parts {
		if isDotDot(seg) {
			return "", nil, &os.PathError{Op: "open", Path: path, Err: errors.New("parent directory traversal (..) is not allowed")}
		}
	}
	if len(parts) == 0 {
		return "", nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_INVALID_NAME}
	}
	return vol + `\`, parts, nil
}

func appendUniqueSID(list []*windows.SID, sid *windows.SID) []*windows.SID {
	if sid == nil || !sid.IsValid() {
		return list
	}
	for _, s := range list {
		if s.Equals(sid) {
			return list
		}
	}
	return append(list, sid)
}

func hasSID(list []*windows.SID, target *windows.SID) bool {
	for _, s := range list {
		if s != nil && s.Equals(target) {
			return true
		}
	}
	return false
}

func isBroadSID(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinWorldSid) ||
		sid.IsWellKnown(windows.WinAuthenticatedUserSid) ||
		sid.IsWellKnown(windows.WinBuiltinUsersSid) ||
		sid.IsWellKnown(windows.WinAnonymousSid)
}

func allowedKeyOwners(me *windows.SID) ([]*windows.SID, error) {
	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	owners := appendUniqueSID(nil, sy)
	owners = appendUniqueSID(owners, ba)
	owners = appendUniqueSID(owners, me)
	if sid := virtualServiceSID(serverService); sid != nil && !isBroadSID(sid) {
		owners = appendUniqueSID(owners, sid)
	}
	if sid := configuredServiceSID(serverService); sid != nil && !isBroadSID(sid) {
		owners = appendUniqueSID(owners, sid)
	}
	return owners, nil
}

// allowedKeyACEs returns the ACE SIDs permitted for an approved owner. Legacy
// inherited OWNER RIGHTS (S-1-3-4) is permitted in the DACL (never as an owner)
// so files created under older private directories remain readable, matching
// private.Ensure and admin socket directory checks.
func allowedKeyACEs(owners []*windows.SID, excludeMe *windows.SID) ([]*windows.SID, error) {
	ow, err := windows.CreateWellKnownSid(windows.WinCreatorOwnerRightsSid)
	if err != nil {
		return nil, err
	}
	allowed := make([]*windows.SID, 0, len(owners)+1)
	for _, s := range owners {
		if excludeMe != nil && s.Equals(excludeMe) &&
			!s.IsWellKnown(windows.WinLocalSystemSid) && !s.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			continue
		}
		allowed = appendUniqueSID(allowed, s)
	}
	return appendUniqueSID(allowed, ow), nil
}

func virtualServiceSID(service string) *windows.SID {
	units := utf16.Encode([]rune(strings.ToUpper(service)))
	raw := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], u)
	}
	sum := sha1.Sum(raw)
	s := fmt.Sprintf("S-1-5-80-%d-%d-%d-%d-%d",
		binary.LittleEndian.Uint32(sum[0:4]),
		binary.LittleEndian.Uint32(sum[4:8]),
		binary.LittleEndian.Uint32(sum[8:12]),
		binary.LittleEndian.Uint32(sum[12:16]),
		binary.LittleEndian.Uint32(sum[16:20]),
	)
	sid, err := windows.StringToSid(s)
	if err != nil {
		return nil
	}
	return sid
}

func configuredServiceSID(service string) *windows.SID {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil
	}
	defer windows.CloseServiceHandle(scm)
	namePtr, err := windows.UTF16PtrFromString(service)
	if err != nil {
		return nil
	}
	svc, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return nil
	}
	defer windows.CloseServiceHandle(svc)
	n := uint32(1024)
	for {
		buf := make([]byte, n)
		cfg := (*windows.QUERY_SERVICE_CONFIG)(unsafe.Pointer(&buf[0]))
		var needed uint32
		err = windows.QueryServiceConfig(svc, cfg, n, &needed)
		if err == nil {
			start := strings.TrimSpace(windows.UTF16PtrToString(cfg.ServiceStartName))
			switch {
			case start == "", strings.EqualFold(start, "LocalSystem"), strings.EqualFold(start, `NT AUTHORITY\SYSTEM`):
				return nil
			case strings.EqualFold(start, "LocalService"):
				start = `NT AUTHORITY\LocalService`
			case strings.EqualFold(start, "NetworkService"):
				start = `NT AUTHORITY\NetworkService`
			}
			sid, _, _, err := windows.LookupSID("", start)
			if err != nil && strings.HasPrefix(start, `.\`) {
				sid, _, _, err = windows.LookupSID("", strings.TrimPrefix(start, `.\`))
			}
			if err != nil || sid == nil || !sid.IsValid() {
				return nil
			}
			return sid
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || needed <= n || needed > 64<<10 {
			return nil
		}
		n = needed
	}
}

func aceSID(ace *windows.ACCESS_ALLOWED_ACE) (*windows.SID, bool) {
	sidOffset := unsafe.Offsetof(ace.SidStart)
	if int(ace.Header.AceSize) < int(sidOffset)+8 {
		return nil, false
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.IsValid() || sid.Len() > int(ace.Header.AceSize)-int(sidOffset) {
		return nil, false
	}
	return sid, true
}

func inspectSD(sd *windows.SECURITY_DESCRIPTOR, path string, owners, allowedACEs []*windows.SID, requireProtected bool) (bool, error) {
	owner, _, err := sd.Owner()
	if err != nil {
		return false, &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if owner == nil || !owner.IsValid() || !hasSID(owners, owner) {
		return false, fmt.Errorf("%s has an untrusted owner", path)
	}
	control, _, err := sd.Control()
	if err != nil {
		return false, &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return false, fmt.Errorf("%s has no access control list", path)
	}
	isProtected := control&windows.SE_DACL_PROTECTED != 0
	if requireProtected && !isProtected {
		return false, fmt.Errorf("%s access control list is not protected", path)
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && (dacl == nil || dacl.AceCount == 0)) {
		return false, fmt.Errorf("%s has a null or empty access control list", path)
	}
	if err != nil {
		return false, &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, &os.PathError{Op: "inspect", Path: path, Err: err}
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false, fmt.Errorf("%s has an unsupported access control entry", path)
		}
		sid, ok := aceSID(ace)
		if !ok || !hasSID(allowedACEs, sid) {
			return false, fmt.Errorf("%s grants access to an untrusted account", path)
		}
	}
	return isProtected, nil
}

func ntStatusErr(op, path string, err error) error {
	if st, ok := err.(windows.NTStatus); ok {
		switch st {
		case windows.STATUS_OBJECT_NAME_NOT_FOUND:
			return &os.PathError{Op: op, Path: path, Err: windows.ERROR_FILE_NOT_FOUND}
		case windows.STATUS_OBJECT_PATH_NOT_FOUND:
			return &os.PathError{Op: op, Path: path, Err: windows.ERROR_PATH_NOT_FOUND}
		case windows.STATUS_OBJECT_NAME_COLLISION:
			return &os.PathError{Op: op, Path: path, Err: windows.ERROR_ALREADY_EXISTS}
		case windows.STATUS_FILE_IS_A_DIRECTORY:
			return fmt.Errorf("%s must be a regular file", path)
		case windows.STATUS_NOT_A_DIRECTORY:
			return &os.PathError{Op: op, Path: path, Err: errors.New("not a directory")}
		default:
			return &os.PathError{Op: op, Path: path, Err: st.Errno()}
		}
	}
	return &os.PathError{Op: op, Path: path, Err: err}
}

func openChildAtHandle(parentH windows.Handle, leaf, path string, access, share, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	name, err := windows.NewNTUnicodeString(leaf)
	if err != nil {
		return 0, err
	}
	oa := windows.OBJECT_ATTRIBUTES{
		RootDirectory:      parentH,
		ObjectName:         name,
		Attributes:         windows.OBJ_CASE_INSENSITIVE,
		SecurityDescriptor: sd,
	}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access, &oa, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL, share, disposition, options|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return 0, ntStatusErr("open", path, err)
	}
	return h, nil
}

func checkDirHandle(h windows.Handle, path string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("reparse point is not allowed")}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("not a directory")}
	}
	return nil
}

func openDirAtHandleNoReparse(parentH windows.Handle, seg, path string, access uint32) (windows.Handle, error) {
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const opts = windows.FILE_DIRECTORY_FILE | windows.FILE_OPEN_FOR_BACKUP_INTENT
	h, err := openChildAtHandle(parentH, seg, path, access|windows.FILE_READ_ATTRIBUTES, share, windows.FILE_OPEN, opts, nil)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = openChildAtHandle(parentH, seg, path, access, share, windows.FILE_OPEN, opts, nil)
	}
	if err != nil {
		return 0, err
	}
	if err := checkDirHandle(h, path); err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

func inspectDirNoReparse(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	h, err := windows.CreateFile(p, access|windows.FILE_READ_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, flags, 0)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, flags, 0)
	}
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if err := checkDirHandle(h, path); err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

func walkParentDir(path string, parentAccess uint32) (target, parent, leaf string, parentHandle windows.Handle, err error) {
	root, parts, err := splitPath(path)
	if err != nil {
		return "", "", "", 0, err
	}
	leaf = parts[len(parts)-1]
	if len(parts) == 1 {
		h, err := inspectDirNoReparse(root, parentAccess)
		if err != nil {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
				return "", "", "", 0, &os.PathError{Op: "open", Path: root, Err: fs.ErrNotExist}
			}
			return "", "", "", 0, err
		}
		return root + leaf, root, leaf, h, nil
	}
	curH, err := inspectDirNoReparse(root, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return "", "", "", 0, &os.PathError{Op: "open", Path: root, Err: fs.ErrNotExist}
		}
		return "", "", "", 0, err
	}
	cur := root
	for i, seg := range parts[:len(parts)-1] {
		if strings.HasSuffix(cur, `\`) {
			cur += seg
		} else {
			cur += `\` + seg
		}
		access := uint32(0)
		if i == len(parts)-2 {
			access = parentAccess
		}
		nextH, err := openDirAtHandleNoReparse(curH, seg, cur, access)
		windows.CloseHandle(curH)
		if err != nil {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
				return "", "", "", 0, &os.PathError{Op: "open", Path: cur, Err: fs.ErrNotExist}
			}
			return "", "", "", 0, err
		}
		curH = nextH
	}
	return cur + `\` + leaf, cur, leaf, curH, nil
}

type fileDispositionInfo struct {
	DeleteFile uint8
}

func deleteHandle(h windows.Handle) error {
	disp := fileDispositionInfo{DeleteFile: 1}
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&disp)), uint32(unsafe.Sizeof(disp)))
}

func keySDDL(me *windows.SID) string {
	return keySDDLFor(me, windows.GetCurrentProcessToken().IsElevated())
}

func keySDDLFor(me *windows.SID, elevated bool) string {
	const base = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if me.IsWellKnown(windows.WinLocalSystemSid) || me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return base
	}
	if elevated {
		return "O:BA" + base
	}
	return base + "(A;;FA;;;" + me.String() + ")"
}

func readKeyFile(path string) ([]byte, error) {
	target, _, leaf, parentH, err := walkParentDir(path, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(parentH)

	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	owners, err := allowedKeyOwners(me.User.Sid)
	if err != nil {
		return nil, err
	}
	allowedACEs, err := allowedKeyACEs(owners, nil)
	if err != nil {
		return nil, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const opts = windows.FILE_NON_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT
	h, err := openChildAtHandle(parentH, leaf, target, windows.FILE_READ_DATA|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.SYNCHRONIZE, share, windows.FILE_OPEN, opts, nil)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = openChildAtHandle(parentH, leaf, target, windows.FILE_READ_DATA|windows.READ_CONTROL|windows.SYNCHRONIZE, share, windows.FILE_OPEN, opts, nil)
	}
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil, &os.PathError{Op: "open", Path: target, Err: fs.ErrNotExist}
	}
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return nil, &os.PathError{Op: "stat", Path: target, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, fmt.Errorf("%s must not be a reparse point", target)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return nil, fmt.Errorf("%s must be a regular file", target)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, &os.PathError{Op: "inspect", Path: target, Err: err}
	}
	if _, err := inspectSD(sd, target, owners, allowedACEs, false); err != nil {
		return nil, err
	}

	var out []byte
	buf := make([]byte, 4096)
	for {
		var n uint32
		err := windows.ReadFile(h, buf, &n, nil)
		if n > 0 {
			out = append(out, buf[:n]...)
			if len(out) > maxKeyFileSize {
				return nil, fmt.Errorf("%s is too large", target)
			}
		}
		if err != nil {
			if errors.Is(err, windows.ERROR_HANDLE_EOF) {
				break
			}
			return nil, &os.PathError{Op: "read", Path: target, Err: err}
		}
		if n == 0 {
			break
		}
	}
	return out, nil
}

func parentIsProtectedPrivate(parentH windows.Handle, parent string, owners, allowedACEs []*windows.SID) bool {
	sd, err := windows.GetSecurityInfo(parentH, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	protected, err := inspectSD(sd, parent, owners, allowedACEs, true)
	return err == nil && protected
}

func writeKeyFile(path string, data []byte) error {
	target, parent, leaf, parentH, err := walkParentDir(path, windows.READ_CONTROL)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(parentH)

	tok := windows.GetCurrentProcessToken()
	me, err := tok.GetTokenUser()
	if err != nil {
		return err
	}
	elevated := tok.IsElevated()
	owners, err := allowedKeyOwners(me.User.Sid)
	if err != nil {
		return err
	}
	// When elevated, do not inherit a personal SID from the parent directory;
	// fall back to O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA) instead, matching place_windows.go.
	var excludeMe *windows.SID
	if elevated {
		excludeMe = me.User.Sid
	}
	parentAllowedACEs, err := allowedKeyACEs(owners, excludeMe)
	if err != nil {
		return err
	}
	var sd *windows.SECURITY_DESCRIPTOR
	// Inherit directly when parent already has a protected private DACL so
	// service installation can still propagate the server account ACE to
	// data_dir\master.key created during setup; otherwise protect explicitly.
	inherit := parentIsProtectedPrivate(parentH, parent, owners, parentAllowedACEs)
	if !inherit {
		sd, err = windows.SecurityDescriptorFromString(keySDDLFor(me.User.Sid, elevated))
		if err != nil {
			return err
		}
	}
	setAdminOwner := elevated && inherit &&
		!me.User.Sid.IsWellKnown(windows.WinLocalSystemSid) &&
		!me.User.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	access := uint32(windows.FILE_WRITE_DATA | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.DELETE | windows.SYNCHRONIZE)
	if setAdminOwner {
		access |= windows.WRITE_OWNER
	}
	const opts = windows.FILE_NON_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT
	h, err := openChildAtHandle(parentH, leaf, target, access, 0, windows.FILE_CREATE, opts, sd)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = deleteHandle(h)
		_ = windows.CloseHandle(h)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		cleanup()
		return &os.PathError{Op: "stat", Path: target, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		cleanup()
		return fmt.Errorf("%s must be a regular file", target)
	}
	if setAdminOwner {
		ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			cleanup()
			return err
		}
		if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, ba, nil, nil, nil); err != nil {
			cleanup()
			return &os.PathError{Op: "set owner", Path: target, Err: err}
		}
	}
	// Re-verify the created file's security descriptor on the pinned handle
	// before writing any key material.
	createdSD, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		cleanup()
		return &os.PathError{Op: "inspect", Path: target, Err: err}
	}
	if _, err := inspectSD(createdSD, target, owners, parentAllowedACEs, !inherit); err != nil {
		cleanup()
		return err
	}
	for len(data) > 0 {
		var n uint32
		if err := windows.WriteFile(h, data, &n, nil); err != nil {
			cleanup()
			return &os.PathError{Op: "write", Path: target, Err: err}
		}
		if n == 0 {
			cleanup()
			return &os.PathError{Op: "write", Path: target, Err: errors.New("short write")}
		}
		data = data[n:]
	}
	if err := windows.FlushFileBuffers(h); err != nil {
		cleanup()
		return &os.PathError{Op: "sync", Path: target, Err: err}
	}
	if err := windows.CloseHandle(h); err != nil {
		return &os.PathError{Op: "close", Path: target, Err: err}
	}
	return nil
}
