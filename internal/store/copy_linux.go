//go:build linux

package store

import (
	"os"

	"golang.org/x/sys/unix"
)

func publishNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	switch err {
	case nil:
		return nil
	case unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP:
		return linkNoReplace(from, to)
	default:
		return &os.PathError{Op: "copy", Path: to, Err: err}
	}
}
