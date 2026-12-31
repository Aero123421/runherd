package server

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// sioAFUnixGetPeerPID is _WSAIOR(IOC_VENDOR, 256) from afunix.h.
	sioAFUnixGetPeerPID = 0x58000100
	// ioReparseTagAFUnix is IO_REPARSE_TAG_AF_UNIX from winnt.h.
	ioReparseTagAFUnix = 0x80000023
	// adminSocketAdminsSDDL grants full access only to SYSTEM and Administrators.
	adminSocketAdminsSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	// adminWindowsServiceName matches the Windows server service account name.
	adminWindowsServiceName = "runherd-server"
)

type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

type fileDispositionInfo struct {
	DeleteFile uint8
}

type adminWindowsPeerOps struct {
	getPeerPID      func(net.Conn) (uint32, error)
	openProcess     func(pid uint32) (windows.Handle, error)
	openToken       func(proc windows.Handle) (windows.Token, error)
	closeHandle     func(windows.Handle) error
	closeToken      func(windows.Token) error
	getTokenUser    func(windows.Token) (*windows.SID, error)
	hasEnabledAdmin func(windows.Token) (bool, error)
	accountName     func(*windows.SID) string
	verifyACL       func() error
}

func adminListenPlatform(ctx context.Context, dir, name string) (net.Listener, error) {
	dir = filepath.Clean(dir)
	path := filepath.Join(dir, name)

	tok := windows.GetCurrentProcessToken()
	me, err := tok.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("inspect current token: %w", err)
	}
	elevated, err := adminWindowsCanAssignOwner(tok)
	if err != nil {
		return nil, fmt.Errorf("inspect socket owner groups: %w", err)
	}
	serviceSIDs := adminWindowsServiceSIDs(adminWindowsServiceName)
	if err := adminWindowsCheckDir(dir, me.User.Sid, serviceSIDs); err != nil {
		return nil, err
	}
	if err := adminWindowsClearStaleSocket(ctx, path, me.User.Sid, serviceSIDs); err != nil {
		return nil, err
	}

	openOwners, err := adminWindowsAllowedSIDs(me.User.Sid, false, nil)
	if err != nil {
		return nil, err
	}
	strictOwners, err := adminWindowsSocketAllowedSIDs(me.User.Sid, elevated)
	if err != nil {
		return nil, err
	}

	// dir already has a verified protected DACL, so the newly bound AF_UNIX
	// socket inherits restricted permissions immediately at creation time.
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		_ = l.Close()
		return nil, fmt.Errorf("unexpected listener type %T for %s", l, path)
	}
	// Avoid net.UnixListener calling os.Remove unconditionally on Close(), which
	// could remove a replacement socket after failover or a swap error.
	ul.SetUnlinkOnClose(false)

	sockInfo, err := adminWindowsProtectSocket(path, me.User.Sid, openOwners, strictOwners, elevated)
	if err != nil {
		_ = l.Close()
		if adminWindowsHasFileID(sockInfo) {
			_ = adminWindowsDeleteIfSameSocket(path, sockInfo, openOwners)
		}
		return nil, err
	}
	return &adminListener{
		Listener: l,
		verify: func(c net.Conn) (string, error) {
			return adminVerifyPeer(c, path, sockInfo, me.User.Sid)
		},
		closeExtra: func() {
			_ = adminWindowsDeleteIfSameSocket(path, sockInfo, strictOwners)
		},
	}, nil
}

func adminWindowsCheckDir(dir string, me *windows.SID, serviceSIDs []*windows.SID) error {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return fmt.Errorf("open admin socket directory %s: %w", dir, err)
	}
	defer windows.CloseHandle(h)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("stat admin socket directory %s: %w", dir, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s is a reparse point; refusing to place admin socket there", dir)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return fmt.Errorf("%s is not a directory", dir)
	}

	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("inspect security descriptor of %s: %w", dir, err)
	}
	trustedOwners, err := adminWindowsAllowedSIDs(me, false, serviceSIDs)
	if err != nil {
		return err
	}
	allowed, err := adminWindowsAllowedSIDs(me, true, serviceSIDs)
	if err != nil {
		return err
	}
	return adminWindowsCheckProtectedDACL(sd, dir, allowed, trustedOwners)
}

