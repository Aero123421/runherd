//go:build windows

package store

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// syncPreparedFile flushes a staged database without applying a protected DACL,
// so files created inside a private data_dir continue inheriting service ACLs
// granted later by icacls.
func syncPreparedFile(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return &os.PathError{Op: "prepare", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return errors.Join(&os.PathError{Op: "prepare", Path: path, Err: err}, windows.CloseHandle(h))
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errors.Join(&os.PathError{Op: "prepare", Path: path, Err: errors.New("not a regular file")}, windows.CloseHandle(h))
	}
	return errors.Join(windows.FlushFileBuffers(h), windows.CloseHandle(h))
}
