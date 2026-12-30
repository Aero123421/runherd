package blob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	diskFull = []error{unix.ENOSPC, unix.EDQUOT}
	// EUCLEAN is a damaged file system.
	diskBroken = []error{unix.EIO, unix.EROFS, unix.ENODEV, unix.ENXIO, unix.EUCLEAN, unix.ESTALE, unix.ESHUTDOWN, unix.EREMOTEIO, unix.ENOMEDIUM}
)

// preallocate gives a file the room between two sizes, if the file system can do
// that.
func preallocate(f *os.File, from, to int64) (done bool, err error) {
	c, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	var failed error
	if err := c.Control(func(fd uintptr) { failed = unix.Fallocate(int(fd), 0, from, to-from) }); err != nil {
		return false, err
	}
	switch failed {
	case nil:
		return true, nil
	case unix.EOPNOTSUPP, unix.ENOSYS, unix.EINTR:
		return false, nil
	}
	return false, &os.PathError{Op: "fallocate", Path: f.Name(), Err: failed}
}

// writeOut brings the content of a file to the disk in small steps. A sync does that
// all at once, and whoever else needs the disk waits until it is over, which for a
// large blob is a good part of a second. A server on the same machine is one of them:
// it is just about to write down that the blob is there.
func writeOut(f *os.File, size int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	const step, wait = 8 << 20, unix.SYNC_FILE_RANGE_WAIT_BEFORE | unix.SYNC_FILE_RANGE_WRITE | unix.SYNC_FILE_RANGE_WAIT_AFTER
	var failed error
	for off := int64(0); off < size && failed == nil; off += step {
		if err := c.Control(func(fd uintptr) { failed = unix.SyncFileRange(int(fd), off, step, wait) }); err != nil {
			return err
		}
	}
	switch failed {
	case nil, unix.EOPNOTSUPP, unix.ENOSYS, unix.EINTR: // the sync that follows does it
		return nil
	}
	return &os.PathError{Op: "sync_file_range", Path: f.Name(), Err: failed}
}

// rotates says whether a directory is on an HDD.
func rotates(_ context.Context, dir string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return false, err
	}
	dev := st.Dev
	if unix.Major(dev) == 0 { // btrfs looks after its disks by itself
		source, err := mountedFrom(dir)
		if err != nil {
			return false, err
		}
		if err := unix.Stat(source, &st); err != nil {
			return false, err
		}
		dev = st.Rdev
	}
	return deviceRotates("/sys", unix.Major(dev), unix.Minor(dev))
}

func mountedFrom(dir string) (device string, err error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, dir, 0, unix.STATX_MNT_ID, &st); err != nil {
		return "", err
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(mounts)) {
		// The part after the dash has the file system's type, source and options.
		mount, fs, _ := strings.Cut(line, " - ")
		id, _, _ := strings.Cut(mount, " ")
		if f := strings.Fields(fs); id == strconv.FormatUint(st.Mnt_id, 10) && len(f) > 1 && strings.HasPrefix(f[1], "/dev/") {
			return f[1], nil
		}
	}
	return "", errors.New("its file system is not on a disk of its own")
}

// deviceRotates follows a partition, a RAID or a logical volume to its disks. One
// HDD among them makes all of it slow.
func deviceRotates(sys string, major, minor uint32) (bool, error) {
	device, err := filepath.EvalSymlinks(filepath.Join(sys, "dev/block", fmt.Sprintf("%d:%d", major, minor)))
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(filepath.Join(device, "partition")); err == nil {
		device = filepath.Dir(device)
	}
	members, err := os.ReadDir(filepath.Join(device, "slaves"))
	if err == nil && len(members) > 0 {
		var unknown error
		for _, m := range members {
			var major, minor uint32
			dev, err := os.ReadFile(filepath.Join(device, "slaves", m.Name(), "dev"))
			if err == nil {
				_, err = fmt.Sscanf(string(dev), "%d:%d", &major, &minor)
			}
			slow := false
			if err == nil {
				slow, err = deviceRotates(sys, major, minor)
			}
			if slow {
				return true, nil
			}
			unknown = errors.Join(unknown, err)
		}
		return false, unknown
	}
	// Linux says that every virtio disk rotates because it cannot know.
	if driver, _ := os.Readlink(filepath.Join(device, "device/driver")); filepath.Base(driver) == "virtio_blk" {
		return false, errors.New("it is a virtual disk")
	}
	flag, err := os.ReadFile(filepath.Join(device, "queue/rotational"))
	return strings.TrimSpace(string(flag)) == "1", err
}
