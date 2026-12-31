package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

// startSSH starts OpenSSH, which makes its host keys when it has none.
func startSSH(context.Context) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService("sshd")
	if err != nil {
		return fmt.Errorf("the image has no OpenSSH server: %w", err)
	}
	defer s.Close()
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	return nil
}

// authorizeAdministrators puts the key where OpenSSH looks for those of all
// administrators, instead of in their home directories. It ignores the file if
// anybody else could change it.
func authorizeAdministrators(key string) error {
	dir := filepath.Join(os.Getenv("ProgramData"), "ssh")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := rejectReparseDir(dir); err != nil {
		return err
	}
	file := filepath.Join(dir, "administrators_authorized_keys")
	if err := rejectReparseFileIfExists(file); err != nil {
		return err
	}
	if err := replaceFile(file, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	// Owned by the administrators, not inherited, full access for them and the system.
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(file, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil)
}
