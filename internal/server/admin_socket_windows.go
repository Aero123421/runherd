package server

import (
	"net"

	"golang.org/x/sys/windows"
)

// adminPrivate closes a directory to everybody but the server's own user, SYSTEM
// and administrators. Files in it, the socket among them, inherit that. Without
// this, everybody could read a directory below ProgramData.
func adminPrivate(dir string) error {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + me.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

// adminPeer has no answer here: Windows does not say who opened a socket.
func adminPeer(net.Conn) string { return "unknown" }
