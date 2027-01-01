package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const streamBufSize = 256 << 10

var streamBuffers = sync.Pool{New: func() any { b := make([]byte, streamBufSize); return &b }}

// ChunkRange identifies one missing chunk to fetch during Assemble.
type ChunkRange struct {
	Index  int
	Offset int64
	Size   uint32
	Digest [32]byte
}

// AssembleOptions configures a chunk-based delta download into a flat blob.
type AssembleOptions struct {
	Digest      string
	Size        int64
	FetchRecipe func(ctx context.Context) ([]byte, error)
	// FetchChunks fetches missing chunks. Call put(idx, r) to stream and verify
	// each chunk directly into the target file. Verified chunks are preserved
	// if put returns an error for another chunk, so callers can retry safely.
	FetchChunks func(ctx context.Context, missing []ChunkRange, put func(idx int, r io.Reader) error) error
	// OnBadRecipe runs before followers see a final digest mismatch, even
	// if the initiating caller has already started streaming.
	OnBadRecipe func()
	// OnStats reports bytes reused and fetched after a successful publish.
	OnStats func(reusedBytes, fetchedBytes int64)
}

// assembler holds per-chunk verification state for an in-flight Assemble
// transfer so peers can read verified chunks and bitfields while downloading.
type assembler struct {
	w      *Writer
	raw    []byte
	descs  []ChunkDesc
	offs   []int64
	byHash map[[32]byte]int
	size   int64

	mu           sync.Mutex
	done         []bool
	writing      []bool
	cond         *sync.Cond
	firstMissing int
	prefix       int64
	reusedBytes  int64
	fetchedBytes int64
	finished     bool
}

func newAssembler(w *Writer, raw []byte, descs []ChunkDesc, offs []int64, size int64) *assembler {
	byHash := make(map[[32]byte]int, len(descs))
	for i, d := range descs {
		if _, exists := byHash[d.Digest]; !exists {
			byHash[d.Digest] = i
		}
	}
	a := &assembler{
		w:       w,
		raw:     raw,
		descs:   descs,
		offs:    offs,
		byHash:  byHash,
		size:    size,
		done:    make([]bool, len(descs)),
		writing: make([]bool, len(descs)),
	}
	a.cond = sync.NewCond(&a.mu)
	return a
}

func (a *assembler) recipeBytes() []byte {
	return a.raw
}

func (a *assembler) haveBits() (bits []byte, count int, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.descs) == 0 {
		return nil, 0, false
	}
	bits = make([]byte, (len(a.descs)+7)/8)
	for i, d := range a.done {
		if d {
			bits[i/8] |= 1 << uint(7-(i%8))
		}
	}
	return bits, len(a.descs), true
}

func (a *assembler) chunkLocation(chunkDigest [32]byte) (*tier, string, int64, uint32, bool) {
	idx, ok := a.byHash[chunkDigest]
	if !ok {
		return nil, "", 0, 0, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished || !a.done[idx] {
		return nil, "", 0, 0, false
	}
	return a.w.t, a.w.file, a.offs[idx], a.descs[idx].Size, true
}

func (a *assembler) markDoneLocked(idx int) int64 {
	a.done[idx] = true
	for a.firstMissing < len(a.descs) && a.done[a.firstMissing] {
		a.prefix += int64(a.descs[a.firstMissing].Size)
		a.firstMissing++
	}
	return a.prefix
}

func (a *assembler) allDone() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.firstMissing == len(a.descs)
}

func (a *assembler) claimWrite(idx int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.writing[idx] && !a.done[idx] && !a.finished {
		a.cond.Wait()
	}
	if a.done[idx] || a.finished {
		return false
	}
	a.writing[idx] = true
	return true
}

func (a *assembler) finishWrite(idx int, ok bool, t *transfer) {
	a.mu.Lock()
	a.writing[idx] = false
	var prefix int64
	if ok && !a.done[idx] {
		prefix = a.markDoneLocked(idx)
		a.fetchedBytes += int64(a.descs[idx].Size)
	}
	a.cond.Broadcast()
	a.mu.Unlock()
	if ok {
		t.update(func() {
			t.have = max(t.have, min(prefix, a.size-heldBack))
		})
	}
}

