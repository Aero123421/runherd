// Package disk reads and writes the image formats of the hypervisors.
package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Format is a disk image format.
type Format string

// Formats. Images are kept and copied as QCOW2, except Windows images, which
// are VHDX.
const (
	Raw   Format = "raw"
	QCOW2 Format = "qcow2" // QEMU
	VHDX  Format = "vhdx"  // Hyper-V, dynamic
)

// Info describes an image file.
type Info struct {
	Format  Format
	Size    int64 // of the disk that a VM sees, in bytes
	Backing string
}

// Stat finds out what an image file is. Everything unknown is Raw. An image that
// Convert cannot read is an error, which says what to do about it.
func Stat(path string) (Info, error) {
	var s source
	defer s.close()
	img, err := s.add(path, "")
	if err != nil {
		return Info{}, err
	}
	return img.info(), nil
}

// Convert copies the disk in the file src to a new file dst. Areas of zeros take
// up no space, nothing is compressed, and dst depends on no other file. On
// failure dst is removed.
func Convert(ctx context.Context, dst string, format Format, src string) (err error) {
	from, err := open(src)
	if err != nil {
		return err
	}
	defer from.close()
	f, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s exists already", dst)
	}
	if err != nil {
		return err
	}
	defer func() {
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(dst)
		}
	}()
	var to layout
	switch size := from.info().Size; format {
	case Raw:
		to = newRaw(f, size)
	case QCOW2:
		to = newQCOW2(f, size, "")
	case VHDX:
		to = newVHDX(f, size)
	default:
		return fmt.Errorf("there is no disk format %q", format)
	}
	if err := copyData(ctx, f, to, from); err != nil {
		return fmt.Errorf("cannot convert %s: %w", src, err)
	}
	head, err := to.finish()
	if err != nil {
		return err
	}
	// What makes the file an image comes last, so that nobody takes it for one
	// when the machine stops before the rest is on the disk.
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.WriteAt(head, 0); err != nil {
		return err
	}
	return f.Sync()
}

// CreateOverlay makes a QCOW2 file at path that starts with the content of the
// QCOW2 file backing and keeps all changes to itself. size is that of the new
// disk and must not be smaller than the old one's. Like everywhere in QCOW2, a
// relative backing is looked for next to path.
func CreateOverlay(path, backing string, size int64) error {
	base, err := Stat(beside(path, backing))
	if err != nil {
		return err
	}
	size, err = diskSize(uint64(size))
	existing, _ := os.Stat(path) // nil if there is none
	below, _ := os.Stat(beside(path, backing))
	switch {
	case err != nil:
		return err
	case os.SameFile(existing, below):
		return fmt.Errorf("%s would be based on itself", path)
	case base.Format != QCOW2:
		return fmt.Errorf("%s is not a QCOW2 file", backing)
	case size < base.Size:
		return fmt.Errorf("a disk of %d bytes cannot hold the %d bytes of %s", size, base.Size, backing)
	case len(backing) > maxBacking:
		return fmt.Errorf("the path of a backing file can have %d bytes at most", maxBacking)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	head, err := newQCOW2(f, size, backing).finish()
	if err == nil {
		_, err = f.WriteAt(head, 0)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
	}
	return err
}

// Grow makes the disk in a file that no VM uses larger. The new part is zero.
func Grow(path string, size int64) error {
	i, err := Stat(path)
	if err != nil {
		return err
	}
	size, err = diskSize(uint64(size))
	switch {
	case err != nil:
		return err
	case size < i.Size:
		return errors.New("a disk cannot shrink")
	case size == i.Size:
		return nil
	case i.Format == Raw:
		return os.Truncate(path, size)
	case i.Format == QCOW2:
		if err := growQCOW2(path, size); err != nil {
			return fmt.Errorf("cannot make the disk in %s larger: %w", path, err)
		}
		return nil
	}
	return fmt.Errorf("cannot make the disk in %s larger: only Hyper-V does that with VHDX files, see Resize-VHD", path)
}

const (
	// sector is what the size of every disk is a multiple of.
	sector = 512
	// maxSize is the limit of VHDX. It bounds the tables of all formats.
	maxSize = 64 << 40
	// maxFiles is how many files one image may consist of.
	maxFiles = 100
)

// diskSize rounds the size of a disk up to full sectors.
func diskSize(n uint64) (int64, error) {
	if n > maxSize {
		return 0, fmt.Errorf("a disk of %d bytes is too large; the limit is 64 TiB", n)
	}
	return roundUp(int64(n), sector), nil
}

// roundUp returns the next multiple of unit, which has to be a power of two.
func roundUp(n, unit int64) int64 { return (n + unit - 1) &^ (unit - 1) }

// beside returns where the file is that the one at path calls name.
func beside(path, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(filepath.Dir(path), name)
}
