package blob

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"runherd/internal/config"
)

// tier is a directory on one disk.
type tier struct {
	path   string
	root   *os.Root // files opened through it can be renamed and deleted on Windows too
	hdd    bool
	unlock func()
	turns  chan struct{} // see turn
	old    []leftover    // for verify

	mu     sync.Mutex  // held while files change their names and while room is given out
	failed atomic.Bool // set under Store.mu, when all blobs leave the tier

	// Guarded by Store.mu.
	unsynced []*place // for settle
	settling bool

	// Guarded by Store.mu, and changed only while mu is held as well.
	max    int64 // what the configuration allows
	limit  int64 // what the disk allows too, when it was last asked
	used   int64 // by blobs
	held   int64 // for blobs that are being written
	unseen int64 // the part of held that the disk does not know about
	blobs  int
}

// leftover is a blob that was not synced when the machine or the process stopped.
type leftover struct {
	digest string
	size   int64
	used   time.Time
}

func (t *tier) kind() string {
	if t.hdd {
		return "hdd"
	}
	return "ssd"
}

// disks returns the tiers of one kind that work.
func (s *Store) disks(hdd bool) (all []*tier) {
	for _, t := range s.tiers {
		if t.hdd == hdd && !t.failed.Load() {
			all = append(all, t)
		}
	}
	return all
}

