package blob

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

var (
	diskFull   = []error{unix.ENOSPC, unix.EDQUOT}
	diskBroken = []error{unix.EIO, unix.EROFS, unix.ENODEV, unix.ENXIO, unix.ESTALE, unix.EDEVERR, unix.EPWROFF}
)

func space(dir string) (total, free int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}

// preallocate gives a file the room between two sizes, if the file system can do
// that.
func preallocate(f *os.File, from, to int64) (done bool, err error) {
	c, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	var failed error
	err = c.Control(func(fd uintptr) {
		// The new room comes after what the file has already.
		failed = unix.FcntlFstore(fd, unix.F_PREALLOCATE, &unix.Fstore_t{Flags: unix.F_ALLOCATEALL, Posmode: unix.F_PEOFPOSMODE, Length: to - from})
	})
	if err != nil {
		return false, err
	}
	switch failed {
	case nil:
		return true, nil
	case unix.ENOTSUP, unix.EOPNOTSUPP, unix.EINVAL, unix.EINTR:
		return false, nil
	}
	return false, &os.PathError{Op: "preallocate", Path: f.Name(), Err: failed}
}

// rotates says whether a directory is on an HDD.
func rotates(ctx context.Context, dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "info", "-plist", unix.ByteSliceToString(st.Mntfromname[:])).Output()
	if err != nil {
		return false, fmt.Errorf("diskutil info: %w", err)
	}
	return diskutilRotates(out)
}
