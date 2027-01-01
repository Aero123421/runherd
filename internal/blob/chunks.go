package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	maxDonorChunks = 262_144
	maxDonorLocs   = 2
)

// donorLoc points to one verified chunk inside an existing flat blob file.
type donorLoc struct {
	digest string
	off    int64
	size   uint32
}

type indexCall struct {
	done   chan struct{}
	recipe []byte
	err    error
}

func manifestName(digest string) string {
	h := strings.TrimPrefix(digest, "sha256:")
	return "manifests/" + h[:2] + "/" + h
}

// loadManifests reads sidecar recipes for already-loaded flat blobs on t and
// removes orphan or corrupt manifest files without touching blobs/.
func (s *Store) loadManifests(t *tier) {
	if unfinished, err := fs.Glob(t.root.FS(), "tmp/manifest-*"); err == nil {
		for _, file := range unfinished {
			_ = t.root.Remove(file)
		}
	}
	var remove []string
	_ = fs.WalkDir(t.root.FS(), "manifests", func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		h := d.Name()
		digest := "sha256:" + h
		if !valid(digest) || file != manifestName(digest) {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > MaxRecipeBytes {
			remove = append(remove, file)
			return nil
		}
		s.mu.Lock()
		b := s.blobs[digest]
		var wantSize int64 = -1
		if b != nil && b.on(t) != nil {
			wantSize = b.size
		}
		s.mu.Unlock()
		if wantSize < MinChunkedBlob {
			remove = append(remove, file)
			return nil
		}
		raw, err := t.root.ReadFile(file)
		if err != nil {
			return nil
		}
		descs, _, err := DecodeRecipe(raw, wantSize)
		if err != nil {
			remove = append(remove, file)
			return nil
		}
		s.mu.Lock()
		if b := s.blobs[digest]; b != nil && b.on(t) != nil && b.size == wantSize {
			s.registerDonorsLocked(digest, descs)
		}
		s.mu.Unlock()
		return nil
	})
	for _, file := range remove {
		_ = t.root.Remove(file)
	}
}

// registerDonorsLocked records chunks of digest in the bounded in-memory donor
// index. Store.mu must be held.
func (s *Store) registerDonorsLocked(digest string, descs []ChunkDesc) {
	b := s.blobs[digest]
	if b == nil {
		return
	}
	if s.donors == nil {
		s.donors = map[[32]byte][]donorLoc{}
	}
	var off int64
	for _, c := range descs {
		loc := donorLoc{digest: digest, off: off, size: c.Size}
		off += int64(c.Size)
		existing, ok := s.donors[c.Digest]
		if !ok && len(s.donors) >= maxDonorChunks {
			continue
		}
		if slices.Contains(existing, loc) {
			continue
		}
		hasDigest := slices.ContainsFunc(existing, func(old donorLoc) bool { return old.digest == digest })
		if len(existing) < maxDonorLocs {
			s.donors[c.Digest] = append(existing, loc)
			if !hasDigest {
				b.donors = append(b.donors, c.Digest)
			}
		} else {
			// Replace oldest entry if it is no longer present.
			for i, old := range existing {
				if s.blobs[old.digest] == nil {
					existing[i] = loc
					if !hasDigest {
						b.donors = append(b.donors, c.Digest)
					}
					break
				}
			}
		}
	}
}

// removeDonorsLocked drops all donor index entries belonging to b without
// scanning s.donors. Store.mu must be held.
func (s *Store) removeDonorsLocked(b *blob) {
	if len(b.donors) == 0 || s.donors == nil {
		b.donors = nil
		return
	}
	for _, cd := range b.donors {
		locs := s.donors[cd]
		if len(locs) == 0 {
			continue
		}
		locs = slices.DeleteFunc(locs, func(l donorLoc) bool { return l.digest == b.digest })
		if len(locs) == 0 {
			delete(s.donors, cd)
		} else {
			s.donors[cd] = locs
		}
	}
	b.donors = nil
}

// removeManifest deletes a blob's sidecar manifest from t. t.mu must be held.
func (s *Store) removeManifest(t *tier, digest string) {
	if digest == "" || t == nil || t.root == nil {
		return
	}
	err := t.root.Remove(manifestName(digest))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = s.check(t, err)
	}
}

