package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func readAllClose(t *testing.T, f *File) []byte {
	t.Helper()
	defer f.Close()
	got, err := io.ReadAll(f)
	check(t, err)
	return got
}

func TestFetchReplicaPrefersRoomiestSSDOverEarlierTightSSD(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	s, _ := open(t, nil, ssd(dir1, 10*mib), ssd(dir2, 10*mib))

	// Put 7 MiB on SSD1 (3 MiB raw free, only 1 MiB above 20% floor).
	tight := content(1, 7*mib)
	w1, err := s.newWriter(s.tiers[0], int64(len(tight)), false)
	check(t, err)
	_, err = w1.Write(tight)
	check(t, err)
	_, err = w1.Commit(int64(len(tight)))
	check(t, err)
	tightDigest := digestOf(tight)

	// Put 2 MiB on SSD2 (8 MiB raw free, 6 MiB above 20% floor).
	roomy := content(2, 2*mib)
	w2, err := s.newWriter(s.tiers[1], int64(len(roomy)), false)
	check(t, err)
	_, err = w2.Write(roomy)
	check(t, err)
	_, err = w2.Commit(int64(len(roomy)))
	check(t, err)

	// 2 MiB replica fits raw free on SSD1 (3 MiB), but would drop SSD1 to 10%
	// free. It must select SSD2 instead.
	big := content(3, 2*mib)
	bigDigest := digestOf(big)
	f, err := s.FetchReplica(t.Context(), bigDigest, int64(len(big)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(big)), nil
	})
	check(t, err)
	if got := readAllClose(t, f); !bytes.Equal(got, big) {
		t.Fatal("replica content mismatch")
	}

	s.mu.Lock()
	bigTier := s.blobs[bigDigest].ssd.t
	ssd1Used := s.tiers[0].used
	ssd2Used := s.tiers[1].used
	_, tightAlive := s.blobs[tightDigest]
	s.mu.Unlock()
	if bigTier != s.tiers[1] {
		t.Fatalf("2 MiB replica placed on %s, want roomier SSD2 %s", bigTier.path, s.tiers[1].path)
	}
	if !tightAlive || ssd1Used != 7*mib {
		t.Fatalf("SSD1 disturbed: alive=%v used=%d", tightAlive, ssd1Used)
	}
	if ssd2Used != 4*mib {
		t.Fatalf("SSD2 used=%d, want %d", ssd2Used, 4*mib)
	}

	// Even when both SSDs satisfy the 20% floor (SSD1: 1 MiB, SSD2: 4 MiB),
	// FetchReplica selects the roomier SSD2 to match api.ReplicaTargetMaxSize.
	small := content(4, mib/2)
	smallDigest := digestOf(small)
	f, err = s.FetchReplica(t.Context(), smallDigest, int64(len(small)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(small)), nil
	})
	check(t, err)
	readAllClose(t, f)

	s.mu.Lock()
	smallTier := s.blobs[smallDigest].ssd.t
	s.mu.Unlock()
	if smallTier != s.tiers[1] {
		t.Fatalf("0.5 MiB replica placed on %s, want roomier SSD2 %s", smallTier.path, s.tiers[1].path)
	}
}

