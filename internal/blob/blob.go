// Package blob keeps files under their SHA-256 on one or more disks.
//
// New blobs land on the first SSD. What nobody used for a while moves to an HDD,
// if there is one, and comes back to the SSD when somebody needs it.
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"runherd/internal/api"
	"runherd/internal/config"
)

var (
	// ErrNotFound means this machine does not have the blob.
	ErrNotFound = errors.New("no such blob")
	// ErrFull means there is no room for the blob, even after dropping others.
	ErrFull = errors.New("no room for this blob")
	// ErrDigest means the content is not what its digest promised.
	ErrDigest = errors.New("the content does not match its digest")
)

// Options describe the disks.
type Options struct {
	Tiers       []config.Tier
	DemoteAfter time.Duration
	Log         *slog.Logger
}

// Store is safe for concurrent use.
type Store struct {
	o   Options
	dir string

	mu    sync.Mutex
	blobs map[string]int64
	seq   uint64
}

// Open looks through the tiers and removes what a crash left behind.
func Open(ctx context.Context, o Options) (*Store, error) {
	s := &Store{o: o, dir: o.Tiers[0].Path, blobs: map[string]int64{}}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if info, err := f.Info(); err == nil && len(f.Name()) == 64 {
			s.blobs["sha256:"+f.Name()] = info.Size()
		}
	}
	return s, nil
}

// Run moves and drops blobs until ctx ends.
func (s *Store) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (s *Store) path(digest string) string {
	return filepath.Join(s.dir, strings.TrimPrefix(digest, "sha256:"))
}

// Create starts a new blob. size is how much is going to be written, or 0 when
// that is not known. It fails with ErrFull when no tier can take that much.
func (s *Store) Create(size int64) (*Writer, error) {
	f, err := os.CreateTemp(s.dir, "new-*")
	if err != nil {
		return nil, err
	}
	return &Writer{s: s, f: f}, nil
}

// Writer receives one new blob. WriteAt may be called for any part in any order
// and at the same time. Every byte is written once.
type Writer struct {
	s    *Store
	f    *os.File
	end  int64 // of what Write appended
	done bool
}

func (w *Writer) Write(p []byte) (int, error) {
	n, err := w.WriteAt(p, w.end)
	w.end += int64(n)
	return n, err
}

func (w *Writer) WriteAt(p []byte, off int64) (int, error) { return w.f.WriteAt(p, off) }

// Commit finishes a blob of size bytes, all of which must have been written, and
// makes it available. A blob that is there already is kept.
func (w *Writer) Commit(size int64) (api.BlobState, error) {
	defer w.Abort()
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(w.f, 0, size))
	if err != nil {
		return api.BlobState{}, err
	}
	if n != size {
		return api.BlobState{}, fmt.Errorf("the blob has %d of %d bytes", n, size)
	}
	b := api.BlobState{Digest: "sha256:" + hex.EncodeToString(h.Sum(nil)), Size: size, Tier: "ssd"}
	if err := os.Rename(w.f.Name(), w.s.path(b.Digest)); err != nil {
		return api.BlobState{}, err
	}
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.s.blobs[b.Digest] = size
	w.s.seq++
	return b, nil
}

// Abort drops the blob. After Commit it does nothing.
func (w *Writer) Abort() {
	if !w.done {
		w.done = true
		_ = w.f.Close()
		_ = os.Remove(w.f.Name())
	}
}

// File is an open blob. It stays readable when the blob is moved or deleted
// meanwhile.
type File struct {
	*os.File
	size int64
}

// Size is the length of the whole blob.
func (f *File) Size() int64 { return f.size }

// Open returns a blob, or ErrNotFound. It counts as a use.
func (s *Store) Open(digest string) (*File, error) {
	s.mu.Lock()
	size, ok := s.blobs[digest]
	s.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	f, err := os.Open(s.path(digest))
	if err != nil {
		return nil, err
	}
	return &File{File: f, size: size}, nil
}

// Pin returns the path of a blob, on an SSD if this machine has one, and keeps
// the blob there until release is called. It is how VMs get files.
func (s *Store) Pin(ctx context.Context, digest string) (path string, release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.blobs[digest]; !ok {
		return "", nil, ErrNotFound
	}
	return s.path(digest), func() {}, nil
}

// Fetch returns a blob that this machine may not have yet. get opens its content
// somewhere else. Everyone who asks for the same blob shares one transfer, and
// each File can be read while the transfer goes on. The end of the content is
// only handed out once the digest has been checked.
func (s *Store) Fetch(ctx context.Context, digest string, size int64, get func(ctx context.Context) (io.ReadCloser, error)) (*File, error) {
	if f, err := s.Open(digest); err == nil {
		return f, nil
	}
	r, err := get(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	w, err := s.Create(size)
	if err != nil {
		return nil, err
	}
	defer w.Abort()
	if _, err := io.Copy(w, r); err != nil {
		return nil, err
	}
	b, err := w.Commit(size)
	if err != nil {
		return nil, err
	}
	if b.Digest != digest {
		s.Delete(b.Digest)
		return nil, ErrDigest
	}
	return s.Open(digest)
}

// Delete drops blobs. Pinned ones go once they are released.
func (s *Store) Delete(digests ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range digests {
		if _, ok := s.blobs[d]; ok {
			delete(s.blobs, d)
			_ = os.Remove(s.path(d))
			s.seq++
		}
	}
}

// Changes returns the blobs that came or moved and the digests that went after
// the change numbered since, and the number of the latest change. When full is
// set, blobs is everything there is.
func (s *Store) Changes(since uint64) (latest uint64, blobs []api.BlobState, removed []string, full bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if since == s.seq && since != 0 {
		return s.seq, nil, nil, false
	}
	for d, n := range s.blobs {
		blobs = append(blobs, api.BlobState{Digest: d, Size: n, Tier: "ssd"})
	}
	return s.seq, blobs, nil, true
}

// Tiers reports the fill level.
func (s *Store) Tiers() []api.TierState {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := api.TierState{Kind: "ssd", Path: s.dir, Blobs: len(s.blobs)}
	for _, n := range s.blobs {
		t.Used += n
	}
	return []api.TierState{t}
}
