package server

import (
	"errors"

	"golang.org/x/sys/unix"
)

// adminPeerID returns the user ID of the process that opened a connection.
func adminPeerID(fd int) (uint32, error) {
	c, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return c.Uid, nil
}

func adminRenameNoReplace(dirfd int, oldName, newName string) error {
	err := unix.Renameat2(dirfd, oldName, dirfd, newName, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		// Older kernels/filesystems may not support RENAME_NOREPLACE.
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