// saveManifest atomically writes a validated recipe sidecar to t for digest.
// Failures are logged and ignored so they never fail a committed flat blob.
func (s *Store) saveManifest(t *tier, digest string, raw []byte) {
	if t == nil || t.failed.Load() || len(raw) == 0 || len(raw) > MaxRecipeBytes {
		return
	}
	tmp := fmt.Sprintf("tmp/manifest-%016x", rand.Uint64())
	f, err := t.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = t.root.Remove(tmp)
		return
	}
	dest := manifestName(digest)
	t.mu.Lock()
	defer t.mu.Unlock()
	s.mu.Lock()
	present := !t.failed.Load() && s.blobs[digest].on(t) != nil
	s.mu.Unlock()
	if !present {
		_ = t.root.Remove(tmp)
		return
	}
	if err = t.root.Mkdir(path.Dir(dest), 0o700); err == nil || errors.Is(err, fs.ErrExist) {
		err = t.root.Rename(tmp, dest)
	}
	if err != nil {
		_ = t.root.Remove(tmp)
		s.log.Debug("could not persist chunk recipe", "digest", digest, "error", err)
	}
}

// indexQueued scans one file at a time per tier, yielding to pending
// writes. Otherwise evicted files can keep most of a full disk allocated
// through open scan handles. Explicit Recipe requests bypass the queue.
func (s *Store) indexQueued(t *tier) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(t.indexQueue) > 0 && !s.stopped && !t.settling {
		var p *place
		for p = range t.indexQueue {
			break
		}
		delete(t.indexQueue, p)
		s.indexBlobLater(p.b.digest, p.size)
		if call := s.indexing[p.b.digest]; call != nil {
			s.mu.Unlock()
			<-call.done
			s.mu.Lock()
		}
	}
	t.indexRunning = false
}

// indexBlobLater computes and saves a sidecar recipe for a newly committed flat
// blob in the background. mu is held.
func (s *Store) indexBlobLater(digest string, size int64) {
	if s.stopped || size < MinChunkedBlob || s.indexing[digest] != nil {
		return
	}
	if s.indexing == nil {
		s.indexing = map[string]*indexCall{}
	}
	call := &indexCall{done: make(chan struct{})}
	s.indexing[digest] = call
	s.work.Go(func() {
		defer close(call.done)
		raw, err := s.computeRecipe(s.ctx, digest)
		s.mu.Lock()
		call.recipe, call.err = raw, err
		if s.indexing[digest] == call {
			delete(s.indexing, digest)
		}
		s.mu.Unlock()
	})
}

func (s *Store) computeRecipe(ctx context.Context, digest string) ([]byte, error) {
	s.mu.Lock()
	b := s.blobs[digest]
	var p *place
	var wantSize int64
	if b != nil {
		p = b.best()
		if p != nil {
			wantSize = p.size
		}
	}
	s.mu.Unlock()
	if p == nil || wantSize < MinChunkedBlob {
		return nil, ErrNotFound
	}
	// Check if a sidecar manifest already exists on disk.
	if raw, descs, ok := s.readManifest(p.t, digest, wantSize); ok {
		s.mu.Lock()
		if b := s.blobs[digest]; b != nil && b.on(p.t) != nil {
			s.registerDonorsLocked(digest, descs)
		}
		s.mu.Unlock()
		return raw, nil
	}
	done, err := p.t.turn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	f, err := s.openPlace(p)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		_ = f.Close()
		return nil, context.Cause(ctx)
	}
	whole := sha256.New()
	var descs []ChunkDesc
	var total int64
	err = SplitCDC(io.TeeReader(f.f, whole), func(cd [32]byte, data []byte) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if len(descs) >= MaxRecipeChunks {
			return ErrBadRecipe
		}
		total += int64(len(data))
		descs = append(descs, ChunkDesc{Digest: cd, Size: uint32(len(data))})
		return nil
	})
	// An evicted file still occupies disk space until its last reader
	// closes. Do not keep the blob open while syncing its sidecar.
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	if total != wantSize || "sha256:"+hex.EncodeToString(whole.Sum(nil)) != digest {
		return nil, ErrDigest
	}
	raw, err := EncodeRecipe(total, descs)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if b := s.blobs[digest]; b != nil && b.on(p.t) != nil {
		s.registerDonorsLocked(digest, descs)
	}
	s.mu.Unlock()
	s.saveManifest(p.t, digest, raw)
	return raw, nil
}

func (s *Store) readManifest(t *tier, digest string, wantSize int64) ([]byte, []ChunkDesc, bool) {
	raw, err := t.root.ReadFile(manifestName(digest))
	if err != nil || len(raw) > MaxRecipeBytes {
		return nil, nil, false
	}
	descs, _, err := DecodeRecipe(raw, wantSize)
	if err != nil {
		return nil, nil, false
	}
	return raw, descs, true
}

