package blob

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

const (
	// Content is read, hashed and copied in pieces of this size.
	chunk = 1 << 20
	// Room for a blob of unknown size is reserved in steps between these.
	minStep, maxStep = 4 << 20, 256 << 20
	// A blob with more holes than this while it is being written is refused.
	maxSpans = 1 << 14
)

var buffers = sync.Pool{New: func() any { b := make([]byte, chunk); return &b }}

var errOver = errors.New("the blob was committed or aborted already")

// Create starts a new blob. size is how much is going to be written, or 0 when
// that is not known. It fails with ErrFull when no tier can take that much.
func (s *Store) Create(size int64) (*Writer, error) {
	switch {
	case size < 0:
		return nil, fmt.Errorf("a blob cannot have %d bytes", size)
	case size == 0:
		size = minStep
	}
	return s.create(size, true)
}

// create starts a blob on the first disk that has room for size bytes, or can
// make some, and on an SSD if possible.
func (s *Store) create(size int64, hdds bool) (*Writer, error) {
	kinds := [][]*tier{s.disks(false)}
	if hdds {
		kinds = append(kinds, s.disks(true))
	}
	for _, disks := range kinds {
		for _, evict := range []bool{false, true} {
			for _, t := range disks {
				w, err := s.newWriter(t, size, evict)
				if err == nil || !errors.Is(err, ErrFull) && !isOneOf(err, diskBroken) {
					return w, err
				}
			}
		}
	}
	return nil, fmt.Errorf("%w: %s are needed, but no disk of the cache can take more than %s", ErrFull, config.Bytes(size), config.Bytes(s.most()))
}

// replicaDisks returns the healthy tiers eligible for background replicas:
// SSD tiers whenever any SSD tier is configured (even if currently failed),
// otherwise HDD tiers. Matches api.ReplicaTargetMaxSize.
func (s *Store) replicaDisks() []*tier {
	hasSSD := false
	for _, t := range s.tiers {
		if !t.hdd {
			hasSSD = true
			break
		}
	}
	return s.disks(!hasSSD)
}

func (s *Store) replicaRoom(t *tier) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := s.measure(t); err != nil {
		return -1, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.failed.Load() {
		return -1, ErrFull
	}
	return t.replicaHeadroom(), nil
}

// HasReplicaHeadroom checks current free space and outstanding reservations
// before contacting a peer. The writer rechecks when reserving that space.
func (s *Store) HasReplicaHeadroom(size int64) bool {
	if size < 0 {
		return false
	}
	for _, t := range s.replicaDisks() {
		if room, err := s.replicaRoom(t); err == nil && room >= size {
			return true
		}
	}
	return false
}

// createReplica starts a background replica writer on the roomiest eligible
// tier that retains at least 20% free capacity without evicting existing blobs
// or falling through from SSD tiers to HDD tiers.
func (s *Store) createReplica(size int64) (*Writer, error) {
	disks := s.replicaDisks()
	if len(disks) == 0 {
		return nil, fmt.Errorf("%w: %s are needed for a background replica while keeping 20%% free", ErrFull, config.Bytes(size))
	}
	type candidate struct {
		t    *tier
		room int64
	}
	var cands []candidate
	for _, t := range disks {
		room, err := s.replicaRoom(t)
		if err != nil {
			if !errors.Is(err, ErrFull) && !isOneOf(err, diskBroken) {
				return nil, err
			}
			continue
		}
		if room >= size {
			cands = append(cands, candidate{t: t, room: room})
		}
	}
	slices.SortStableFunc(cands, func(a, b candidate) int {
		return cmp.Compare(b.room, a.room)
	})
	for _, c := range cands {
		w, err := s.newWriterWith(c.t, size, false, true)
		if err == nil || !errors.Is(err, ErrFull) && !isOneOf(err, diskBroken) {
			return w, err
		}
	}
	return nil, fmt.Errorf("%w: %s are needed for a background replica while keeping 20%% free", ErrFull, config.Bytes(size))
}

func (s *Store) newWriter(t *tier, size int64, evict bool) (*Writer, error) {
	return s.newWriterWith(t, size, evict, false)
}

