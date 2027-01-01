package blob

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"time"
)

const (
	// Smaller blobs stay on the SSD. An HDD would spend its time looking for them.
	demoteMin = 1 << 20
	// A demotion lets others use the HDD after each part of this size.
	demotePart = 64 << 20
)

// Run moves and drops blobs until ctx ends. When the context that Open got has
// ended too, the disks are free for the next one who opens them after that.
func (s *Store) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	go s.watch(ctx)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for ctx.Err() == nil {
		s.tidy(ctx)
		select {
		case <-tick.C:
		case <-s.wake:
		case <-ctx.Done():
		}
	}
	if s.ctx.Err() != nil {
		select {
		case <-s.closed:
		case <-time.After(10 * time.Second): // a disk does not answer
		}
	}
	return nil
}

// watch looks at the disks often, because VMs write a lot in a short time.
func (s *Store) watch(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		if !s.busy() {
			return
		}
		for _, hdd := range []bool{false, true} {
			for _, t := range s.disks(hdd) {
				s.yield(t)
			}
		}
		s.work.Done()
	}
}

// tidySoon makes Run look at the disks now.
func (s *Store) tidySoon() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Store) tidy(ctx context.Context) {
	if !s.busy() {
		return
	}
	defer s.work.Done()
	s.saveUses()
	hdds := s.disks(true)
	for _, t := range hdds {
		s.retrySettle(t)
		s.trim(ctx, t)
		s.flushQuarantine(t)
	}
	for _, t := range s.disks(false) {
		s.retrySettle(t)
		if len(hdds) > 0 {
			s.demoteOld(ctx, t)
		}
		s.trim(ctx, t)
		s.flushQuarantine(t)
	}
}

// saveUses writes the last use of blobs into their files, so that it is known
// after the next start. Once an hour is enough for a blob.
func (s *Store) saveUses() {
	uses := map[*place]time.Time{}
	s.mu.Lock()
	for _, b := range s.blobs {
		if p := b.best(); b.used.Sub(p.saved).Abs() >= time.Hour {
			p.saved = b.used
			uses[p] = b.used
		}
	}
	s.mu.Unlock()
	for p, used := range uses {
		p.t.mu.Lock()
		s.mu.Lock()
		if p.b.on(p.t) != p || p.t.failed.Load() {
			s.mu.Unlock()
			p.t.mu.Unlock()
			continue
		}
		file := p.name()
		s.mu.Unlock()
		err := p.t.root.Chtimes(file, used, used)
		p.t.mu.Unlock()
		_ = s.check(p.t, err)
	}
}

// demoteOld moves what nobody used for a while from an SSD to the HDDs, as long as
// they have room. The largest blobs go first.
func (s *Store) demoteOld(ctx context.Context, t *tier) {
	hdds := s.disks(true)
	if len(hdds) == 0 {
		return
	}
	type candidate struct {
		p      *place
		size   int64
		digest string
	}
	var cands []candidate
	now := s.now()
	s.mu.Lock()
	var maxRoom int64
	for _, h := range hdds {
		if r := h.limit/10*9 - (h.used + h.held); r > maxRoom {
			maxRoom = r
		}
	}
	for _, b := range s.blobs {
		if p := b.on(t); p != nil && b.pins == 0 && b.size >= demoteMin && now.Sub(b.used) >= s.o.DemoteAfter && (b.hdd != nil || b.size <= maxRoom) {
			cands = append(cands, candidate{p: p, size: b.size, digest: b.digest})
		}
	}
	s.mu.Unlock()
	if len(cands) == 0 {
		return
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(b.size, a.size), cmp.Compare(a.digest, b.digest))
	})
	old := make([]*place, len(cands))
	for i, c := range cands {
		old[i] = c.p
	}
	s.evacuate(ctx, old, now, false)
}

// trim makes a disk that is more than 90% full 80% full. From an SSD, blobs move
// to an HDD if they can.
func (s *Store) trim(ctx context.Context, t *tier) {
	t.mu.Lock()
	err := s.measure(t)
	t.mu.Unlock()
	if err != nil {
		return
	}
	var out []*place
	now := s.now()
	s.mu.Lock()
	if level := t.used + t.held; level > t.limit/10*9 {
		out, _ = s.oldest(t, level-t.limit/10*8)
	}
	s.mu.Unlock()
	s.evacuate(ctx, out, now, true)
}

// evacuate takes blobs off a disk, one after the other, except those that somebody
// has used since. From an SSD they go to an HDD. Where that is not possible, force
// decides whether a blob is dropped or stays.
func (s *Store) evacuate(ctx context.Context, blobs []*place, since time.Time, force bool) {
	s.evacuateWith(ctx, blobs, since, force, s.verifyPeer)
}

