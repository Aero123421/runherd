package blob

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
)

// An HDD is read in windows of this size, one after the other. Seeking between
// them costs little then.
const window = 8 << 20

// File is an open blob. It stays readable when the blob is moved or deleted
// meanwhile.
//
// While the blob is still on its way here, Read and ReadAt wait for the part they
// need. When it does not arrive or turns out to be wrong, they and Seek return the
// reason. Close may be called at any time and ends such a wait.
//
// http.ServeContent should be given the File itself. As soon as all of the blob
// is on an SSD, net/http finds SyscallConn and lets the kernel send it without
// copying.
type File struct {
	f    *os.File
	size int64
	s    *Store
	t    *tier     // that has f
	from *transfer // that brings the content, or nil

	ctx    context.Context // ends when the File is closed
	cancel context.CancelCauseFunc
	sent   atomic.Bool // the kernel has read f by itself

	mu     sync.Mutex
	loaded map[int64]bool // the windows of an HDD's file that are in memory
}

func (s *Store) file(t *tier, f *os.File, size int64) *File {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &File{f: f, size: size, s: s, t: t, ctx: ctx, cancel: cancel, loaded: map[int64]bool{}}
}

// Size is the length of the whole blob.
func (f *File) Size() int64 { return f.size }

// Kind says what kind of disk of this machine the content comes from: "ssd", "hdd",
// or nothing if it comes from elsewhere.
func (f *File) Kind() string {
	switch {
	case f.from == nil:
		return f.t.kind()
	case f.from.source != nil:
		return "hdd"
	}
	return ""
}

// direct says whether f can be read without waiting for anything else.
func (f *File) direct() bool {
	if f.from == nil {
		return !f.t.hdd
	}
	f.from.mu.Lock()
	defer f.from.mu.Unlock()
	return f.from.done
}

// ready waits until the bytes from off to end can be read. It returns how many
// there are after off.
func (f *File) ready(off, end int64) (n int64, err error) {
	if f.from != nil {
		err = f.from.wait(f.ctx, func() bool {
			if n = f.from.have - off; f.from.done {
				n = math.MaxInt64
			}
			return n >= end-off
		})
		return n, err
	}
	n = math.MaxInt64
	for i := off / window; i*window < min(end, f.size); i++ {
		if err := f.load(i); err != nil {
			return 0, err
		}
		n = (i+1)*window - off
	}
	return n, nil
}

// load reads a window of an HDD's file, so that it is in memory.
func (f *File) load(i int64) error {
	f.mu.Lock()
	loaded := f.loaded[i]
	f.mu.Unlock()
	if loaded {
		return nil
	}
	done, err := f.t.turn(f.ctx)
	if err != nil {
		return err
	}
	defer done()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	end := min((i+1)*window, f.size)
	for at := i * window; at < end; at += chunk {
		if _, err := f.f.ReadAt((*buf)[:min(chunk, end-at)], at); err != nil {
			return f.s.check(f.t, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loaded[i] = true
	return nil
}

func (f *File) Read(p []byte) (int, error) {
	if len(p) > 0 && !f.direct() {
		off, err := f.f.Seek(0, io.SeekCurrent)
		if err != nil {
			return 0, err
		}
		n, err := f.ready(off, off+1)
		if err != nil {
			return 0, err
		}
		p = p[:min(int64(len(p)), n)]
	}
	n, err := f.f.Read(p)
	return n, f.s.check(f.t, err)
}

func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > 0 && off >= 0 && !f.direct() {
		if _, err := f.ready(off, off+int64(len(p))); err != nil {
			return 0, err
		}
	}
	n, err := f.f.ReadAt(p, off)
	return n, f.s.check(f.t, err)
}

// Seek never waits.
func (f *File) Seek(offset int64, whence int) (int64, error) {
	if f.from != nil {
		if err := f.from.wait(f.ctx, func() bool { return true }); err != nil {
			return 0, err
		}
	}
	if whence == io.SeekEnd { // the file on the disk may still have another size
		offset, whence = f.size+offset, io.SeekStart
	}
	return f.f.Seek(offset, whence)
}

// SyscallConn makes the file on the disk available to net/http. It fails, and
// net/http uses Read, as long as something has to wait for the content.
func (f *File) SyscallConn() (syscall.RawConn, error) {
	if !f.direct() {
		return nil, errors.ErrUnsupported
	}
	f.sent.Store(true)
	return f.f.SyscallConn()
}

// Close ends the use of the blob. A transfer that nobody else follows ends too.
func (f *File) Close() error {
	f.mu.Lock()
	first := f.ctx.Err() == nil
	f.cancel(os.ErrClosed)
	f.mu.Unlock()
	if first && f.from != nil {
		f.s.leave(f.from)
	}
	if first && f.sent.Load() {
		// Nobody hears about a disk that failed while the kernel was sending from
		// it, so try to read where it stopped.
		if off, err := f.f.Seek(0, io.SeekCurrent); err == nil && off < f.size {
			_, err = f.f.ReadAt(make([]byte, 1), off)
			_ = f.s.check(f.t, err)
		}
	}
	return f.f.Close()
}