func TestFetchReplicaZeroHeadroomAndHeldBytesNoEvictNoHDD(t *testing.T) {
	s, _ := open(t, nil, ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 100*mib))

	// Fill SSD to 8 MiB (exact 20% floor -> 0 headroom).
	hot := content(10, 8*mib)
	hotDigest := add(t, s, hot)

	// Non-empty replica must fail with ErrFull, without evicting or using HDD.
	one := content(11, 1)
	if _, err := s.FetchReplica(t.Context(), digestOf(one), int64(len(one)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(one)), nil
	}); !errors.Is(err, ErrFull) {
		t.Fatalf("replica at zero headroom got err=%v, want ErrFull", err)
	}
	s.mu.Lock()
	_, hotAlive := s.blobs[hotDigest]
	hddUsed := s.tiers[1].used
	hddHeld := s.tiers[1].held
	s.mu.Unlock()
	if !hotAlive || hddUsed != 0 || hddHeld != 0 {
		t.Fatalf("zero headroom violated invariants: hotAlive=%v hddUsed=%d hddHeld=%d", hotAlive, hddUsed, hddHeld)
	}

	// Zero-byte replica still fits at exact 20% floor (matches api.HasReplicaHeadroom).
	emptyDigest := digestOf(nil)
	f, err := s.FetchReplica(t.Context(), emptyDigest, 0, func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	})
	check(t, err)
	if got := readAllClose(t, f); len(got) != 0 {
		t.Fatalf("expected empty blob, got %d bytes", len(got))
	}
	s.mu.Lock()
	emptyOnSSD := s.blobs[emptyDigest].ssd != nil
	s.mu.Unlock()
	if !emptyOnSSD {
		t.Fatal("zero-byte replica at exact floor should land on SSD")
	}

	// Put 6 MiB used + 1.5 MiB held in-flight -> 0.5 MiB headroom above 20% floor.
	s2, _ := open(t, nil, ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 100*mib))
	base := content(12, 6*mib)
	baseDigest := add(t, s2, base)
	inflight, err := s2.Create(3 * mib / 2)
	check(t, err)
	defer inflight.Abort()

	cand := content(13, mib)
	if _, err := s2.FetchReplica(t.Context(), digestOf(cand), int64(len(cand)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(cand)), nil
	}); !errors.Is(err, ErrFull) {
		t.Fatalf("replica exceeding headroom with held bytes got err=%v, want ErrFull", err)
	}
	s2.mu.Lock()
	_, baseAlive := s2.blobs[baseDigest]
	hddUsed2 := s2.tiers[1].used
	s2.mu.Unlock()
	if !baseAlive || hddUsed2 != 0 {
		t.Fatalf("held-bytes check violated invariants: baseAlive=%v hddUsed=%d", baseAlive, hddUsed2)
	}

	// Below floor (9 MiB used of 10 MiB), even a 0-byte replica fails with ErrFull.
	s3, _ := open(t, nil, ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 100*mib))
	add(t, s3, content(14, 9*mib))
	if _, err := s3.FetchReplica(t.Context(), emptyDigest, 0, func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}); !errors.Is(err, ErrFull) {
		t.Fatalf("0-byte replica below 20%% floor got err=%v, want ErrFull", err)
	}
}

func TestFetchReplicaHDDOnlyAndFailedSSD(t *testing.T) {
	// HDD-only store enforces 20% floor without eviction.
	hddOnly, _ := open(t, nil, hdd(t.TempDir(), 10*mib))
	keep := content(20, 7*mib)
	keepDigest := add(t, hddOnly, keep)

	fit := content(21, mib)
	f, err := hddOnly.FetchReplica(t.Context(), digestOf(fit), int64(len(fit)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(fit)), nil
	})
	check(t, err)
	readAllClose(t, f)

	extra := content(22, 1)
	if _, err := hddOnly.FetchReplica(t.Context(), digestOf(extra), int64(len(extra)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(extra)), nil
	}); !errors.Is(err, ErrFull) {
		t.Fatalf("HDD-only replica past 20%% floor got err=%v, want ErrFull", err)
	}
	hddOnly.mu.Lock()
	_, keepAlive := hddOnly.blobs[keepDigest]
	hddOnly.mu.Unlock()
	if !keepAlive {
		t.Fatal("HDD-only replica evicted existing blob")
	}

	// Mixed store whose SSD has failed must NOT fall through to HDD.
	var logBuf bytes.Buffer
	mixed, _ := open(t, logTo(&logBuf), ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 100*mib))
	mixed.fail(mixed.tiers[0], errors.New("boom"))
	small := content(23, 4096)
	if _, err := mixed.FetchReplica(t.Context(), digestOf(small), int64(len(small)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(small)), nil
	}); !errors.Is(err, ErrFull) {
		t.Fatalf("replica with failed SSD and empty HDD got err=%v, want ErrFull", err)
	}
}

