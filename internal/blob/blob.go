// Package blob keeps files under their SHA-256 on one or more disks.
//
// New blobs land on the first SSD. What nobody used for a while moves to an HDD,
// if there is one, and comes back to the SSD when somebody needs it.
//
// Each disk, or tier, is a directory. A blob is the file blobs/ab/abcdef…, and
// what is still being written lies in tmp/. After a power failure a file can have
// the right name and size and still the wrong content. That is why a blob's name
// ends in .new until its content has safely reached the disk, and why a blob that
// only has such a name when the store opens is offered after its hash was checked.
package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

var (
	// ErrNotFound means this machine does not have the blob.
	ErrNotFound = errors.New("no such blob")
	// ErrFull means there is no room for the blob, even after dropping others.
	ErrFull = errors.New("there is not enough room")
	// ErrDigest means the content is not what its digest promised.
	ErrDigest = errors.New("the content does not match its digest")
	// errNotRegular means a blob path on disk is not a regular file (for example, a symlink).
	errNotRegular = errors.New("not a regular file")
)

// Options describe the disks.
type Options struct {
	Tiers       []config.Tier
	DemoteAfter time.Duration
	Log         *slog.Logger
	// Space says how full the disk of a directory is. By default it asks the system.
	Space func(dir string) (hostinfo.Disk, error)
}

// Store is safe for concurrent use.
type Store struct {
	o     Options
	log   *slog.Logger
	now   func() time.Time
	stall time.Duration // a source that is silent for longer has failed

	ctx    context.Context // ends all work in the background
	work   sync.WaitGroup
	closed chan struct{} // when the disks were let go
	wake   chan struct{} // capacity 1, for Run
	tiers  []*tier

	// mu guards everything below, blobs and the numbers in tiers. It is never
	// held while a disk works: a tier's own mutex, which is always taken first,
	// keeps its files and what is known about them together.
	mu          sync.Mutex
	stopped     bool
	blobs       map[string]*blob
	transfers   map[string]*transfer
	pendingPins map[string]map[*pendingPin]struct{} // holds on blobs still being verified
	donors      map[[32]byte][]donorLoc             // bounded in-memory chunk donor index
	indexing    map[string]*indexCall               // singleflight background/on-demand recipe indexing
	seq         uint64                              // number of the latest change
	saveGen     uint64                              // incremented on each blob creation or re-save
	changes     []string                            // digests of the latest changes
	diskID      func(dir string) (string, bool)
	conflicted  map[string]bool  // only during start
	unsynced    map[string]int64 // only during start: leftover .new sizes
}

type pendingPin struct {
	digest string
	b      *blob // set under Store.mu when transferred into b.pins
}

// blob is a file on an SSD, an HDD or both.
type blob struct {
	digest   string
	size     int64
	used     time.Time
	saveGen  uint64
	pins     int
	doomed   bool       // to be deleted as soon as nobody pins it
	donors   [][32]byte // chunk digests registered in Store.donors for this blob
	ssd, hdd *place
}

// place is one copy of a blob.
type place struct {
	b        *blob
	t        *tier
	size     int64     // length of this copy on t
	synced   bool      // it survives a power failure and has its final name
	twice    bool      // it has its first name as well, which somebody may have pinned
	verified bool      // its content matched b.digest during this run
	saved    time.Time // the last use as the file itself remembers it, if it does
}

// name is the one to use. Either mu or the tier's own mutex is held.
func (p *place) name() string { return name(p.b.digest, p.synced) }

// names returns all of them, to delete. mu is held.
func (p *place) names() []string {
	if p.twice {
		return []string{name(p.b.digest, true), name(p.b.digest, false)}
	}
	return []string{p.name()}
}

func (b *blob) slot(t *tier) **place {
	if t.hdd {
		return &b.hdd
	}
	return &b.ssd
}

// on returns b's place on t, if there is one. b may be nil.
func (b *blob) on(t *tier) *place {
	if b != nil {
		if p := *b.slot(t); p != nil && p.t == t {
			return p
		}
	}
	return nil
}

func (b *blob) best() *place {
	if b.ssd != nil {
		return b.ssd
	}
	return b.hdd
}

func (b *blob) places() (all []*place) {
	for _, p := range []*place{b.ssd, b.hdd} {
		if p != nil {
			all = append(all, p)
		}
	}
	return all
}