func (s *Store) evacuateWith(ctx context.Context, blobs []*place, since time.Time, force bool, verify func(*place, *place) (bool, error)) {
	var failed error
	for _, p := range blobs {
		b := p.b
		unused := func() bool { return ctx.Err() == nil && b.pins == 0 && !b.used.After(since) }
		s.mu.Lock()
		goes, peer, pSize := unused(), b.hdd, p.size
		if p.t.hdd {
			peer = nil
		}
		safe := peer != nil
		s.mu.Unlock()
		var checkPeer *place
		if goes && peer != nil {
			ok, err := verify(peer, p)
			if err != nil {
				goes, safe = false, false
				if !isOneOf(err, diskBroken) {
					failed = err
				}
			} else {
				safe = ok
				if safe {
					checkPeer = peer
				}
			}
		}
		var err error
		if goes && !safe && !p.t.hdd && pSize >= demoteMin {
			err = s.demote(ctx, p, force)
			safe = err == nil
			if !safe && !errors.Is(err, ErrFull) && !isOneOf(err, diskBroken) {
				failed = err
			}
		}
		canDrop := safe || (force && (err == nil || errors.Is(err, ErrFull) || isOneOf(err, diskBroken)))
		if goes && canDrop {
			requireHDD := !p.t.hdd && safe
			s.drop(p, func() bool {
				if !unused() {
					return false
				}
				if checkPeer != nil {
					return b.hdd == checkPeer && !checkPeer.t.failed.Load() && checkPeer.synced && checkPeer.verified
				}
				if requireHDD && !b.doomed {
					return b.hdd != nil && !b.hdd.t.failed.Load() && b.hdd.synced && b.hdd.verified
				}
				return true
			})
		}
	}
	if failed != nil && ctx.Err() == nil {
		s.log.Warn("could not move blobs to an HDD", "error", failed)
	}
}

// verifyPeer hashes peer and confirms it is still durable on disk before
// relying on it to drop p from the SSD.
func (s *Store) verifyPeer(peer, _ *place) (safe bool, err error) {
	intact, _, verifyErr := s.verifyPlace(peer)
	if verifyErr != nil || !intact {
		return false, verifyErr
	}
	s.mu.Lock()
	safe = peer.b.on(peer.t) == peer && !peer.t.failed.Load() && peer.synced && peer.verified
	s.mu.Unlock()
	return safe, nil
}

// demote copies a blob from an SSD to an HDD. Only with force other blobs may have
// to go for it. A blob that is gone or broken by now is no error.
func (s *Store) demote(ctx context.Context, p *place, force bool) error {
	if len(s.disks(true)) == 0 {
		return ErrFull
	}
	s.mu.Lock()
	if p.b.on(p.t) != p {
		s.mu.Unlock()
		return nil
	}
	size := p.size
	s.mu.Unlock()
	w, err := s.demoted(size, force)
	if err != nil {
		return err
	}
	defer w.Abort()
	r, err := s.openPlace(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer r.Close()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	for more := true; more; {
		done, err := w.t.turn(ctx)
		if err != nil {
			return err
		}
		n, err := io.CopyBuffer(w, io.LimitReader(r, demotePart), *buf)
		if err == nil {
			err = s.check(w.t, w.f.Sync())
		}
		done()
		if err != nil {
			return err
		}
		more = n == demotePart
	}
	digest, err := w.finish(w.end)
	if err != nil {
		return err
	}
	if digest != p.b.digest {
		intact, corrupt, verifyErr := s.verifyPlace(p)
		if verifyErr != nil {
			return verifyErr
		}
		if corrupt {
			return nil
		}
		if !intact {
			s.mu.Lock()
			gone := p.b.on(p.t) != p
			s.mu.Unlock()
			if gone {
				return nil
			}
			return ErrDigest
		}
		s.log.Warn("a copy to the hard disk did not match its digest, but the source copy is intact; leaving it on disk", "digest", p.b.digest, "path", p.t.path)
		return ErrDigest
	}
	_, err = w.publish(digest, w.end, true)
	return err
}

// demoted starts a blob on an HDD that is not 90% full with it, or with force on
// one that has to drop others for it.
func (s *Store) demoted(size int64, force bool) (*Writer, error) {
	for _, t := range s.disks(true) {
		s.mu.Lock()
		room := t.used+t.held+size <= t.limit/10*9
		s.mu.Unlock()
		if room {
			if w, err := s.newWriter(t, size, false); !errors.Is(err, ErrFull) {
				return w, err
			}
		}
	}
	if force {
		for _, t := range s.disks(true) {
			if w, err := s.newWriter(t, size, true); !errors.Is(err, ErrFull) {
				return w, err
			}
		}
	}
	return nil, ErrFull
}
