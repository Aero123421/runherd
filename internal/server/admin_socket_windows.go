package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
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
)

type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

type fileDispositionInfo struct {
	DeleteFile uint8
}

func adminListenPlatform(ctx context.Context, dir, name string) (net.Listener, error) {
	dir = filepath.Clean(dir)
	path := filepath.Join(dir, name)

	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("inspect current token: %w", err)
	}
	if err := adminWindowsCheckDir(dir, me.User.Sid); err != nil {
		return nil, err
	}
	if err := adminWindowsClearStaleSocket(ctx, path, me.User.Sid); err != nil {
		return nil, err
	}

	// dir already has a verified protected DACL, so the newly bound AF_UNIX
	// socket inherits restricted permissions immediately at creation time.
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := adminWindowsProtectSocket(path, me.User.Sid); err != nil {
		_ = l.Close()
		return nil, err
	}
	return &adminListener{
		Listener: l,
		verify:   adminVerifyPeer,
	}, nil
}

func adminWindowsCheckDir(dir string, me *windows.SID) error {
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
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("inspect owner of %s: %w", dir, err)
	}
	if !adminWindowsTrustedOwner(owner, me) {
		return fmt.Errorf("%s belongs to untrusted account %s", dir, adminWindowsAccountName(owner))
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	if control&windows.SE_DACL_PRESENT == 0 || control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("%s does not have a protected access control list", dir)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount == 0 {
		return fmt.Errorf("%s has no valid access control list", dir)
	}
	allowed, err := adminWindowsAllowedSIDs(me, true)
	if err != nil {
		return err
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("%s contains an unsupported access control entry", dir)
		}
		sid, ok := adminWindowsAceSID(ace)
		if !ok || !adminWindowsHasSID(allowed, sid) {
			return fmt.Errorf("%s grants access to an untrusted account", dir)
		}
	}
	return nil
}

func adminWindowsClearStaleSocket(ctx context.Context, path string, me *windows.SID) error {
	h, info, err := adminWindowsOpenSocket(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL, me)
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
	if os.IsTimeout(err) || errors.Is(err, syscall.EAGAIN) {
		return fmt.Errorf("another server answers on %s", path)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if !errors.Is(err, windows.WSAECONNREFUSED) {
		return fmt.Errorf("cannot verify existing socket %s: %w", path, err)
	}

	h2, info2, err := adminWindowsOpenSocket(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.DELETE, me)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h2)
	if info2.VolumeSerialNumber != info.VolumeSerialNumber || info2.FileIndexHigh != info.FileIndexHigh || info2.FileIndexLow != info.FileIndexLow {
		return fmt.Errorf("%s changed while checking stale socket; refusing to remove it", path)
	}
	disp := fileDispositionInfo{DeleteFile: 1}
	return windows.SetFileInformationByHandle(h2, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&disp)), uint32(unsafe.Sizeof(disp)))
}

func adminWindowsProtectSocket(path string, me *windows.SID) error {
	h, _, err := adminWindowsOpenSocket(path, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.WRITE_DAC, me)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)

	sddl := adminSocketAdminsSDDL
	if !me.IsWellKnown(windows.WinLocalSystemSid) && !me.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		sddl += "(A;;FA;;;" + me.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

func adminWindowsOpenSocket(path string, access uint32, me *windows.SID) (windows.Handle, windows.ByHandleFileInformation, error) {
	var zero windows.ByHandleFileInformation
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, zero, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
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
	if !adminWindowsTrustedOwner(owner, me) {
		return 0, zero, fmt.Errorf("%s belongs to untrusted account %s", path, adminWindowsAccountName(owner))
	}
	closeOnErr = false
	return h, info, nil
}

func adminVerifyPeer(c net.Conn) (string, error) {
	u, ok := c.(*net.UnixConn)
	if !ok {
		return "", fmt.Errorf("unexpected connection type %T", c)
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return "", fmt.Errorf("inspect local peer socket: %w", err)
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
		return "", fmt.Errorf("query local peer pid: %w", err)
	}
	if ioctlEr != nil {
		return "", fmt.Errorf("query local peer pid: %w", ioctlEr)
	}
	if ret != uint32(unsafe.Sizeof(pid)) || pid == 0 {
		return "", errors.New("local peer pid was unavailable")
	}

	hProc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", fmt.Errorf("open local peer process %d: %w", pid, err)
	}
	defer windows.CloseHandle(hProc)

	var tok windows.Token
	if err := windows.OpenProcessToken(hProc, windows.TOKEN_QUERY, &tok); err != nil {
		return "", fmt.Errorf("open local peer token: %w", err)
	}
	defer tok.Close()

	peerUser, err := tok.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("inspect local peer user: %w", err)
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("inspect current token: %w", err)
	}
	if !adminWindowsTrustedOwner(peerUser.User.Sid, me.User.Sid) {
		elevatedAdmin, err := adminWindowsHasEnabledAdmin(tok)
		if err != nil {
			return "", fmt.Errorf("inspect local peer groups: %w", err)
		}
		if !elevatedAdmin {
			return "", fmt.Errorf("reject local peer %s", adminWindowsAccountName(peerUser.User.Sid))
		}
	}
	return adminWindowsAccountName(peerUser.User.Sid), nil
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

func adminWindowsTrustedOwner(owner, me *windows.SID) bool {
	if owner == nil || !owner.IsValid() {
		return false
	}
	return owner.IsWellKnown(windows.WinLocalSystemSid) ||
		owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		(me != nil && owner.Equals(me))
}

func adminWindowsAllowedSIDs(me *windows.SID, includeCreatorOwner bool) ([]*windows.SID, error) {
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
	if me != nil && me.IsValid() && !adminWindowsHasSID(allowed, me) {
		allowed = append(allowed, me)
	}
	return allowed, nil
}

func adminWindowsHasSID(list []*windows.SID, target *windows.SID) bool {
	for _, s := range list {
		if s != nil && s.Equals(target) {
			return true
		}
	}
	return false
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
	if name, domain, _, err := sid.LookupAccount(""); err == nil {
		if domain != "" {
			return domain + `\` + name
		}
		return name
	}
	return sid.String()
}
