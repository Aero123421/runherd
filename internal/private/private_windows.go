package private

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// admins are the rights that all directories get. They inherit nothing from above,
// because everybody can read below ProgramData and write to a new directory on another
// disk. SYSTEM and administrators may do anything, also with everything below.
const admins = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// adminsFile are the rights that sanitized files below an Admins directory get.
const adminsFile = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"

const (
	trustedInstallerSIDString = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
	adminsServerService       = "runherd-server"
	maxAdminsWalkDepth        = 128

	// adminSocketName is the Unix socket created in the server data directory.
	adminSocketName = "admin.sock"
	// ioReparseTagAFUnix is IO_REPARSE_TAG_AF_UNIX from winnt.h.
	ioReparseTagAFUnix = 0x80000023

	// fileGenericReadMask is FILE_GENERIC_READ (0x00120089).
	fileGenericReadMask = windows.STANDARD_RIGHTS_READ |
		windows.FILE_READ_DATA |
		windows.FILE_READ_ATTRIBUTES |
		windows.FILE_READ_EA |
		windows.SYNCHRONIZE
	// fileGenericWriteMask is FILE_GENERIC_WRITE (0x00120116).
	fileGenericWriteMask = windows.STANDARD_RIGHTS_WRITE |
		windows.FILE_WRITE_DATA |
		windows.FILE_WRITE_ATTRIBUTES |
		windows.FILE_WRITE_EA |
		windows.FILE_APPEND_DATA |
		windows.SYNCHRONIZE
	// hyperVReadMask permits only read access (mapped or generic) for S-1-5-83-0.
	hyperVReadMask = fileGenericReadMask | windows.GENERIC_READ
	// hyperVVMDiskMask permits read/write access (mapped or generic) for per-VM
	// SIDs (S-1-5-83-1-...) on agent-owned shared Hyper-V base disk files,
	// excluding delete, execute, WRITE_DAC, WRITE_OWNER, and full-control rights.
	hyperVVMDiskMask = fileGenericReadMask | fileGenericWriteMask | windows.GENERIC_READ | windows.GENERIC_WRITE
	// hyperVVMFullMask permits Hyper-V per-VM SIDs (S-1-5-83-1-...) up to
	// Modify or Full Control (mapped or generic) on managed per-VM directories,
	// config/state files, and disk files under agent/vms/hyperv/vms/<id>/.
	hyperVVMFullMask = fileAllAccess | windows.GENERIC_ALL | windows.GENERIC_READ | windows.GENERIC_WRITE | windows.GENERIC_EXECUTE
)

type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

// fileAllAccess is the FILE_ALL_ACCESS mask emitted by SDDL "FA".
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff

// also gives somebody the same rights: a SID, or OW for whoever a file belongs to.
func also(who string) string { return "(A;OICI;FA;;;" + who + ")" }

func dirSDDL(me *windows.SID) string {
	return dirSDDLFor(me, windows.GetCurrentProcessToken().IsElevated())
}

func dirSDDLFor(me *windows.SID, elevated bool) string {
	if elevated && !me.IsWellKnown(windows.WinLocalSystemSid) && !me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return "O:BA" + admins + also("OW")
	}
	return admins + also("OW")
}

// Dir makes a directory for the current user, the system and administrators only,
// unless it exists. Those above it that are missing as well become the same: whoever
// may use a directory gets there without rights to the ones above. An existing
// directory is validated without following reparse points or modifying its ACL.
func Dir(path string) error {
	target, err := walkParents(path)
	if err != nil {
		return err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	h, err := openDirForInspect(target)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		if err := mkdir(target, dirSDDL(me.User.Sid)); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		h, err = openDirForInspect(target)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return validateDirHandle(h, target, me.User.Sid)
}

func validateDirHandle(h windows.Handle, path string, me *windows.SID) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if !trustedOwner(owner, me) {
		return untrustedOwnerError(path, owner)
	}
	control, _, err := sd.Control()
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return fmt.Errorf("%s has no valid access control list for a private Runherd directory", path)
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && dacl == nil) {
		return fmt.Errorf("%s has a null access control list for a private Runherd directory", path)
	}
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	return nil
}

