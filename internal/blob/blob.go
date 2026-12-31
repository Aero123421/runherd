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
	"io"
	"io/fs"
	"log/slog"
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
	mu        sync.Mutex
	stopped   bool
	blobs     map[string]*blob
	transfers map[string]*transfer
	seq       uint64   // number of the latest change
	changes   []string // digests of the latest changes
}

// blob is a file on an SSD, an HDD or both.
type blob struct {
	digest   string
	size     int64
	used     time.Time
	pins     int
	doomed   bool // to be deleted as soon as nobody pins it
	ssd, hdd *place
}

// place is one copy of a blob.
type place struct {
	b      *blob
	t      *tier
	synced bool      // it survives a power failure and has its final name
	twice  bool      // it has its first name as well, which somebody may have pinned
	saved  time.Time // the last use as the file itself remembers it, if it does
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
	return api.BlobState{Digest: b.digest, Size: b.size, Tier: b.best().t.kind()}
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
		blobs: map[string]*blob{}, transfers: map[string]*transfer{}, seq: 1,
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
		case isOneOf(err, diskBroken) || errors.Is(err, fs.ErrNotExist):
			broken = err
			s.log.Error("a disk does not work, going on without it", "path", c.Path, "error", err)
		default:
			s.letGo()
			return err
		}
	}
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

// put notes that t has a blob now, and when it was used according to the file, or
// zero if the file does not know. It returns nil when another disk of the same
// kind has the blob already, or when t has failed. mu is held.
func (s *Store) put(t *tier, digest string, size int64, used time.Time, synced bool) *place {
	if t.failed.Load() {
		return nil
	}
	b := s.blobs[digest]
	if b == nil {
		b = &blob{digest: digest, size: size}
		s.blobs[digest] = b
	}
	if used.After(b.used) {
		b.used = used
	}
	slot := b.slot(t)
	if *slot != nil {
		return nil
	}
	if b.ssd == nil {
		s.changed(digest)
	}
	*slot = &place{b: b, t: t, synced: synced, saved: used}
	t.used += size
	t.blobs++
	return *slot
}

// take forgets one copy of a blob. mu is held.
func (s *Store) take(p *place) {
	b := p.b
	if b.best() == p {
		s.changed(b.digest)
	}
	*b.slot(p.t) = nil
	p.t.used -= b.size
	p.t.blobs--
	if b.best() == nil {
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
	for stay := false; ; {
		s.mu.Lock()
		b, p, t := s.find(digest, stay)
		if t != nil {
			t.followers++
		}
		s.mu.Unlock()
		if t != nil {
			f, err := s.follow(context.Background(), t)
			if f != nil || err != nil && b == nil {
				return f, err
			}
			stay = err != nil // reading from the HDD is slow, but it works
			continue
		}
		if p == nil {
			return nil, ErrNotFound
		}
		f, err := s.openPlace(p)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !isOneOf(err, diskBroken) {
			return nil, err
		}
		// That copy is out, but there may be another one.
	}
}

// openPlace opens one copy of a blob.
func (s *Store) openPlace(p *place) (*File, error) {
	for {
		s.mu.Lock()
		file := p.name()
		s.mu.Unlock()
		f, err := p.t.root.Open(file)
		if err == nil {
			return s.file(p.t, f, p.b.size), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || s.missing(p) {
			return nil, s.check(p.t, err)
		}
	}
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

// Pin returns the path of a blob, on an SSD if this machine has one, and keeps
// the blob there until release is called. It is how VMs get files. The name of the
// file does not say what is in it. After a crash Pin waits until the content of a
// blob is checked.
func (s *Store) Pin(ctx context.Context, digest string) (path string, release func(), err error) {
	for {
		s.mu.Lock()
		b, p, t := s.find(digest, false)
		if b != nil {
			b.pins++
		}
		if t != nil {
			t.followers++
		}
		s.mu.Unlock()
		if b == nil && t == nil {
			if checked := s.leftover(digest); checked != nil {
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
			p = b.best() // still on the HDD if the SSD has no room
			s.mu.Unlock()
		}
		if p == nil || s.missing(p) {
			s.unpin(b)
			continue
		}
		// The file keeps this name from now on, because the blob is pinned.
		s.mu.Lock()
		defer s.mu.Unlock()
		path := filepath.Join(p.t.path, filepath.FromSlash(p.name()))
		return path, sync.OnceFunc(func() { s.unpin(b) }), nil
	}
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
	if !valid(digest) || size < 0 {
		return nil, errors.New("cannot fetch " + digest + ": not a blob's digest and size")
	}
	for {
		if f, err := s.Open(digest); !errors.Is(err, ErrNotFound) {
			return f, err
		}
		s.mu.Lock()
		t := s.transfers[digest]
		switch {
		case s.stopped:
			s.mu.Unlock()
			return nil, context.Cause(s.ctx)
		case s.blobs[digest] != nil:
			s.mu.Unlock()
			continue
		case t == nil:
			t = s.begin(&transfer{digest: digest, size: size}, get)
		}
		t.followers++
		s.mu.Unlock()
		if f, err := s.follow(ctx, t); f != nil || err != nil {
			return f, err
		}
	}
}

// Delete drops blobs. Pinned ones go once they are released.
func (s *Store) Delete(digests ...string) {
	for _, d := range digests {
		s.mu.Lock()
		b := s.blobs[d]
		if b != nil {
			b.doomed = true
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
	var here []*tier
	for _, t := range s.tiers {
		if !t.failed.Load() && s.sameDisk(t.path, dir) {
			here = append(here, t)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.blobs {
		for _, p := range b.places() {
			if b.pins == 0 && slices.Contains(here, p.t) {
				n += b.size
			}
		}
	}
	return n
}

// Space says how full the disk of dir is. What Idle returns counts as free.
func (s *Store) Space(dir string) (hostinfo.Disk, error) {
	d, err := s.o.Space(dir)
	d.Free += s.Idle(dir)
	return d, err
}

// sameDisk reports whether two directories share their free space. Volumes can do
// that too, so comparing devices would not be enough.
func (s *Store) sameDisk(a, b string) bool {
	x, err := s.o.Space(a)
	for range 10 {
		if err != nil {
			return false
		}
		y, err2 := s.o.Space(b)
		if err2 != nil {
			return false
		}
		before := x
		if x, err = s.o.Space(a); x == before { // nobody wrote anything in between
			return x == y || x.Free == y.Free && x.Free > 0
		} else if x.Total != y.Total {
			return false
		}
	}
	return true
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