func (b *blob) state() api.BlobState {
	best := b.best()
	return api.BlobState{Digest: b.digest, Size: best.size, Tier: best.t.kind()}
}

// Open looks through the tiers and removes what a crash left behind. It goes on
// without a disk that does not work, or whose directory does not exist. The disks
// belong to the store, and it works on them in the background, until ctx ends.
// Another store can open them after that.
func Open(ctx context.Context, o Options) (*Store, error) {
	s := newStore(o)
	if err := s.start(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Done is closed after all background work has stopped and all tiers are closed.
func (s *Store) Done() <-chan struct{} { return s.closed }

func newStore(o Options) *Store {
	if o.DemoteAfter == 0 {
		o.DemoteAfter = 3 * config.Day
	}
	if o.Space == nil {
		o.Space = hostinfo.Space
	}
	s := &Store{
		o: o, log: o.Log, now: time.Now, stall: 30 * time.Second,
		closed: make(chan struct{}), wake: make(chan struct{}, 1),
		blobs: map[string]*blob{}, transfers: map[string]*transfer{},
		pendingPins: map[string]map[*pendingPin]struct{}{}, seq: 1,
		diskID: diskID,
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s
}

func (s *Store) start(ctx context.Context) error {
	s.ctx = ctx
	var broken error
	for _, c := range s.o.Tiers {
		t, err := s.openTier(ctx, c)
		switch {
		case err == nil:
			s.tiers = append(s.tiers, t)
		case isOneOf(err, diskBroken) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, errBadQuarantine):
			broken = err
			s.log.Error("a disk does not work, going on without it", "path", c.Path, "error", err)
		default:
			s.letGo()
			return err
		}
	}
	s.conflicted = nil
	s.unsynced = nil
	if len(s.tiers) == 0 {
		return errors.Join(errors.New("there is no disk to keep blobs on"), broken)
	}
	for _, t := range s.tiers {
		s.work.Go(func() { s.verify(t) })
	}
	go func() {
		<-ctx.Done()
		s.mu.Lock()
		s.stopped = true
		s.mu.Unlock()
		s.work.Wait()
		for _, t := range s.tiers {
			s.flushQuarantine(t)
		}
		s.letGo()
		close(s.closed)
	}()
	return nil
}

// busy keeps the disks from being let go before work.Done is called. It returns
// false when the store has ended.
func (s *Store) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.work.Add(1)
	}
	return !s.stopped
}

func (s *Store) letGo() {
	for _, t := range s.tiers {
		t.letGo()
	}
}

// name is where a tier keeps a blob.
func name(digest string, synced bool) string {
	hex := strings.TrimPrefix(digest, "sha256:")
	if !synced {
		return "blobs/" + hex[:2] + "/" + hex + ".new"
	}
	return "blobs/" + hex[:2] + "/" + hex
}

// valid keeps everything else out of file names.
func valid(digest string) bool {
	hex, ok := strings.CutPrefix(digest, "sha256:")
	return ok && len(hex) == 64 && strings.Trim(hex, "0123456789abcdef") == ""
}

func (s *Store) quarantineKeyLocked(t *tier, digest string, synced bool, size int64) {
	if t.quarantined == nil {
		t.quarantined = map[quarantineKey]int64{}
	}
	key := quarantineKey{digest: digest, synced: synced}
	if prev, ok := t.quarantined[key]; ok {
		t.held -= prev
	}
	t.quarantined[key] = size
	t.held += size
	t.quarantineDirty = true
}

func (s *Store) clearQuarantinedLocked(t *tier, digest string, synced bool) {
	key := quarantineKey{digest: digest, synced: synced}
	if size, ok := t.quarantined[key]; ok {
		t.held -= size
		delete(t.quarantined, key)
		t.quarantineDirty = true
	}
}

// quarantinePlace removes p from s.blobs without deleting its file from disk,
// keeping its space reserved in t.held and persisted across restarts until it is
// replaced or verified.
func (s *Store) quarantinePlace(p *place) bool {
	t := p.t
	t.mu.Lock()
	s.mu.Lock()
	if p.b.on(t) != p || t.failed.Load() {
		s.mu.Unlock()
		t.mu.Unlock()
		return false
	}
	s.quarantineKeyLocked(t, p.b.digest, p.synced, p.size)
	s.take(p)
	s.mu.Unlock()
	t.mu.Unlock()
	s.saveQuarantine(t)
	return true
}

