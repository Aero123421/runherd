package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

func openTestStore(t *testing.T, dir string, maxBytes int64) *Store {
	t.Helper()
	s, err := Open(t.Context(), Options{
		Tiers: []config.Tier{{Path: dir, Kind: "ssd", Max: config.Bytes(maxBytes)}},
		Space: func(string) (hostinfo.Disk, error) {
			return hostinfo.Disk{Total: 10 << 30, Free: 10 << 30}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sumDigest(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

func writeBlob(t *testing.T, s *Store, data []byte) string {
	t.Helper()
	w, err := s.Create(int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		w.Abort()
		t.Fatal(err)
	}
	st, err := w.Commit(int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return st.Digest
}

func TestAssembleReusesLocalChunksAndStreamsHeldBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := openTestStore(t, dir, 128<<20)

	// Store v1 (8 MiB).
	v1 := pseudoBytes(101, 8<<20)
	d1 := writeBlob(t, s, v1)
	raw1, err := s.Recipe(t.Context(), d1)
	if err != nil {
		t.Fatalf("Recipe(v1): %v", err)
	}
	if _, _, err := DecodeRecipe(raw1, int64(len(v1))); err != nil {
		t.Fatalf("DecodeRecipe(v1): %v", err)
	}

	// Build v2 with a 64 KiB insertion at offset 2 MiB.
	ins := pseudoBytes(202, 64<<10)
	v2 := append(append(append([]byte{}, v1[:2<<20]...), ins...), v1[2<<20:]...)
	d2 := sumDigest(v2)
	_, descs2, err := IndexCDC(bytes.NewReader(v2))
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := EncodeRecipe(int64(len(v2)), descs2)
	if err != nil {
		t.Fatal(err)
	}
	offs2 := RecipeOffsets(descs2)

	var reusedBytes, fetchedBytes int64
	var fetchCalls atomic.Int32
	gate := make(chan struct{})
	f, err := s.Assemble(t.Context(), AssembleOptions{
		Digest: d2,
		Size:   int64(len(v2)),
		FetchRecipe: func(context.Context) ([]byte, error) {
			return raw2, nil
		},
		FetchChunks: func(ctx context.Context, missing []ChunkRange, put func(idx int, r io.Reader) error) error {
			fetchCalls.Add(1)
			// Verify HaveChunks exposes verified local donor chunks while in flight.
			bits, count, complete, ok := s.HaveChunks(d2)
			if !ok || complete || count != len(descs2) || len(bits) == 0 {
				t.Errorf("HaveChunks during assembly: len=%d count=%d complete=%v ok=%v", len(bits), count, complete, ok)
			}
			// Also verify Recipe returns the active validated recipe.
			if activeRaw, err := s.Recipe(ctx, d2); err != nil || !bytes.Equal(activeRaw, raw2) {
				t.Errorf("Recipe during assembly mismatch: err=%v len=%d", err, len(activeRaw))
			}
			// Verify OpenChunk serves a donor chunk from the active transfer.
			for i, c := range descs2 {
				if bits[i/8]&(1<<uint(7-(i%8))) != 0 {
					rc, sz, err := s.OpenChunk(c.Digest, d2)
					if err != nil || sz != int64(c.Size) {
						t.Errorf("OpenChunk in-flight %d: sz=%d err=%v", i, sz, err)
					} else {
						got, _ := io.ReadAll(rc)
						rc.Close()
						if !bytes.Equal(got, v2[offs2[i]:offs2[i]+int64(c.Size)]) {
							t.Errorf("OpenChunk in-flight %d bytes mismatch", i)
						}
					}
					break
				}
			}
			<-gate
			for _, m := range missing {
				if err := put(m.Index, bytes.NewReader(v2[m.Offset:m.Offset+int64(m.Size)])); err != nil {
					return err
				}
			}
			return nil
		},
		OnStats: func(r, f int64) { reusedBytes, fetchedBytes = r, f },
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer f.Close()

	// Final byte must remain held back until whole-blob SHA-256 passes.
	tailDone := make(chan error, 1)
	go func() {
		_, err := f.ReadAt(make([]byte, 1), int64(len(v2))-1)
		tailDone <- err
	}()
	select {
	case err := <-tailDone:
		t.Fatalf("final byte released before verification finished: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	close(gate)
	if err := <-tailDone; err != nil {
		t.Fatalf("reading tail failed: %v", err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, v2) {
		t.Fatal("assembled bytes do not match v2")
	}
	if fetchCalls.Load() != 1 || reusedBytes == 0 || fetchedBytes >= int64(len(v2)) {
		t.Fatalf("unexpected stats: calls=%d reused=%d fetched=%d total=%d", fetchCalls.Load(), reusedBytes, fetchedBytes, len(v2))
	}
	// Exact flat tier used bytes must exclude sidecar manifest overhead.
	if gotUsed := s.Tiers()[0].Used; gotUsed != int64(len(v1)+len(v2)) {
		t.Fatalf("tier Used = %d, want %d", gotUsed, len(v1)+len(v2))
	}
	t.Logf("Assemble v1->v2 reused %d of %d bytes (%.1f%%), fetched %d bytes", reusedBytes, len(v2), float64(reusedBytes)*100/float64(len(v2)), fetchedBytes)
}

func TestAssembleRejectsForgedRecipeAndCorruptChunkRetry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := openTestStore(t, dir, 64<<20)

	want := pseudoBytes(303, 4<<20)
	wantDigest := sumDigest(want)
	forged := append([]byte{}, want...)
	forged[len(forged)-10] ^= 0xff // inside heldBack tail
	_, forgedDescs, err := IndexCDC(bytes.NewReader(forged))
	if err != nil {
		t.Fatal(err)
	}
	forgedRaw, err := EncodeRecipe(int64(len(forged)), forgedDescs)
	if err != nil {
		t.Fatal(err)
	}

	f, err := s.Assemble(t.Context(), AssembleOptions{
		Digest:      wantDigest,
		Size:        int64(len(want)),
		FetchRecipe: func(context.Context) ([]byte, error) { return forgedRaw, nil },
		FetchChunks: func(_ context.Context, missing []ChunkRange, put func(idx int, r io.Reader) error) error {
			for _, m := range missing {
				if err := put(m.Index, bytes.NewReader(forged[m.Offset:m.Offset+int64(m.Size)])); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err == nil {
		_, err = io.ReadAll(f)
		f.Close()
	}
	if !errors.Is(err, ErrBadRecipe) {
		t.Fatalf("forged recipe: err = %v, want ErrBadRecipe", err)
	}
	if _, err := s.Open(wantDigest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forged blob leaked into store: %v", err)
	}

	// Valid recipe with one corrupt chunk delivery that succeeds on retry.
	_, wantDescs, err := IndexCDC(bytes.NewReader(want))
	if err != nil {
		t.Fatal(err)
	}
	wantRaw, err := EncodeRecipe(int64(len(want)), wantDescs)
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	f2, err := s.Assemble(t.Context(), AssembleOptions{
		Digest:      wantDigest,
		Size:        int64(len(want)),
		FetchRecipe: func(context.Context) ([]byte, error) { return wantRaw, nil },
		FetchChunks: func(_ context.Context, missing []ChunkRange, put func(idx int, r io.Reader) error) error {
			for _, m := range missing {
				if m.Index == 0 && attempts.Add(1) == 1 {
					bad := append([]byte{}, want[m.Offset:m.Offset+int64(m.Size)]...)
					bad[0] ^= 0x01
					if err := put(m.Index, bytes.NewReader(bad)); !errors.Is(err, ErrDigest) {
						t.Errorf("corrupt chunk put err = %v, want ErrDigest", err)
					}
				}
				if err := put(m.Index, bytes.NewReader(want[m.Offset:m.Offset+int64(m.Size)])); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f2)
	f2.Close()
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("retry assembly failed: err=%v match=%v", err, bytes.Equal(got, want))
	}
}

func TestFetchParallelOutOfOrderStreaming(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := openTestStore(t, dir, 64<<20)

	data := pseudoBytes(505, 6<<20)
	digest := sumDigest(data)
	block0 := make(chan struct{})
	f, err := s.FetchParallel(t.Context(), digest, int64(len(data)), func(_ context.Context, w *Writer) error {
		var wg sync.WaitGroup
		// Write upper half first, then wait to write lower half.
		wg.Go(func() {
			_, _ = w.WriteAt(data[3<<20:], 3<<20)
		})
		wg.Go(func() {
			<-block0
			_, _ = w.WriteAt(data[:3<<20], 0)
		})
		wg.Wait()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	readCh := make(chan []byte, 1)
	go func() {
		got, _ := io.ReadAll(f)
		readCh <- got
	}()
	select {
	case <-readCh:
		t.Fatal("reader completed before offset 0 arrived")
	case <-time.After(30 * time.Millisecond):
	}
	close(block0)
	got := <-readCh
	if !bytes.Equal(got, data) {
		t.Fatal("parallel fetch bytes mismatch")
	}
}

func TestManifestOrphanCleanupOnOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	orphanDigest := sumDigest([]byte("missing-blob"))
	mPath := filepath.Join(dir, filepath.FromSlash(manifestName(orphanDigest)))
	if err := os.MkdirAll(filepath.Dir(mPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mPath, []byte("RHM1garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = openTestStore(t, dir, 64<<20)
	if _, err := os.Stat(mPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan manifest was not cleaned up: %v", err)
	}
}

func TestManifestDeletedWithBlob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := openTestStore(t, dir, 64<<20)
	data := pseudoBytes(707, 2<<20)
	d := writeBlob(t, s, data)
	if _, err := s.Recipe(t.Context(), d); err != nil {
		t.Fatalf("Recipe: %v", err)
	}
	mPath := filepath.Join(dir, filepath.FromSlash(manifestName(d)))
	if _, err := os.Stat(mPath); err != nil {
		t.Fatalf("expected manifest on disk: %v", err)
	}
	s.Delete(d)
	if _, err := os.Stat(mPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest remained after deleting blob: %v", err)
	}
}

func TestParallelOwnerCancelWhileCreatingWriter(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, t.TempDir(), 16<<20)
	data := pseudoBytes(57, 256<<10)
	digest := sumDigest(data)
	s.tiers[0].mu.Lock() // stop the writer in hold before it can publish a prefix
	unblock := sync.OnceFunc(s.tiers[0].mu.Unlock)
	defer unblock()

	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	ownerDone := make(chan error, 1)
	released := make(chan struct{})
	go func() {
		f, err := s.FetchParallelWithCleanup(owner, digest, int64(len(data)), func() { close(released) }, func(_ context.Context, w *Writer) error {
			select {
			case <-released:
				return errors.New("released the probe before the remaining follower could read it")
			default:
			}
			_, err := w.WriteAt(data, 0)
			return err
		})
		if f != nil {
			f.Close()
		}
		ownerDone <- err
	}()
	waitFor := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			s.mu.Lock()
			tr := s.transfers[digest]
			ready := tr != nil && tr.followers == n
			s.mu.Unlock()
			if ready {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %d followers", n)
			}
		}
	}
	waitFor(1)
	joined := make(chan error, 1)
	go func() {
		f, err := s.FetchParallel(t.Context(), digest, int64(len(data)), func(context.Context, *Writer) error {
			return errors.New("unexpected second transfer")
		})
		if err == nil {
			defer f.Close()
			var got []byte
			got, err = io.ReadAll(f)
			if err == nil && !bytes.Equal(got, data) {
				err = errors.New("joined read returned different bytes")
			}
		}
		joined <- err
	}()
	waitFor(2)
	cancel()
	if err := <-ownerDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("owner returned %v", err)
	}
	unblock()
	if err := <-joined; err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("probe not released")
	}
}
