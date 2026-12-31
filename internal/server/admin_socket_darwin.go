package server

import (
	"errors"
	"path/filepath"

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

func adminRenameNoReplace(_ int, dir, oldName, newName string) error {
	return unix.RenamexNp(filepath.Join(dir, oldName), filepath.Join(dir, newName), unix.RENAME_EXCL)
}