// Recipe returns the encoded RHM1 recipe for digest from either a committed
// local blob (computing and caching it lazily if needed) or an active in-flight
// assembly transfer. Returns ErrNotFound for unknown or small (< MinChunkedBlob)
// blobs.
func (s *Store) Recipe(ctx context.Context, digest string) ([]byte, error) {
	if !valid(digest) {
		return nil, ErrNotFound
	}
	if !s.busy() {
		return nil, ErrNotFound
	}
	defer s.work.Done()
	s.mu.Lock()
	if t := s.transfers[digest]; t != nil && t.asm != nil {
		raw := t.asm.recipeBytes()
		if len(raw) > 0 {
			s.mu.Unlock()
			return raw, nil
		}
	}
	b := s.blobs[digest]
	var p *place
	var wantSize int64
	if b != nil {
		p = b.best()
		if p != nil {
			wantSize = p.size
		}
	}
	call := s.indexing[digest]
	s.mu.Unlock()

	if p == nil || wantSize < MinChunkedBlob {
		return nil, ErrNotFound
	}
	if raw, descs, ok := s.readManifest(p.t, digest, wantSize); ok {
		s.mu.Lock()
		if cur := s.blobs[digest]; cur != nil && cur.on(p.t) != nil {
			s.registerDonorsLocked(digest, descs)
		}
		s.mu.Unlock()
		return raw, nil
	}
	// A peer's HTTP request can time out before a large disk scan
	// finishes. Let the store own the scan and each waiter own its wait.
	if call == nil {
		s.mu.Lock()
		s.indexBlobLater(digest, wantSize)
		call = s.indexing[digest]
		s.mu.Unlock()
		if call == nil {
			return nil, ErrNotFound
		}
	}
	select {
	case <-call.done:
		return call.recipe, call.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// HaveChunks reports which chunks of digest this store currently holds.
// When the whole blob is already committed locally, complete is true and ok is
// true. When an active chunked transfer is in flight with a validated recipe,
// bits is an MSB-first bitfield of verified chunks (count chunks total).
func (s *Store) HaveChunks(digest string) (bits []byte, count int, complete, ok bool) {
	if !valid(digest) {
		return nil, 0, false, false
	}
	s.mu.Lock()
	if b := s.blobs[digest]; b != nil && b.best() != nil {
		s.mu.Unlock()
		return nil, 0, true, true
	}
	t := s.transfers[digest]
	var a *assembler
	if t != nil {
		a = t.asm
	}
	s.mu.Unlock()
	if a == nil {
		return nil, 0, false, false
	}
	bits, count, ok = a.haveBits()
	return bits, count, false, ok
}

// OpenChunk opens a verified chunk for reading from either an active in-flight
// assembly transfer (when hintBlob matches) or any committed local flat blob in
// the donor index. Does not bump LRU timestamps on donor blobs.
func (s *Store) OpenChunk(chunkDigest [32]byte, hintBlob string) (io.ReadCloser, int64, error) {
	if valid(hintBlob) {
		if rc, sz, err := s.openTransferChunk(hintBlob, chunkDigest); err == nil {
			return rc, sz, nil
		}
		if rc, sz, err := s.openHintedBlobChunk(hintBlob, chunkDigest); err == nil {
			return rc, sz, nil
		}
	}
	return s.openDonorChunk(chunkDigest)
}

func (s *Store) openTransferChunk(blobDigest string, chunkDigest [32]byte) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	t := s.transfers[blobDigest]
	var a *assembler
	if t != nil {
		a = t.asm
	}
	s.mu.Unlock()
	if a == nil {
		return nil, 0, ErrNotFound
	}
	tTier, file, off, size, ok := a.chunkLocation(chunkDigest)
	if !ok {
		return nil, 0, ErrNotFound
	}
	f, err := tTier.root.Open(file)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < off+int64(size) {
		_ = f.Close()
		return nil, 0, ErrNotFound
	}
	return &sectionReadCloser{
		SectionReader: io.NewSectionReader(f, off, int64(size)),
		closeFn:       f.Close,
	}, int64(size), nil
}

func (s *Store) openHintedBlobChunk(blobDigest string, chunkDigest [32]byte) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	b := s.blobs[blobDigest]
	var p *place
	var wantSize int64
	if b != nil {
		p = b.best()
		if p != nil {
			wantSize = p.size
		}
	}
	s.mu.Unlock()
	if p == nil || wantSize < MinChunkedBlob {
		return nil, 0, ErrNotFound
	}
	_, descs, ok := s.readManifest(p.t, blobDigest, wantSize)
	if !ok {
		return nil, 0, ErrNotFound
	}
	var off int64
	for _, c := range descs {
		if c.Digest == chunkDigest {
			return s.openDonorAt(donorLoc{digest: blobDigest, off: off, size: c.Size})
		}
		off += int64(c.Size)
	}
	return nil, 0, ErrNotFound
}

