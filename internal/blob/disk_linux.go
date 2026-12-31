package blob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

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

// From linux/btrfs.h: BTRFS_IOCTL_MAGIC (0x94), BTRFS_FSID_SIZE (16),
// struct btrfs_ioctl_fs_info_args (1024 bytes), and
// BTRFS_IOC_FS_INFO = _IOR(BTRFS_IOCTL_MAGIC, 31, struct btrfs_ioctl_fs_info_args)
// using the generic Linux ioctl encoding shared by amd64 and arm64.
const (
	btrfsFSIDSize  = 16
	btrfsIOCFSInfo = 0x8400941f
)

// btrfsIOCTLFSInfoArgs matches struct btrfs_ioctl_fs_info_args in linux/btrfs.h.
type btrfsIOCTLFSInfoArgs struct {
	maxID          uint64
	numDevices     uint64
	fsid           [btrfsFSIDSize]byte
	nodesize       uint32
	sectorsize     uint32
	cloneAlignment uint32
	csumType       uint16
	csumSize       uint16
	flags          uint64
	generation     uint64
	metadataUUID   [btrfsFSIDSize]byte
	reserved       [944]byte
}

type diskOps struct {
	stat    func(string, *unix.Stat_t) error
	statfs  func(string, *unix.Statfs_t) error
	open    func(string, uint32) (int, error)
	close   func(int) error
	fstat   func(int, *unix.Stat_t) error
	fstatfs func(int, *unix.Statfs_t) error
	btrfsID func(int) ([btrfsFSIDSize]byte, bool)
}

var realDiskOps = diskOps{
	stat:    unix.Stat,
	statfs:  unix.Statfs,
	open:    openForDiskID,
	close:   unix.Close,
	fstat:   unix.Fstat,
	fstatfs: unix.Fstatfs,
	btrfsID: btrfsFSID,
}

func isBtrfsIoctlMode(mode uint32) bool {
	kind := mode & unix.S_IFMT
	return kind == unix.S_IFDIR || kind == unix.S_IFREG
}

func openForDiskID(path string, mode uint32) (int, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		flags |= unix.O_DIRECTORY
	case unix.S_IFREG:
	default:
		return -1, unix.ENOTDIR
	}
	for {
		fd, err := unix.Open(path, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func btrfsFSID(fd int) ([btrfsFSIDSize]byte, bool) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return [btrfsFSIDSize]byte{}, false
	}
	var args btrfsIOCTLFSInfoArgs
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), btrfsIOCFSInfo, uintptr(unsafe.Pointer(&args)))
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 || args.fsid == [btrfsFSIDSize]byte{} {
			return [btrfsFSIDSize]byte{}, false
		}
		return args.fsid, true
	}
}

// diskID returns a stable identity for the file system holding dir (or its
// nearest existing parent). Returns ok=false when the identity cannot be
// determined reliably.
func diskID(dir string) (string, bool) {
	return resolveDiskID(dir, realDiskOps)
}

func resolveDiskID(dir string, ops diskOps) (string, bool) {
	var st unix.Stat_t
	for {
		err := ops.stat(dir, &st)
		if err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, unix.ENOENT) || parent == dir {
			return "", false
		}
		dir = parent
	}
	if unix.Major(st.Dev) != 0 {
		return diskIDFromStat(st, unix.Statfs_t{}, false, [btrfsFSIDSize]byte{}, false)
	}
	var fs unix.Statfs_t
	var fsid [btrfsFSIDSize]byte
	fsOK, fsidOK := false, false
	if fd, err := ops.open(dir, st.Mode); err == nil {
		defer ops.close(fd)
		if err := ops.fstat(fd, &st); err != nil {
			return "", false
		}
		if unix.Major(st.Dev) != 0 {
			return diskIDFromStat(st, unix.Statfs_t{}, false, [btrfsFSIDSize]byte{}, false)
		}
		fsOK = ops.fstatfs(fd, &fs) == nil
		if fsOK && fs.Type == unix.BTRFS_SUPER_MAGIC && isBtrfsIoctlMode(st.Mode) {
			fsid, fsidOK = ops.btrfsID(fd)
		}
	} else {
		fsOK = ops.statfs(dir, &fs) == nil
	}
	return diskIDFromStat(st, fs, fsOK, fsid, fsidOK)
}

func diskIDFromStat(st unix.Stat_t, fs unix.Statfs_t, fsOK bool, btrfsUUID [btrfsFSIDSize]byte, btrfsOK bool) (string, bool) {
	if unix.Major(st.Dev) == 0 {
		if !fsOK {
			return "", false
		}
		// Btrfs assigns each subvolume its own anonymous st_dev and mixes the
		// subvolume ID into statfs f_fsid, so only the filesystem UUID from
		// BTRFS_IOC_FS_INFO identifies the shared filesystem.
		if fs.Type == unix.BTRFS_SUPER_MAGIC && btrfsOK && btrfsUUID != [btrfsFSIDSize]byte{} {
			return fmt.Sprintf("btrfs:%x", btrfsUUID), true
		}
	}
	if st.Dev == 0 {
		return "", false
	}
	return fmt.Sprintf("dev:%d", st.Dev), true
}
