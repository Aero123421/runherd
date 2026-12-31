package disk

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// allocated returns the first stretch of the file between off and end that is
// not a hole, or end twice if there is none.
func allocated(f *os.File, off, end int64) (from, to int64) {
	type fileRange struct{ offset, length int64 } // FILE_ALLOCATED_RANGE_BUFFER
	in := fileRange{off, end - off}
	var out fileRange
	const size = uint32(unsafe.Sizeof(in))
	var n uint32
	err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_QUERY_ALLOCATED_RANGES,
		(*byte)(unsafe.Pointer(&in)), size, (*byte)(unsafe.Pointer(&out)), size, &n, nil)
	if err != nil && err != windows.ERROR_MORE_DATA {
		return off, end // this file system cannot tell
	}
	if n < size {
		return end, end
	}
	return max(off, out.offset), min(end, out.offset+out.length)
}

// makeSparse allows the file to have holes. Where the file system cannot do that
// it takes up more space.
func makeSparse(f *os.File) {
	var n uint32
	windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
}

// growRaw marks the file sparse before extending it so NTFS does not allocate
// zero-filled blocks for the new space.
func growRaw(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	makeSparse(f)
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
