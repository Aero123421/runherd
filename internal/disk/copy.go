package disk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"sync"

	"golang.org/x/sync/errgroup"
)

// layout decides where the content of a disk goes in the file of a new image.
type layout interface {
	// place returns the position for the piece of the disk at off. It is called
	// in ascending order, once for each piece that is not zero.
	place(off int64) (int64, error)
	// finish writes what else belongs into the file, except for its beginning,
	// which it returns.
	finish() (head []byte, err error)
}

const (
	// pieceSize is the unit in which zeros are found and left out. New QCOW2 files
	// have clusters of that size.
	pieceSize = 64 << 10
	// chunkSize is how much is read at once. No QCOW2 cluster is larger, so
	// nothing has to be unpacked twice.
	chunkSize = 2 << 20
	// searchSize is how far to look for data before asking whether to go on.
	searchSize = 64 << 20
	// flushSize is how much is written before the system has to bring it to the
	// disk. Without that it would collect gigabytes, and the sync at the end
	// would take long and could not be interrupted.
	flushSize = 64 << 20
	// checkSpaceSize is how much may be written between CheckSpace callbacks.
	checkSpaceSize = 64 << 20
)

var (
	chunks = sync.Pool{New: func() any { return new([chunkSize]byte) }}
	zeros  [pieceSize]byte
)

type writeBudget struct {
	maxWritten int64
	checkSpace func(written, needed int64) error
	written    int64
	pending    int64
	sinceCheck int64
	checked    bool
}

func (b *writeBudget) checkLimit(needed int64) (int64, error) {
	if needed < 0 {
		return 0, errors.New("negative write size")
	}
	if b.pending > math.MaxInt64-needed || b.written > math.MaxInt64-(b.pending+needed) {
		return 0, errors.New("write size overflow")
	}
	totalNeeded := b.pending + needed
	if b.maxWritten > 0 && (totalNeeded > b.maxWritten || b.written > b.maxWritten-totalNeeded) {
		return 0, fmt.Errorf("%w: would write more than %d bytes", ErrWriteLimit, b.maxWritten)
	}
	return totalNeeded, nil
}

func (b *writeBudget) check(needed int64) error {
	totalNeeded, err := b.checkLimit(needed)
	if err != nil {
		return err
	}
	if b.checkSpace != nil && (!b.checked || b.sinceCheck >= checkSpaceSize-totalNeeded) {
		if err := b.checkSpace(b.written, totalNeeded); err != nil {
			return err
		}
		b.checked = true
		b.sinceCheck = 0
	}
	return nil
}

func (b *writeBudget) checkNow(needed int64) error {
	totalNeeded, err := b.checkLimit(needed)
	if err != nil {
		return err
	}
	if b.checkSpace != nil {
		if err := b.checkSpace(b.written, totalNeeded); err != nil {
			return err
		}
		b.checked = true
		b.sinceCheck = 0
	}
	return nil
}

func (b *writeBudget) add(n int64) {
	b.written += n
	b.sinceCheck += n
}

func (b *writeBudget) reserve(needed int64) error {
	if needed <= 0 {
		return nil
	}
	if err := b.checkNow(needed); err != nil {
		return err
	}
	// Require CheckSpace again before the first data write.
	b.checked = false
	b.sinceCheck = 0
	b.written += needed
	return nil
}

// copyData writes everything in from that is not zero to f. Several goroutines
// read and unpack it, but they write one after the other, so that the file grows
// from its beginning to its end.
func copyData(ctx context.Context, f *os.File, to layout, from image, opts ConvertOptions) error {
	budget := &writeBudget{maxWritten: opts.MaxWritten, checkSpace: opts.CheckSpace}
	switch t := to.(type) {
	case *vhdxLayout:
		t.ctx = ctx
		t.budget = budget
		if err := budget.reserve(t.batLen); err != nil {
			return err
		}
	case *qcow2Layout:
		t.budget = budget
	}
	g, ctx := errgroup.WithContext(ctx)
	w := writer{ctx: ctx, f: f, to: to, budget: budget}
	g.SetLimit(1 + min(2*runtime.GOMAXPROCS(0), 16)) // the first one looks for data
	g.Go(func() error {
		turn := make(chan struct{})
		close(turn)
		size := from.info().Size
		for off := int64(0); off < size; {
			if err := ctx.Err(); err != nil {
				return err
			}
			lo, hi, err := from.data(off, min(off+searchSize, size))
			if err != nil {
				return err
			}
			if lo == hi {
				off = hi
				continue
			}
			// Full pieces, and no more than what is left of the chunk.
			lo &^= pieceSize - 1
			hi = min(roundUp(hi, pieceSize), lo&^(chunkSize-1)+chunkSize)
			off = hi

			before, after := turn, make(chan struct{})
			turn = after
			g.Go(func() error {
				buf := chunks.Get().(*[chunkSize]byte)
				defer chunks.Put(buf)
				p := buf[:hi-lo]
				n := min(hi, size) - lo
				clear(p[n:])
				if err := from.read(p[:n], lo); err != nil {
					return err
				}
				var used [chunkSize / pieceSize]bool
				for i := range len(p) / pieceSize {
					used[i] = !isZero(p[i*pieceSize:][:pieceSize])
				}
				select {
				case <-before:
				case <-ctx.Done():
					return ctx.Err()
				}
				if err := w.write(p, lo, used[:]); err != nil {
					return err
				}
				close(after)
				return nil
			})
		}
		return nil
	})
	err := g.Wait()
	w.flush.Wait()
	if err == nil {
		err = w.err
	}
	return err
}

// isZero reports whether p, which has at most pieceSize bytes, is all zeros.
func isZero(p []byte) bool { return bytes.Equal(p, zeros[:len(p)]) }

type writer struct {
	ctx    context.Context
	f      *os.File
	to     layout
	budget *writeBudget
	dirty  int64 // written since the last flush
	flush  sync.WaitGroup
	err    error // of the flush
}

// write stores the used pieces of p, which is the content of the disk at off.
func (w *writer) write(p []byte, off int64, used []bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	var toWrite int64
	for _, u := range used {
		if u {
			toWrite += pieceSize
		}
	}
	if toWrite == 0 {
		return nil
	}
	if err := w.budget.check(toWrite); err != nil {
		return err
	}
	w.budget.pending = toWrite
	defer func() { w.budget.pending = 0 }()
	// p[start:end] goes to at, together with what follows it in both places.
	var start, end int
	var at int64
	for i, u := range used {
		if !u {
			continue
		}
		if err := w.ctx.Err(); err != nil {
			return err
		}
		next := i * pieceSize
		pos, err := w.to.place(off + int64(next))
		if err != nil {
			return err
		}
		if next != end || pos != at+int64(end-start) {
			if _, err := w.f.WriteAt(p[start:end], at); err != nil {
				return err
			}
			start, at = next, pos
		}
		end = next + pieceSize
		w.dirty += pieceSize
	}
	if _, err := w.f.WriteAt(p[start:end], at); err != nil {
		return err
	}
	w.budget.pending = 0
	w.budget.add(toWrite)
	if w.dirty < flushSize {
		return nil
	}
	w.dirty = 0
	w.flush.Wait()
	if w.err != nil {
		return w.err
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	w.flush.Go(func() { w.err = w.f.Sync() })
	return nil
}
