package blob

import (
	"context"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	diskFull   = []error{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL, windows.ERROR_DISK_QUOTA_EXCEEDED}
	diskBroken = []error{
		windows.ERROR_WRITE_PROTECT, windows.ERROR_NOT_READY, windows.ERROR_CRC, windows.ERROR_SEEK,
		windows.ERROR_SECTOR_NOT_FOUND, windows.ERROR_WRITE_FAULT, windows.ERROR_READ_FAULT, windows.ERROR_DEV_NOT_EXIST,
		windows.ERROR_NO_SUCH_DEVICE, windows.ERROR_DEVICE_HARDWARE_ERROR, windows.ERROR_IO_DEVICE,
		windows.ERROR_DISK_OPERATION_FAILED, windows.ERROR_DEVICE_NOT_CONNECTED, windows.ERROR_FILE_CORRUPT,
		windows.ERROR_DISK_CORRUPT, windows.ERROR_DEVICE_REMOVED,
	}
)

func space(dir string) (total, free int64, err error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, err
	}
	var available, all, unused uint64
	if err := windows.GetDiskFreeSpaceEx(path, &available, &all, &unused); err != nil {
		return 0, 0, &os.PathError{Op: "GetDiskFreeSpaceEx", Path: dir, Err: err}
	}
	return int64(all), int64(available), nil
}

// preallocate gives a file the room between two sizes, if the file system can do
// that.
func preallocate(f *os.File, _, to int64) (done bool, err error) {
	c, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	var failed error
	err = c.Control(func(fd uintptr) { // to is a FILE_ALLOCATION_INFO
		failed = windows.SetFileInformationByHandle(windows.Handle(fd), windows.FileAllocationInfo, (*byte)(unsafe.Pointer(&to)), uint32(unsafe.Sizeof(to)))
	})
	if err != nil {
		return false, err
	}
	switch failed {
	case nil:
		return true, nil
	case windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_PARAMETER, windows.ERROR_INVALID_FUNCTION:
		return false, nil
	}
	return false, &os.PathError{Op: "SetFileInformationByHandle", Path: f.Name(), Err: failed}
}

// From winioctl.h.
const (
	ioctlStorageQueryProperty        = 0x2d1400
	storageDeviceSeekPenaltyProperty = 7
)

// rotates says whether a directory is on an HDD. Windows does not tell for volumes
// that span several disks.
func rotates(_ context.Context, dir string) (bool, error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return false, err
	}
	mount, volume := make([]uint16, windows.MAX_PATH+1), make([]uint16, 64)
	if err := windows.GetVolumePathName(path, &mount[0], uint32(len(mount))); err != nil {
		return false, err
	}
	if err := windows.GetVolumeNameForVolumeMountPoint(&mount[0], &volume[0], uint32(len(volume))); err != nil {
		return false, err
	}
	// With the backslash at the end it would be the root directory, not the volume.
	device, err := windows.UTF16PtrFromString(strings.TrimSuffix(windows.UTF16ToString(volume), `\`))
	if err != nil {
		return false, err
	}
	h, err := windows.CreateFile(device, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h)
	query := struct { // STORAGE_PROPERTY_QUERY
		property, kind uint32
		_              [1]byte
	}{property: storageDeviceSeekPenaltyProperty}
	var answer struct { // DEVICE_SEEK_PENALTY_DESCRIPTOR
		version, size uint32
		penalty       bool
	}
	var n uint32
	err = windows.DeviceIoControl(h, ioctlStorageQueryProperty, (*byte)(unsafe.Pointer(&query)), uint32(unsafe.Sizeof(query)),
		(*byte)(unsafe.Pointer(&answer)), uint32(unsafe.Sizeof(answer)), &n, nil)
	return answer.penalty, err
}