func TestReplicaWriterGrowRespectsFloorWithoutEviction(t *testing.T) {
	s, _ := open(t, nil, ssd(t.TempDir(), 10*mib))
	keep := content(30, 6*mib)
	keepDigest := add(t, s, keep)

	// Initial 1 MiB fits (6 + 1 = 7 MiB <= 8 MiB floor cap).
	w, err := s.createReplica(mib)
	check(t, err)
	defer w.Abort()
	if _, err := w.Write(content(31, mib)); err != nil {
		t.Fatal(err)
	}
	// Growing by another 2 MiB (total 9 MiB > 8 MiB) must fail with ErrFull
	// without evicting the existing 6 MiB blob.
	if _, err := w.Write(content(32, 2*mib)); !errors.Is(err, ErrFull) {
		t.Fatalf("replica writer grow past 20%% floor got err=%v, want ErrFull", err)
	}
	s.mu.Lock()
	_, keepAlive := s.blobs[keepDigest]
	s.mu.Unlock()
	if !keepAlive {
		t.Fatal("replica writer growth evicted existing blob")
	}
}

func TestFetchForegroundUnaffectedByReplicaFloor(t *testing.T) {
	s, _ := open(t, nil, ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 100*mib))
	// Fill SSD to 8 MiB (0% replica headroom).
	add(t, s, content(40, 8*mib))

	// Foreground Fetch still succeeds on SSD even though it drops free space below 20%.
	fg := content(41, mib)
	fgDigest := digestOf(fg)
	f, err := s.Fetch(t.Context(), fgDigest, int64(len(fg)), func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(fg)), nil
	})
	check(t, err)
	if got := readAllClose(t, f); !bytes.Equal(got, fg) {
		t.Fatal("foreground content mismatch")
	}
	s.mu.Lock()
	onSSD := s.blobs[fgDigest].ssd != nil
	ssdUsed := s.tiers[0].used
	s.mu.Unlock()
	if !onSSD || ssdUsed != 9*mib {
		t.Fatalf("foreground Fetch changed: onSSD=%v ssdUsed=%d", onSSD, ssdUsed)
	}
}

func TestFetchReplicaSkipsPromotionForLocalHDDBlob(t *testing.T) {
	s, _ := open(t, nil, ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 10*mib))
	data := content(50, mib)
	w, err := s.newWriter(s.tiers[1], int64(len(data)), false)
	check(t, err)
	_, err = w.Write(data)
	check(t, err)
	_, err = w.Commit(int64(len(data)))
	check(t, err)
	d := digestOf(data)

	called := false
	f, err := s.FetchReplica(t.Context(), d, int64(len(data)), func(context.Context) (io.ReadCloser, error) {
		called = true
		return nil, errors.New("should not fetch")
	})
	check(t, err)
	if f.Kind() != "hdd" {
		t.Fatalf("FetchReplica kind=%s, want hdd", f.Kind())
	}
	if got := readAllClose(t, f); !bytes.Equal(got, data) {
		t.Fatal("HDD blob content mismatch")
	}
	if called {
		t.Fatal("FetchReplica fetched an already-local HDD blob")
	}
	time.Sleep(30 * time.Millisecond)
	s.mu.Lock()
	hasTransfer := s.transfers[d] != nil
	promoted := s.blobs[d].ssd != nil
	s.mu.Unlock()
	if hasTransfer || promoted {
		t.Fatalf("FetchReplica promoted HDD blob: transfer=%v promoted=%v", hasTransfer, promoted)
	}
}

