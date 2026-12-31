//go:build unix

package disk

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// allocated returns the first stretch of the file between off and end that is
// not a hole, or end twice if there is none.
func allocated(f *os.File, off, end int64) (from, to int64) {
	// It has to ask for a hole first. On macOS SEEK_DATA skips the data that off
	// lies in, and SEEK_HOLE fails when no hole follows.
	hole, err := f.Seek(off, unix.SEEK_HOLE)
	if err != nil {
		return off, end
	}
	if hole > off {
		return off, min(hole, end)
	}
	from, err = f.Seek(off, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) || err == nil && from >= end {
		return end, end
	}
	if err != nil {
		return off, end
	}
	hole, err = f.Seek(from, unix.SEEK_HOLE)
	if err != nil || hole <= from {
		return from, end
	}
	return from, min(hole, end)
}

// makeSparse does nothing, because every file can have holes.
func makeSparse(*os.File) {}

// growRaw extends a raw image file sparsely.
func growRaw(path string, size int64) error {
	return os.Truncate(path, size)
}