func checkParentsNoReparse(path string) error {
	root, parts, err := splitPath(path)
	if err != nil {
		return err
	}
	if err := rejectVolumeRoot(path, parts); err != nil {
		return err
	}
	if err := rejectDotDot(path, parts); err != nil {
		return err
	}
	if len(parts) <= 1 {
		return nil
	}
	if err := inspectDirNoReparse(root); err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return err
	}
	cur := root
	for _, seg := range parts[:len(parts)-1] {
		if strings.HasSuffix(cur, `\`) {
			cur += seg
		} else {
			cur += `\` + seg
		}
		if err := inspectDirNoReparse(cur); err != nil {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
				return nil
			}
			return err
		}
	}
	return nil
}

// CheckDir validates path without creating directories or changing permissions.
// It rejects empty or invalid paths, volume and UNC share roots (including
// paths that collapse to a root), and parent directory traversal ("..").
func CheckDir(path string) error {
	_, parts, err := splitPath(path)
	if err != nil {
		return err
	}
	if err := rejectVolumeRoot(path, parts); err != nil {
		return err
	}
	return rejectDotDot(path, parts)
}

// Own is like Dir, but for a directory that nobody else has anything to do with.
// It rejects reparse points and untrusted owners before changing anything, and
// ensures the target has the intended protected DACL even if one is already set.
func Own(path string) error {
	target, err := walkParents(path)
	if err != nil {
		return err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	elevated := windows.GetCurrentProcessToken().IsElevated()
	allowed, err := ownAllowedSIDsFor(me.User.Sid, elevated)
	if err != nil {
		return err
	}
	rights := ownSDDLFor(me.User.Sid, elevated)
	h, hasWriteOwner, err := openDirForOwn(target, elevated)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		if err := mkdir(target, rights); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		h, hasWriteOwner, err = openDirForOwn(target, elevated)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return ownHandleFor(h, target, me.User.Sid, allowed, rights, elevated, hasWriteOwner)
}

// Ensure creates path like Own when it does not exist. When path already exists,
// it validates the directory, owner, and DACL without modifying any ACEs, so
// foreground recovery by an administrator preserves the virtual account SID for
// service (if non-empty) and any service identity configured in SCM.
func Ensure(path, service string) error {
	target, err := walkParents(path)
	if err != nil {
		return err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	rights := ownSDDL(me.User.Sid)
	h, err := openDirForInspect(target)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		if err := mkdir(target, rights); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		h, err = openDirForInspect(target)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return inspectExistingHandle(h, target, me.User.Sid, serviceSIDs(service))
}

func walkParents(path string) (target string, err error) {
	root, parts, err := splitPath(path)
	if err != nil {
		return "", err
	}
	if err := rejectVolumeRoot(path, parts); err != nil {
		return "", err
	}
	if err := rejectDotDot(path, parts); err != nil {
		return "", err
	}
	target = root
	if len(parts) > 0 {
		if err := inspectDirNoReparse(root); err != nil {
			return "", err
		}
		cur := root
		for i, seg := range parts {
			if strings.HasSuffix(cur, `\`) {
				cur += seg
			} else {
				cur += `\` + seg
			}
			if i == len(parts)-1 {
				target = cur
				break
			}
			if err := inspectDirNoReparse(cur); err != nil {
				if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) && !errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
					return "", err
				}
				parentSDDL := admins + also("OW")
				if me, merr := windows.GetCurrentProcessToken().GetTokenUser(); merr == nil {
					parentSDDL = dirSDDL(me.User.Sid)
				}
				if err := mkdir(cur, parentSDDL); err != nil && !errors.Is(err, fs.ErrExist) {
					return "", err
				}
				if err := inspectDirNoReparse(cur); err != nil {
					return "", err
				}
			}
		}
	}
	return target, nil
}

func isDotDot(seg string) bool {
	return seg != "" && strings.Trim(seg, " .") == "" && strings.Count(seg, ".") >= 2
}

func hasDotDot(parts []string) bool {
	for _, seg := range parts {
		if isDotDot(seg) {
			return true
		}
	}
	return false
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

func rejectDotDot(path string, parts []string) error {
	if hasDotDot(parts) || hasRawDotDot(path) {
		return &os.PathError{
			Op:   "protect",
			Path: path,
			Err:  errors.New("parent directory traversal (..) is not allowed"),
		}
	}
	return nil
}

// resolvesToRoot reports whether raw path segments collapse to the volume or UNC
// share root after applying "." and ".." (clamped at the root).
func resolvesToRoot(parts []string) bool {
	depth := 0
	for _, seg := range parts {
		switch seg {
		case "", ".":
		case "..":
			if depth > 0 {
				depth--
			}
		default:
			depth++
		}
	}
	return depth == 0
}

func rejectVolumeRoot(path string, parts []string) error {
	if resolvesToRoot(parts) {
		return &os.PathError{
			Op:   "protect",
			Path: path,
			Err:  errors.New("refusing to change permissions on a volume or share root; choose a subdirectory"),
		}
	}
	return nil
}

// splitPath splits path into its volume root and raw path segments without
// collapsing ".." so reparse points before ".." are still inspected.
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
	return vol + `\`, parts, nil
}

func ownSDDL(me *windows.SID) string {
	return ownSDDLFor(me, windows.GetCurrentProcessToken().IsElevated())
}

func ownSDDLFor(me *windows.SID, elevated bool) string {
	if me.IsWellKnown(windows.WinLocalSystemSid) || me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return admins
	}
	if elevated {
		return "O:BA" + admins
	}
	return admins + also(me.String())
}

func ownAllowedSIDs(me *windows.SID) ([]*windows.SID, error) {
	return ownAllowedSIDsFor(me, windows.GetCurrentProcessToken().IsElevated())
}

func ownAllowedSIDsFor(me *windows.SID, elevated bool) ([]*windows.SID, error) {
	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	allowed := []*windows.SID{sy, ba}
	if !elevated && !me.IsWellKnown(windows.WinLocalSystemSid) && !me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		allowed = append(allowed, me)
	}
	return allowed, nil
}

func trustedOwner(owner, me *windows.SID) bool {
	return owner.IsWellKnown(windows.WinLocalSystemSid) ||
		owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		owner.Equals(me)
}

func accountName(sid *windows.SID) string {
	if name, domain, _, err := sid.LookupAccount(""); err == nil {
		if domain != "" {
			return domain + `\` + name
		}
		return name
	}
	return sid.String()
}

func inspectDirNoReparse(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	h, err := windows.CreateFile(p, 0, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	return checkDirHandle(h, path)
}

func openDirForOwn(path string, elevated bool) (windows.Handle, bool, error) {
	if elevated {
		h, err := openDirHandle(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return h, err == nil, err
		}
	}
	h, err := openDirHandle(path, windows.READ_CONTROL|windows.WRITE_DAC)
	return h, false, err
}

func openDirForInspect(path string) (windows.Handle, error) {
	return openDirHandle(path, windows.READ_CONTROL)
}

func openDirHandle(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES|access, share, nil,
		windows.OPEN_EXISTING, flags, 0)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// An owner whose protected DACL omits FILE_READ_ATTRIBUTES still has
		// implicit READ_CONTROL (and WRITE_DAC) to inspect (and repair) it.
		h, err = windows.CreateFile(p, access, share, nil,
			windows.OPEN_EXISTING, flags, 0)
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

func ownHandleFor(h windows.Handle, path string, me *windows.SID, allowed []*windows.SID, rights string, elevated, hasWriteOwner bool) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if !trustedOwner(owner, me) {
		return untrustedOwnerError(path, owner)
	}
	needOwner := elevated && !owner.IsWellKnown(windows.WinLocalSystemSid) && !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	ok, err := daclMatches(sd, allowed, nil)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if ok && !needOwner {
		return nil
	}
	if !needOwner || hasWriteOwner {
		return protectHandle(h, path, rights, !ok, needOwner)
	}
	// Fallback handle lacks WRITE_OWNER: tighten the DACL first so
	// Administrators gain full access, then reopen and verify the file ID
	// before claiming ownership.
	if !ok {
		if err := protectHandle(h, path, rights, true, false); err != nil {
			return err
		}
	}
	var before windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &before); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	reopened, err := openDirHandle(path, windows.READ_CONTROL|windows.WRITE_OWNER)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(reopened)
	var after windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(reopened, &after); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if !sameFileID(before, after) {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("directory changed while claiming ownership")}
	}
	ownerSD, err := windows.GetSecurityInfo(reopened, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	newOwner, _, err := ownerSD.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if newOwner == nil || !newOwner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if !trustedOwner(newOwner, me) {
		return untrustedOwnerError(path, newOwner)
	}
	if newOwner.IsWellKnown(windows.WinLocalSystemSid) || newOwner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return nil
	}
	return protectHandle(reopened, path, rights, false, true)
}

func untrustedOwnerError(path string, owner *windows.SID) error {
	return fmt.Errorf("%s belongs to %s, which is not trusted for a private Runherd directory; "+
		"remove it or set its owner to your account, SYSTEM, or Administrators", path, accountName(owner))
}

func inspectExistingHandle(h windows.Handle, path string, me *windows.SID, service []*windows.SID) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	return inspectExistingSD(sd, path, me, service)
}

func inspectExistingSD(sd *windows.SECURITY_DESCRIPTOR, path string, me *windows.SID, service []*windows.SID) error {
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if !trustedOwner(owner, me) && !hasSID(service, owner) {
		return untrustedOwnerError(path, owner)
	}
	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	ow, err := windows.CreateWellKnownSid(windows.WinCreatorOwnerRightsSid)
	if err != nil {
		return err
	}
	allowed := appendUniqueSID(nil, sy)
	allowed = appendUniqueSID(allowed, ba)
	allowed = appendUniqueSID(allowed, me)
	allowed = appendUniqueSID(allowed, ow)
	for _, s := range service {
		allowed = appendUniqueSID(allowed, s)
	}
	control, _, err := sd.Control()
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return fmt.Errorf("%s has no valid access control list for a private Runherd directory; restrict its permissions before running recovery", path)
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && (dacl == nil || dacl.AceCount == 0)) {
		return fmt.Errorf("%s has no valid access control list for a private Runherd directory; restrict its permissions before running recovery", path)
	}
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	const wantFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	var hasSY, hasBA bool
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return &os.PathError{Op: "inspect", Path: path, Err: err}
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			var typ uint8
			if ace != nil {
				typ = ace.Header.AceType
			}
			return fmt.Errorf("%s has an unsupported access control entry (type %d) for a private Runherd directory; inspect and restrict its permissions before running recovery", path, typ)
		}
		sid, ok := aceSID(ace)
		if !ok {
			return fmt.Errorf("%s has an invalid access control entry for a private Runherd directory; inspect and restrict its permissions before running recovery", path)
		}
		if !hasSID(allowed, sid) {
			return fmt.Errorf("%s grants access to %s, which is not trusted for a private Runherd directory; remove that access before running recovery", path, accountName(sid))
		}
		if ace.Header.AceFlags&wantFlags == wantFlags && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0 && ace.Mask == fileAllAccess {
			if sid.Equals(sy) {
				hasSY = true
			} else if sid.Equals(ba) {
				hasBA = true
			}
		}
	}
	if !hasSY || !hasBA {
		return fmt.Errorf("%s does not grant full inherited access to SYSTEM and Administrators; restrict its permissions before running recovery", path)
	}
	return nil
}

func hasSID(list []*windows.SID, target *windows.SID) bool {
	for _, s := range list {
		if s != nil && s.Equals(target) {
			return true
		}
	}
	return false
}

func appendUniqueSID(list []*windows.SID, sid *windows.SID) []*windows.SID {
	if sid == nil || !sid.IsValid() || hasSID(list, sid) {
		return list
	}
	return append(list, sid)
}

func isBroadSID(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinWorldSid) ||
		sid.IsWellKnown(windows.WinAuthenticatedUserSid) ||
		sid.IsWellKnown(windows.WinBuiltinUsersSid) ||
		sid.IsWellKnown(windows.WinAnonymousSid)
}

func serviceSIDs(service string) []*windows.SID {
	if service == "" {
		return nil
	}
	var out []*windows.SID
	if sid := virtualServiceSID(service); sid != nil && !isBroadSID(sid) {
		out = appendUniqueSID(out, sid)
	}
	if sid := configuredServiceSID(service); sid != nil && !isBroadSID(sid) {
		out = appendUniqueSID(out, sid)
	}
	return out
}

// virtualServiceSID derives the deterministic Windows virtual service account SID
// (S-1-5-80-<5 little-endian uint32s of SHA-1(UTF-16LE(UPPER(name)))>).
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

// configuredServiceSID returns the SID of the account configured to run service
// in the local Service Control Manager, if the service exists and resolves.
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

// The virtual server account checks the attributes of every ancestor and
// resolves the SQLite path with FindFirstFile. It needs to enumerate this
// directory, but must not inherit any rights on the files or agent directory.
const settingsLookup = windows.FILE_LIST_DIRECTORY | windows.FILE_TRAVERSE | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE

func daclMatches(sd *windows.SECURITY_DESCRIPTOR, allowed []*windows.SID, lookup *windows.SID) (bool, error) {
	control, _, err := sd.Control()
	if err != nil {
		return false, err
	}
	if control&windows.SE_DACL_PRESENT == 0 || control&windows.SE_DACL_PROTECTED == 0 {
		return false, nil
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	wantCount := len(allowed)
	if lookup != nil {
		wantCount++
	}
	if dacl == nil || int(dacl.AceCount) != wantCount {
		return false, nil
	}
	const wantFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	seen := make([]bool, len(allowed))
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false, nil
		}
		sid, ok := aceSID(ace)
		if !ok {
			return false, nil
		}
		if lookup != nil && sid.Equals(lookup) {
			if ace.Header.AceFlags != 0 || ace.Mask != settingsLookup {
				return false, nil
			}
			lookup = nil
			continue
		}
		if ace.Header.AceFlags != wantFlags || ace.Mask != fileAllAccess {
			return false, nil
		}
		matched := false
		for j, want := range allowed {
			if sid.Equals(want) {
				if seen[j] {
					return false, nil
				}
				seen[j] = true
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

// Admins makes a directory that belongs to administrators and that nobody else can
// use, or turns one that exists into that. Everybody may make files and directories
// below ProgramData, so it fails when others have put something there before.
func Admins(path string) error {
	return adminsDir(path, nil)
}

// SettingsDir protects the Runherd settings tree like Admins and permits
// only the server's virtual account to look up child names at its root.
func SettingsDir(path string) error {
	server := virtualServiceSID(adminsServerService)
	if server == nil {
		return errors.New("cannot identify the Runherd server account")
	}
	return adminsDir(path, server)
}

func adminsDir(path string, lookup *windows.SID) error {
	rights := admins
	if lookup != nil {
		rights += fmt.Sprintf("(A;;0x%x;;;%s)", settingsLookup, lookup.String())
	}
	parentH, _, leaf, target, err := walkAdminsParentsPinned(path)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(parentH)

	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	rootH, created, canList, rootAccess, err := createOrOpenAdminsRoot(parentH, leaf, target, rights)
	if err != nil {
		return err
	}
	defer func() {
		if rootH != 0 {
			windows.CloseHandle(rootH)
		}
	}()
	if created {
		return nil
	}

	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(rootH, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: target, Err: err}
	}
	needOwner, err := classifyAdminsOwner(sd, target, me.User.Sid, nil)
	if err != nil {
		return err
	}
	daclOK, err := daclMatches(sd, []*windows.SID{sy, ba}, lookup)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: target, Err: err}
	}
	if !daclOK || needOwner {
		if err := protectPinnedHandle(rootH, parentH, leaf, target, rights, !daclOK, needOwner, rootAccess, true, me.User.Sid, nil); err != nil {
			return err
		}
	}
	if !canList {
		reopened, err := reopenAdminsDirForList(parentH, leaf, target, rootH, daclOK)
		if err != nil {
			return err
		}
		rootH = reopened
	}

	svcOwners := serviceSIDs(adminsServerService)
	trustedACEs, err := adminsAllowedACESIDs(svcOwners)
	if err != nil {
		return err
	}
	return sanitizeAdminsDir(rootH, target, nil, me.User.Sid, svcOwners, trustedACEs, 0)
}

func adminsAllowedACESIDs(svcSIDs []*windows.SID) ([]*windows.SID, error) {
	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	ow, err := windows.CreateWellKnownSid(windows.WinCreatorOwnerRightsSid)
	if err != nil {
		return nil, err
	}
	allowed := appendUniqueSID(nil, sy)
	allowed = appendUniqueSID(allowed, ba)
	allowed = appendUniqueSID(allowed, ow)
	if ti, err := windows.StringToSid(trustedInstallerSIDString); err == nil {
		allowed = appendUniqueSID(allowed, ti)
	}
	for _, s := range svcSIDs {
		allowed = appendUniqueSID(allowed, s)
	}
	return allowed, nil
}

func classifyAdminsOwner(sd *windows.SECURITY_DESCRIPTOR, path string, me *windows.SID, svcOwners []*windows.SID) (claimOwner bool, err error) {
	of, _, err := sd.Owner()
	if err != nil {
		return false, &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if of == nil || !of.IsValid() {
		return false, fmt.Errorf("%s has no valid owner", path)
	}
	switch {
	case of.IsWellKnown(windows.WinLocalSystemSid), of.IsWellKnown(windows.WinBuiltinAdministratorsSid):
		return false, nil
	case hasSID(svcOwners, of):
		return false, nil
	case me != nil && of.Equals(me):
		return true, nil
	default:
		who := accountName(of)
		return false, fmt.Errorf("%s belongs to %s, who may have put anything there, and services with all rights would follow it: look at it; "+
			"then delete it, or run `icacls \"%s\" /setowner *S-1-5-32-544 /T` to keep it, and try again", path, who, path)
	}
}

func isHyperVDiskFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".vhdx", ".avhdx", ".vhd", ".vhds", ".iso":
		return true
	default:
		return false
	}
}

func isHyperVVMConfigFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".vmcx", ".vmrs", ".vmgs":
		return true
	default:
		return false
	}
}

func isHyperVVMID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	isAlnum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	s = strings.ToLower(s)
	if !isAlnum(s[0]) || !isAlnum(s[len(s)-1]) {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		b := s[i]
		if !isAlnum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isHyperVGUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			b := s[i]
			if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')) {
				return false
			}
		}
	}
	return true
}

type hyperVAccessScope uint8

const (
	hyperVScopeNone hyperVAccessScope = iota
	hyperVScopeSharedDisk
	hyperVScopePerVMFile
	hyperVScopePerVMConfigFile
	hyperVScopePerVMDir
)

// hyperVAccessScopeFor classifies relative path segments under the Runherd
// Admins root against the managed Hyper-V layouts created by internal/vm/hyperv:
//   - [<prefix>/]hyperv/images/<disk>
//   - [<prefix>/]hyperv/vms/<id>/<disk>
//   - [<prefix>/]hyperv/vms/<id>/[runherd-<id>/]Virtual Machines/[<guid>/][<config|disk>]
//
// Paths under server/ are always excluded so server data cannot keep Hyper-V ACEs.
func hyperVAccessScopeFor(rel []string, isDir bool) hyperVAccessScope {
	if len(rel) < 3 || strings.EqualFold(rel[0], "server") {
		return hyperVScopeNone
	}
	for i := 0; i+2 < len(rel); i++ {
		if !strings.EqualFold(rel[i], "hyperv") {
			continue
		}
		tail := rel[i+1:]
		if !strings.EqualFold(tail[0], "images") && !strings.EqualFold(tail[0], "vms") {
			continue
		}
		return hyperVAccessScopeFromTail(tail, isDir)
	}
	return hyperVScopeNone
}