func (a *assembler) close() {
	a.mu.Lock()
	a.finished = true
	a.cond.Broadcast()
	a.mu.Unlock()
}

// Assemble downloads a flat blob using a peer-provided RHM1 recipe, reusing
// matching chunks from local flat blobs and calling FetchChunks only for missing
// chunks. Streaming readers receive bytes along the contiguous verified prefix
// up to size - heldBack until the whole-blob SHA-256 passes.
//
// Like Fetch, callers share one in-flight transfer per digest.
func (s *Store) Assemble(ctx context.Context, o AssembleOptions) (*File, error) {
	if !valid(o.Digest) || o.Size < 0 {
		return nil, errors.New("cannot fetch " + o.Digest + ": not a blob's digest and size")
	}
	if o.FetchRecipe == nil || o.FetchChunks == nil {
		return nil, errors.New("assemble requires FetchRecipe and FetchChunks")
	}
	for {
		if f, err := s.OpenContext(ctx, o.Digest); !errors.Is(err, ErrNotFound) {
			return f, err
		}
		s.mu.Lock()
		t := s.transfers[o.Digest]
		switch {
		case s.stopped:
			s.mu.Unlock()
			return nil, context.Cause(s.ctx)
		case s.blobs[o.Digest] != nil:
			s.mu.Unlock()
			continue
		case t == nil:
			t = s.beginAssemble(&transfer{digest: o.Digest, size: o.Size}, o)
		}
		t.followers++
		s.mu.Unlock()
		if f, err := s.follow(ctx, t); f != nil || err != nil {
			return f, err
		}
	}
}

func (s *Store) beginAssemble(t *transfer, o AssembleOptions) *transfer {
	ctx, cancel := context.WithCancelCause(s.ctx)
	t.cancel, t.changed = cancel, make(chan struct{})
	s.transfers[t.digest] = t
	s.work.Go(func() {
		defer cancel(nil)
		stop := context.AfterFunc(ctx, func() { s.end(t, context.Cause(ctx)) })
		defer stop()
		err := s.runAssemble(ctx, t, o)
		if err != nil && ctx.Err() != nil {
			err = context.Cause(ctx)
		} else if errors.Is(err, ErrDigest) || errors.Is(err, ErrBadRecipe) {
			s.log.Warn("chunked transfer failed verification", "digest", t.digest, "error", err)
		}
		s.end(t, err)
	})
	return t
}

