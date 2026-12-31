package private

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	h, err := openDirForOwn(target, elevated)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		if err := mkdir(target, rights); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		h, err = openDirForOwn(target, elevated)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return ownHandleFor(h, target, me.User.Sid, allowed, rights, elevated)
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
	return seg == ".." || strings.TrimRight(seg, " ") == ".."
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
		if filepath.VolumeName(full) == "" && !strings.HasPrefix(full, `\`) && !strings.HasPrefix(full, `/`) {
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
			if seg != "" {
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

func openDirForOwn(path string, elevated bool) (windows.Handle, error) {
	if elevated {
		h, err := openDirHandle(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return h, err
		}
	}
	return openDirHandle(path, windows.READ_CONTROL|windows.WRITE_DAC)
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

func ownHandleFor(h windows.Handle, path string, me *windows.SID, allowed []*windows.SID, rights string, elevated bool) error {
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
	ok, err := daclMatches(sd, allowed)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if ok && !needOwner {
		return nil
	}
	return protectHandle(h, path, rights, !ok, needOwner)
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

func daclMatches(sd *windows.SECURITY_DESCRIPTOR, allowed []*windows.SID) (bool, error) {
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
	if dacl == nil || int(dacl.AceCount) != len(allowed) {
		return false, nil
	}
	const wantFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	seen := make([]bool, len(allowed))
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != wantFlags || ace.Mask != fileAllAccess {
			return false, nil
		}
		sid, ok := aceSID(ace)
		if !ok {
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
	if err := checkParentsNoReparse(path); err != nil {
		return err
	}
	if err := mkdir(path, "O:BA"+admins); !errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, err := claim(path); err != nil {
		return err
	}
	if err := protect(path, admins); err != nil {
		return err
	}
	return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		closed, err := claim(p)
		if err == nil && closed && d.IsDir() && p != path {
			return filepath.SkipDir // others could not put anything into it
		}
		return err
	})
}

// claim gives a file or directory of the current user to administrators, so that a
// program without their rights cannot change it any more. closed says that it inherits
// nothing. It fails if it belongs to somebody else.
func claim(path string) (closed bool, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	// If it is a link, it matters whose link it is.
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_OWNER, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	of, _, err := sd.Owner()
	if err != nil {
		return false, err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, err
	}
	switch {
	case of.IsWellKnown(windows.WinLocalSystemSid), of.IsWellKnown(windows.WinBuiltinAdministratorsSid):
	case of.Equals(me.User.Sid):
		sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return false, err
		}
		if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, sid, nil, nil, nil); err != nil {
			return false, &os.PathError{Op: "take over", Path: path, Err: err}
		}
	default:
		who := of.String()
		if name, domain, _, err := of.LookupAccount(""); err == nil {
			who = domain + `\` + name
		}
		return false, fmt.Errorf("%s belongs to %s, who may have put anything there, and services with all rights would follow it: look at it; "+
			"then delete it, or run `icacls \"%s\" /setowner *S-1-5-32-544 /T` to keep it, and try again", path, who, path)
	}
	return protected(sd)
}

func protected(sd *windows.SECURITY_DESCRIPTOR) (bool, error) {
	control, _, err := sd.Control()
	return control&windows.SE_DACL_PROTECTED != 0, err
}

// protect replaces the rights to a directory, and what is below it inherits them.
func protect(path, rights string) error {
	sd, err := windows.SecurityDescriptorFromString(rights)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if err != nil {
		return &os.PathError{Op: "close to others", Path: path, Err: err}
	}
	return nil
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
