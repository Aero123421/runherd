package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"
)

// The end of a blob is only handed out once its hash is right, so that nobody who
// reads all of it can finish with wrong content.
const heldBack = 64 << 10

// transfer brings a blob to a disk of this machine while others read it already.
type transfer struct {
	digest  string
	size    int64
	source  *place // on an HDD, or nil when the blob is fetched
	replica bool
	cancel  context.CancelCauseFunc

	followers int        // guarded by Store.mu
	asm       *assembler // guarded by Store.mu; set for Assemble transfers

	mu      sync.Mutex
	changed chan struct{} // closed when something below has changed
	w       *Writer       // once there is something to follow
	have    int64         // may be read
	done    bool          // the machine has the blob
	err     error
}

func (t *transfer) update(change func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	change()
	close(t.changed)
	t.changed = make(chan struct{})
}

// wait returns when enough is true, or the transfer's error once it has failed.
func (t *transfer) wait(ctx context.Context, enough func() bool) error {
	for {
		t.mu.Lock()
		err, ok, changed := t.err, enough(), t.changed
		t.mu.Unlock()
		if err != nil || ok {
			return err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

func (t *transfer) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.w != nil
}

// promote starts to copy a blob from an HDD to an SSD. mu is held.
func (s *Store) promote(p *place) *transfer {
	t := &transfer{digest: p.b.digest, size: p.size, source: p}
	return s.begin(t, func(context.Context) (io.ReadCloser, error) { return s.openPlace(p) })
}

// transferFor gives foreground readers priority while a replica is still
// connecting. Once its writer has space, readers can share it normally.
// A background caller must never keep a foreground transfer alive. mu is held.
func (s *Store) transferFor(digest string, replica bool) *transfer {
	t := s.transfers[digest]
	if t != nil && t.replica && !replica && !t.started() {
		delete(s.transfers, digest)
		t.cancel(errors.New("replica superseded by foreground fetch"))
		return nil
	}
	return t
}

// begin starts a transfer from what get returns. mu is held.
func (s *Store) begin(t *transfer, get func(ctx context.Context) (io.ReadCloser, error)) *transfer {
	ctx, cancel := context.WithCancelCause(s.ctx)
	t.cancel, t.changed = cancel, make(chan struct{})
	s.transfers[t.digest] = t
	s.work.Go(func() {
		defer cancel(nil)
		// Followers learn at once when the transfer is over, even if the source
		// takes no notice of it.
		stop := context.AfterFunc(ctx, func() { s.end(t, context.Cause(ctx)) })
		defer stop()
		err := s.carry(ctx, t, get)
		switch {
		case err != nil && ctx.Err() != nil:
			err = context.Cause(ctx)
		case errors.Is(err, ErrDigest) && t.source != nil:
			intact, corrupt, verifyErr := s.verifyPlace(t.source)
			if s.ctx.Err() != nil || ctx.Err() != nil {
				err = context.Cause(ctx)
			} else if verifyErr != nil {
				if s.quarantinePlace(t.source) {
					s.log.Warn("could not check a blob after a failed copy; quarantining it", "digest", t.digest, "path", t.source.t.path, "error", verifyErr)
				}
				err = errors.Join(err, verifyErr)
			} else if intact {
				s.log.Warn("a copy from the hard disk did not match its digest, but the hard disk copy is intact; leaving it on disk", "digest", t.digest, "path", t.source.t.path)
			} else if !corrupt {
				if s.quarantinePlace(t.source) {
					s.log.Warn("could not confirm a blob after a failed copy; quarantining it", "digest", t.digest, "path", t.source.t.path)
				}
			}
		case errors.Is(err, ErrDigest):
			s.log.Warn("another machine sent wrong content for a blob", "digest", t.digest)
		}
		s.end(t, err)
	})
	return t
}

// end tells the followers how the transfer went. Only the first call counts.
func (s *Store) end(t *transfer, err error) {
	s.mu.Lock()
	if s.transfers[t.digest] == t {
		delete(s.transfers, t.digest)
	}
	s.mu.Unlock()
	t.update(func() {
		if t.done || t.err != nil {
			return
		}
		t.done, t.err = err == nil, err
	})
}

// carry writes what get returns to a disk and makes it a blob.
func (s *Store) carry(ctx context.Context, t *transfer, get func(ctx context.Context) (io.ReadCloser, error)) error {
	silent := time.AfterFunc(s.stall, func() { t.cancel(fmt.Errorf("the source has sent nothing for %s", s.stall)) })
	defer silent.Stop()
	r, err := get(ctx)
	silent.Stop()
	if err != nil {
		return err
	}
	shut := sync.OnceFunc(func() { r.Close() })
	defer shut()
	defer context.AfterFunc(ctx, shut)()

	if err := context.Cause(ctx); err != nil {
		return err
	}
	var w *Writer
	if t.replica {
		w, err = s.createReplica(t.size)
	} else {
		w, err = s.create(t.size, t.source == nil)
	}
	if err != nil {
		return err
	}
	defer w.Abort()
	w.from = t
	t.update(func() { t.w = w })
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	for {
		if t.source == nil { // an HDD may be slow, but it says itself when it fails
			silent.Reset(s.stall)
		}
		n, err := r.Read(*buf)
		silent.Stop()
		if w.end+int64(n) > t.size {
			return ErrDigest
		}
		if _, err := w.Write((*buf)[:n]); err != nil {
			return err
		}
		t.update(func() { t.have = min(w.end, t.size-heldBack) })
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if w.end < t.size && t.source == nil {
		return fmt.Errorf("the source ended after %d of %d bytes: %w", w.end, t.size, io.ErrUnexpectedEOF)
	}
	digest, err := w.finish(w.end)
	if err != nil {
		return err
	}
	if digest != t.digest {
		return ErrDigest
	}
	_, err = w.publish(digest, w.end, t.source != nil)
	return err
}

// follow opens the file that t writes. Without a file and an error t is over, and
// the blob is somewhere else now. The caller has counted itself as a follower.
func (s *Store) follow(ctx context.Context, t *transfer) (*File, error) {
	err := t.wait(ctx, func() bool { return t.w != nil })
	if err == nil {
		r, openErr := t.w.t.root.Open(t.w.file)
		if openErr == nil {
			f := s.file(t.w.t, r, t.size)
			f.from = t
			return f, nil
		}
		err = s.check(t.w.t, openErr)
		if errors.Is(err, fs.ErrNotExist) { // it is just getting its final name
			err = t.wait(ctx, func() bool { return t.done })
		}
	}
	s.leave(t)
	return nil, err
}

// leave ends a transfer that nobody follows any more. One from an HDD of this
// machine goes on: whoever reads a blob in parts would have it start over and
// over again.
func (s *Store) leave(t *transfer) {
	s.mu.Lock()
	t.followers--
	over := t.followers == 0 && t.source == nil
	if over && s.transfers[t.digest] == t {
		delete(s.transfers, t.digest)
	}
	s.mu.Unlock()
	if over {
		t.cancel(errors.New("nobody reads the blob any more"))
	}
}