func (s *Store) openDonorChunk(chunkDigest [32]byte) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	locs := slices.Clone(s.donors[chunkDigest])
	var alive []donorLoc
	for _, loc := range locs {
		if s.blobs[loc.digest] != nil {
			alive = append(alive, loc)
		}
	}
	if len(alive) == 0 {
		delete(s.donors, chunkDigest)
	} else if len(alive) != len(locs) {
		s.donors[chunkDigest] = alive
	}
	s.mu.Unlock()
	for _, loc := range alive {
		if rc, sz, err := s.openDonorAt(loc); err == nil {
			return rc, sz, nil
		}
	}
	return nil, 0, ErrNotFound
}

func (s *Store) openDonorAt(loc donorLoc) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	b := s.blobs[loc.digest]
	var p *place
	if b != nil {
		p = b.best()
	}
	s.mu.Unlock()
	if p == nil {
		return nil, 0, ErrNotFound
	}
	f, err := s.openPlace(p)
	if err != nil {
		return nil, 0, err
	}
	if f.size < loc.off+int64(loc.size) {
		_ = f.Close()
		return nil, 0, ErrNotFound
	}
	return &sectionReadCloser{
		SectionReader: io.NewSectionReader(f.f, loc.off, int64(loc.size)),
		closeFn:       f.Close,
	}, int64(loc.size), nil
}

func (s *Store) dropDonorLoc(chunkDigest [32]byte, bad donorLoc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	locs := s.donors[chunkDigest]
	if len(locs) == 0 {
		return
	}
	locs = slices.DeleteFunc(locs, func(l donorLoc) bool { return l == bad })
	if len(locs) == 0 {
		delete(s.donors, chunkDigest)
	} else {
		s.donors[chunkDigest] = locs
	}
	if !slices.ContainsFunc(locs, func(l donorLoc) bool { return l.digest == bad.digest }) {
		if b := s.blobs[bad.digest]; b != nil {
			b.donors = slices.DeleteFunc(b.donors, func(d [32]byte) bool { return d == chunkDigest })
		}
	}
}

// copyLocalChunk copies a chunk from any existing local flat donor into dst at
// dstOff, verifying its SHA-256 matches want before returning true.
func (s *Store) copyLocalChunk(dst *os.File, dstOff int64, want ChunkDesc, buf []byte) (bool, error) {
	s.mu.Lock()
	locs := slices.Clone(s.donors[want.Digest])
	var alive []donorLoc
	for _, loc := range locs {
		if s.blobs[loc.digest] != nil && loc.size == want.Size {
			alive = append(alive, loc)
		}
	}
	if len(alive) == 0 {
		delete(s.donors, want.Digest)
	} else if len(alive) != len(locs) {
		s.donors[want.Digest] = alive
	}
	s.mu.Unlock()
	for _, loc := range alive {
		rc, sz, err := s.openDonorAt(loc)
		if err != nil || sz != int64(want.Size) {
			if rc != nil {
				_ = rc.Close()
			}
			continue
		}
		h := sha256.New()
		var written int64
		var readErr error
		for written < int64(want.Size) {
			wantRead := min(int64(len(buf)), int64(want.Size)-written)
			n, err := rc.Read(buf[:wantRead])
			if n > 0 {
				h.Write(buf[:n])
				if _, werr := dst.WriteAt(buf[:n], dstOff+written); werr != nil {
					_ = rc.Close()
					return false, werr
				}
				written += int64(n)
			}
			if err != nil {
				readErr = err
				break
			}
		}
		_ = rc.Close()
		var sum [32]byte
		h.Sum(sum[:0])
		if written == int64(want.Size) && (readErr == nil || errors.Is(readErr, io.EOF)) && sum == want.Digest {
			return true, nil
		}
		if readErr == nil || errors.Is(readErr, io.EOF) {
			s.dropDonorLoc(want.Digest, loc)
		}
	}
	return false, nil
}

type sectionReadCloser struct {
	*io.SectionReader
	closeFn func() error
}

func (s *sectionReadCloser) Close() error { return s.closeFn() }