func adminWindowsCheckProtectedDACL(sd *windows.SECURITY_DESCRIPTOR, path string, allowedSIDs, trustedOwners []*windows.SID) error {
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("inspect owner of %s: %w", path, err)
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if !adminWindowsHasSID(trustedOwners, owner) {
		return fmt.Errorf("%s belongs to untrusted account %s", path, adminWindowsAccountName(owner))
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	if control&windows.SE_DACL_PRESENT == 0 || control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("%s does not have a protected access control list", path)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount == 0 {
		return fmt.Errorf("%s has no valid access control list", path)
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("%s contains an unsupported access control entry", path)
		}
		sid, ok := adminWindowsAceSID(ace)
		if !ok || !adminWindowsHasSID(allowedSIDs, sid) {
			return fmt.Errorf("%s grants access to an untrusted account", path)
		}
	}
	return nil
}

func adminWindowsClearStaleSocket(ctx context.Context, path string, me *windows.SID, serviceSIDs []*windows.SID) error {
	trustedOwners, err := adminWindowsAllowedSIDs(me, false, serviceSIDs)
	if err != nil {
		return err
	}
	h, info, err := adminWindowsOpenSocket(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL, trustedOwners)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = windows.CloseHandle(h)

	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "unix", path)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("another server answers on %s", path)
	}
	if os.IsTimeout(err) || errors.Is(err, windows.WSAEWOULDBLOCK) {
		return fmt.Errorf("another server answers on %s", path)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if !errors.Is(err, windows.WSAECONNREFUSED) {
		return fmt.Errorf("cannot verify existing socket %s: %w", path, err)
	}

	return adminWindowsDeleteIfSameSocket(path, info, trustedOwners)
}

func adminWindowsDeleteIfSameSocket(path string, want windows.ByHandleFileInformation, trustedOwners []*windows.SID) error {
	if !adminWindowsHasFileID(want) {
		return fmt.Errorf("missing file identity for %s; refusing to remove it", path)
	}
	h, info, err := adminWindowsOpenSocket(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.DELETE, trustedOwners)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if !adminWindowsSameFileID(info, want) {
		return fmt.Errorf("%s changed while checking socket identity; refusing to remove it", path)
	}
	disp := fileDispositionInfo{DeleteFile: 1}
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&disp)), uint32(unsafe.Sizeof(disp)))
}

func adminSocketSDDLFor(me *windows.SID, elevated bool) string {
	if me.IsWellKnown(windows.WinLocalSystemSid) || me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return adminSocketAdminsSDDL
	}
	if elevated {
		return "O:BA" + adminSocketAdminsSDDL
	}
	return adminSocketAdminsSDDL + "(A;;FA;;;" + me.String() + ")"
}

func adminWindowsSocketAllowedSIDs(me *windows.SID, elevated bool) ([]*windows.SID, error) {
	if elevated {
		return adminWindowsAllowedSIDs(nil, false, nil)
	}
	return adminWindowsAllowedSIDs(me, false, nil)
}

func adminWindowsProtectSocket(path string, me *windows.SID, openOwners, strictOwners []*windows.SID, elevated bool) (windows.ByHandleFileInformation, error) {
	var zero windows.ByHandleFileInformation
	setAdminOwner := elevated &&
		!me.IsWellKnown(windows.WinLocalSystemSid) &&
		!me.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	access := uint32(windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.WRITE_DAC)
	if setAdminOwner {
		access |= windows.WRITE_OWNER
	}
	h, info, err := adminWindowsOpenSocket(path, access, openOwners)
	if err != nil {
		return zero, err
	}
	defer windows.CloseHandle(h)

	sd, err := windows.SecurityDescriptorFromString(adminSocketSDDLFor(me, elevated))
	if err != nil {
		return info, err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return info, err
	}
	var owner *windows.SID
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if setAdminOwner {
		owner, err = windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return info, err
		}
		secInfo |= windows.OWNER_SECURITY_INFORMATION
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, secInfo, owner, nil, acl, nil); err != nil {
		return info, err
	}
	verifiedSD, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return info, fmt.Errorf("verify security descriptor of %s: %w", path, err)
	}
	if err := adminWindowsCheckProtectedDACL(verifiedSD, path, strictOwners, strictOwners); err != nil {
		return info, err
	}
	return info, nil
}