func TestFetchReplicaDedupAndCancel(t *testing.T) {
	s, _ := open(t, nil, ssd(t.TempDir(), 10*mib))
	data := content(60, 256<<10)
	d := digestOf(data)

	started := make(chan struct{})
	gate := make(chan struct{})
	var calls atomic.Int32
	get := func(ctx context.Context) (io.ReadCloser, error) {
		calls.Add(1)
		close(started)
		select {
		case <-gate:
			return io.NopCloser(bytes.NewReader(data)), nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}

	ctx1, cancel1 := context.WithCancelCause(t.Context())
	defer cancel1(nil)
	res1 := make(chan error, 1)
	go func() {
		f, err := s.FetchReplica(ctx1, d, int64(len(data)), get)
		if f != nil {
			f.Close()
		}
		res1 <- err
	}()
	<-started

	res2 := make(chan error, 1)
	go func() {
		f, err := s.FetchReplica(t.Context(), d, int64(len(data)), get)
		if err != nil {
			res2 <- err
			return
		}
		if got := readAllClose(t, f); !bytes.Equal(got, data) {
			res2 <- errors.New("content mismatch")
			return
		}
		res2 <- nil
	}()
	// Wait until follower 2 is registered.
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		tr := s.transfers[d]
		n := 0
		if tr != nil {
			n = tr.followers
		}
		s.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 2 followers (got %d)", n)
		}
		time.Sleep(5 * time.Millisecond)
	}

	why := errors.New("bg preempted")
	cancel1(why)
	if err := <-res1; !errors.Is(err, why) {
		t.Fatalf("canceled follower got err=%v, want %v", err, why)
	}

	close(gate)
	if err := <-res2; err != nil {
		t.Fatalf("remaining follower failed: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("get called %d times, want 1", got)
	}
}

func TestForegroundPreemptsConnectingReplica(t *testing.T) {
	for _, mode := range []string{"fetch", "parallel", "assemble"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := open(t, nil, ssd(t.TempDir(), 10*mib))
				add(t, s, content(70, 8*mib))
				data := content(71, mib)
				d := digestOf(data)
				started := make(chan struct{})
				bg := make(chan error, 1)
				go func() {
					_, err := s.FetchReplica(t.Context(), d, mib, func(ctx context.Context) (io.ReadCloser, error) {
						close(started)
						<-ctx.Done()
						return nil, context.Cause(ctx)
					})
					bg <- err
				}()
				<-started

				var f *File
				var err error
				switch mode {
				case "fetch":
					f, err = s.Fetch(t.Context(), d, mib, func(context.Context) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader(data)), nil
					})
				case "parallel":
					f, err = s.FetchParallel(t.Context(), d, mib, func(_ context.Context, w *Writer) error {
						_, err := w.WriteAt(data, 0)
						return err
					})
				case "assemble":
					_, descs, e := IndexCDC(bytes.NewReader(data))
					check(t, e)
					f, err = s.Assemble(t.Context(), AssembleOptions{
						Digest: d, Size: mib,
						FetchRecipe: func(context.Context) ([]byte, error) { return EncodeRecipe(mib, descs) },
						FetchChunks: func(_ context.Context, missing []ChunkRange, put func(int, io.Reader) error) error {
							for _, r := range missing {
								if err := put(r.Index, bytes.NewReader(data[r.Offset:r.Offset+int64(r.Size)])); err != nil {
									return err
								}
							}
							return nil
						},
					})
				}
				check(t, err)
				if !bytes.Equal(readAllClose(t, f), data) {
					t.Fatal("foreground content mismatch")
				}
				if err := <-bg; err == nil {
					t.Fatal("connecting replica was not preempted")
				}
			})
		})
	}
}

func TestReplicaDoesNotKeepForegroundAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 10*mib))
		hot := content(72, 10*mib)
		add(t, s, hot)
		data := content(73, mib)
		d := digestOf(data)
		started := make(chan struct{})
		release := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fg, bg := make(chan error, 1), make(chan error, 1)
		go func() {
			f, err := s.Fetch(ctx, d, mib, func(context.Context) (io.ReadCloser, error) {
				close(started)
				<-release // even if the source ignores cancellation
				return io.NopCloser(bytes.NewReader(data)), nil
			})
			if f != nil {
				f.Close()
			}
			fg <- err
		}()
		<-started
		go func() {
			f, err := s.FetchReplica(t.Context(), d, mib, func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(data)), nil
			})
			if f != nil {
				f.Close()
			}
			bg <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-fg; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(release)
		if err := <-bg; !errors.Is(err, ErrFull) {
			t.Fatalf("replica got %v, want ErrFull", err)
		}
		synctest.Wait()
		if where(s)[digestOf(hot)] != "ssd" {
			t.Fatal("replica evicted hot blob")
		}
	})
}