// put notes that t has a blob now, and when it was used according to the file, or
// zero if the file does not know. It returns nil when another disk of the same
// kind has the blob already, or when t has failed. mu is held.
func (s *Store) put(t *tier, digest string, size int64, used time.Time, synced bool) *place {
	if t.failed.Load() {
		return nil
	}
	b := s.blobs[digest]
	if b != nil && *b.slot(t) != nil {
		return nil
	}
	s.clearQuarantinedLocked(t, digest, synced)
	if b == nil {
		s.saveGen++
		b = &blob{digest: digest, size: size, saveGen: s.saveGen}
		s.blobs[digest] = b
	}
	if pps := s.pendingPins[digest]; len(pps) > 0 {
		for pp := range pps {
			pp.b = b
			b.pins++
		}
		delete(s.pendingPins, digest)
	}
	if used.After(b.used) {
		b.used = used
	}
	slot := b.slot(t)
	if b.ssd == nil {
		s.changed(digest)
	}
	*slot = &place{b: b, t: t, size: size, synced: synced, saved: used}
	t.used += size
	t.blobs++
	return *slot
}

// take forgets one copy of a blob. mu is held.
func (s *Store) take(p *place) {
	delete(p.t.indexQueue, p)
	delete(p.t.settleRetry, p)
	b := p.b
	if b.best() == p {
		s.changed(b.digest)
	}
	*b.slot(p.t) = nil
	p.t.used -= p.size
	p.t.blobs--
	if b.best() == nil {
		s.removeDonorsLocked(b)
		delete(s.blobs, b.digest)
		if t := s.transfers[b.digest]; t != nil && t.source != nil {
			delete(s.transfers, b.digest) // only its present followers still get it
		}
	}
}

// drop removes one copy of a blob if it is still there and ok agrees.
func (s *Store) drop(p *place, ok func() bool) {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	var files []string
	s.mu.Lock()
	if p.b.on(p.t) == p && ok() {
		files = p.names()
		s.take(p)
	}
	s.mu.Unlock()
	s.remove(p.t, files...)
	if len(files) > 0 {
		s.removeManifest(p.t, p.b.digest)
	}
}

// find says where a blob can be read: from p, or behind the transfer that brings
// it. A blob that only an HDD has starts its way to an SSD, unless stay is set.
// mu is held.
func (s *Store) find(digest string, stay bool) (b *blob, p *place, t *transfer) {
	b, t = s.blobs[digest], s.transfers[digest]
	if b != nil {
		b.used = s.now()
	}
	switch {
	case b != nil && b.ssd != nil:
		return b, b.ssd, nil
	case t != nil && !stay && (t.source != nil || t.started()):
		return b, nil, t
	case b == nil:
		return nil, nil, nil
	case t == nil && !stay && !s.stopped && len(s.disks(false)) > 0:
		return b, nil, s.promote(b.hdd)
	}
	return b, b.hdd, nil
}

// Open returns a blob, or ErrNotFound. It counts as a use.
func (s *Store) Open(digest string) (*File, error) {
	return s.OpenContext(context.Background(), digest)
}

// nextPlace returns p if it has not already failed during this lookup, or
// another copy of b that has not failed yet. mu is held.
func nextPlace(b *blob, p *place, failed map[*place]bool) *place {
	if p != nil && !failed[p] {
		return p
	}
	if b == nil {
		return nil
	}
	for _, alt := range b.places() {
		if !failed[alt] {
			return alt
		}
	}
	return nil
}

// OpenContext is like Open but lets a caller stop waiting for a transfer.
// A local promotion may continue for other readers.
func (s *Store) OpenContext(ctx context.Context, digest string) (*File, error) {
	var firstErr error
	var failed map[*place]bool
	for stay := false; ; {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		b, p, t := s.find(digest, stay)
		if t == nil {
			p = nextPlace(b, p, failed)
		}
		if t != nil {
			t.followers++
		}
		s.mu.Unlock()
		if t != nil {
			f, err := s.follow(ctx, t)
			if f != nil || err != nil && (b == nil || ctx.Err() != nil) {
				return f, err
			}
			stay = err != nil // reading from the HDD is slow, but it works
			continue
		}
		if p == nil {
			if firstErr != nil {
				return nil, firstErr
			}
			return nil, ErrNotFound
		}
		f, err := s.openPlace(p)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, errNotRegular) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) && !isOneOf(err, diskBroken) {
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = map[*place]bool{}
			}
			failed[p] = true
			stay = true
		}
		// That copy is out or unreadable, but there may be another one.
	}
}

