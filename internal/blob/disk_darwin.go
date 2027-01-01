package blob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

var (
	diskFull   = []error{unix.ENOSPC, unix.EDQUOT}
	diskBroken = []error{unix.EIO, unix.EROFS, unix.ENODEV, unix.ENXIO, unix.ESTALE, unix.EDEVERR, unix.EPWROFF}
)

// preallocate gives a file the room between two sizes, if the file system can do
// that.
func preallocate(f *os.File, from, to int64) (done bool, err error) {
	if to <= from {
		return true, nil
	}
	c, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	need := to - from
	var store unix.Fstore_t
	var st unix.Stat_t
	var failed, statErr error
	err = c.Control(func(fd uintptr) {
		// F_PEOFPOSMODE adds length after the file's physical EOF.
		store = unix.Fstore_t{Flags: unix.F_ALLOCATEALL, Posmode: unix.F_PEOFPOSMODE, Length: need}
		failed = unix.FcntlFstore(fd, unix.F_PREALLOCATE, &store)
		if failed == nil {
			statErr = unix.Fstat(int(fd), &st)
		}
	})
	if err != nil {
		return false, err
	}
	switch failed {
	case nil:
		if statErr != nil || to <= 0 {
			return false, nil
		}
		return store.Bytesalloc >= need && st.Blocks >= (to-1)/512+1, nil
	case unix.ENOTSUP, unix.EOPNOTSUPP, unix.EINVAL, unix.EINTR:
		return false, nil
	}
	return false, &os.PathError{Op: "preallocate", Path: f.Name(), Err: failed}
}

// syncDir flushes directory metadata updates for root to disk.
func syncDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil && (errors.Is(syncErr, unix.EINVAL) || errors.Is(syncErr, unix.ENOTSUP) || errors.Is(syncErr, unix.EOPNOTSUPP)) {
		syncErr = nil
	}
	return errors.Join(syncErr, closeErr)
}

// writeOut would write a part of a file after the other, but a sync of the whole file
// is all that there is here.
func writeOut(*os.File, int64) error { return nil }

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

// diskID returns a stable identity for the volume holding dir (or its nearest
// existing parent). Returns ok=false when the identity cannot be determined
// reliably; distinct APFS volumes are kept separate conservatively.
func diskID(dir string) (string, bool) {
	var st unix.Stat_t
	for {
		err := unix.Stat(dir, &st)
		if err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, unix.ENOENT) || parent == dir {
			return "", false
		}
		dir = parent
	}
	if st.Dev == 0 {
		return "", false
	}
	return fmt.Sprintf("dev:%d", st.Dev), true
}