func adminWindowsVerifySocketACL(path string, want windows.ByHandleFileInformation, me *windows.SID) error {
	if !adminWindowsHasFileID(want) {
		return fmt.Errorf("missing pinned identity for %s", path)
	}
	elevated, err := adminWindowsCanAssignOwner(windows.GetCurrentProcessToken())
	if err != nil {
		return fmt.Errorf("inspect socket owner groups: %w", err)
	}
	ownOwners, err := adminWindowsSocketAllowedSIDs(me, elevated)
	if err != nil {
		return err
	}
	h, info, err := adminWindowsOpenSocket(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL, ownOwners)
	if err != nil {
		return fmt.Errorf("re-open admin socket %s: %w", path, err)
	}
	defer windows.CloseHandle(h)
	if !adminWindowsSameFileID(info, want) {
		return fmt.Errorf("admin socket %s identity changed", path)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("inspect security descriptor of %s: %w", path, err)
	}
	return adminWindowsCheckProtectedDACL(sd, path, ownOwners, ownOwners)
}

func adminWindowsOpenSocket(path string, access uint32, trustedOwners []*windows.SID) (windows.Handle, windows.ByHandleFileInformation, error) {
	var zero windows.ByHandleFileInformation
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, zero, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	h, err := windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return 0, zero, err
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = windows.CloseHandle(h)
		}
	}()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, zero, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return 0, zero, fmt.Errorf("%s is a directory, not a socket", path)
	}
	var tag fileAttributeTagInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tag)), uint32(unsafe.Sizeof(tag))); err != nil {
		return 0, zero, err
	}
	if tag.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 || tag.ReparseTag != ioReparseTagAFUnix {
		return 0, zero, fmt.Errorf("%s is not an AF_UNIX socket", path)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return 0, zero, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return 0, zero, err
	}
	if owner == nil || !owner.IsValid() || !adminWindowsHasSID(trustedOwners, owner) {
		return 0, zero, fmt.Errorf("%s belongs to untrusted account %s", path, adminWindowsAccountName(owner))
	}
	closeOnErr = false
	return h, info, nil
}

func adminVerifyPeer(c net.Conn, path string, sockInfo windows.ByHandleFileInformation, me *windows.SID) (string, error) {
	return adminVerifyPeerWindowsWith(c, me, adminWindowsPeerOps{
		getPeerPID: adminWindowsPeerPID,
		openProcess: func(pid uint32) (windows.Handle, error) {
			return windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		},
		openToken: func(proc windows.Handle) (windows.Token, error) {
			var tok windows.Token
			err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok)
			return tok, err
		},
		closeHandle: windows.CloseHandle,
		closeToken:  func(tok windows.Token) error { return tok.Close() },
		getTokenUser: func(tok windows.Token) (*windows.SID, error) {
			u, err := tok.GetTokenUser()
			if err != nil {
				return nil, err
			}
			return u.User.Sid, nil
		},
		hasEnabledAdmin: adminWindowsHasEnabledAdmin,
		accountName:     adminWindowsAccountName,
		verifyACL: func() error {
			return adminWindowsVerifySocketACL(path, sockInfo, me)
		},
	})
}