func hyperVAccessScopeFromTail(tail []string, isDir bool) hyperVAccessScope {
	switch {
	case strings.EqualFold(tail[0], "images"):
		if len(tail) == 2 && !isDir && isHyperVDiskFile(tail[1]) {
			return hyperVScopeSharedDisk
		}
		return hyperVScopeNone
	case strings.EqualFold(tail[0], "vms"):
		if len(tail) < 3 || !isHyperVVMID(tail[1]) {
			return hyperVScopeNone
		}
		vmRel := tail[2:]
		if len(vmRel) == 1 {
			if !isDir && isHyperVDiskFile(vmRel[0]) {
				return hyperVScopePerVMFile
			}
			if isDir && strings.EqualFold(vmRel[0], "Virtual Machines") {
				return hyperVScopePerVMDir
			}
			return hyperVScopeNone
		}
		if strings.EqualFold(vmRel[0], "runherd-"+tail[1]) {
			vmRel = vmRel[1:]
		}
		if len(vmRel) == 0 || !strings.EqualFold(vmRel[0], "Virtual Machines") {
			return hyperVScopeNone
		}
		switch len(vmRel) {
		case 1:
			if isDir {
				return hyperVScopePerVMDir
			}
		case 2:
			if isDir {
				if isHyperVGUID(vmRel[1]) {
					return hyperVScopePerVMDir
				}
			} else if isHyperVVMConfigFile(vmRel[1]) {
				return hyperVScopePerVMConfigFile
			} else if isHyperVDiskFile(vmRel[1]) {
				return hyperVScopePerVMFile
			}
		case 3:
			if !isDir && isHyperVGUID(vmRel[1]) {
				if isHyperVVMConfigFile(vmRel[2]) {
					return hyperVScopePerVMConfigFile
				}
				if isHyperVDiskFile(vmRel[2]) {
					return hyperVScopePerVMFile
				}
			}
		}
		return hyperVScopeNone
	default:
		return hyperVScopeNone
	}
}

