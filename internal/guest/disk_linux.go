package guest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Less than this at the end of a disk is not worth a change. Partitions rarely
// end exactly where the disk does.
const minGrowth = 64 << 20

// growDisk extends the last partition of the system's disk, and the ext4 file
// system in it, when the host made the disk larger than the image was.
//
// The partition only grows in the kernel. The table on the disk stays as it is,
// because this system never boots again.
func growDisk() error {
	ms, err := readMounts("self")
	if err != nil {
		return err
	}
	root, ok := ms.at("/")
	if !ok {
		return errors.New("find the disk of the system")
	}
	disk, err := filepath.EvalSymlinks("/sys/dev/block/" + root.dev)
	if err != nil {
		return nil // not on a disk of its own
	}
	if _, err := os.Stat(filepath.Join(disk, "partition")); err == nil {
		disk = filepath.Dir(disk)
	}
	size, err := readNumber(disk, "size")
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(disk, "*", "partition"))
	if err != nil {
		return err
	}
	last, device := unix.BlkpgPartition{Length: size}, disk // if there are no partitions
	for i, file := range files {
		dir := filepath.Dir(file)
		number, err1 := readNumber(dir, "partition")
		start, err2 := readNumber(dir, "start")
		length, err3 := readNumber(dir, "size")
		if err := errors.Join(err1, err2, err3); err != nil {
			return err
		}
		if i == 0 || start > last.Start {
			last, device = unix.BlkpgPartition{Start: start, Length: length, Pno: int32(number)}, dir
		}
	}
	// The kernel counts in units of 512 bytes here, whatever the disk itself does.
	size, last.Start, last.Length = size*512, last.Start*512, last.Length*512
	if size-last.Start-last.Length >= minGrowth {
		last.Length = (size - last.Start) &^ 4095
		if err := resizePartition("/dev/"+filepath.Base(disk), &last); err != nil {
			return fmt.Errorf("extend the partition %s: %w", filepath.Base(device), err)
		}
	}
	number, err := os.ReadFile(filepath.Join(device, "dev"))
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.dev == strings.TrimSpace(string(number)) && m.kind == "ext4" {
			if err := growExt4("/dev/"+filepath.Base(device), m.dir, last.Length); err != nil {
				return fmt.Errorf("extend the file system in %s: %w", m.dir, err)
			}
			break
		}
	}
	return nil
}

func readNumber(dir, file string) (int64, error) {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

func resizePartition(disk string, p *unix.BlkpgPartition) error {
	f, err := os.Open(disk)
	if err != nil {
		return err
	}
	defer f.Close()
	return ioctl(f, unix.BLKPG, unsafe.Pointer(&unix.BlkpgIoctlArg{
		Op: unix.BLKPG_RESIZE_PARTITION, Datalen: int32(unsafe.Sizeof(*p)), Data: (*byte)(unsafe.Pointer(p)),
	}))
}

// growExt4 extends a mounted file system to size bytes, unless it has them.
func growExt4(device, dir string, size int64) error {
	f, err := os.Open(device)
	if err != nil {
		return err
	}
	defer f.Close()
	super := make([]byte, 1024)
	if _, err := f.ReadAt(super, 1024); err != nil {
		return err
	}
	le := binary.LittleEndian
	if le.Uint16(super[0x38:]) != unix.EXT4_SUPER_MAGIC || le.Uint32(super[0x18:]) > 6 {
		return errors.New("the superblock is not one of ext4")
	}
	block := int64(1024) << le.Uint32(super[0x18:])
	blocks := int64(le.Uint32(super[0x4:])) | int64(le.Uint32(super[0x150:]))<<32
	if size-blocks*block < minGrowth {
		return nil
	}
	mounted, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer mounted.Close()
	const ext4IocResizeFs = 0x40086610 // _IOW('f', 16, __u64)
	want := uint64(size / block)
	return ioctl(mounted, ext4IocResizeFs, unsafe.Pointer(&want))
}

func ioctl(f *os.File, request uint, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), uintptr(request), uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}
