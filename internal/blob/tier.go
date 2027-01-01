package blob

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/private"
)

// tier is a directory on one disk.
type tier struct {
	path   string
	root   *os.Root // files opened through it can be renamed and deleted on Windows too
	hdd    bool
	unlock func()
	turns  chan struct{} // see turn

	old     []leftover    // for verify
	checked chan struct{} // closed when verify is done with them

	mu     sync.Mutex  // held while files change their names and while room is given out
	qmu    sync.Mutex  // serializes quarantine.json writes independently of mu
	failed atomic.Bool // set under Store.mu, when all blobs leave the tier

	// Guarded by Store.mu.
	unsynced              []*place            // for settle
	settleRetry           map[*place]struct{} // failed settles awaiting retry from tidy
	indexQueue            map[*place]struct{} // new uploads awaiting a background recipe scan
	indexRunning          bool
	settling              bool
	quarantined           map[quarantineKey]int64 // unreadable copies left on disk until replaced or verified
	quarantineDirty       bool                    // quarantined changed since quarantine.json was written
	quarantineNeedDirSync bool                    // tier directory must be synced for quarantine.json

	// Guarded by Store.mu, and changed only while mu is held as well.
	max    int64 // what the configuration allows
	limit  int64 // what the disk allows too, when it was last asked
	used   int64 // by blobs
	held   int64 // for blobs that are being written
	unseen int64 // the part of held that the disk does not know about
	blobs  int
}

const quarantineFile = "quarantine.json"

type quarantineKey struct {
	digest string
	synced bool
}

type quarantineEntry struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
	Synced bool   `json:"synced"`
}