// OpenDirect returns a blob from its current local disk without promoting it to
// an SSD or following a transfer, or ErrNotFound. It counts as a use.
func (s *Store) OpenDirect(digest string) (*File, error) {
	var firstErr error
	var failed map[*place]bool
	for {
		s.mu.Lock()
		b, p, _ := s.find(digest, true)
		p = nextPlace(b, p, failed)
		s.mu.Unlock()
		if p == nil {
			if firstErr != nil {
				return nil, firstErr
			}
			return nil, ErrNotFound
		}
		f, err := s.openPlace(p)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, errNotRegular) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) && !isOneOf(err, diskBroken) {
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = map[*place]bool{}
			}
			failed[p] = true
		}
		// That copy is out or unreadable, but there may be another one.
	}
}

// openPlace opens one copy of a blob.
func (s *Store) openPlace(p *place) (*File, error) {
	for range maxVerifyAttempts {
		s.mu.Lock()
		if p.b.on(p.t) != p || p.t.failed.Load() {
			s.mu.Unlock()
			return nil, fs.ErrNotExist
		}
		file, size := p.name(), p.size
		s.mu.Unlock()
		linfo, lerr := p.t.root.Lstat(file)
		if lerr == nil && !linfo.Mode().IsRegular() {
			s.quarantinePlace(p)
			return nil, fmt.Errorf("blob %s is %w", file, errNotRegular)
		}
		if lerr == nil {
			f, err := p.t.root.Open(file)
			if err == nil {
				info, statErr := f.Stat()
				if statErr != nil {
					_ = f.Close()
					return nil, s.check(p.t, statErr)
				}
				if !info.Mode().IsRegular() {
					_ = f.Close()
					s.quarantinePlace(p)
					return nil, fmt.Errorf("blob %s is %w", file, errNotRegular)
				}
				if !os.SameFile(linfo, info) {
					_ = f.Close()
					continue
				}
				return s.file(p.t, f, size), nil
			}
			lerr = err
		}
		retry, err := s.recheckOpenError(p, file, lerr)
		if !retry {
			return nil, err
		}
	}
	return nil, fmt.Errorf("blob %s kept changing while being opened", p.b.digest)
}

// recheckOpenError inspects p after Lstat or Open on file failed with lerr.
// It returns retry=true only when openPlace should retry under p's current name.
func (s *Store) recheckOpenError(p *place, file string, lerr error) (retry bool, err error) {
	if !errors.Is(lerr, fs.ErrNotExist) && !errors.Is(lerr, fs.ErrPermission) {
		return false, s.check(p.t, lerr)
	}
	p.t.mu.Lock()
	s.mu.Lock()
	if p.b.on(p.t) != p || p.t.failed.Load() {
		s.mu.Unlock()
		p.t.mu.Unlock()
		return false, fs.ErrNotExist
	}
	curName := p.name()
	s.mu.Unlock()
	if errors.Is(lerr, fs.ErrPermission) && curName == file {
		p.t.mu.Unlock()
		return false, s.check(p.t, lerr)
	}
	curInfo, curErr := p.t.root.Lstat(curName)
	if errors.Is(curErr, fs.ErrNotExist) {
		s.mu.Lock()
		if p.b.on(p.t) == p {
			s.take(p)
		}
		s.mu.Unlock()
		p.t.mu.Unlock()
		return false, s.check(p.t, curErr)
	}
	p.t.mu.Unlock()
	if curErr != nil {
		return false, s.check(p.t, curErr)
	}
	if !curInfo.Mode().IsRegular() {
		s.quarantinePlace(p)
		return false, fmt.Errorf("blob %s is %w", curName, errNotRegular)
	}
	return true, nil
}

// missing says whether a blob's file is gone because somebody removed it by hand,
// and forgets it then. It waits for a change of the name that is going on.
func (s *Store) missing(p *place) bool {
	p.t.mu.Lock()
	defer p.t.mu.Unlock()
	if _, err := p.t.root.Lstat(p.name()); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.b.on(p.t) == p {
		s.take(p)
	}
	return true
}