func (s *Store) openTier(ctx context.Context, c config.Tier) (_ *tier, err error) {
	t := &tier{path: c.Path, turns: make(chan struct{}, 2)}
	defer func() {
		if err != nil {
			s.mu.Lock()
			s.takeAll(t)
			s.mu.Unlock()
			t.letGo()
			err = fmt.Errorf("cannot keep cached data in %s: %w", t.path, err)
		}
	}()
	if t.path, err = filepath.Abs(c.Path); err != nil {
		return nil, err
	}
	if _, err := os.Stat(t.path); errors.Is(err, fs.ErrNotExist) {
		// Creating it would fill the disk below when its own is not mounted.
		return nil, fmt.Errorf("%w; mount its disk, or create the directory if the disk is new", err)
	} else if err != nil {
		return nil, err
	}
	if t.unlock, err = lockFile(ctx, filepath.Join(t.path, "lock")); err != nil {
		return nil, fmt.Errorf("another agent may be using it: %w", err)
	}
	if t.root, err = os.OpenRoot(t.path); err != nil {
		return nil, err
	}
	for _, dir := range []string{"blobs", "tmp"} {
		if err := t.root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	switch c.Kind {
	case "ssd":
	case "hdd":
		t.hdd = true
	default:
		if t.hdd, err = rotates(ctx, t.path); err != nil {
			s.log.Info("cannot tell whether this is an SSD or an HDD, taking it for an SSD; set the kind if that is wrong", "path", t.path, "reason", err)
		}
	}
	total, _, err := s.space(t.path)
	if err != nil {
		return nil, err
	}
	switch {
	case c.Max > 0:
		t.max = int64(c.Max)
	case t.hdd:
		t.max = total / 10 * 9
	default:
		t.max = total / 10 * 4
	}
	if err := s.load(t); err != nil {
		return nil, err
	}
	if err := s.measure(t); err != nil {
		return nil, err
	}
	s.log.Info("keeping blobs", "path", t.path, "kind", t.kind(), "limit", config.Bytes(t.limit), "used", config.Bytes(t.used), "blobs", t.blobs)
	return t, nil
}

func (t *tier) letGo() {
	if t.root != nil {
		t.root.Close()
	}
	if t.unlock != nil {
		t.unlock()
	}
}

// load finds the blobs of a tier and removes unfinished files.
func (s *Store) load(t *tier) error {
	unfinished, err := fs.Glob(t.root.FS(), "tmp/blob-*")
	if err != nil {
		return err
	}
	for _, file := range unfinished {
		if err := t.root.Remove(file); err != nil {
			return err
		}
	}
	return fs.WalkDir(t.root.FS(), "blobs", func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		hex, unsynced := strings.CutSuffix(d.Name(), ".new")
		digest := "sha256:" + hex
		if d.IsDir() || !valid(digest) || file != name(digest, !unsynced) {
			return nil // not ours
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		// A clock that was wrong once must not protect a blob for years.
		used := info.ModTime()
		if now := s.now(); used.After(now) {
			used = now
		}
		s.mu.Lock()
		if unsynced {
			t.old = append(t.old, leftover{digest, info.Size(), used})
			t.held += info.Size()
			s.mu.Unlock()
			return nil
		}
		p := s.put(t, digest, info.Size(), used, true)
		if p != nil {
			p.saved = info.ModTime() // saveUses corrects it
		}
		s.mu.Unlock()
		if p == nil {
			return t.root.Remove(file) // another disk of this kind has it
		}
		return nil
	})
}

// verify offers the blobs that were not synced before the last stop once their
// content has proved to be right.
func (s *Store) verify(t *tier) {
	for _, l := range t.old {
		file := name(l.digest, false)
		digest, err := s.hashFile(t, file, l.size)
		if s.ctx.Err() != nil || t.failed.Load() {
			return
		}
		if err == nil && digest != l.digest {
			s.log.Warn("dropped a blob that had not reached the disk when the machine stopped", "digest", l.digest, "path", t.path)
		}
		t.mu.Lock()
		s.mu.Lock()
		t.held -= l.size
		if p := s.blobs[l.digest].on(t); p != nil && !p.synced {
			file = "" // the same blob has come again, and this is its file now
		} else if digest == l.digest {
			if p := s.put(t, digest, l.size, l.used, false); p != nil {
				file = ""
				s.settleLater(p)
			}
		}
		s.mu.Unlock()
		if file != "" {
			s.remove(t, file)
		}
		t.mu.Unlock()
	}
}

func (s *Store) hashFile(t *tier, file string, size int64) (digest string, err error) {
	r, err := t.root.Open(file)
	if err != nil {
		return "", s.check(t, err)
	}
	f := s.file(t, r, size)
	defer f.Close()
	defer context.AfterFunc(s.ctx, func() { f.Close() })()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, *buf); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// settle makes a blob survive a power failure and gives it its final name.
func (s *Store) settle(p *place) {
	t, unsynced, synced := p.t, name(p.b.digest, false), name(p.b.digest, true)
	f, err := t.root.OpenFile(unsynced, os.O_RDWR, 0)
	if err != nil {
		_ = s.check(t, err)
		return // gone, or it is checked at the next start
	}
	err = f.Sync()
	f.Close()

	t.mu.Lock()
	defer t.mu.Unlock()
	s.mu.Lock()
	ours := p.b.on(t) == p && !p.synced && p.b.pins == 0 // a pinned blob keeps its name
	if ours && err != nil {
		s.take(p)
	}
	s.mu.Unlock()
	if !ours {
		return
	}
	if err != nil {
		s.remove(t, unsynced)
	} else if err = t.root.Rename(unsynced, synced); err == nil {
		s.mu.Lock()
		p.synced = true
		s.mu.Unlock()
		return
	}
	if err = s.check(t, err); !t.failed.Load() {
		s.log.Warn("could not make a blob permanent", "digest", p.b.digest, "error", err)
	}
}

// settleLater leaves settle to the background, where each disk has one blob after
// the other. mu is held.
func (s *Store) settleLater(p *place) {
	t := p.t
	if p.synced || s.stopped {
		return
	}
	t.unsynced = append(t.unsynced, p)
	if !t.settling {
		t.settling = true
		s.work.Go(func() { s.settleAll(t) })
	}
}

func (s *Store) settleAll(t *tier) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(t.unsynced) > 0 && !s.stopped {
		p := t.unsynced[0]
		t.unsynced = t.unsynced[1:]
		s.mu.Unlock()
		s.settle(p)
		s.mu.Lock()
	}
	t.settling = false
}

// remove deletes a file. t.mu is held.
func (s *Store) remove(t *tier, file string) {
	err := t.root.Remove(file)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err = s.check(t, err); !t.failed.Load() {
		s.log.Warn("could not delete a file", "error", err)
	}
}