// leftover is a blob that was not synced when the machine or the process stopped,
// or a synced copy whose size disagrees with another copy of the same digest.
type leftover struct {
	digest      string
	size        int64
	used        time.Time
	synced      bool
	quarantined bool // already accounted for in t.quarantined and t.held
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
	t := &tier{path: c.Path, turns: make(chan struct{}, 2), checked: make(chan struct{})}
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
	if info, err := os.Stat(t.path); errors.Is(err, fs.ErrNotExist) {
		// Creating it would fill the disk below when its own is not mounted.
		return nil, fmt.Errorf("%w; mount its disk, or create the directory if the disk is new", err)
	} else if err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, errors.New("it is not a directory")
	}
	if t.unlock, err = lockFile(ctx, filepath.Join(t.path, "lock")); err != nil {
		return nil, fmt.Errorf("another agent may be using it: %w", err)
	}
	if t.root, err = os.OpenRoot(t.path); err != nil {
		return nil, err
	}
	for _, dir := range []string{"blobs", "manifests", "tmp"} {
		if err := private.Dir(filepath.Join(t.path, dir)); err != nil {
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
	disk, err := s.o.Space(t.path)
	if err != nil {
		return nil, err
	}
	switch {
	case c.Max > 0:
		t.max = int64(c.Max)
	case t.hdd:
		t.max = disk.Total / 10 * 9
	default:
		t.max = disk.Total / 10 * 4
	}
	if err := s.load(t); err != nil {
		return nil, err
	}
	s.loadManifests(t)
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

var errBadQuarantine = errors.New("quarantine metadata is unusable")

// loadQuarantine reads persisted quarantine entries for t into t.quarantined
// and t.held. Called during openTier before the tier is exposed.
func (s *Store) loadQuarantine(t *tier) error {
	linfo, err := t.root.Lstat(quarantineFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		if isOneOf(err, diskBroken) {
			return fmt.Errorf("cannot read %s: %w", quarantineFile, err)
		}
		return fmt.Errorf("%w: cannot stat %s: %w", errBadQuarantine, quarantineFile, err)
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", errBadQuarantine, quarantineFile)
	}
	f, err := t.root.Open(quarantineFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		if isOneOf(err, diskBroken) {
			return fmt.Errorf("cannot read %s: %w", quarantineFile, err)
		}
		return fmt.Errorf("%w: cannot open %s: %w", errBadQuarantine, quarantineFile, err)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		if isOneOf(statErr, diskBroken) {
			return fmt.Errorf("cannot read %s: %w", quarantineFile, statErr)
		}
		return fmt.Errorf("%w: cannot stat %s: %w", errBadQuarantine, quarantineFile, statErr)
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		_ = f.Close()
		return fmt.Errorf("%w: %s changed while opening", errBadQuarantine, quarantineFile)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		if isOneOf(err, diskBroken) {
			return fmt.Errorf("cannot read %s: %w", quarantineFile, err)
		}
		return fmt.Errorf("%w: cannot read %s: %w", errBadQuarantine, quarantineFile, err)
	}
	var entries []quarantineEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("%w: cannot parse %s: %w", errBadQuarantine, quarantineFile, err)
	}
	if entries == nil {
		return fmt.Errorf("%w: %s must be a JSON array", errBadQuarantine, quarantineFile)
	}
	parsed := make(map[quarantineKey]int64, len(entries))
	var total int64
	for _, e := range entries {
		if !valid(e.Digest) || e.Size < 0 {
			return fmt.Errorf("%w: invalid entry in %s: %q (%d bytes)", errBadQuarantine, quarantineFile, e.Digest, e.Size)
		}
		key := quarantineKey{digest: e.Digest, synced: e.Synced}
		if prev, ok := parsed[key]; ok {
			return fmt.Errorf("%w: duplicate entry in %s for %q (synced=%v, sizes %d and %d)", errBadQuarantine, quarantineFile, e.Digest, e.Synced, prev, e.Size)
		}
		if e.Size > math.MaxInt64-total {
			return fmt.Errorf("%w: %s size total overflows", errBadQuarantine, quarantineFile)
		}
		parsed[key] = e.Size
		total += e.Size
	}
	if len(parsed) == 0 {
		return nil
	}
	s.mu.Lock()
	t.quarantined = parsed
	t.held += total
	s.mu.Unlock()
	return nil
}

var (
	preallocateFn = preallocate
	syncDirFn     = syncDir
	syncFileFn    = func(f *os.File) error { return f.Sync() }
)

// flushQuarantine retries persisting quarantine.json if a previous save or
// directory sync failed. Neither t.mu nor s.mu may be held.
func (s *Store) flushQuarantine(t *tier) {
	s.mu.Lock()
	need := (t.quarantineDirty || t.quarantineNeedDirSync) && !t.failed.Load()
	s.mu.Unlock()
	if !need {
		return
	}
	s.saveQuarantine(t)
}

// saveQuarantine atomically writes t.quarantined to quarantine.json if it has
// changed (or removes the file when empty). s.mu must not be held; t.qmu
// serializes file updates independently of t.mu.
func (s *Store) saveQuarantine(t *tier) {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	s.mu.Lock()
	dirty := t.quarantineDirty
	needDirSync := t.quarantineNeedDirSync
	if !dirty && !needDirSync {
		s.mu.Unlock()
		return
	}
	entries := make([]quarantineEntry, 0, len(t.quarantined))
	for k, size := range t.quarantined {
		entries = append(entries, quarantineEntry{Digest: k.digest, Size: size, Synced: k.synced})
	}
	t.quarantineDirty = false
	t.quarantineNeedDirSync = false
	s.mu.Unlock()

	var err error
	var dirChanged bool
	if dirty {
		if len(entries) == 0 {
			err = t.root.Remove(quarantineFile)
			if errors.Is(err, fs.ErrNotExist) {
				err = nil
			} else if err == nil {
				dirChanged = true
			}
		} else {
			slices.SortFunc(entries, func(a, b quarantineEntry) int {
				return cmp.Or(cmp.Compare(a.Digest, b.Digest), cmp.Compare(boolInt(a.Synced), boolInt(b.Synced)))
			})
			var data []byte
			if data, err = json.Marshal(entries); err == nil {
				const tmp = "tmp/quarantine.tmp"
				var f *os.File
				if f, err = t.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err == nil {
					if _, err = f.Write(data); err == nil {
						err = f.Sync()
					}
					if cerr := f.Close(); err == nil {
						err = cerr
					}
					if err == nil {
						if err = t.root.Rename(tmp, quarantineFile); err == nil {
							dirChanged = true
						}
					}
					if err != nil {
						_ = t.root.Remove(tmp)
					}
				}
			}
		}
	}
	var dirSyncFailed bool
	if err == nil && (dirChanged || needDirSync) {
		if err = syncDirFn(t.root); err != nil {
			dirSyncFailed = true
		}
	}
	if err != nil {
		s.mu.Lock()
		if dirSyncFailed {
			t.quarantineNeedDirSync = true
		} else {
			t.quarantineDirty = true
			if needDirSync {
				t.quarantineNeedDirSync = true
			}
		}
		s.mu.Unlock()
		if err = s.check(t, err); !t.failed.Load() {
			s.log.Warn("could not persist quarantine state", "path", t.path, "error", err)
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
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
	if err := s.loadQuarantine(t); err != nil {
		return err
	}
	seenQuarantined := map[quarantineKey]bool{}
	err = fs.WalkDir(t.root.FS(), "blobs", func(file string, d fs.DirEntry, err error) error {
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
		synced := !unsynced
		qKey := quarantineKey{digest: digest, synced: synced}
		s.mu.Lock()
		qSize, isQuarantined := t.quarantined[qKey]
		s.mu.Unlock()
		if !info.Mode().IsRegular() {
			if isQuarantined {
				seenQuarantined[qKey] = true
			}
			s.log.Warn("ignoring a blob entry that is not a regular file", "digest", digest, "path", t.path, "mode", info.Mode())
			return nil
		}
		// A clock that was wrong once must not protect a blob for years.
		used := info.ModTime()
		if now := s.now(); used.After(now) {
			used = now
		}
		if unsynced && !isQuarantined {
			if finalInfo, statErr := t.root.Lstat(name(digest, true)); statErr == nil && finalInfo.Mode().IsRegular() && os.SameFile(info, finalInfo) {
				_ = t.root.Remove(file) // unless a VM still uses it, on Windows
				return nil
			}
		}
		s.mu.Lock()
		existing := s.blobs[digest]
		if unsynced {
			if s.unsynced == nil {
				s.unsynced = map[string]int64{}
			}
			prev, seen := s.unsynced[digest]
			diffUnsynced := seen && prev != info.Size()
			if !seen {
				s.unsynced[digest] = info.Size()
			}
			same := existing.on(t)
			sameKind := existing != nil && *existing.slot(t) != nil && same == nil
			diffSize := diffUnsynced || (existing != nil && existing.size != info.Size())
			if existing != nil || seen || isQuarantined || s.conflicted[digest] {
				if diffSize {
					s.log.Warn("found copies of a blob with different sizes; checking them", "digest", digest, "path", t.path)
				} else if sameKind {
					s.log.Warn("found copies of a blob on multiple disks of the same kind; checking them", "digest", digest, "path", t.path)
				} else if !isQuarantined {
					s.log.Warn("found duplicate copies of a blob; checking them", "digest", digest, "path", t.path)
				}
				if existing != nil {
					s.quarantineLocked(existing)
				}
				if s.conflicted == nil {
					s.conflicted = map[string]bool{}
				}
				s.conflicted[digest] = true
			}
			if isQuarantined {
				seenQuarantined[qKey] = true
				if info.Size() != qSize {
					t.held += info.Size() - qSize
					t.quarantined[qKey] = info.Size()
					t.quarantineDirty = true
				}
			} else {
				t.held += info.Size()
			}
			t.old = append(t.old, leftover{digest: digest, size: info.Size(), used: used, synced: false, quarantined: isQuarantined})
			s.mu.Unlock()
			return nil
		}
		unsyncedSize, hasUnsynced := s.unsynced[digest]
		sameKind := existing != nil && *existing.slot(t) != nil && existing.on(t) == nil
		diffSize := (existing != nil && existing.size != info.Size()) || (hasUnsynced && unsyncedSize != info.Size())
		if existing != nil || s.conflicted[digest] || hasUnsynced || isQuarantined {
			if existing != nil {
				s.quarantineLocked(existing)
			}
			if s.conflicted == nil {
				s.conflicted = map[string]bool{}
			}
			s.conflicted[digest] = true
			if isQuarantined {
				seenQuarantined[qKey] = true
				if info.Size() != qSize {
					t.held += info.Size() - qSize
					t.quarantined[qKey] = info.Size()
					t.quarantineDirty = true
				}
			} else {
				t.held += info.Size()
			}
			t.old = append(t.old, leftover{digest: digest, size: info.Size(), used: used, synced: true, quarantined: isQuarantined})
			s.mu.Unlock()
			if diffSize {
				s.log.Warn("found copies of a blob with different sizes; checking them", "digest", digest, "path", t.path)
			} else if sameKind {
				s.log.Warn("found copies of a blob on multiple disks of the same kind; checking them", "digest", digest, "path", t.path)
			} else if isQuarantined {
				s.log.Warn("found a quarantined blob; checking it before serving", "digest", digest, "path", t.path)
			} else {
				s.log.Warn("found duplicate copies of a blob; checking them", "digest", digest, "path", t.path)
			}
			return nil
		}
		p := s.put(t, digest, info.Size(), used, true)
		if p != nil {
			p.saved = info.ModTime() // saveUses corrects it
		}
		s.mu.Unlock()
		return nil
	})
	if err != nil {
		return err
	}
	// Drop quarantine records whose files are no longer on disk.
	s.mu.Lock()
	var stale []quarantineKey
	for k := range t.quarantined {
		if !seenQuarantined[k] {
			stale = append(stale, k)
		}
	}
	s.mu.Unlock()
	for _, k := range stale {
		if _, statErr := t.root.Lstat(name(k.digest, k.synced)); errors.Is(statErr, fs.ErrNotExist) {
			s.mu.Lock()
			s.clearQuarantinedLocked(t, k.digest, k.synced)
			s.mu.Unlock()
		}
	}
	s.saveQuarantine(t)
	return nil
}

// quarantineLocked moves all loaded copies of b out of s.blobs and into their
// tiers' leftover queues so verify checks every copy before serving or dropping
// any of them. mu is held during load, before verify goroutines start.
func (s *Store) quarantineLocked(b *blob) {
	if s.conflicted == nil {
		s.conflicted = map[string]bool{}
	}
	s.conflicted[b.digest] = true
	now := s.now()
	for _, p := range b.places() {
		used := p.saved
		if used.After(now) {
			used = now
		}
		p.t.old = append(p.t.old, leftover{digest: b.digest, size: p.size, used: used, synced: p.synced})
		p.t.held += p.size
		if p.twice {
			p.t.old = append(p.t.old, leftover{digest: b.digest, size: p.size, used: used, synced: false})
			p.t.held += p.size
		}
		s.take(p)
	}
}

// leftover returns what ends once it is known whether this machine has a blob that
// was not synced before the last stop, or nil if there is nothing to wait for.
func (s *Store) leftover(digest string) <-chan struct{} {
	for _, t := range s.tiers {
		select {
		case <-t.checked:
			continue
		default:
		}
		if slices.ContainsFunc(t.old, func(l leftover) bool { return l.digest == digest }) {
			return t.checked
		}
	}
	return nil
}

// verify offers the blobs that were not synced before the last stop, or whose
// copies disagreed on size, once their content has proved to be right.
func (s *Store) verify(t *tier) {
	var pending sync.WaitGroup
	defer func() {
		pending.Wait()
		close(t.checked)
	}()
	releaseRemaining := func(from int) {
		s.mu.Lock()
		for _, rem := range t.old[from:] {
			if !rem.quarantined {
				t.held -= rem.size
			}
		}
		s.mu.Unlock()
	}
	for i, l := range t.old {
		file := name(l.digest, l.synced)
		digest, actualSize, openedInfo, err := s.hashFile(t, file)
		if s.ctx.Err() != nil || t.failed.Load() {
			releaseRemaining(i)
			return
		}
		corrupt := err == nil && digest != l.digest
		var dropFile string
		var checkOther *place
		t.mu.Lock()
		cur, statErr := t.root.Lstat(file)
		sameFile := statErr == nil && openedInfo != nil && cur.Mode().IsRegular() && os.SameFile(openedInfo, cur)
		var dropSameTier bool
		var finalName string
		s.mu.Lock()
		if !l.quarantined {
			t.held -= l.size
		} else if err == nil && actualSize != l.size {
			if qSize, ok := t.quarantined[quarantineKey{digest: l.digest, synced: l.synced}]; ok && qSize == l.size {
				t.held += actualSize - qSize
				t.quarantined[quarantineKey{digest: l.digest, synced: l.synced}] = actualSize
				t.quarantineDirty = true
			}
		}
		b := s.blobs[l.digest]
		p := b.on(t)
		switch {
		case errors.Is(statErr, fs.ErrNotExist):
			// A concurrent upload may have settled this name before we opened it.
			// A missing file no longer takes up any reserved space.
			s.clearQuarantinedLocked(t, l.digest, l.synced)
		case p != nil && (p.synced == l.synced || (!l.synced && p.twice)):
			// A new upload owns the name, even if hashing the leftover failed.
			// Its bytes already count toward used space.
			s.clearQuarantinedLocked(t, l.digest, l.synced)
		case err != nil:
			// Never delete on a read or transient error; keep it quarantined and accounted.
			if !l.quarantined {
				s.quarantineKeyLocked(t, l.digest, l.synced, l.size)
			}
		case !sameFile:
			// Replaced while hashing.
		case corrupt:
			dropFile = file
		case p != nil && l.synced && !p.synced:
			// Keep the verified synced copy untouched and reserved while the newer unsynced copy settles.
			if !l.quarantined {
				s.quarantineKeyLocked(t, l.digest, true, actualSize)
			}
		case p == nil:
			if b != nil && b.size != actualSize {
				// Another tier holds an unverified copy with a different size; keep
				// both on disk until that other copy is hash-checked, then put ours
				// if it is still needed.
				if !s.stopped {
					checkOther = b.best()
					if !l.quarantined {
						t.held += actualSize
					}
					s.work.Add(1)
					pending.Add(1)
				} else if !l.quarantined {
					s.quarantineKeyLocked(t, l.digest, l.synced, actualSize)
				}
			} else if placed := s.put(t, digest, actualSize, l.used, l.synced); placed != nil {
				placed.verified = true
				s.settleLater(placed)
			} else if b != nil && !t.failed.Load() {
				other := *b.slot(t)
				if other != nil && !other.t.failed.Load() && other.size == actualSize && other.verified && other.synced {
					dropFile = file
				} else if !s.stopped && other != nil && !other.t.failed.Load() {
					checkOther = other
					if !l.quarantined {
						t.held += actualSize
					}
					s.work.Add(1)
					pending.Add(1)
				} else if !l.quarantined {
					s.quarantineKeyLocked(t, l.digest, l.synced, actualSize)
				}
			}
		default:
			// p != nil && !l.synced && p.synced && !p.twice: the final name is already in place.
			if p.verified && p.synced && p.size == actualSize && !p.t.failed.Load() {
				dropSameTier = true
				finalName = p.name()
			} else if !s.stopped && !p.t.failed.Load() {
				checkOther = p
				if !l.quarantined {
					t.held += actualSize
				}
				s.work.Add(1)
				pending.Add(1)
			} else if !l.quarantined {
				s.quarantineKeyLocked(t, l.digest, l.synced, actualSize)
			}
		}
		s.mu.Unlock()
		if dropSameTier && file != finalName {
			if pInfo, pErr := t.root.Lstat(finalName); pErr == nil && pInfo.Mode().IsRegular() {
				dropFile = file
			}
		}
		if err != nil {
			s.log.Warn("could not check a blob; leaving it on disk", "digest", l.digest, "path", t.path, "error", err)
		} else if corrupt && dropFile != "" {
			if l.synced {
				s.log.Error("dropped a blob because its content has changed on the disk", "digest", l.digest, "path", t.path)
			} else {
				s.log.Warn("dropped a blob that had not reached the disk when the machine stopped", "digest", l.digest, "path", t.path)
			}
		}
		if dropFile != "" && s.removeOne(t, dropFile) && l.quarantined {
			s.mu.Lock()
			s.clearQuarantinedLocked(t, l.digest, l.synced)
			s.mu.Unlock()
		}
		t.mu.Unlock()
		s.saveQuarantine(t)
		if checkOther != nil {
			l.size = actualSize
			go func() {
				defer s.work.Done()
				defer pending.Done()
				s.resolveVerified(t, l, file, actualSize, openedInfo, checkOther)
			}()
		}
	}
}

// resolveVerified checks an alternate tier's copy for digest and durability
// before putting or dropping t's already-hashed copy so a healthy copy is never
// stranded or deleted in favor of an unverified or unsynced copy.
func (s *Store) resolveVerified(t *tier, l leftover, file string, actualSize int64, openedInfo fs.FileInfo, checkOther *place) {
	held := actualSize
	if l.quarantined {
		held = 0
	}
	defer func() {
		if held != 0 {
			s.mu.Lock()
			t.held -= held
			s.mu.Unlock()
		}
	}()
	triedSettle := map[*place]bool{}
	for checkOther != nil {
		if s.ctx.Err() != nil || t.failed.Load() {
			return
		}
		var verifyErr error
		s.mu.Lock()
		otherAlive := checkOther.b.on(checkOther.t) == checkOther && !checkOther.t.failed.Load()
		otherVerified := checkOther.verified
		otherSynced := checkOther.synced
		otherSameKind := checkOther.t.hdd == t.hdd
		s.mu.Unlock()
		if otherAlive && !otherVerified {
			_, _, verifyErr = s.verifyPlace(checkOther)
			if verifyErr != nil && s.ctx.Err() == nil && s.quarantinePlace(checkOther) {
				s.log.Warn("could not check a conflicting blob; quarantining it", "digest", l.digest, "path", checkOther.t.path, "error", verifyErr)
			}
		} else if otherAlive && !otherSynced && otherSameKind && !triedSettle[checkOther] {
			triedSettle[checkOther] = true
			s.settle(checkOther)
		}
		if s.ctx.Err() != nil || t.failed.Load() {
			return
		}
		t.mu.Lock()
		cur, statErr := t.root.Lstat(file)
		sameFile := statErr == nil && cur.Mode().IsRegular() && os.SameFile(openedInfo, cur)
		var dropFile string
		var dropSameTier bool
		var finalName string
		var nextOther *place
		s.mu.Lock()
		b := s.blobs[l.digest]
		p := b.on(t)
		switch {
		case !sameFile:
			// Gone or replaced while checking the other tier.
			if l.quarantined && errors.Is(statErr, fs.ErrNotExist) {
				s.clearQuarantinedLocked(t, l.digest, l.synced)
			}
		case p != nil && (p.synced == l.synced || (!l.synced && p.twice)):
			// The same blob has come again, and this is its file now.
		case p != nil && l.synced && !p.synced:
			// Keep the verified synced copy untouched and reserved while the newer unsynced copy settles.
			if !l.quarantined {
				s.quarantineKeyLocked(t, l.digest, true, actualSize)
			}
		case p != nil:
			// p.synced && !l.synced && !p.twice: the final name is already in place.
			if p.verified && p.synced && p.size == actualSize && !p.t.failed.Load() {
				dropSameTier = true
				finalName = p.name()
			} else if p != checkOther && !p.t.failed.Load() {
				nextOther = p
			} else if !l.quarantined {
				s.quarantineKeyLocked(t, l.digest, l.synced, actualSize)
			}
		case b == nil || b.size == actualSize:
			if placed := s.put(t, l.digest, actualSize, l.used, l.synced); placed != nil {
				placed.verified = true
				s.settleLater(placed)
			} else if b != nil && !t.failed.Load() {
				other := *b.slot(t)
				if other != nil && !other.t.failed.Load() && other.size == actualSize && other.verified && other.synced {
					dropFile = file
				} else if other != nil && !other.t.failed.Load() && (other != checkOther || (other.verified && !other.synced && !triedSettle[other])) {
					nextOther = other
				} else if !l.quarantined {
					s.quarantineKeyLocked(t, l.digest, l.synced, actualSize)
				}
			}
		case verifyErr == nil && b.best() != checkOther:
			nextOther = b.best()
		default:
			// checkOther could not be verified (e.g. a transient read error). Keep
			// this verified copy on disk and expose it when on the other tier kind.
			if b.best().t.hdd != t.hdd {
				if placed := s.put(t, l.digest, actualSize, l.used, l.synced); placed != nil {
					placed.verified = true
					if b.best() == placed {
						b.size = actualSize
					}
					s.settleLater(placed)
				}
			} else if !l.quarantined {
				s.quarantineKeyLocked(t, l.digest, l.synced, actualSize)
			}
		}
		if nextOther == nil {
			t.held -= held
			held = 0
		}
		s.mu.Unlock()
		if dropSameTier && file != finalName {
			if pInfo, pErr := t.root.Lstat(finalName); pErr == nil && pInfo.Mode().IsRegular() {
				dropFile = file
			}
		}
		if dropFile != "" && s.removeOne(t, dropFile) && l.quarantined {
			s.mu.Lock()
			s.clearQuarantinedLocked(t, l.digest, l.synced)
			s.mu.Unlock()
		}
		t.mu.Unlock()
		s.saveQuarantine(t)
		checkOther = nextOther
	}
}

func (s *Store) hashFile(t *tier, file string) (digest string, size int64, info fs.FileInfo, err error) {
	linfo, err := t.root.Lstat(file)
	if err != nil {
		return "", 0, nil, s.check(t, err)
	}
	if !linfo.Mode().IsRegular() {
		return "", 0, nil, fmt.Errorf("blob %s is not a regular file", file)
	}
	r, err := t.root.Open(file)
	if err != nil {
		return "", 0, nil, s.check(t, err)
	}
	info, err = r.Stat()
	if err != nil {
		_ = r.Close()
		return "", 0, nil, s.check(t, err)
	}
	if !info.Mode().IsRegular() {
		_ = r.Close()
		return "", 0, nil, fmt.Errorf("blob %s is not a regular file", file)
	}
	size = info.Size()
	f := s.file(t, r, size)
	defer f.Close()
	defer context.AfterFunc(s.ctx, func() { f.Close() })()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	h := sha256.New()
	n, err := io.CopyBuffer(h, f, *buf)
	if err != nil {
		return "", 0, nil, err
	}
	if n != size {
		return "", 0, nil, fmt.Errorf("the file changed while it was being checked (%d of %d bytes)", n, size)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), size, info, nil
}

// verifyCorrupt hashes p's actual file on disk before removing it. It never
// deletes p on a size mismatch alone or on a read/transient error, and it checks
// that the directory entry still refers to the same file it hashed.
func (s *Store) verifyCorrupt(p *place) (corrupt bool, err error) {
	_, corrupt, err = s.verifyPlace(p)
	return corrupt, err
}

const maxVerifyAttempts = 8

// verifyPlace hashes p's actual file on disk before removing it. It never
// deletes p on a size mismatch alone or on a read/transient error, and it checks
// that the directory entry still refers to the same file it hashed. intact is
// true only when p matched its digest and remained present as that same file.
func (s *Store) verifyPlace(p *place) (intact, corrupt bool, err error) {
	for attempt := range maxVerifyAttempts {
		if s.ctx.Err() != nil {
			return false, false, nil
		}
		s.mu.Lock()
		if p.b.on(p.t) != p || p.t.failed.Load() {
			s.mu.Unlock()
			return false, false, nil
		}
		digest, file := p.b.digest, p.name()
		s.mu.Unlock()
		got, actualSize, openedInfo, err := s.hashFile(p.t, file)
		if errors.Is(err, fs.ErrNotExist) {
			if s.missing(p) {
				return false, false, nil
			}
			p.t.mu.Lock()
			curName := p.name()
			linfo, lerr := p.t.root.Lstat(curName)
			p.t.mu.Unlock()
			if lerr == nil && !linfo.Mode().IsRegular() {
				return false, false, fmt.Errorf("blob %s is not a regular file", curName)
			}
			if attempt+1 == maxVerifyAttempts {
				return false, false, fmt.Errorf("blob %s kept changing while being checked", curName)
			}
			continue
		}
		if err != nil {
			return false, false, err
		}
		p.t.mu.Lock()
		curName := p.name()
		cur, statErr := p.t.root.Lstat(curName)
		if statErr == nil && !cur.Mode().IsRegular() {
			p.t.mu.Unlock()
			return false, false, fmt.Errorf("blob %s is not a regular file", curName)
		}
		var files []string
		s.mu.Lock()
		if p.b.on(p.t) == p && !p.t.failed.Load() && statErr == nil && os.SameFile(openedInfo, cur) {
			if got == digest {
				if p.size != actualSize {
					p.t.used += actualSize - p.size
					p.size = actualSize
					if p.b.best() == p {
						p.b.size = actualSize
					}
				}
				p.verified = true
				intact = true
			} else {
				s.log.Error("dropped a blob because its content has changed on the disk", "digest", digest, "path", p.t.path)
				files = p.names()
				s.take(p)
				corrupt = true
			}
		} else if errors.Is(statErr, fs.ErrNotExist) && p.b.on(p.t) == p {
			s.take(p)
		}
		gone := p.b.on(p.t) != p || p.t.failed.Load()
		s.mu.Unlock()
		s.remove(p.t, files...)
		if corrupt {
			s.removeManifest(p.t, digest)
		}
		p.t.mu.Unlock()
		if intact || corrupt {
			return intact, corrupt, nil
		}
		if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			return false, false, s.check(p.t, statErr)
		}
		if gone {
			return false, false, nil
		}
	}
	return false, false, fmt.Errorf("blob %s kept changing while being checked", p.b.digest)
}

// settle makes a blob survive a power failure and gives it its final name. One
// that is pinned also keeps the first name until it is released.
func (s *Store) settle(p *place) {
	t, first, final := p.t, name(p.b.digest, false), name(p.b.digest, true)
	s.mu.Lock()
	synced, size := p.synced, p.size
	s.mu.Unlock()
	var err error
	if !synced {
		f, openErr := t.root.OpenFile(first, os.O_RDWR, 0)
		if openErr != nil {
			if !errors.Is(openErr, fs.ErrNotExist) {
				err = s.check(t, openErr)
				if !t.failed.Load() {
					s.mu.Lock()
					if p.b.on(t) == p && !p.synced {
						s.queueSettleRetryLocked(t, p)
					}
					s.mu.Unlock()
					s.log.Warn("could not open a blob to sync; will retry", "digest", p.b.digest, "error", err)
				}
			}
			return // gone, or it is checked at the next start or retry
		}
		if err = writeOut(f, size); err == nil {
			err = syncFileFn(f)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}

	t.mu.Lock()
	s.mu.Lock()
	ours, pinned := p.b.on(t) == p, p.b.pins > 0
	synced, twice := p.synced, p.twice
	if !ours || (synced && !twice) {
		delete(t.settleRetry, p)
	}
	s.mu.Unlock()
	switch {
	case !ours:
		t.mu.Unlock()
		return
	case synced:
		if twice && !pinned {
			if s.removeOne(t, first) {
				s.mu.Lock()
				if p.b.on(t) == p {
					p.twice = false
					delete(t.settleRetry, p)
				}
				s.mu.Unlock()
			} else if !t.failed.Load() {
				s.mu.Lock()
				if p.b.on(t) == p {
					s.queueSettleRetryLocked(t, p)
				}
				s.mu.Unlock()
			}
		}
		t.mu.Unlock()
		return
	case err != nil:
		err = s.check(t, err)
		if !t.failed.Load() {
			s.mu.Lock()
			if p.b.on(t) == p && !p.synced {
				s.queueSettleRetryLocked(t, p)
			}
			s.mu.Unlock()
			s.log.Warn("could not sync a blob; will retry", "digest", p.b.digest, "error", err)
		}
		t.mu.Unlock()
		return
	case pinned:
		err = t.root.Link(first, final)
	default:
		err = t.root.Rename(first, final)
	}
	if err == nil {
		s.mu.Lock()
		if p.b.on(t) == p {
			p.synced, p.twice = true, pinned
			delete(t.settleRetry, p)
			s.clearQuarantinedLocked(t, p.b.digest, true)
		}
		s.mu.Unlock()
		t.mu.Unlock()
		s.saveQuarantine(t)
		return
	}
	// Some file systems have no links, or a transient error blocked rename.
	// Retry during tidy so the blob reaches its final name later.
	if err = s.check(t, err); !t.failed.Load() {
		s.mu.Lock()
		if p.b.on(t) == p {
			s.queueSettleRetryLocked(t, p)
		}
		s.mu.Unlock()
		if !pinned {
			s.log.Warn("could not make a blob permanent", "digest", p.b.digest, "error", err)
		}
	}
	t.mu.Unlock()
}

// queueSettleRetryLocked records p for a later settle retry from tidy. mu is held.
func (s *Store) queueSettleRetryLocked(t *tier, p *place) {
	if s.stopped || t.failed.Load() {
		return
	}
	if t.settleRetry == nil {
		t.settleRetry = make(map[*place]struct{})
	}
	t.settleRetry[p] = struct{}{}
}

// retrySettle moves previously failed settles back onto t.unsynced.
func (s *Store) retrySettle(t *tier) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || t.failed.Load() || len(t.settleRetry) == 0 {
		return
	}
	for p := range t.settleRetry {
		delete(t.settleRetry, p)
		if p.b.on(t) == p && (!p.synced || p.twice) {
			t.unsynced = append(t.unsynced, p)
		}
	}
	if len(t.unsynced) > 0 && !t.settling {
		t.settling = true
		s.work.Go(func() { s.settleAll(t) })
	}
}

// settleLater leaves settle to the background, where each disk has one blob after
// the other. mu is held.
func (s *Store) settleLater(p *place) {
	t := p.t
	if p.synced && !p.twice || s.stopped {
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
	if !s.stopped && !t.indexRunning && len(t.indexQueue) > 0 {
		t.indexRunning = true
		s.work.Go(func() { s.indexQueued(t) })
	}
}

// remove deletes files. t.mu is held.
func (s *Store) remove(t *tier, files ...string) {
	for _, file := range files {
		s.removeOne(t, file)
	}
}

// removeOne deletes one file and reports whether it is gone. t.mu is held.
func (s *Store) removeOne(t *tier, file string) bool {
	err := t.root.Remove(file)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err = s.check(t, err); !t.failed.Load() {
		s.log.Warn("could not delete a file", "error", err)
	}
	return false
}

// measure asks the disk how much it can take. t.mu is held.
func (s *Store) measure(t *tier) error {
	d, err := s.o.Space(t.path)
	if err != nil {
		return s.check(t, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !t.failed.Load() {
		t.limit = max(0, min(t.max, t.used+t.held-t.unseen+d.Free-spare(d.Total)))
	}
	return nil
}

// spare is what blobs leave free on a disk: besides the reserve as much again for
// the disks of VMs and whatever else is there, until yield has made room for them.
func spare(total int64) int64 { return 2 * hostinfo.DiskReserve(total) }

// replicaHeadroom returns the bytes available on t for a background replica
// while keeping at least 20% of t.limit free, including held/in-flight bytes.
// It returns a negative value when t cannot satisfy the floor. mu is held.
func (t *tier) replicaHeadroom() int64 {
	if t.limit <= 0 || t.used < 0 || t.held < 0 || t.held > math.MaxInt64-t.used {
		return -1
	}
	used := t.used + t.held
	floor := t.limit / 5
	if t.limit-used < floor {
		return -1
	}
	return t.limit - used - floor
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
	var room int64
	if w.replica {
		evict = false
		room = t.replicaHeadroom()
	} else {
		room = t.limit - t.used - t.held
	}
	var out []*place
	if room < n && evict {
		var size int64
		out, size = s.oldest(t, n-room)
		room += size
	}
	if room < n || t.failed.Load() || w.released {
		s.mu.Unlock()
		if w.released {
			return errOver
		}
		return ErrFull
	}
	from := w.reserved
	w.reserved += n
	w.unseen += n
	t.held += n
	t.unseen += n
	to := w.reserved
	s.mu.Unlock()

	evicted := false
	commitEvict := func() {
		if evicted || len(out) == 0 {
			return
		}
		evicted = true
		var files []string
		var manifestDigests []string
		s.mu.Lock()
		for _, p := range out {
			if p.b.on(t) == p && p.b.pins == 0 {
				files = append(files, p.names()...)
				manifestDigests = append(manifestDigests, p.b.digest)
				s.take(p)
			}
		}
		s.mu.Unlock()
		s.remove(t, files...)
		for _, d := range manifestDigests {
			s.removeManifest(t, d)
		}
	}

	var seen bool
	var err error
	if n > 0 {
		seen, err = preallocateFn(w.f, from, to)
		if err != nil && len(out) > 0 && isOneOf(err, diskFull) {
			if d, dErr := s.o.Space(t.path); dErr == nil && d.Free < n {
				commitEvict()
				seen, err = preallocateFn(w.f, from, to)
			}
		}
		if err != nil {
			s.mu.Lock()
			w.reserved -= n
			w.unseen -= n
			t.held -= n
			t.unseen -= n
			s.mu.Unlock()
			return s.check(t, err)
		}
	}
	commitEvict()
	s.mu.Lock()
	if seen {
		w.unseen -= n
		t.unseen -= n
	}
	if t.used+t.held > t.limit/10*9 {
		s.tidySoon()
	}
	s.mu.Unlock()
	return nil
}

// yield drops blobs from a disk that something else has filled. Moving them to an
// HDD would take too long.
func (s *Store) yield(t *tier) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s.measure(t) != nil {
		return
	}
	var files []string
	var manifestDigests []string
	s.mu.Lock()
	out, _ := s.oldest(t, t.used+t.held-t.limit)
	for _, p := range out {
		files = append(files, p.names()...)
		manifestDigests = append(manifestDigests, p.b.digest)
		s.take(p)
	}
	s.mu.Unlock()
	s.remove(t, files...)
	for _, d := range manifestDigests {
		s.removeManifest(t, d)
	}
}

// oldest returns the blobs that have to leave a tier to make room for n bytes, or
// all that may leave it, and their size. mu is held.
func (s *Store) oldest(t *tier, n int64) (out []*place, size int64) {
	if n <= 0 {
		return nil, 0
	}
	for _, p := range s.unused(t) {
		if size >= n {
			break
		}
		size += p.size
		out = append(out, p)
	}
	return out, size
}

// most is how much one of the disks could take without the blobs that may leave it.
func (s *Store) most() (n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tiers {
		_, idle := s.oldest(t, math.MaxInt64)
		n = max(n, t.limit-t.used-t.held+idle)
	}
	return n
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