func adminVerifyPeerWindowsWith(c net.Conn, me *windows.SID, ops adminWindowsPeerOps) (string, error) {
	if ops.getPeerPID == nil || ops.openProcess == nil || ops.openToken == nil ||
		ops.getTokenUser == nil || ops.hasEnabledAdmin == nil {
		return "", errors.New("local peer verifier is incomplete")
	}
	pid, err := ops.getPeerPID(c)
	if err != nil {
		return "", err
	}
	if pid == 0 {
		return "", errors.New("local peer pid was unavailable")
	}

	aclFallback := func(cause error) (string, error) {
		// Only permitted when OpenProcess/OpenProcessToken specifically fails
		// with ERROR_ACCESS_DENIED (for example NT SERVICE\runherd-server
		// receiving an elevated Administrator or SYSTEM connection), and only
		// after re-verifying the pinned admin.sock handle still has a
		// protected DACL granting access strictly to [SY, BA, me].
		if ops.verifyACL == nil {
			return "", cause
		}
		if err := ops.verifyACL(); err != nil {
			return "", fmt.Errorf("%w (socket ACL re-verification failed: %v)", cause, err)
		}
		return fmt.Sprintf("acl-verified:pid=%d", pid), nil
	}

	hProc, err := ops.openProcess(pid)
	if err != nil {
		wrapped := fmt.Errorf("open local peer process %d: %w", pid, err)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return aclFallback(wrapped)
		}
		return "", wrapped
	}
	if ops.closeHandle != nil {
		defer ops.closeHandle(hProc)
	}

	tok, err := ops.openToken(hProc)
	if err != nil {
		wrapped := fmt.Errorf("open local peer token: %w", err)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return aclFallback(wrapped)
		}
		return "", wrapped
	}
	if ops.closeToken != nil {
		defer ops.closeToken(tok)
	}

	peerSID, err := ops.getTokenUser(tok)
	if err != nil {
		return "", fmt.Errorf("inspect local peer user: %w", err)
	}
	if peerSID == nil || !peerSID.IsValid() {
		return "", errors.New("local peer user sid was invalid")
	}
	nameFn := ops.accountName
	if nameFn == nil {
		nameFn = adminWindowsAccountName
	}
	if !adminWindowsTrustedOwner(peerSID, me) {
		elevatedAdmin, err := ops.hasEnabledAdmin(tok)
		if err != nil {
			return "", fmt.Errorf("inspect local peer groups: %w", err)
		}
		if !elevatedAdmin {
			return "", fmt.Errorf("reject local peer %s", nameFn(peerSID))
		}
	}
	return nameFn(peerSID), nil
}

func adminWindowsPeerPID(c net.Conn) (uint32, error) {
	u, ok := c.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("unexpected connection type %T", c)
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("inspect local peer socket: %w", err)
	}
	var (
		pid     uint32
		ret     uint32
		ioctlEr error
	)
	if err := raw.Control(func(fd uintptr) {
		ioctlEr = windows.WSAIoctl(
			windows.Handle(fd),
			sioAFUnixGetPeerPID,
			nil, 0,
			(*byte)(unsafe.Pointer(&pid)), uint32(unsafe.Sizeof(pid)),
			&ret, nil, 0,
		)
	}); err != nil {
		return 0, fmt.Errorf("query local peer pid: %w", err)
	}
	return adminWindowsPeerPIDResult(pid, ret, ioctlEr)
}

func adminWindowsPeerPIDResult(pid, ret uint32, ioctlEr error) (uint32, error) {
	if ioctlEr != nil {
		return 0, fmt.Errorf("query local peer pid: %w", ioctlEr)
	}
	// Windows Server 2025 can fill the zero-initialized DWORD and report
	// success with zero bytes returned. Require a nonzero PID either way.
	if pid == 0 || (ret != 0 && ret != uint32(unsafe.Sizeof(pid))) {
		return 0, fmt.Errorf("local peer pid was unavailable (returned %d bytes, nonzero PID %t)", ret, pid != 0)
	}
	return pid, nil
}

// A virtual service account cannot assign a socket to Administrators just
// because its token is elevated. The group must also be enabled.
func adminWindowsCanAssignOwner(tok windows.Token) (bool, error) {
	if !tok.IsElevated() {
		return false, nil
	}
	return adminWindowsHasEnabledAdmin(tok)
}

