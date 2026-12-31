//go:build linux

package image

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

var renameat2NoReplace = func(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

func renameNoReplace(from, to string) (viaLink bool, err error) {
	err = renameat2NoReplace(from, to)
	switch err {
	case nil:
		return false, nil
	case unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP:
		return true, linkNoReplace(from, to)
	case unix.EEXIST:
		return false, &os.PathError{Op: "rename", Path: to, Err: fs.ErrExist}
	default:
		return false, &os.PathError{Op: "rename", Path: to, Err: err}
	}
}