func isHyperVAllVMsSID(sid *windows.SID) bool {
	return sid != nil && sid.IsValid() && sid.String() == "S-1-5-83-0"
}

func isHyperVPerVMSID(sid *windows.SID) bool {
	if sid == nil || !sid.IsValid() {
		return false
	}
	rest, ok := strings.CutPrefix(sid.String(), "S-1-5-83-1-")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if _, err := strconv.ParseUint(p, 10, 32); err != nil {
			return false
		}
	}
	return true
}

func isAgentDiskOwner(owner, me *windows.SID) bool {
	if owner == nil || !owner.IsValid() {
		return false
	}
	return owner.IsWellKnown(windows.WinLocalSystemSid) ||
		owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		(me != nil && owner.Equals(me))
}

func isAllowedHyperVACEFor(ace *windows.ACCESS_ALLOWED_ACE, sid *windows.SID, scope hyperVAccessScope) bool {
	if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask == 0 || scope == hyperVScopeNone {
		return false
	}
	const dirInheritFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE | windows.INHERIT_ONLY_ACE | windows.NO_PROPAGATE_INHERIT_ACE
	switch {
	case isHyperVAllVMsSID(sid):
		if scope != hyperVScopeSharedDisk && scope != hyperVScopePerVMFile {
			return false
		}
		if ace.Header.AceFlags&^windows.INHERITED_ACE != 0 {
			return false
		}
		return uint32(ace.Mask)&^uint32(hyperVReadMask) == 0
	case isHyperVPerVMSID(sid):
		switch scope {
		case hyperVScopeSharedDisk:
			if ace.Header.AceFlags&^windows.INHERITED_ACE != 0 {
				return false
			}
			return uint32(ace.Mask)&^uint32(hyperVVMDiskMask) == 0
		case hyperVScopePerVMFile, hyperVScopePerVMConfigFile:
			if ace.Header.AceFlags&^windows.INHERITED_ACE != 0 {
				return false
			}
			return uint32(ace.Mask)&^uint32(hyperVVMFullMask) == 0
		case hyperVScopePerVMDir:
			if ace.Header.AceFlags&^(dirInheritFlags|windows.INHERITED_ACE) != 0 {
				return false
			}
			return uint32(ace.Mask)&^uint32(hyperVVMFullMask) == 0
		}
		return false
	default:
		return false
	}
}

func isCleanAdminsDACL(sd *windows.SECURITY_DESCRIPTOR, allowedACEs []*windows.SID) (bool, error) {
	return isCleanAdminsDACLFor(sd, allowedACEs, true, nil, nil, nil)
}

func isCleanAdminsDACLFor(sd *windows.SECURITY_DESCRIPTOR, allowedACEs []*windows.SID, isDir bool, rel []string, owner, me *windows.SID) (bool, error) {
	control, _, err := sd.Control()
	if err != nil {
		return false, err
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return false, nil
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && (dacl == nil || dacl.AceCount == 0)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	hyperVScope := hyperVScopeNone
	if isAgentDiskOwner(owner, me) {
		hyperVScope = hyperVAccessScopeFor(rel, isDir)
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false, nil
		}
		sid, ok := aceSID(ace)
		if !ok {
			return false, nil
		}
		if hasSID(allowedACEs, sid) {
			continue
		}
		if hyperVScope != hyperVScopeNone && isAllowedHyperVACEFor(ace, sid, hyperVScope) {
			continue
		}
		return false, nil
	}
	return true, nil
}

func aceFlagsSDDL(flags uint8) string {
	var b strings.Builder
	if flags&windows.OBJECT_INHERIT_ACE != 0 {
		b.WriteString("OI")
	}
	if flags&windows.CONTAINER_INHERIT_ACE != 0 {
		b.WriteString("CI")
	}
	if flags&windows.NO_PROPAGATE_INHERIT_ACE != 0 {
		b.WriteString("NP")
	}
	if flags&windows.INHERIT_ONLY_ACE != 0 {
		b.WriteString("IO")
	}
	return b.String()
}

// buildSanitizedAdminsSDDL constructs a protected baseline DACL for a directory
// or file while preserving narrow runherd-server service ACEs (and service
// owner rights), plus appropriate Hyper-V VM SID ACEs on managed Hyper-V paths.
// All untrusted, deny, or overly wide Hyper-V ACEs are dropped.
func buildSanitizedAdminsSDDL(base string, sd *windows.SECURITY_DESCRIPTOR, owner *windows.SID, isDir bool, rel []string, me *windows.SID, svcOwners []*windows.SID) (string, error) {
	control, _, err := sd.Control()
	if err != nil {
		return "", err
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return base, nil
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && (dacl == nil || dacl.AceCount == 0)) {
		return base, nil
	}
	if err != nil {
		return "", err
	}
	hyperVScope := hyperVScopeNone
	if isAgentDiskOwner(owner, me) {
		hyperVScope = hyperVAccessScopeFor(rel, isDir)
	}
	ownerIsService := owner != nil && owner.IsValid() && hasSID(svcOwners, owner)
	const dirInheritMask = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE | windows.NO_PROPAGATE_INHERIT_ACE | windows.INHERIT_ONLY_ACE

	var b strings.Builder
	b.WriteString(base)
	seen := make(map[string]struct{})
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return "", err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask == 0 {
			continue
		}
		sid, ok := aceSID(ace)
		if !ok {
			continue
		}
		if sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			continue
		}
		keepSID := sid
		switch {
		case hasSID(svcOwners, sid):
		case ownerIsService && sid.IsWellKnown(windows.WinCreatorOwnerRightsSid) && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0:
			keepSID = owner
		case hyperVScope != hyperVScopeNone && isAllowedHyperVACEFor(ace, sid, hyperVScope):
		default:
			continue
		}
		var flags uint8
		if isDir {
			flags = ace.Header.AceFlags & dirInheritMask
		} else if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		entry := fmt.Sprintf("(A;%s;0x%x;;;%s)", aceFlagsSDDL(flags), uint32(ace.Mask), keepSID.String())
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		b.WriteString(entry)
	}
	return b.String(), nil
}

