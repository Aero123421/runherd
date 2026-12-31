//go:build windows

package store

import (
	"errors"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func backupSecurityDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + me.User.Sid.String() + ")")
}

func createPrivateFile(path string) error {
	sd, err := backupSecurityDescriptor()
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, &sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return &os.PathError{Op: "copy", Path: path, Err: err}
	}
	return windows.CloseHandle(h)
}

func syncSnapshot(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.WRITE_DAC, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return &os.PathError{Op: "copy", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return errors.Join(&os.PathError{Op: "copy", Path: path, Err: err}, windows.CloseHandle(h))
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errors.Join(&os.PathError{Op: "copy", Path: path, Err: errors.New("not a regular file")}, windows.CloseHandle(h))
	}
	sd, err := backupSecurityDescriptor()
	if err != nil {
		return errors.Join(err, windows.CloseHandle(h))
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return errors.Join(err, windows.CloseHandle(h))
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return errors.Join(&os.PathError{Op: "copy", Path: path, Err: err}, windows.CloseHandle(h))
	}
	return errors.Join(windows.FlushFileBuffers(h), windows.CloseHandle(h))
}

func publishNoReplace(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	for wait := time.Millisecond; ; wait *= 2 {
		err := windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_WRITE_THROUGH)
		if err == nil {
			return nil
		}
		if wait > time.Second || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return &os.PathError{Op: "copy", Path: to, Err: err}
		}
		time.Sleep(wait)
	}
}

func syncDir(string) error { return nil }