// checkPinPlace checks that p still belongs to s.blobs and refers to a regular
// file on disk, returning its absolute path. Missing files are dropped and
// return fs.ErrNotExist; non-regular files are quarantined and return an error
// wrapping errNotRegular.
func (s *Store) checkPinPlace(p *place) (string, error) {
	t := p.t
	t.mu.Lock()
	s.mu.Lock()
	if p.b.on(t) != p || t.failed.Load() {
		s.mu.Unlock()
		t.mu.Unlock()
		return "", fs.ErrNotExist
	}
	file := p.name()
	s.mu.Unlock()
	info, err := t.root.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		s.mu.Lock()
		if p.b.on(t) == p {
			s.take(p)
		}
		s.mu.Unlock()
		t.mu.Unlock()
		return "", fs.ErrNotExist
	}
	if err != nil {
		t.mu.Unlock()
		return "", s.check(t, err)
	}
	if !info.Mode().IsRegular() {
		s.mu.Lock()
		quarantined := p.b.on(t) == p && !t.failed.Load()
		if quarantined {
			s.quarantineKeyLocked(t, p.b.digest, p.synced, p.size)
			s.take(p)
		}
		s.mu.Unlock()
		t.mu.Unlock()
		if quarantined {
			s.saveQuarantine(t)
		}
		return "", fmt.Errorf("blob %s is %w", file, errNotRegular)
	}
	full := filepath.Join(t.path, filepath.FromSlash(file))
	t.mu.Unlock()
	return full, nil
}

// Pin returns the path of a blob, on an SSD if this machine has one, and keeps
// the blob there until release is called. It is how VMs get files. The name of the
// file does not say what is in it. After a crash Pin waits until the content of a
// blob is checked.
func (s *Store) Pin(ctx context.Context, digest string) (path string, release func(), err error) {
	var firstErr error
	var failed map[*place]bool
	for stay := false; ; {
		s.mu.Lock()
		b, p, t := s.find(digest, stay)
		if t == nil {
			p = nextPlace(b, p, failed)
		}
		if b != nil {
			b.pins++
		}
		if t != nil {
			t.followers++
		}
		var checked <-chan struct{}
		if b == nil && t == nil {
			checked = s.leftover(digest)
		}
		s.mu.Unlock()
		if b == nil && t == nil {
			if firstErr != nil && checked == nil {
				return "", nil, firstErr
			}
			if checked != nil {
				select {
				case <-checked:
					continue
				case <-ctx.Done():
					return "", nil, context.Cause(ctx)
				}
			}
			return "", nil, ErrNotFound
		}
		if t != nil {
			err := t.wait(ctx, func() bool { return t.done })
			s.leave(t)
			if b == nil {
				if err != nil {
					return "", nil, err
				}
				continue // it has just arrived
			}
			if ctx.Err() != nil {
				s.unpin(b)
				return "", nil, ctx.Err()
			}
			s.mu.Lock()
			p = nextPlace(b, b.best(), failed) // still on the HDD if the SSD has no room
			s.mu.Unlock()
			if p == nil && err != nil {
				s.unpin(b)
				return "", nil, err
			}
		}
		if p == nil {
			s.unpin(b)
			if firstErr != nil && len(failed) > 0 {
				return "", nil, firstErr
			}
			continue
		}
		// The file keeps this name from now on, because the blob is pinned.
		path, err := s.checkPinPlace(p)
		if err != nil {
			s.unpin(b)
			if errors.Is(err, fs.ErrNotExist) || isOneOf(err, diskBroken) {
				continue
			}
			if errors.Is(err, errNotRegular) {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = map[*place]bool{}
			}
			failed[p] = true
			stay = true
			continue
		}
		return path, sync.OnceFunc(func() { s.unpin(b) }), nil
	}
}