func (s *Store) runAssemble(ctx context.Context, t *transfer, o AssembleOptions) error {
	silent := time.AfterFunc(s.stall, func() { t.cancel(fmt.Errorf("the source has sent nothing for %s", s.stall)) })
	raw, err := o.FetchRecipe(ctx)
	silent.Stop()
	if err != nil {
		return err
	}
	descs, total, err := DecodeRecipe(raw, o.Size)
	if err != nil {
		return err
	}
	if total != o.Size {
		return fmt.Errorf("%w: size mismatch %d != %d", ErrBadRecipe, total, o.Size)
	}
	offs := RecipeOffsets(descs)

	w, err := s.create(o.Size, true)
	if err != nil {
		return err
	}
	defer w.Abort()
	w.from = t
	a := newAssembler(w, raw, descs, offs, o.Size)
	defer a.close()
	s.mu.Lock()
	t.asm = a
	s.mu.Unlock()
	t.update(func() { t.w = w })

	// First reuse any matching chunks already present in local flat blobs.
	buf := streamBuffers.Get().(*[]byte)
	var missing []ChunkRange
	for i, c := range descs {
		if ctx.Err() != nil {
			streamBuffers.Put(buf)
			return context.Cause(ctx)
		}
		ok, copyErr := s.copyLocalChunk(w.f, offs[i], c, *buf)
		if copyErr != nil {
			streamBuffers.Put(buf)
			return s.check(w.t, copyErr)
		}
		if ok {
			a.mu.Lock()
			prefix := a.markDoneLocked(i)
			a.reusedBytes += int64(c.Size)
			a.mu.Unlock()
			t.update(func() { t.have = max(t.have, min(prefix, o.Size-heldBack)) })
		} else {
			missing = append(missing, ChunkRange{
				Index:  i,
				Offset: offs[i],
				Size:   c.Size,
				Digest: c.Digest,
			})
		}
	}
	streamBuffers.Put(buf)

	put := func(idx int, r io.Reader) error {
		if idx < 0 || idx >= len(descs) {
			return fmt.Errorf("%w: chunk index %d out of range", ErrBadRecipe, idx)
		}
		if !a.claimWrite(idx) {
			return nil
		}
		want := descs[idx]
		dstOff := offs[idx]
		pbuf := streamBuffers.Get().(*[]byte)
		defer streamBuffers.Put(pbuf)

		h := sha256.New()
		var written int64
		for written < int64(want.Size) {
			if ctx.Err() != nil {
				a.finishWrite(idx, false, t)
				return context.Cause(ctx)
			}
			wantRead := min(int64(len(*pbuf)), int64(want.Size)-written)
			n, rerr := r.Read((*pbuf)[:wantRead])
			if n > 0 {
				h.Write((*pbuf)[:n])
				if _, werr := w.f.WriteAt((*pbuf)[:n], dstOff+written); werr != nil {
					a.finishWrite(idx, false, t)
					return s.check(w.t, werr)
				}
				written += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				a.finishWrite(idx, false, t)
				return rerr
			}
		}
		if written != int64(want.Size) {
			a.finishWrite(idx, false, t)
			return fmt.Errorf("chunk %d ended after %d of %d bytes: %w", idx, written, want.Size, io.ErrUnexpectedEOF)
		}
		var sum [32]byte
		h.Sum(sum[:0])
		if sum != want.Digest {
			a.finishWrite(idx, false, t)
			return ErrDigest
		}
		a.finishWrite(idx, true, t)
		return nil
	}

	if len(missing) > 0 {
		if err := o.FetchChunks(ctx, missing, put); err != nil {
			return err
		}
	}
	if !a.allDone() {
		return fmt.Errorf("incomplete chunked transfer: %w", io.ErrUnexpectedEOF)
	}
	if err := w.f.Truncate(o.Size); err != nil {
		return s.check(w.t, err)
	}
	// Verify the entire flat blob SHA-256 before publishing or releasing heldBack.
	whole := sha256.New()
	vbuf := buffers.Get().(*[]byte)
	var pos int64
	for pos < o.Size {
		n := min(int64(len(*vbuf)), o.Size-pos)
		rn, rerr := w.f.ReadAt((*vbuf)[:n], pos)
		if rn > 0 {
			whole.Write((*vbuf)[:rn])
			pos += int64(rn)
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			buffers.Put(vbuf)
			return s.check(w.t, rerr)
		}
		if rn == 0 {
			break
		}
	}
	buffers.Put(vbuf)
	if pos != o.Size {
		return fmt.Errorf("short read verifying assembled blob (%d of %d): %w", pos, o.Size, io.ErrUnexpectedEOF)
	}
	gotDigest := "sha256:" + hex.EncodeToString(whole.Sum(nil))
	if gotDigest != o.Digest {
		if o.OnBadRecipe != nil {
			o.OnBadRecipe()
		}
		return fmt.Errorf("%w: assembled blob digest %s does not match %s", ErrBadRecipe, gotDigest, o.Digest)
	}
	if !w.stop(nil) {
		return errOver
	}
	<-w.hashing
	if _, err := w.publishStopped(gotDigest, o.Size, false, raw, descs); err != nil {
		return err
	}
	// Persist sidecar manifest after publishStopped has released t.mu.
	s.saveManifest(w.t, gotDigest, raw)
	if o.OnStats != nil {
		a.mu.Lock()
		rBytes, fBytes := a.reusedBytes, a.fetchedBytes
		a.mu.Unlock()
		o.OnStats(rBytes, fBytes)
	}
	return nil
}

