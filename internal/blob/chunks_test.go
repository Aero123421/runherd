package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

func syntheticDigest(i int) string {
	var b [32]byte
	binary.BigEndian.PutUint64(b[:8], uint64(i))
	return "sha256:" + hex.EncodeToString(b[:])
}

func syntheticChunk(i int) [32]byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i))
	return sha256.Sum256(b[:])
}

func TestDonorIndexPrunesEvictedBlobsAtCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := openTestStore(t, dir, 128<<20)
	tier := s.tiers[0]

	const (
		numSynthetic = 64
		perBlob      = maxDonorChunks / numSynthetic
	)
	if numSynthetic*perBlob != maxDonorChunks {
		t.Fatalf("test setup: %d * %d != %d", numSynthetic, perBlob, maxDonorChunks)
	}

	// Fill s.donors to exact maxDonorChunks using synthetic blobs in s.blobs.
	places := make([]*place, numSynthetic)
	s.mu.Lock()
	chunkID := 0
	for i := range numSynthetic {
		d := syntheticDigest(i + 1)
		p := s.put(tier, d, MinChunkedBlob, s.now(), true)
		if p == nil {
			s.mu.Unlock()
			t.Fatalf("put synthetic blob %d returned nil", i)
		}
		places[i] = p
		descs := make([]ChunkDesc, perBlob)
		for j := range perBlob {
			descs[j] = ChunkDesc{Digest: syntheticChunk(chunkID), Size: 256}
			chunkID++
		}
		s.registerDonorsLocked(d, descs)
	}
	if got := len(s.donors); got != maxDonorChunks {
		s.mu.Unlock()
		t.Fatalf("len(s.donors) = %d, want %d", got, maxDonorChunks)
	}
	// Confirm the cap rejects an extra distinct chunk while all blobs are live.
	extraDigest := syntheticDigest(numSynthetic + 1)
	extraPlace := s.put(tier, extraDigest, MinChunkedBlob, s.now(), true)
	extraChunk := syntheticChunk(chunkID)
	s.registerDonorsLocked(extraDigest, []ChunkDesc{{Digest: extraChunk, Size: 256}})
	if _, ok := s.donors[extraChunk]; ok {
		s.mu.Unlock()
		t.Fatal("expected extra chunk to be rejected at maxDonorChunks")
	}
	s.take(extraPlace)

	// Evict one synthetic blob and verify only its chunks are freed immediately.
	s.take(places[0])
	if got := len(s.donors); got != maxDonorChunks-perBlob {
		s.mu.Unlock()
		t.Fatalf("after evicting 1 blob, len(s.donors) = %d, want %d", got, maxDonorChunks-perBlob)
	}
	// Evict the remaining synthetic blobs and verify the donor map empties.
	for i := 1; i < numSynthetic; i++ {
		s.take(places[i])
	}
	if got := len(s.donors); got != 0 {
		s.mu.Unlock()
		t.Fatalf("after evicting all synthetic blobs, len(s.donors) = %d, want 0", got)
	}
	s.mu.Unlock()

	// Store a real v1 blob and ensure its chunks are indexed and reused by v2.
	v1 := pseudoBytes(808, 4<<20)
	d1 := writeBlob(t, s, v1)
	if _, err := s.Recipe(t.Context(), d1); err != nil {
		t.Fatalf("Recipe(v1): %v", err)
	}
	s.mu.Lock()
	v1Donors := len(s.donors)
	s.mu.Unlock()
	if v1Donors == 0 {
		t.Fatal("expected v1 chunks to be indexed after evicted blobs were pruned")
	}

	ins := pseudoBytes(909, 64<<10)
	v2 := append(append(append([]byte{}, v1[:1<<20]...), ins...), v1[1<<20:]...)
	d2 := sumDigest(v2)
	_, descs2, err := IndexCDC(bytes.NewReader(v2))
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := EncodeRecipe(int64(len(v2)), descs2)
	if err != nil {
		t.Fatal(err)
	}

	var reusedBytes int64
	f, err := s.Assemble(t.Context(), AssembleOptions{
		Digest:      d2,
		Size:        int64(len(v2)),
		FetchRecipe: func(context.Context) ([]byte, error) { return raw2, nil },
		FetchChunks: func(_ context.Context, missing []ChunkRange, put func(idx int, r io.Reader) error) error {
			for _, m := range missing {
				if err := put(m.Index, bytes.NewReader(v2[m.Offset:m.Offset+int64(m.Size)])); err != nil {
					return err
				}
			}
			return nil
		},
		OnStats: func(r, _ int64) { reusedBytes = r },
	})
	if err != nil {
		t.Fatalf("Assemble(v2): %v", err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || !bytes.Equal(got, v2) {
		t.Fatalf("Assemble(v2) mismatch: err=%v len=%d want=%d", err, len(got), len(v2))
	}
	if reusedBytes == 0 {
		t.Fatal("expected local delta reuse after cap cleanup (reusedBytes == 0)")
	}

	// Deleting real blobs removes their donor entries as well.
	s.Delete(d1, d2)
	s.mu.Lock()
	left := len(s.donors)
	s.mu.Unlock()
	if left != 0 {
		t.Fatalf("len(s.donors) after deleting v1 and v2 = %d, want 0", left)
	}
}

func TestDonorIndexRefTrackingAndTierDrop(t *testing.T) {
	t.Parallel()
	ssdDir := t.TempDir()
	hddDir := t.TempDir()
	s, err := Open(t.Context(), Options{
		Tiers: []config.Tier{
			{Path: ssdDir, Kind: "ssd", Max: config.Bytes(64 << 20)},
			{Path: hddDir, Kind: "hdd", Max: config.Bytes(64 << 20)},
		},
		Space: func(string) (hostinfo.Disk, error) {
			return hostinfo.Disk{Total: 10 << 30, Free: 10 << 30}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ssd, hdd := s.tiers[0], s.tiers[1]

	s.mu.Lock()
	// 1. Shared chunk across two blobs: deleting A keeps B's entry.
	shared := syntheticChunk(1)
	dA, dB := syntheticDigest(10), syntheticDigest(11)
	pA := s.put(ssd, dA, MinChunkedBlob, s.now(), true)
	pB := s.put(ssd, dB, MinChunkedBlob, s.now(), true)
	s.registerDonorsLocked(dA, []ChunkDesc{{Digest: shared, Size: 512}})
	s.registerDonorsLocked(dB, []ChunkDesc{{Digest: shared, Size: 512}})
	s.take(pA)
	if locs := s.donors[shared]; len(locs) != 1 || locs[0].digest != dB {
		s.mu.Unlock()
		t.Fatalf("after dropping dA, donors[shared] = %+v, want only dB", locs)
	}
	s.take(pB)
	if _, ok := s.donors[shared]; ok {
		s.mu.Unlock()
		t.Fatal("after dropping dB, expected shared chunk key to be deleted")
	}

	// 2. Duplicate chunk within one blob: b.donors stays deduplicated and both
	// donorLocs are removed when the blob is deleted.
	dupChunk := syntheticChunk(2)
	dDup := syntheticDigest(12)
	pDup := s.put(ssd, dDup, MinChunkedBlob, s.now(), true)
	s.registerDonorsLocked(dDup, []ChunkDesc{
		{Digest: dupChunk, Size: 512},
		{Digest: dupChunk, Size: 512},
	})
	if got := len(pDup.b.donors); got != 1 {
		s.mu.Unlock()
		t.Fatalf("len(b.donors) for duplicate chunk = %d, want 1", got)
	}
	if got := len(s.donors[dupChunk]); got != 2 {
		s.mu.Unlock()
		t.Fatalf("len(donors[dupChunk]) = %d, want 2", got)
	}
	s.take(pDup)
	if _, ok := s.donors[dupChunk]; ok {
		s.mu.Unlock()
		t.Fatal("expected duplicate chunk key to be removed after take")
	}

	// 3. Blob on both SSD and HDD keeps donors until the last tier copy is gone.
	tierChunk := syntheticChunk(3)
	dTier := syntheticDigest(13)
	pSSD := s.put(ssd, dTier, MinChunkedBlob, s.now(), true)
	pHDD := s.put(hdd, dTier, MinChunkedBlob, s.now(), true)
	s.registerDonorsLocked(dTier, []ChunkDesc{{Digest: tierChunk, Size: 512}})
	s.take(pSSD)
	if locs := s.donors[tierChunk]; len(locs) != 1 || locs[0].digest != dTier {
		s.mu.Unlock()
		t.Fatalf("after dropping SSD copy while HDD remains, donors[tierChunk] = %+v", locs)
	}
	s.take(pHDD)
	if _, ok := s.donors[tierChunk]; ok {
		s.mu.Unlock()
		t.Fatal("expected donors[tierChunk] to be removed after last copy dropped")
	}
	s.mu.Unlock()

	// 4. dropDonorLoc keeps b.donors in sync so repeated registrations do not grow it.
	badChunk := syntheticChunk(4)
	dBad := syntheticDigest(14)
	s.mu.Lock()
	pBad := s.put(ssd, dBad, MinChunkedBlob, s.now(), true)
	s.registerDonorsLocked(dBad, []ChunkDesc{{Digest: badChunk, Size: 512}})
	s.mu.Unlock()
	s.dropDonorLoc(badChunk, donorLoc{digest: dBad, off: 0, size: 512})
	s.mu.Lock()
	if len(s.donors[badChunk]) != 0 || len(pBad.b.donors) != 0 {
		s.mu.Unlock()
		t.Fatalf("after dropDonorLoc: donors=%d b.donors=%d, want 0/0", len(s.donors[badChunk]), len(pBad.b.donors))
	}
	s.registerDonorsLocked(dBad, []ChunkDesc{{Digest: badChunk, Size: 512}})
	s.registerDonorsLocked(dBad, []ChunkDesc{{Digest: badChunk, Size: 512}})
	if got := len(pBad.b.donors); got != 1 {
		s.mu.Unlock()
		t.Fatalf("after re-registering twice: len(b.donors) = %d, want 1", got)
	}
	s.take(pBad)
	s.mu.Unlock()
}

func TestRecipeIndexYieldsToWrites(t *testing.T) {
	dir := t.TempDir()
	s, _ := open(t, nil, ssd(dir, 16*mib))
	disk := s.tiers[0]
	// Hold the flush pass until requested, as in TestPinNewBlob.
	s.mu.Lock()
	disk.settling = true
	s.mu.Unlock()
	first := writeBlob(t, s, content(41, 2*mib))
	removed := writeBlob(t, s, content(42, 2*mib))
	last := writeBlob(t, s, content(43, 2*mib))
	s.Delete(removed)
	s.work.Wait()
	manifest := func(d string) string { return filepath.Join(dir, filepath.FromSlash(manifestName(d))) }
	if _, err := os.Stat(manifest(first)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("background scan ran before flush: %v", err)
	}
	if len(disk.indexQueue) != 2 {
		t.Fatalf("expected only the two live uploads in the queue, got %d", len(disk.indexQueue))
	}
	// An explicit peer request for a queued upload can run right away.
	_, err := s.Recipe(t.Context(), first)
	check(t, err)
	_, err = os.Stat(manifest(first))
	check(t, err)
	s.settleAll(disk)
	s.work.Wait()
	_, err = os.Stat(manifest(last))
	check(t, err)
	if _, err := os.Stat(manifest(removed)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest of evicted blob: %v", err)
	}
	if disk.indexRunning || len(disk.indexQueue) != 0 {
		t.Fatal("indexer did not drain the queue")
	}
}

func TestStoreRecipeConcurrentShutdown(t *testing.T) {
	t.Parallel()

	// Seed the settled name directly. Canceling a writer immediately after
	// indexing can leave a .new file awaiting verification on the next Open.
	seedDir := func(t *testing.T, seed uint64) (dir, digest string) {
		t.Helper()
		dir = t.TempDir()
		data := pseudoBytes(seed, 2<<20)
		digest = digestOf(data)
		file := filepath.Join(dir, filepath.FromSlash(name(digest, true)))
		check(t, os.MkdirAll(filepath.Dir(file), 0o700))
		check(t, os.WriteFile(file, data, 0o600))
		return dir, digest
	}

	// Only HDD tiers throttle long reads. Occupy both read slots to
	// hold the scan in turn() even on fast machines without -race.
	openHDD := func(t *testing.T, ctx context.Context, dir string) *Store {
		t.Helper()
		s, err := Open(ctx, Options{
			Tiers: []config.Tier{{Path: dir, Kind: "hdd", Max: config.Bytes(64 << 20)}},
			Space: func(string) (hostinfo.Disk, error) {
				return hostinfo.Disk{Total: 10 << 30, Free: 10 << 30}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("caller cancellation leaves shared index running", func(t *testing.T) {
		dir, digest := seedDir(t, 911)
		s := openHDD(t, t.Context(), dir)
		turns := s.tiers[0].turns
		turns <- struct{}{}
		turns <- struct{}{}
		unblock := sync.OnceFunc(func() { <-turns; <-turns })
		defer unblock()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := s.Recipe(ctx, digest)
			done <- err
		}()
		var call *indexCall
		for deadline := time.Now().Add(5 * time.Second); call == nil; time.Sleep(time.Millisecond) {
			s.mu.Lock()
			call = s.indexing[digest]
			s.mu.Unlock()
			if time.Now().After(deadline) {
				t.Fatal("indexing did not start")
			}
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("canceled caller still waiting for scan")
		}
		unblock()
		raw, err := s.Recipe(t.Context(), digest)
		<-call.done
		if err != nil || call.err != nil || len(raw) == 0 || !bytes.Equal(call.recipe, raw) {
			t.Fatalf("original scan: %v, new waiter: %v", call.err, err)
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(manifestName(digest)))); err != nil {
			t.Fatal(err)
		}
	})

	// Part A: deterministic barrier proving Recipe waits inside s.work and cancels
	// promptly when the Store context closes before t.root is closed.
	t.Run("blocked_in_turn", func(t *testing.T) {
		dir, digest := seedDir(t, 1201)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := openHDD(t, ctx, dir)
		tier := s.tiers[0]
		tier.turns <- struct{}{}
		tier.turns <- struct{}{}
		defer func() {
			<-tier.turns
			<-tier.turns
		}()

		errCh := make(chan error, 1)
		go func() {
			_, err := s.Recipe(context.Background(), digest)
			errCh <- err
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			active := s.indexing[digest] != nil
			s.mu.Unlock()
			if active {
				break
			}
			time.Sleep(time.Millisecond)
		}
		s.mu.Lock()
		active := s.indexing[digest] != nil
		s.mu.Unlock()
		if !active {
			cancel()
			<-s.Done()
			t.Fatal("Recipe did not enter computeRecipe")
		}

		cancel()
		select {
		case err := <-errCh:
			if errors.Is(err, os.ErrClosed) {
				t.Fatalf("Recipe returned os.ErrClosed during shutdown: %v", err)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Recipe err = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Recipe did not stop promptly on store shutdown")
		}
		select {
		case <-s.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("Store did not finish shutting down")
		}
		if _, err := s.Recipe(context.Background(), digest); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Recipe after Done() = %v, want ErrNotFound", err)
		}
	})

	// Part B: concurrent Recipe calls racing with store shutdown.
	t.Run("stress", func(t *testing.T) {
		for iter := range 20 {
			dir, digest := seedDir(t, uint64(2000+iter))
			ctx, cancel := context.WithCancel(t.Context())
			s, err := Open(ctx, Options{
				Tiers: []config.Tier{{Path: dir, Kind: "ssd", Max: config.Bytes(64 << 20)}},
				Space: func(string) (hostinfo.Disk, error) {
					return hostinfo.Disk{Total: 10 << 30, Free: 10 << 30}, nil
				},
			})
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			errCh := make(chan error, 8)
			for range 4 {
				wg.Go(func() {
					_, err := s.Recipe(context.Background(), digest)
					if errors.Is(err, os.ErrClosed) {
						errCh <- fmt.Errorf("iter %d: %w", iter, err)
					}
				})
			}
			cancel()
			<-s.Done()
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatal(err)
			}
			if _, err := s.Recipe(context.Background(), digest); !errors.Is(err, ErrNotFound) {
				t.Fatalf("iter %d: Recipe after Done() = %v, want ErrNotFound", iter, err)
			}
		}
	})
}