func adminWindowsHasEnabledAdmin(tok windows.Token) (bool, error) {
	groups, err := tok.GetTokenGroups()
	if err != nil {
		return false, err
	}
	for _, g := range groups.AllGroups() {
		if g.Sid != nil && g.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) && g.Attributes&windows.SE_GROUP_ENABLED != 0 {
			return true, nil
		}
	}
	return false, nil
}

func adminWindowsHasFileID(info windows.ByHandleFileInformation) bool {
	return info.VolumeSerialNumber != 0 || info.FileIndexHigh != 0 || info.FileIndexLow != 0
}

func adminWindowsSameFileID(a, b windows.ByHandleFileInformation) bool {
	return adminWindowsHasFileID(a) &&
		a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

func adminWindowsTrustedOwner(owner, me *windows.SID) bool {
	if owner == nil || !owner.IsValid() {
		return false
	}
	return owner.IsWellKnown(windows.WinLocalSystemSid) ||
		owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		(me != nil && owner.Equals(me))
}

func adminWindowsAllowedSIDs(me *windows.SID, includeCreatorOwner bool, extra []*windows.SID) ([]*windows.SID, error) {
	sy, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	allowed := []*windows.SID{sy, ba}
	if includeCreatorOwner {
		ow, err := windows.CreateWellKnownSid(windows.WinCreatorOwnerRightsSid)
		if err != nil {
			return nil, err
		}
		allowed = append(allowed, ow)
	}
	allowed = adminWindowsAppendUniqueSID(allowed, me)
	for _, s := range extra {
		allowed = adminWindowsAppendUniqueSID(allowed, s)
	}
	return allowed, nil
}

func adminWindowsAppendUniqueSID(list []*windows.SID, sid *windows.SID) []*windows.SID {
	if sid == nil || !sid.IsValid() || adminWindowsHasSID(list, sid) {
		return list
	}
	return append(list, sid)
}

func adminWindowsHasSID(list []*windows.SID, target *windows.SID) bool {
	for _, s := range list {
		if s != nil && s.Equals(target) {
			return true
		}
	}
	return false
}

func adminWindowsIsBroadSID(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinWorldSid) ||
		sid.IsWellKnown(windows.WinAuthenticatedUserSid) ||
		sid.IsWellKnown(windows.WinBuiltinUsersSid) ||
		sid.IsWellKnown(windows.WinAnonymousSid)
}

func adminWindowsServiceSIDs(service string) []*windows.SID {
	if service == "" {
		return nil
	}
	var out []*windows.SID
	if sid, _, _, err := windows.LookupSID("", `NT SERVICE\`+service); err == nil && sid != nil && sid.IsValid() && !adminWindowsIsBroadSID(sid) {
		out = adminWindowsAppendUniqueSID(out, sid)
	}
	if sid := adminWindowsVirtualServiceSID(service); sid != nil && !adminWindowsIsBroadSID(sid) {
		out = adminWindowsAppendUniqueSID(out, sid)
	}
	if sid := adminWindowsConfiguredServiceSID(service); sid != nil && !adminWindowsIsBroadSID(sid) {
		out = adminWindowsAppendUniqueSID(out, sid)
	}
	return out
}

// adminWindowsVirtualServiceSID derives the deterministic Windows virtual
// service account SID (S-1-5-80-<5 little-endian uint32s of SHA-1(UTF-16LE(UPPER(name)))>).
func adminWindowsVirtualServiceSID(service string) *windows.SID {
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

// adminWindowsConfiguredServiceSID returns the SID of the account configured to
// run service in the local Service Control Manager, if the service exists and
// resolves.
func adminWindowsConfiguredServiceSID(service string) *windows.SID {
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

func adminWindowsAceSID(ace *windows.ACCESS_ALLOWED_ACE) (*windows.SID, bool) {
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

func adminWindowsAccountName(sid *windows.SID) string {
	if sid == nil || !sid.IsValid() {
		return "unknown"
	}
	if name, domain, _, err := sid.LookupAccount(""); err == nil {
		if domain != "" {
			return domain + `\` + name
		}
		return name
	}
	return sid.String()
}
