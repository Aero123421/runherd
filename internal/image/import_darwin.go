//go:build darwin

package image

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func renameNoReplace(from, to string) (viaLink bool, err error) {
	err = unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
	switch err {
	case nil:
		return false, nil
	case unix.EINVAL, unix.ENOSYS, unix.ENOTSUP, unix.EOPNOTSUPP:
		return true, linkNoReplace(from, to)
	case unix.EEXIST:
		return false, &os.PathError{Op: "rename", Path: to, Err: fs.ErrExist}
	default:
		return false, &os.PathError{Op: "rename", Path: to, Err: err}
	}
}
