package disk

import (
	"io"
	"os"
)

// raw is a file that is the disk.
type raw struct {
	Info
	f    *os.File
	file *io.SectionReader
}

func openRaw(f *os.File, file *io.SectionReader) (image, error) {
	size, err := diskSize(uint64(file.Size()))
	return &raw{Info{Format: Raw, Size: size}, f, file}, err
}

func (r *raw) data(off, end int64) (int64, int64, error) {
	from, to := allocated(r.f, off, end)
	return from, to, nil
}

func (r *raw) read(p []byte, off int64) error {
	n := max(0, min(int64(len(p)), r.file.Size()-off)) // the last sector may be incomplete
	clear(p[n:])
	return readFull(r.file, p[:n], off)
}

// rawLayout leaves holes where the disk is zero.
type rawLayout struct {
	f    *os.File
	size int64
}

func newRaw(f *os.File, size int64) rawLayout {
	makeSparse(f)
	return rawLayout{f, size}
}

func (r rawLayout) place(off int64) (int64, error) { return off, nil }

func (r rawLayout) finish() ([]byte, error) { return nil, r.f.Truncate(r.size) }
