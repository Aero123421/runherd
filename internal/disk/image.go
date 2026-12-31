package disk

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
)

// image is a disk image that is open for reading. Its methods may be called at
// the same time.
type image interface {
	info() Info
	// data returns the first stretch between off and end that may hold something
	// other than zeros, or end twice if there is none.
	data(off, end int64) (from, to int64, err error)
	// read fills p with the content of the disk at off.
	read(p []byte, off int64) error
}

func (i Info) info() Info { return i }

// source is an image together with the files it consists of.
type source struct {
	image
	files []*os.File
}

// open opens an image and all files it is based on.
func open(path string) (*source, error) {
	return openWithOptions(path, false)
}

// openWithOptions opens an image and, unless rejectBacking is true, all files
// it is based on.
func openWithOptions(path string, rejectBacking bool) (*source, error) {
	s := &source{}
	if err := s.open(path, rejectBacking); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *source) open(top string, rejectBacking bool) (err error) {
	if s.image, err = s.add(top, ""); err != nil {
		return err
	}
	if rejectBacking {
		if m, _ := s.image.(*mapped); m != nil && m.Backing != "" {
			return fmt.Errorf("%s is only the difference to another file (%s); an image has to be complete", top, m.Backing)
		}
		return nil
	}
	path := top
	for m, _ := s.image.(*mapped); m != nil && m.Backing != ""; m, _ = m.backing.(*mapped) {
		if len(s.files) == maxFiles {
			return fmt.Errorf("%s is based on more than %d files, or on itself", top, maxFiles)
		}
		// Nobody guesses here: a guest can make its raw disk look like an image
		// that is based on any file of the host.
		if m.backingFormat != Raw && m.backingFormat != QCOW2 {
			return fmt.Errorf(`%s has to say that the file it is based on is raw or qcow2, and says %q; change that with "qemu-img rebase -u -F FORMAT -b BASE FILE"`, path, m.backingFormat)
		}
		path = beside(path, m.Backing)
		if m.backing, err = s.add(path, m.backingFormat); err != nil {
			return fmt.Errorf("cannot open what %s is based on: %w", top, err)
		}
	}
	return nil
}

func (s *source) close() {
	for _, f := range s.files {
		f.Close()
	}
}

// add opens a single file. Without a format its first bytes decide.
func (s *source) add(path string, format Format) (image, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() { // opening a pipe would block
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	s.files = append(s.files, f)

	file := io.NewSectionReader(f, 0, st.Size())
	var magic [8]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil && err != io.EOF {
		return nil, err
	}
	var img image
	switch {
	case format == Raw:
		img, err = openRaw(f, file)
	case string(magic[:4]) == "QFI\xfb":
		img, err = openQCOW2(file)
	case format == QCOW2:
		err = errors.New("this is not a QCOW2 file")
	case string(magic[:]) == "vhdxfile":
		img, err = openVHDX(file)
	default:
		img, err = openRaw(f, file)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return img, nil
}

// mapped is an image with tables that say where the parts of the disk are.
type mapped struct {
	Info
	file *io.SectionReader
	// find looks up how the disk is stored from off on. The answer covers at
	// least one byte and at most n.
	find func(off, n int64) (extent, error)
	// validate checks table structure and referenced file ranges without
	// materializing sparse contents.
	validate func(context.Context) error
	// backing has what is missing here, if there is such a file.
	backing       image
	backingFormat Format
}

// extent is a stretch of a disk that is stored in one way.
type extent struct {
	kind kind
	n    int64 // length on the disk
	at   int64 // position in the file, if it is stored or packed
	// Packed data takes up size bytes at most. skip bytes of what it unpacks to
	// come before the stretch.
	size, skip int64
}

type kind int

const (
	missing kind = iota // see the backing file
	zero
	stored
	packed
)

// data puts together what comes from several clusters, because many small pieces
// take longer to copy than a large one.
func (m *mapped) data(off, end int64) (int64, int64, error) {
	from := end
	for off < end && off-from < chunkSize {
		e, err := m.find(off, end-off)
		switch {
		case err != nil:
			return 0, 0, err
		case e.kind == stored || e.kind == packed:
			from = min(from, off)
		case from < end:
			return from, off, nil
		case e.kind == missing && m.backing != nil:
			// The backing file may be smaller.
			if last := min(off+e.n, m.backing.info().Size); off < last {
				lo, hi, err := m.backing.data(off, last)
				if err != nil || lo < hi {
					return lo, hi, err
				}
			}
		}
		off += e.n
	}
	return from, off, nil
}

func (m *mapped) read(p []byte, off int64) error {
	for len(p) > 0 {
		e, err := m.find(off, int64(len(p)))
		if err != nil {
			return err
		}
		part := p[:e.n]
		switch {
		case e.kind == stored:
			err = readFull(m.file, part, e.at)
		case e.kind == packed:
			err = unpack(part, m.file, e)
		case e.kind == missing && m.backing != nil:
			n := max(0, min(e.n, m.backing.info().Size-off))
			clear(part[n:])
			err = m.backing.read(part[:n], off)
		default:
			clear(part)
		}
		if err != nil {
			return err
		}
		p, off = p[e.n:], off+e.n
	}
	return nil
}

// lookUp reads up to count entries of a table, or fewer if they are many. The
// answer is what the first one stands for, made longer by those that follow and
// are stored in the same way.
func lookUp(table io.ReaderAt, at, count int64, order binary.ByteOrder, entry func(uint64) (extent, error)) (extent, error) {
	var buf [4096]byte
	b := buf[:8*min(count, int64(len(buf)/8))]
	if err := readFull(table, b, at); err != nil {
		return extent{}, err
	}
	e, err := entry(order.Uint64(b))
	if err != nil || e.kind == packed {
		return e, err
	}
	for b = b[8:]; len(b) > 0; b = b[8:] {
		next, err := entry(order.Uint64(b))
		if err != nil || next.kind != e.kind || e.kind == stored && next.at != e.at+e.n {
			break
		}
		e.n += next.n
	}
	return e, nil
}

// damaged returns an error for a file that breaks the rules of its format.
func damaged(format string, args ...any) error {
	return fmt.Errorf("the image is damaged, download or make it again: "+format, args...)
}

var errCut = damaged("the file ends too early")

// readFull reads what has to be there.
func readFull(r io.ReaderAt, p []byte, at int64) error {
	n, err := r.ReadAt(p, at)
	if n == len(p) {
		return nil
	}
	if err == io.EOF {
		return errCut
	}
	return err
}

// unpacker is worth keeping, because it is large.
type unpacker struct {
	buf []byte
	in  bytes.Reader
	out io.ReadCloser
}

var unpackers = sync.Pool{New: func() any { return &unpacker{out: flate.NewReader(nil)} }}

// unpack reads a part of a compressed cluster.
func unpack(p []byte, file io.ReaderAt, e extent) error {
	u := unpackers.Get().(*unpacker)
	defer unpackers.Put(u)
	u.buf = slices.Grow(u.buf[:0], int(e.size))[:e.size]
	n, err := file.ReadAt(u.buf, e.at)
	if err != nil && err != io.EOF { // the size is that of full sectors, and the file can end before
		return err
	}
	u.in.Reset(u.buf[:n])
	u.out.(flate.Resetter).Reset(&u.in, nil) // never fails
	if _, err = io.CopyN(io.Discard, u.out, e.skip); err == nil {
		_, err = io.ReadFull(u.out, p)
	}
	if err != nil {
		return damaged("cannot unpack the cluster at byte %d: %w", e.at, err)
	}
	return nil
}