func (s *Store) newWriterWith(t *tier, size int64, evict, replica bool) (*Writer, error) {
	if !s.busy() { // until release
		return nil, context.Cause(s.ctx)
	}
	w := &Writer{s: s, t: t, replica: replica, file: fmt.Sprintf("tmp/blob-%016x", rand.Uint64()), sum: sha256.New(), hashing: make(chan struct{})}
	w.more = sync.NewCond(&w.mu)
	f, err := t.root.OpenFile(w.file, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	w.f = f
	s.work.Go(w.hash)
	w.mu.Lock()
	w.quit = context.AfterFunc(s.ctx, w.Abort)
	w.mu.Unlock()
	if err != nil {
		err = s.check(t, err)
	} else {
		err = s.hold(w, size, evict)
	}
	if err != nil {
		w.Abort()
		return nil, err
	}
	w.room = size
	return w, nil
}

// Writer receives one new blob. WriteAt may be called for any part in any order
// and at the same time. Every byte is written once.
type Writer struct {
	s        *Store
	t        *tier
	f        *os.File
	file     string    // the name of f below t
	from     *transfer // that writes, or nil
	replica  bool      // keep 20% free and never evict
	end      int64     // of what Write appended
	onPrefix func(int64)

	growing sync.Mutex
	hashing chan struct{} // closed when sum does not change any more
	sum     hash.Hash
	hashed  int64

	// Guarded by Store.mu, like the numbers of the tier they are part of.
	reserved int64
	unseen   int64
	released bool

	mu    sync.Mutex
	more  *sync.Cond  // there is more to hash, or nothing more will come
	quit  func() bool // forgets about the end of the store
	spans []span      // sorted; neighbours that are written are one
	room  int64       // f may grow to this size
	last  bool        // no more writes
	over  bool        // committed or aborted
	err   error       // the first one; the blob cannot be committed any more
}

// span is a part of a blob that is written or being written.
type span struct {
	off, end int64
	done     bool
}

// Write appends to the blob.
func (w *Writer) Write(p []byte) (int, error) {
	n, err := w.WriteAt(p, w.end)
	w.end += int64(n)
	return n, err
}

func (w *Writer) WriteAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.claim(off, off+int64(len(p))); err != nil {
		return 0, err
	}
	n, err := w.f.WriteAt(p, off)
	return n, w.wrote(off, err)
}

// claim makes sure that the bytes from off to end belong to one call only, and
// that there is room for them.
func (w *Writer) claim(off, end int64) error {
	w.mu.Lock()
	i := sort.Search(len(w.spans), func(i int) bool { return w.spans[i].end > off })
	switch {
	case w.err != nil:
	case w.last || w.over:
		w.err = errOver
	case off < 0 || end < off:
		w.err = fmt.Errorf("a blob has no byte %d", off)
	case i < len(w.spans) && w.spans[i].off < end:
		w.err = fmt.Errorf("byte %d of the blob was written twice", max(off, w.spans[i].off))
	case len(w.spans) == maxSpans:
		w.err = errors.New("the parts of the blob are too small and too far apart")
	default:
		w.spans = slices.Insert(w.spans, i, span{off: off, end: end})
	}
	err, short := w.err, end > w.room
	w.mu.Unlock()
	if err == nil && short {
		if err = w.grow(end); err != nil {
			return w.wrote(off, err)
		}
	}
	return err
}

// wrote ends a call that claimed the bytes from off on.
func (w *Writer) wrote(off int64, err error) error {
	err = w.s.check(w.t, err)
	w.mu.Lock()
	if err != nil {
		if w.err == nil {
			w.err = err
		}
		w.mu.Unlock()
		return err
	}
	i := sort.Search(len(w.spans), func(i int) bool { return w.spans[i].off >= off })
	w.spans[i].done = true
	w.join(i)
	w.join(i - 1)
	p := w.prefix()
	if p-w.hashed >= chunk {
		w.more.Broadcast()
	}
	cb := w.onPrefix
	w.mu.Unlock()
	if cb != nil {
		cb(p)
	}
	return nil
}

// Prefix returns the contiguous byte count written from offset 0 so far.
func (w *Writer) Prefix() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prefix()
}

// join makes the spans i and i+1 one if nothing is missing in between.
func (w *Writer) join(i int) {
	if i < 0 || i+1 == len(w.spans) {
		return
	}
	if a, b := &w.spans[i], w.spans[i+1]; a.done && b.done && a.end == b.off {
		a.end = b.end
		w.spans = slices.Delete(w.spans, i+1, i+2)
	}
}