// measure asks the disk how much it can take. t.mu is held.
func (s *Store) measure(t *tier) error {
	total, free, err := s.space(t.path)
	if err != nil {
		return s.check(t, err)
	}
	// The disks of VMs may be on the same file system, so some of it stays free.
	spare := min(total/20, 20*int64(config.GiB))
	s.mu.Lock()
	defer s.mu.Unlock()
	if !t.failed.Load() {
		t.limit = max(0, min(t.max, t.used+t.held-t.unseen+free-spare))
	}
	return nil
}

// hold reserves room for n more bytes of w. With evict it drops the blobs that
// were not used for the longest time, unless even that is not enough.
func (s *Store) hold(w *Writer, n int64, evict bool) error {
	t := w.t
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := s.measure(t); err != nil {
		return err
	}
	s.mu.Lock()
	room := t.limit - t.used - t.held
	var out []*place
	if room < n && evict {
		for _, p := range s.unused(t) {
			if room >= n {
				break
			}
			room += p.b.size
			out = append(out, p)
		}
	}
	if room < n || t.failed.Load() || w.released {
		s.mu.Unlock()
		if w.released {
			return errOver
		}
		return ErrFull
	}
	var files []string
	for _, p := range out {
		files = append(files, name(p.b.digest, p.synced))
		s.take(p)
	}
	w.reserved += n
	w.unseen += n
	t.held += n
	t.unseen += n
	if t.used+t.held > t.limit/10*9 {
		s.tidySoon()
	}
	s.mu.Unlock()
	for _, file := range files {
		s.remove(t, file)
	}
	if n == 0 {
		return nil
	}
	seen, err := preallocate(w.f, w.reserved-n, w.reserved)
	if seen {
		s.mu.Lock()
		w.unseen -= n
		t.unseen -= n
		s.mu.Unlock()
	}
	return s.check(t, err)
}

// unused returns the blobs that may leave a tier, the least recently used first.
// mu is held.
func (s *Store) unused(t *tier) (all []*place) {
	for _, b := range s.blobs {
		if p := b.on(t); p != nil && b.pins == 0 {
			all = append(all, p)
		}
	}
	slices.SortFunc(all, func(a, b *place) int {
		return cmp.Or(a.b.used.Compare(b.b.used), cmp.Compare(a.b.digest, b.b.digest))
	})
	return all
}

// turn waits until the disk has time for another long read or write. SSDs always
// have, but an HDD that serves many at once spends its time seeking, so there
// are never more than two.
func (t *tier) turn(ctx context.Context) (done func(), err error) {
	if !t.hdd {
		return func() {}, nil
	}
	select {
	case t.turns <- struct{}{}:
		return func() { <-t.turns }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// check looks what an error says about the disk. One that fails, or that can only
// be read from, is not used again before the next start.
func (s *Store) check(t *tier, err error) error {
	if err == nil {
		return nil
	}
	var p *fs.PathError
	if errors.As(err, &p) && !filepath.IsAbs(p.Path) { // os.Root leaves out where it is
		p.Path = filepath.Join(t.path, p.Path)
	}
	switch {
	case isOneOf(err, diskFull):
		return fmt.Errorf("%w: %w", ErrFull, err)
	case isOneOf(err, diskBroken):
		s.fail(t, err)
	}
	return err
}

func isOneOf(err error, list []error) bool {
	return slices.ContainsFunc(list, func(e error) bool { return errors.Is(err, e) })
}

func (s *Store) fail(t *tier, err error) {
	s.mu.Lock()
	known := t.failed.Swap(true)
	t.limit = 0
	s.takeAll(t)
	s.mu.Unlock()
	if !known {
		s.log.Error("a disk does not work any more; its cached data is not used until it is repaired and the agent starts again", "path", t.path, "error", err)
	}
}

// takeAll forgets the blobs of a disk. mu is held.
func (s *Store) takeAll(t *tier) {
	for _, b := range s.blobs {
		if p := b.on(t); p != nil {
			s.take(p)
		}
	}
}
