package server

import (
	"errors"

	"golang.org/x/sys/unix"
)

// adminPeerID returns the user ID of the process that opened a connection.
func adminPeerID(fd int) (uint32, error) {
	c, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, err
	}
	if c.Version != 0 {
		return 0, errors.New("unexpected peer credential version")
	}
	return c.Uid, nil
}

func adminRenameNoReplace(dirfd int, oldName, newName string) error {
	err := unix.RenameatxNp(dirfd, oldName, dirfd, newName, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		// Older filesystems may not support RENAME_EXCL.
		var st unix.Stat_t
		if statErr := unix.Fstatat(dirfd, newName, &st, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(statErr, unix.ENOENT) {
			if statErr != nil {
				return statErr
			}
			return unix.EEXIST
		}
		return unix.Renameat(dirfd, oldName, dirfd, newName)
	}
	return err
}