const (
	parallelPending = iota
	parallelStarted
	parallelSkipped
)

var errParallelCanceled = errors.New("parallel transfer canceled before starting")

// FetchParallel downloads a flat blob using caller-driven parallel range writes
// into a *Writer while keeping streaming prefix semantics (holding back the last
// heldBack bytes until whole-blob SHA-256 verification succeeds).
func (s *Store) FetchParallel(ctx context.Context, digest string, size int64, run func(ctx context.Context, w *Writer) error) (*File, error) {
	f, _, err := s.FetchParallelJoin(ctx, digest, size, run)
	return f, err
}

// FetchParallelJoin behaves like FetchParallel and also reports whether this
// call's run callback was started to perform the transfer (as opposed to
// opening a local blob, joining another in-flight transfer, or failing before
// run began).
func (s *Store) FetchParallelJoin(ctx context.Context, digest string, size int64, run func(ctx context.Context, w *Writer) error) (*File, bool, error) {
	if !valid(digest) || size < 0 {
		return nil, false, errors.New("cannot fetch " + digest + ": not a blob's digest and size")
	}
	var mu sync.Mutex
	var state int
	var hasState bool
	owned := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if !hasState {
			return false
		}
		if state == parallelPending {
			state = parallelSkipped
			return false
		}
		return state == parallelStarted
	}
	for {
		if f, err := s.OpenContext(ctx, digest); !errors.Is(err, ErrNotFound) {
			return f, owned(), err
		}
		s.mu.Lock()
		t := s.transfers[digest]
		switch {
		case s.stopped:
			s.mu.Unlock()
			return nil, owned(), context.Cause(s.ctx)
		case s.blobs[digest] != nil:
			s.mu.Unlock()
			continue
		case t == nil:
			if hasState {
				s.mu.Unlock()
				return nil, owned(), ErrNotFound
			}
			hasState = true
			t = s.beginParallel(&transfer{digest: digest, size: size}, run, &mu, &state)
		}
		t.followers++
		s.mu.Unlock()
		if f, err := s.follow(ctx, t); f != nil || err != nil {
			return f, owned(), err
		}
	}
}

func (s *Store) beginParallel(t *transfer, run func(ctx context.Context, w *Writer) error, stateMu *sync.Mutex, state *int) *transfer {
	ctx, cancel := context.WithCancelCause(s.ctx)
	t.cancel, t.changed = cancel, make(chan struct{})
	s.transfers[t.digest] = t
	s.work.Go(func() {
		defer cancel(nil)
		stop := context.AfterFunc(ctx, func() { s.end(t, context.Cause(ctx)) })
		defer stop()
		err := s.runParallel(ctx, t, run, stateMu, state)
		if err != nil && ctx.Err() != nil {
			err = context.Cause(ctx)
		} else if errors.Is(err, ErrDigest) {
			s.log.Warn("another machine sent wrong content for a blob", "digest", t.digest)
		}
		s.end(t, err)
	})
	return t
}

func (s *Store) runParallel(ctx context.Context, t *transfer, run func(ctx context.Context, w *Writer) error, stateMu *sync.Mutex, state *int) error {
	w, err := s.create(t.size, true)
	if err != nil {
		return err
	}
	defer w.Abort()
	w.from = t
	w.onPrefix = func(p int64) {
		t.update(func() { t.have = max(t.have, min(p, t.size-heldBack)) })
	}
	stateMu.Lock()
	if *state != parallelPending {
		stateMu.Unlock()
		if err := context.Cause(ctx); err != nil {
			return err
		}
		return errParallelCanceled
	}
	if err := context.Cause(ctx); err != nil {
		*state = parallelSkipped
		stateMu.Unlock()
		return err
	}
	*state = parallelStarted
	stateMu.Unlock()
	t.update(func() { t.w = w })
	if err := run(ctx, w); err != nil {
		return err
	}
	digest, err := w.finish(t.size)
	if err != nil {
		return err
	}
	if digest != t.digest {
		return ErrDigest
	}
	_, err = w.publish(digest, t.size, false)
	return err
}