func joinWindows(parent, name string) string {
	if strings.HasSuffix(parent, `\`) {
		return parent + name
	}
	return parent + `\` + name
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
		case windows.STATUS_NOT_A_DIRECTORY:
			return &os.PathError{Op: op, Path: path, Err: errors.New("not a directory")}
		default:
			return &os.PathError{Op: op, Path: path, Err: st.Errno()}
		}
	}
	return &os.PathError{Op: op, Path: path, Err: err}
}

func openChildAtHandle(parentH windows.Handle, leaf, path string, access, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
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
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	err = windows.NtCreateFile(&h, access, &oa, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL, share, disposition, options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT, 0, 0)
	if err != nil {
		return 0, ntStatusErr("open", path, err)
	}
	return h, nil
}

func openRootDirPinned(root string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, share, nil, windows.OPEN_EXISTING, flags, 0)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = windows.CreateFile(p, 0, share, nil, windows.OPEN_EXISTING, flags, 0)
	}
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: root, Err: err}
	}
	if err := checkDirHandle(h, root); err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

func walkAdminsParentsPinned(path string) (parentH windows.Handle, parentPath, leaf, target string, err error) {
	root, parts, err := splitPath(path)
	if err != nil {
		return 0, "", "", "", err
	}
	if err := rejectVolumeRoot(path, parts); err != nil {
		return 0, "", "", "", err
	}
	if err := rejectDotDot(path, parts); err != nil {
		return 0, "", "", "", err
	}
	curH, err := openRootDirPinned(root)
	if err != nil {
		return 0, "", "", "", err
	}
	curPath := root
	for _, seg := range parts[:len(parts)-1] {
		nextPath := joinWindows(curPath, seg)
		nextH, err := openChildAtHandle(curH, seg, nextPath, windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE, nil)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			nextH, err = openChildAtHandle(curH, seg, nextPath, 0, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE, nil)
		}
		windows.CloseHandle(curH)
		if err != nil {
			return 0, "", "", "", err
		}
		if err := checkDirHandle(nextH, nextPath); err != nil {
			windows.CloseHandle(nextH)
			return 0, "", "", "", err
		}
		curH = nextH
		curPath = nextPath
	}
	leaf = parts[len(parts)-1]
	return curH, curPath, leaf, joinWindows(curPath, leaf), nil
}

func createOrOpenAdminsRoot(parentH windows.Handle, leaf, target, rights string) (h windows.Handle, created, canList bool, access uint32, err error) {
	sd, err := windows.SecurityDescriptorFromString("O:BA" + rights)
	if err != nil {
		return 0, false, false, 0, err
	}
	const createAccess = windows.READ_CONTROL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.FILE_LIST_DIRECTORY | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	h, err = openChildAtHandle(parentH, leaf, target, createAccess, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, sd)
	if err == nil {
		return h, true, true, createAccess, nil
	}
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) && !errors.Is(err, windows.ERROR_FILE_EXISTS) && !errors.Is(err, fs.ErrExist) {
		var pe *os.PathError
		if errors.As(err, &pe) {
			return 0, false, false, 0, &os.PathError{Op: "mkdir", Path: target, Err: pe.Err}
		}
		return 0, false, false, 0, &os.PathError{Op: "mkdir", Path: target, Err: err}
	}
	h, canList, access, err = openAdminsDirHandle(parentH, leaf, target)
	if err != nil {
		return 0, false, false, 0, err
	}
	return h, false, canList, access, nil
}

func openAdminsDirHandle(parentH windows.Handle, leaf, path string) (windows.Handle, bool, uint32, error) {
	type attempt struct {
		access  uint32
		canList bool
	}
	const listSync = windows.FILE_LIST_DIRECTORY | windows.SYNCHRONIZE
	attempts := []attempt{
		{windows.READ_CONTROL | listSync | windows.FILE_READ_ATTRIBUTES | windows.WRITE_DAC | windows.WRITE_OWNER, true},
		{windows.READ_CONTROL | listSync | windows.WRITE_DAC | windows.WRITE_OWNER, true},
		{windows.READ_CONTROL | listSync | windows.FILE_READ_ATTRIBUTES | windows.WRITE_DAC, true},
		{windows.READ_CONTROL | listSync | windows.WRITE_DAC, true},
		{windows.READ_CONTROL | listSync | windows.FILE_READ_ATTRIBUTES, true},
		{windows.READ_CONTROL | listSync, true},
		{windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES | windows.WRITE_DAC | windows.WRITE_OWNER, false},
		{windows.READ_CONTROL | windows.WRITE_DAC | windows.WRITE_OWNER, false},
		{windows.READ_CONTROL | windows.WRITE_DAC, false},
	}
	var lastErr error
	for _, a := range attempts {
		opts := uint32(windows.FILE_DIRECTORY_FILE)
		if a.canList {
			opts |= windows.FILE_SYNCHRONOUS_IO_NONALERT
		}
		h, err := openChildAtHandle(parentH, leaf, path, a.access, windows.FILE_OPEN, opts, nil)
		if err == nil {
			if err := checkDirHandle(h, path); err != nil {
				windows.CloseHandle(h)
				return 0, false, 0, err
			}
			return h, a.canList, a.access, nil
		}
		lastErr = err
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return 0, false, 0, err
		}
	}
	return 0, false, 0, lastErr
}

func reopenAdminsDirForList(parentH windows.Handle, leaf, path string, h windows.Handle, clean bool) (windows.Handle, error) {
	if clean {
		return h, &os.PathError{Op: "readdir", Path: path, Err: windows.ERROR_ACCESS_DENIED}
	}
	var before windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &before); err != nil {
		return h, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	reopened, err := openChildAtHandle(parentH, leaf, path, windows.READ_CONTROL|windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, nil)
	if err != nil {
		return h, err
	}
	if err := checkDirHandle(reopened, path); err != nil {
		windows.CloseHandle(reopened)
		return h, err
	}
	var after windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(reopened, &after); err != nil {
		windows.CloseHandle(reopened)
		return h, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if !sameFileID(before, after) {
		windows.CloseHandle(reopened)
		return h, &os.PathError{Op: "open", Path: path, Err: errors.New("directory changed while sanitizing permissions")}
	}
	windows.CloseHandle(h)
	return reopened, nil
}

func isAllowedLeafReparse(leaf, path string, info windows.ByHandleFileInformation, getTag func() (fileAttributeTagInfo, error)) error {
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("directory entry changed type while inspecting")}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return nil
	}
	if !strings.EqualFold(leaf, adminSocketName) {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("reparse point is not allowed")}
	}
	tag, err := getTag()
	if err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if tag.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 ||
		tag.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 ||
		tag.ReparseTag != ioReparseTagAFUnix {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("reparse point is not allowed")}
	}
	return nil
}

func checkAdminsFileHandle(h windows.Handle, leaf, path string) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return info, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	err := isAllowedLeafReparse(leaf, path, info, func() (fileAttributeTagInfo, error) {
		var tag fileAttributeTagInfo
		err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tag)), uint32(unsafe.Sizeof(tag)))
		return tag, err
	})
	return info, err
}

func openAdminsFileHandle(parentH windows.Handle, leaf, path string) (windows.Handle, windows.ByHandleFileInformation, uint32, error) {
	attempts := []uint32{
		windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES | windows.WRITE_DAC | windows.WRITE_OWNER,
		windows.READ_CONTROL | windows.WRITE_DAC | windows.WRITE_OWNER,
		windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES | windows.WRITE_DAC,
		windows.READ_CONTROL | windows.WRITE_DAC,
		windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES,
		windows.READ_CONTROL,
	}
	var lastErr error
	for _, access := range attempts {
		h, err := openChildAtHandle(parentH, leaf, path, access, windows.FILE_OPEN, 0, nil)
		if err == nil {
			info, err := checkAdminsFileHandle(h, leaf, path)
			if err != nil {
				windows.CloseHandle(h)
				return 0, info, 0, err
			}
			return h, info, access, nil
		}
		lastErr = err
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return 0, windows.ByHandleFileInformation{}, 0, err
		}
	}
	return 0, windows.ByHandleFileInformation{}, 0, lastErr
}

func sameFileID(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

type fileFullDirInfo struct {
	NextEntryOffset uint32
	FileIndex       uint32
	CreationTime    int64
	LastAccessTime  int64
	LastWriteTime   int64
	ChangeTime      int64
	EndOfFile       int64
	AllocationSize  int64
	FileAttributes  uint32
	FileNameLength  uint32
	EaSize          uint32
	FileName        [1]uint16
}

type adminsDirEntry struct {
	name  string
	attrs uint32
}

func listDirHandle(h windows.Handle, path string) ([]adminsDirEntry, error) {
	const nameOffset = int(unsafe.Offsetof(fileFullDirInfo{}.FileName))
	buf := make([]byte, 32<<10)
	var entries []adminsDirEntry
	class := uint32(windows.FileFullDirectoryRestartInfo)
	for {
		err := windows.GetFileInformationByHandleEx(h, class, &buf[0], uint32(len(buf)))
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return entries, nil
		}
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			if len(buf) >= 1<<20 {
				return nil, &os.PathError{Op: "readdir", Path: path, Err: err}
			}
			buf = make([]byte, len(buf)*2)
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "readdir", Path: path, Err: err}
		}
		class = windows.FileFullDirectoryInfo
		for offset := 0; ; {
			if offset+nameOffset > len(buf) {
				return nil, &os.PathError{Op: "readdir", Path: path, Err: errors.New("truncated directory entry")}
			}
			info := (*fileFullDirInfo)(unsafe.Pointer(&buf[offset]))
			if info.FileNameLength%2 != 0 || offset+nameOffset+int(info.FileNameLength) > len(buf) {
				return nil, &os.PathError{Op: "readdir", Path: path, Err: errors.New("invalid directory entry name length")}
			}
			if info.FileNameLength > 0 {
				u16 := unsafe.Slice(&info.FileName[0], int(info.FileNameLength)/2)
				name := string(utf16.Decode(u16))
				if name != "." && name != ".." {
					entries = append(entries, adminsDirEntry{name: name, attrs: info.FileAttributes})
				}
			}
			if info.NextEntryOffset == 0 {
				break
			}
			next := offset + int(info.NextEntryOffset)
			if next <= offset || next >= len(buf) {
				return nil, &os.PathError{Op: "readdir", Path: path, Err: errors.New("invalid directory entry offset")}
			}
			offset = next
		}
	}
}

func sanitizeAdminsDir(dirH windows.Handle, dirPath string, rel []string, me *windows.SID, svcOwners, trustedACEs []*windows.SID, depth int) error {
	if depth > maxAdminsWalkDepth {
		return &os.PathError{Op: "inspect", Path: dirPath, Err: errors.New("directory nesting exceeds limit")}
	}
	entries, err := listDirHandle(dirH, dirPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		childPath := joinWindows(dirPath, entry.name)
		childRel := append(rel, entry.name)
		if entry.attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			if entry.attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 || !strings.EqualFold(entry.name, adminSocketName) {
				return &os.PathError{Op: "open", Path: childPath, Err: errors.New("reparse point is not allowed")}
			}
		} else if entry.attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
			if err := sanitizeAdminsChildDir(dirH, entry.name, childPath, childRel, me, svcOwners, trustedACEs, depth+1); err != nil {
				return err
			}
			continue
		}
		if err := sanitizeAdminsChildFile(dirH, entry.name, childPath, childRel, me, svcOwners, trustedACEs); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeAdminsChildDir(parentH windows.Handle, leaf, childPath string, rel []string, me *windows.SID, svcOwners, trustedACEs []*windows.SID, depth int) error {
	h, canList, access, err := openAdminsDirHandle(parentH, leaf, childPath)
	if err != nil {
		return err
	}
	defer func() {
		if h != 0 {
			windows.CloseHandle(h)
		}
	}()
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: childPath, Err: err}
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: childPath, Err: err}
	}
	claimOwner, err := classifyAdminsOwner(sd, childPath, me, svcOwners)
	if err != nil {
		return err
	}
	clean, err := isCleanAdminsDACLFor(sd, trustedACEs, true, rel, owner, me)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: childPath, Err: err}
	}
	if !clean || claimOwner {
		sddl := admins
		if !clean {
			sddl, err = buildSanitizedAdminsSDDL(admins, sd, owner, true, rel, me, svcOwners)
			if err != nil {
				return &os.PathError{Op: "build ACL", Path: childPath, Err: err}
			}
		}
		if err := protectPinnedHandle(h, parentH, leaf, childPath, sddl, !clean, claimOwner, access, true, me, svcOwners); err != nil {
			return err
		}
	}
	if !canList {
		reopened, err := reopenAdminsDirForList(parentH, leaf, childPath, h, clean)
		if err != nil {
			return err
		}
		h = reopened
	}
	return sanitizeAdminsDir(h, childPath, rel, me, svcOwners, trustedACEs, depth)
}

func sanitizeAdminsChildFile(parentH windows.Handle, leaf, childPath string, rel []string, me *windows.SID, svcOwners, trustedACEs []*windows.SID) error {
	h, _, access, err := openAdminsFileHandle(parentH, leaf, childPath)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: childPath, Err: err}
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: childPath, Err: err}
	}
	claimOwner, err := classifyAdminsOwner(sd, childPath, me, svcOwners)
	if err != nil {
		return err
	}
	clean, err := isCleanAdminsDACLFor(sd, trustedACEs, false, rel, owner, me)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: childPath, Err: err}
	}
	if !clean || claimOwner {
		sddl := adminsFile
		if !clean {
			sddl, err = buildSanitizedAdminsSDDL(adminsFile, sd, owner, false, rel, me, svcOwners)
			if err != nil {
				return &os.PathError{Op: "build ACL", Path: childPath, Err: err}
			}
		}
		return protectPinnedHandle(h, parentH, leaf, childPath, sddl, !clean, claimOwner, access, false, me, svcOwners)
	}
	return nil
}

type pinnedProtectOps struct {
	apply      func(h windows.Handle, setDACL, setOwner bool) error
	fileID     func(h windows.Handle) (windows.ByHandleFileInformation, error)
	reopen     func() (windows.Handle, error)
	close      func(h windows.Handle)
	checkClaim func(h windows.Handle) (bool, error)
}

func protectPinnedWith(h windows.Handle, path string, setDACL, claimOwner bool, access uint32, ops pinnedProtectOps) error {
	if !setDACL && !claimOwner {
		return nil
	}
	if setDACL && access&windows.WRITE_DAC == 0 {
		return &os.PathError{Op: "close to others", Path: path, Err: windows.ERROR_ACCESS_DENIED}
	}
	if !claimOwner || access&windows.WRITE_OWNER != 0 {
		return ops.apply(h, setDACL, claimOwner)
	}
	// Fallback handle lacks WRITE_OWNER: tighten the DACL first so
	// Administrators gain full access, then reopen via the pinned parent
	// handle and verify the file ID before claiming ownership.
	if setDACL {
		if err := ops.apply(h, true, false); err != nil {
			return err
		}
	}
	before, err := ops.fileID(h)
	if err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	reopened, err := ops.reopen()
	if err != nil {
		return err
	}
	defer ops.close(reopened)
	after, err := ops.fileID(reopened)
	if err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if !sameFileID(before, after) {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("entry changed while claiming ownership")}
	}
	stillClaim, err := ops.checkClaim(reopened)
	if err != nil {
		return err
	}
	if !stillClaim {
		return nil
	}
	return ops.apply(reopened, false, true)
}

func protectPinnedHandle(h, parentH windows.Handle, leaf, path, rights string, setDACL, claimOwner bool, access uint32, isDir bool, me *windows.SID, svcOwners []*windows.SID) error {
	return protectPinnedWith(h, path, setDACL, claimOwner, access, pinnedProtectOps{
		apply: func(target windows.Handle, dacl, owner bool) error {
			return protectHandle(target, path, rights, dacl, owner)
		},
		fileID: func(target windows.Handle) (windows.ByHandleFileInformation, error) {
			var info windows.ByHandleFileInformation
			err := windows.GetFileInformationByHandle(target, &info)
			return info, err
		},
		reopen: func() (windows.Handle, error) {
			opts := uint32(0)
			if isDir {
				opts = windows.FILE_DIRECTORY_FILE
			}
			reopened, err := openChildAtHandle(parentH, leaf, path, windows.READ_CONTROL|windows.WRITE_OWNER, windows.FILE_OPEN, opts, nil)
			if err != nil {
				return 0, err
			}
			if isDir {
				err = checkDirHandle(reopened, path)
			} else {
				_, err = checkAdminsFileHandle(reopened, leaf, path)
			}
			if err != nil {
				windows.CloseHandle(reopened)
				return 0, err
			}
			return reopened, nil
		},
		close: func(target windows.Handle) {
			_ = windows.CloseHandle(target)
		},
		checkClaim: func(target windows.Handle) (bool, error) {
			sd, err := windows.GetSecurityInfo(target, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
			if err != nil {
				return false, &os.PathError{Op: "inspect owner", Path: path, Err: err}
			}
			return classifyAdminsOwner(sd, path, me, svcOwners)
		},
	})
}

func protectHandle(h windows.Handle, path, rights string, setDACL, setAdminOwner bool) error {
	var (
		secInfo windows.SECURITY_INFORMATION
		owner   *windows.SID
		acl     *windows.ACL
	)
	if setDACL {
		sd, err := windows.SecurityDescriptorFromString(rights)
		if err != nil {
			return err
		}
		acl, _, err = sd.DACL()
		if err != nil {
			return err
		}
		secInfo |= windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	if setAdminOwner {
		var err error
		owner, err = windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return err
		}
		secInfo |= windows.OWNER_SECURITY_INFORMATION
	}
	if secInfo == 0 {
		return nil
	}
	err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, secInfo, owner, nil, acl, nil)
	if err != nil {
		return &os.PathError{Op: "close to others", Path: path, Err: err}
	}
	return nil
}

func mkdir(path, rights string) error {
	sd, err := windows.SecurityDescriptorFromString(rights)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(p, &sa); err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil
}

// replace renames a file. Windows refuses that for the moment in which another program
// has one of the two open, and virus scanners look at every new file.
func replace(from, to string) error {
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.Rename(from, to)
		if wait > time.Second || !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		time.Sleep(wait)
	}
}