// prefix is how much is there from the start without a hole.
func (w *Writer) prefix() int64 {
	if len(w.spans) == 0 || w.spans[0].off > 0 || !w.spans[0].done {
		return 0
	}
	return w.spans[0].end
}

// grow reserves room up to end when the size of the blob was not known.
func (w *Writer) grow(end int64) error {
	w.growing.Lock()
	defer w.growing.Unlock()
	w.mu.Lock()
	room := w.room
	w.mu.Unlock()
	if end <= room {
		return nil
	}
	// Each step doubles the room, so that there are few of them.
	step := max(end-room, min(max(room, minStep), maxStep))
	if err := w.s.hold(w, step, false); err != nil {
		if !errors.Is(err, ErrFull) {
			return err
		}
		if w.replica {
			if end-room < step {
				step = end - room
				err = w.s.hold(w, step, false)
			}
		} else {
			err = w.s.hold(w, step, true)
			if errors.Is(err, ErrFull) {
				step = end - room
				err = w.s.hold(w, step, true)
			}
		}
		if err != nil {
			return err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.room = room + step
	return nil
}

// hash follows the writers and reads back everything before the first hole, so
// that a commit does not have to wait for more than the tail. What was just
// written is still in memory.
func (w *Writer) hash() {
	defer close(w.hashing)
	for {
		w.mu.Lock()
		for w.prefix()-w.hashed < chunk && !w.last && !w.over && w.err == nil {
			w.more.Wait()
		}
		n := min(w.prefix()-w.hashed, chunk)
		stop := n == 0 || w.over || w.err != nil
		w.mu.Unlock()
		if stop {
			return
		}
		buf := buffers.Get().(*[]byte)
		_, err := w.f.ReadAt((*buf)[:n], w.hashed)
		w.sum.Write((*buf)[:n])
		buffers.Put(buf)
		err = w.s.check(w.t, err)
		w.mu.Lock()
		w.hashed += n
		if w.err == nil {
			w.err = err
		}
		w.mu.Unlock()
	}
}

// Commit finishes a blob of size bytes, all of which must have been written, and
// makes it available. A blob that is there already is kept.
func (w *Writer) Commit(size int64) (api.BlobState, error) {
	defer w.Abort()
	digest, err := w.finish(size)
	if err != nil {
		return api.BlobState{}, err
	}
	return w.publish(digest, size, false)
}

// finish waits for the digest of the whole content, which has to have size bytes.
func (w *Writer) finish(size int64) (digest string, err error) {
	w.mu.Lock()
	have := w.prefix()
	switch {
	case w.err != nil:
	case w.last || w.over:
		w.err = errOver
	case have < size:
		w.err = fmt.Errorf("the blob is not complete: it should have %d bytes, but byte %d was not written", size, have)
	case have > size || len(w.spans) > 1:
		w.err = fmt.Errorf("the blob should have %d bytes, but more were written", size)
	}
	w.last = true
	w.more.Broadcast()
	w.mu.Unlock()
	<-w.hashing
	w.mu.Lock()
	err = w.err
	w.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err := w.f.Truncate(size); err != nil { // more may be reserved
		return "", w.s.check(w.t, err)
	}
	return "sha256:" + hex.EncodeToString(w.sum.Sum(nil)), nil
}

// publish makes the file a blob, unless the machine has the content in an equally
// good place already. A copy from one disk to another is not needed either once
// the blob was deleted. On an HDD such a copy is synced before it gets here, so it
// has its final name from the start.
func (w *Writer) publish(digest string, size int64, copied bool) (api.BlobState, error) {
	if !w.stop(nil) {
		return api.BlobState{}, errOver
	}
	return w.publishStopped(digest, size, copied, nil, nil)
}

func (w *Writer) publishStopped(digest string, size int64, copied bool, recipeRaw []byte, recipeDescs []ChunkDesc) (api.BlobState, error) {
	// Keep the tier open through quarantine persistence, after release has
	// given back the writer's space and dropped the tier lock.
	defer w.s.work.Done()
	s, t := w.s, w.t
	needed := func() bool {
		b := s.blobs[digest]
		switch {
		case b == nil:
			return !copied
		case *b.slot(t) != nil:
			return false
		case copied:
			return !b.doomed
		}
		return !t.hdd
	}
	checkExisting := func() *place {
		b := s.blobs[digest]
		if b == nil || (copied && b.doomed) {
			return nil
		}
		if p := *b.slot(t); p != nil {
			return p
		}
		if !copied && t.hdd {
			return b.best()
		}
		return nil
	}
	synced := copied && t.hdd
	file, rest := name(digest, synced), w.file

	// A copy previously verified by this process may have changed on disk.
	// Check the copy that would make us discard the new file, then confirm
	// it is still the same place after reacquiring the locks.
	var checked *place
	var keep bool
	for {
		t.mu.Lock()
		s.mu.Lock()
		existing := checkExisting()
		keep = needed()
		s.mu.Unlock()
		if existing == nil || existing == checked {
			break
		}
		t.mu.Unlock()
		intact, _, verifyErr := s.verifyPlace(existing)
		if s.ctx.Err() != nil {
			t.mu.Lock()
			w.release(rest)
			t.mu.Unlock()
			return api.BlobState{}, context.Cause(s.ctx)
		}
		if verifyErr != nil {
			if s.quarantinePlace(existing) {
				s.log.Warn("could not check an existing blob before replacing it; quarantining it", "digest", digest, "path", existing.t.path, "error", verifyErr)
			}
		} else if intact {
			checked = existing
		}
	}
	var err error
	if keep {
		if err = t.root.Mkdir(path.Dir(file), 0o700); err == nil || errors.Is(err, fs.ErrExist) {
			err = t.root.Rename(w.file, file)
		}
		if err == nil {
			rest = file
		}
	}
	var used time.Time
	if !copied {
		used = s.now()
	}
	s.mu.Lock()
	// Another disk may have got the blob meanwhile, or somebody deleted it.
	var p *place
	if keep && err == nil {
		// Rename replaced this path, even if a different disk won the race.
		s.clearQuarantinedLocked(t, digest, synced)
		if needed() {
			p = s.put(t, digest, size, used, synced)
			if p != nil {
				p.verified = true
				if p.b.best() == p {
					p.b.size = size
				}
			}
		}
	}
	b := s.blobs[digest]
	if b != nil && !copied {
		b.used = used
		b.doomed = false
		if !keep || err == nil {
			s.saveGen++
			b.saveGen = s.saveGen
		}
	}
	if p != nil {
		rest = ""
		s.settleLater(p)
		if len(recipeDescs) > 0 {
			s.registerDonorsLocked(digest, recipeDescs)
		} else if !copied && !s.stopped && size >= MinChunkedBlob {
			// settleAll starts the scan after flushing pending writes.
			if t.indexQueue == nil {
				t.indexQueue = make(map[*place]struct{})
			}
			t.indexQueue[p] = struct{}{}
		}
	}
	var state api.BlobState
	if b != nil {
		state = b.state()
	} else if !copied && err == nil {
		err = ErrFull // the disk has failed
	}
	if w.from != nil && s.transfers[digest] == w.from {
		delete(s.transfers, digest)
	}
	s.mu.Unlock()
	w.release(rest)
	t.mu.Unlock()
	s.saveQuarantine(t)
	return state, s.check(t, err)
}

// Abort drops the blob. After Commit it does nothing.
func (w *Writer) Abort() {
	if w.stop(errOver) {
		defer w.s.work.Done()
		w.t.mu.Lock()
		defer w.t.mu.Unlock()
		w.release(w.file)
	}
}

// stop ends all work on w. It returns true once: whoever gets that deals with the
// file.
func (w *Writer) stop(err error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.over {
		return false
	}
	w.over = true
	if w.err == nil {
		w.err = err
	}
	w.more.Broadcast()
	w.quit()
	return true
}

// release gives back what was reserved and deletes a file that is not a blob. t.mu
// is held.
func (w *Writer) release(file string) {
	w.f.Close()
	if file != "" {
		w.s.remove(w.t, file)
	}
	w.s.mu.Lock()
	w.t.held -= w.reserved
	w.t.unseen -= w.unseen
	w.released = true
	w.s.mu.Unlock()
}
