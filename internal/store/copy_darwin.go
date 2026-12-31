//go:build darwin

package store

import (
	"os"

	"golang.org/x/sys/unix"
)

func publishNoReplace(from, to string) error {
	err := unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
	switch err {
	case nil:
		return nil
	case unix.EINVAL, unix.ENOSYS, unix.ENOTSUP, unix.EOPNOTSUPP:
		return linkNoReplace(from, to)
	default:
		return &os.PathError{Op: "copy", Path: to, Err: err}
	}
}