// PinLocal keeps a blob on its current disk until release is called, without
// promoting it to an SSD or following a transfer. Like Pin, it waits for any
// pending verification of the digest to finish.
func (s *Store) PinLocal(ctx context.Context, digest string) (release func(), err error) {
	var firstErr error
	var failed map[*place]bool
	for {
		s.mu.Lock()
		b, p, _ := s.find(digest, true)
		p = nextPlace(b, p, failed)
		if b != nil {
			b.pins++
		}
		var checked <-chan struct{}
		if b == nil {
			checked = s.leftover(digest)
		}
		s.mu.Unlock()
		if b == nil {
			if firstErr != nil && checked == nil {
				return nil, firstErr
			}
			if checked != nil {
				select {
				case <-checked:
					continue
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
			}
			return nil, ErrNotFound
		}
		if p == nil {
			s.unpin(b)
			if firstErr != nil && len(failed) > 0 {
				return nil, firstErr
			}
			continue
		}
		if _, err := s.checkPinPlace(p); err != nil {
			s.unpin(b)
			if errors.Is(err, fs.ErrNotExist) || isOneOf(err, diskBroken) {
				continue
			}
			if errors.Is(err, errNotRegular) {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			if failed == nil {
				failed = map[*place]bool{}
			}
			failed[p] = true
			continue
		}
		return sync.OnceFunc(func() { s.unpin(b) }), nil
	}
}

// Hold keeps a blob that is already loaded or waiting to be verified on its
// current disk until release is called, without promoting it or evicting other
// blobs. It returns nil when the blob is neither loaded nor being verified.
func (s *Store) Hold(digest string) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.blobs[digest]; b != nil {
		b.pins++
		return sync.OnceFunc(func() { s.unpin(b) })
	}
	if s.leftover(digest) == nil {
		return nil
	}
	pp := &pendingPin{digest: digest}
	if s.pendingPins[digest] == nil {
		s.pendingPins[digest] = map[*pendingPin]struct{}{}
	}
	s.pendingPins[digest][pp] = struct{}{}
	return sync.OnceFunc(func() { s.releasePendingPin(pp) })
}

func (s *Store) releasePendingPin(pp *pendingPin) {
	s.mu.Lock()
	b := pp.b
	if b == nil {
		if pps := s.pendingPins[pp.digest]; pps != nil {
			delete(pps, pp)
			if len(pps) == 0 {
				delete(s.pendingPins, pp.digest)
			}
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.unpin(b)
}

func (s *Store) unpin(b *blob) {
	s.mu.Lock()
	b.pins--
	b.used = s.now()
	free, doomed := b.pins == 0, b.doomed
	if free && !doomed {
		for _, p := range b.places() {
			s.settleLater(p)
		}
	}
	s.mu.Unlock()
	if free && doomed {
		s.bury(b)
	}
}

// Fetch returns a blob that this machine may not have yet. get opens its content
// somewhere else. Everyone who asks for the same blob shares one transfer, and
// each File can be read while the transfer goes on. The end of the content is
// only handed out once the digest has been checked.
//
// ctx only bounds the wait for the transfer to start. The context that get
// receives ends with the transfer, which is when the last File is closed, or when
// the source sends nothing for half a minute. What get returns is closed then,
// even if a Read is going on.
func (s *Store) Fetch(ctx context.Context, digest string, size int64, get func(ctx context.Context) (io.ReadCloser, error)) (*File, error) {
	return s.fetch(ctx, digest, size, false, get)
}

// FetchReplica is like Fetch for a background replica. It never evicts
// existing blobs, never falls through from SSD tiers to HDD tiers, and
// reserves space on the roomiest eligible tier that still keeps at least 20%
// free capacity (counting held in-flight bytes).
func (s *Store) FetchReplica(ctx context.Context, digest string, size int64, get func(ctx context.Context) (io.ReadCloser, error)) (*File, error) {
	return s.fetch(ctx, digest, size, true, get)
}

func (s *Store) fetch(ctx context.Context, digest string, size int64, replica bool, get func(ctx context.Context) (io.ReadCloser, error)) (*File, error) {
	if !valid(digest) || size < 0 {
		return nil, errors.New("cannot fetch " + digest + ": not a blob's digest and size")
	}
	for {
		var f *File
		var err error
		if replica {
			if err = context.Cause(ctx); err != nil {
				return nil, err
			}
			f, err = s.OpenDirect(digest)
		} else {
			f, err = s.OpenContext(ctx, digest)
		}
		if !errors.Is(err, ErrNotFound) {
			return f, err
		}
		s.mu.Lock()
		t := s.transferFor(digest, replica)
		switch {
		case s.stopped:
			s.mu.Unlock()
			return nil, context.Cause(s.ctx)
		case s.blobs[digest] != nil:
			s.mu.Unlock()
			continue
		case t == nil:
			t = s.begin(&transfer{digest: digest, size: size, replica: replica}, get)
		case replica && !t.replica:
			// Wait for publication without becoming a follower. If the
			// foreground caller leaves, retry under the replica policy.
			s.mu.Unlock()
			_ = t.wait(ctx, func() bool { return t.done })
			continue
		}
		t.followers++
		s.mu.Unlock()
		if f, err := s.follow(ctx, t); f != nil || err != nil {
			return f, err
		}
	}
}

// SaveGen returns the current save generation counter. Any blob created or
// re-saved after a call to SaveGen has a generation strictly greater than the
// returned value.
func (s *Store) SaveGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveGen
}

// Delete drops blobs. Pinned ones go once they are released.
func (s *Store) Delete(digests ...string) {
	s.deleteMatching(digests, func(*blob) bool { return true })
}

// DeleteIfUnchanged drops blobs that have not been created or re-saved after
// gen. Pinned ones that qualify go once they are released unless re-saved
// before then.
func (s *Store) DeleteIfUnchanged(gen uint64, digests ...string) {
	s.deleteMatching(digests, func(b *blob) bool { return b.saveGen <= gen })
}

func (s *Store) deleteMatching(digests []string, ok func(*blob) bool) {
	for _, d := range digests {
		s.mu.Lock()
		b := s.blobs[d]
		if b != nil && ok(b) {
			b.doomed = true
		} else {
			b = nil
		}
		s.mu.Unlock()
		if b != nil {
			s.bury(b)
		}
	}
}

// bury removes a doomed blob unless somebody pins it.
func (s *Store) bury(b *blob) {
	s.mu.Lock()
	places := b.places()
	s.mu.Unlock()
	for _, p := range places {
		s.drop(p, func() bool { return b.doomed && b.pins == 0 })
	}
}

// Changes older than this many are only visible in the list of all blobs.
const keptChanges = 4096

// changed notes that a blob came, went or moved. mu is held.
func (s *Store) changed(digest string) {
	s.seq++
	if len(s.changes) == 2*keptChanges {
		s.changes = append(s.changes[:0], s.changes[keptChanges:]...)
	}
	s.changes = append(s.changes, digest)
}

// Changes returns the blobs that came or moved and the digests that went after
// the change numbered since, and the number of the latest change. When full is
// set, blobs is everything there is.
func (s *Store) Changes(since uint64) (latest uint64, blobs []api.BlobState, removed []string, full bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if missed := s.seq - since; since > 0 && since <= s.seq && missed <= uint64(len(s.changes)) {
		seen := map[string]bool{}
		for _, d := range s.changes[len(s.changes)-int(missed):] {
			if seen[d] {
				continue
			}
			seen[d] = true
			if b := s.blobs[d]; b != nil {
				blobs = append(blobs, b.state())
			} else {
				removed = append(removed, d)
			}
		}
		return s.seq, blobs, removed, false
	}
	for _, b := range s.blobs {
		blobs = append(blobs, b.state())
	}
	return s.seq, blobs, nil, true
}

// Idle returns how much of the disk that dir is on belongs to blobs that nobody
// is using. Run drops them as soon as something else needs the room.
func (s *Store) Idle(dir string) (n int64) {
	dirID, ok := s.diskID(dir)
	if !ok {
		return 0
	}
	var here []*tier
	for _, t := range s.tiers {
		if !t.failed.Load() {
			if id, ok := s.diskID(t.path); ok && id == dirID {
				here = append(here, t)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.blobs {
		for _, p := range b.places() {
			if b.pins == 0 && slices.Contains(here, p.t) {
				n += p.size
			}
		}
	}
	return n
}

// Space says how full the disk of dir is. What Idle returns counts as free.
func (s *Store) Space(dir string) (hostinfo.Disk, error) {
	d, err := s.o.Space(dir)
	if err != nil {
		return d, err
	}
	idle := s.Idle(dir)
	if d.Total > 0 {
		d.Free = min(d.Free, d.Total)
		if d.Free >= 0 && idle > d.Total-d.Free {
			d.Free = d.Total
		} else {
			d.Free = min(d.Free+idle, d.Total)
		}
	} else {
		d.Free += idle
	}
	return d, nil
}

// sameDisk reports whether two directories share their free space using platform
// disk identity. It returns false when either identity cannot be determined.
func (s *Store) sameDisk(a, b string) bool {
	idA, okA := s.diskID(a)
	if !okA {
		return false
	}
	idB, okB := s.diskID(b)
	return okB && idA == idB
}

// Tiers reports the fill level.
func (s *Store) Tiers() []api.TierState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []api.TierState
	for _, t := range s.tiers {
		all = append(all, api.TierState{Kind: t.kind(), Path: t.path, Capacity: t.limit, Used: t.used, Blobs: t.blobs})
	}
	return all
}
