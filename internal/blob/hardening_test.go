package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

// verify and resolveVerified preserve disk reservation and quarantine
// tracking when a verified synced leftover meets a newer unsynced upload.
func TestVerifySyncedLeftoverConcurrentUnsyncedKeepsReserve(t *testing.T) {
	t.Run("verify path", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(201, mib)
			d := digestOf(good)
			finalRel := name(d, true)
			finalPath := filepath.Join(dir, filepath.FromSlash(finalRel))
			check(t, os.MkdirAll(filepath.Dir(finalPath), 0o700))
			check(t, os.WriteFile(finalPath, good, 0o600))

			var log bytes.Buffer
			s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			s.ctx = t.Context()
			tr := &tier{path: dir, max: 50 * mib, limit: 50 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			var err error
			tr.root, err = os.OpenRoot(dir)
			check(t, err)
			defer tr.letGo()
			check(t, os.MkdirAll(filepath.Join(dir, "tmp"), 0o700))
			s.tiers = append(s.tiers, tr)

			// Simulate a non-quarantined synced leftover queued by load.
			s.mu.Lock()
			tr.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: true}}
			tr.held = int64(len(good))
			// A newer unsynced upload now owns .new on the same tier.
			newRel := name(d, false)
			check(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(newRel)), good, 0o600))
			p := s.put(tr, d, int64(len(good)), s.now(), false)
			p.verified = true
			s.mu.Unlock()

			s.verify(tr)
			synctest.Wait()

			if _, err := os.Lstat(finalPath); err != nil {
				t.Fatalf("verified synced leftover was removed: %v", err)
			}
			s.mu.Lock()
			qSize, qOK := tr.quarantined[quarantineKey{digest: d, synced: true}]
			held, used := tr.held, tr.used
			s.mu.Unlock()
			if !qOK || qSize != int64(len(good)) {
				t.Fatalf("quarantined synced leftover = (%d, %v), want (%d, true)", qSize, qOK, len(good))
			}
			if held != int64(len(good)) || used != int64(len(good)) {
				t.Fatalf("held=%d used=%d, want %d and %d", held, used, len(good), len(good))
			}
			raw, err := os.ReadFile(filepath.Join(dir, quarantineFile))
			check(t, err)
			var entries []quarantineEntry
			check(t, json.Unmarshal(raw, &entries))
			if len(entries) != 1 || entries[0].Digest != d || !entries[0].Synced || entries[0].Size != int64(len(good)) {
				t.Fatalf("quarantine.json = %+v, want single synced entry for %s", entries, d)
			}

			// While pinned, settle fails Link with EEXIST and keeps both files accounted.
			_, unpin, err := s.Pin(t.Context(), d)
			check(t, err)
			s.settle(p)
			s.mu.Lock()
			held, used = tr.held, tr.used
			s.mu.Unlock()
			if held != int64(len(good)) || used != int64(len(good)) {
				t.Fatalf("while pinned after settle: held=%d used=%d, want %d and %d", held, used, len(good), len(good))
			}

			// Once unpinned, settle renames .new over final and clears the quarantine reserve.
			unpin()
			synctest.Wait()
			s.mu.Lock()
			held, used = tr.held, tr.used
			qLen := len(tr.quarantined)
			s.mu.Unlock()
			if held != 0 || used != int64(len(good)) || qLen != 0 {
				t.Fatalf("after unpin settle: held=%d used=%d qLen=%d, want 0, %d, 0", held, used, qLen, len(good))
			}
			if _, err := os.Stat(filepath.Join(dir, quarantineFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("quarantine.json remained after settle replaced final: %v", err)
			}
		})
	})

	t.Run("resolveVerified path", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			good := content(202, mib)
			d := digestOf(good)
			finalRel := name(d, true)
			check(t, os.MkdirAll(filepath.Join(fast, filepath.Dir(finalRel)), 0o700))
			check(t, os.MkdirAll(filepath.Join(fast, "tmp"), 0o700))
			check(t, os.MkdirAll(filepath.Join(slow, filepath.Dir(finalRel)), 0o700))
			check(t, os.MkdirAll(filepath.Join(slow, "tmp"), 0o700))
			check(t, os.WriteFile(filepath.Join(fast, filepath.FromSlash(finalRel)), good, 0o600))
			check(t, os.WriteFile(filepath.Join(slow, filepath.FromSlash(finalRel)), good, 0o600))

			s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
			s.ctx = t.Context()
			ssdTier := &tier{path: fast, max: 50 * mib, limit: 50 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			hddTier := &tier{path: slow, hdd: true, max: 50 * mib, limit: 50 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			var err error
			ssdTier.root, err = os.OpenRoot(fast)
			check(t, err)
			defer ssdTier.letGo()
			hddTier.root, err = os.OpenRoot(slow)
			check(t, err)
			defer hddTier.letGo()
			s.tiers = append(s.tiers, ssdTier, hddTier)

			info, err := os.Lstat(filepath.Join(fast, filepath.FromSlash(finalRel)))
			check(t, err)

			s.mu.Lock()
			other := s.put(hddTier, d, int64(len(good)), s.now(), true)
			other.verified = true
			ssdTier.held = int64(len(good))
			newRel := name(d, false)
			check(t, os.WriteFile(filepath.Join(fast, filepath.FromSlash(newRel)), good, 0o600))
			p := s.put(ssdTier, d, int64(len(good)), s.now(), false)
			p.verified = true
			s.mu.Unlock()

			l := leftover{digest: d, size: int64(len(good)), used: s.now(), synced: true}
			s.resolveVerified(ssdTier, l, finalRel, int64(len(good)), info, other)

			s.mu.Lock()
			qSize, qOK := ssdTier.quarantined[quarantineKey{digest: d, synced: true}]
			held, used := ssdTier.held, ssdTier.used
			s.mu.Unlock()
			if !qOK || qSize != int64(len(good)) {
				t.Fatalf("quarantined synced leftover = (%d, %v), want (%d, true)", qSize, qOK, len(good))
			}
			if held != int64(len(good)) || used != int64(len(good)) {
				t.Fatalf("held=%d used=%d, want %d and %d", held, used, len(good), len(good))
			}
			if _, err := os.Stat(filepath.Join(fast, quarantineFile)); err != nil {
				t.Fatalf("quarantine.json missing after resolveVerified: %v", err)
			}
		})
	})
}

// Pin/PinLocal reject symlinks; Pin/PinLocal/Open/OpenDirect fall
// back to a healthy copy on another tier after quarantining a symlink.
func TestSymlinkRejectionAndFallback(t *testing.T) {
	t.Run("Pin and PinLocal reject and quarantine single symlink", func(t *testing.T) {
		for _, broken := range []bool{false, true} {
			for _, local := range []bool{false, true} {
				caseName := "live"
				if broken {
					caseName = "broken"
				}
				if local {
					caseName += "-PinLocal"
				} else {
					caseName += "-Pin"
				}
				t.Run(caseName, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						dir := t.TempDir()
						good := content(210, mib)
						s, _ := open(t, logTo(new(bytes.Buffer)), ssd(dir, 50*mib))
						d := add(t, s, good)
						synctest.Wait()

						blobPath := filepath.Join(dir, filepath.FromSlash(name(d, true)))
						if broken {
							check(t, os.Remove(blobPath))
							check(t, os.Symlink("../../missing", blobPath))
						} else {
							target := filepath.Join(dir, "live-target")
							check(t, os.Rename(blobPath, target))
							check(t, os.Symlink("../../live-target", blobPath))
						}

						if local {
							if rel, err := s.PinLocal(t.Context(), d); !errors.Is(err, errNotRegular) || rel != nil {
								t.Fatalf("PinLocal returned (nil=%t, %v), want errNotRegular", rel == nil, err)
							}
							if _, err := s.PinLocal(t.Context(), d); !errors.Is(err, ErrNotFound) {
								t.Fatalf("second PinLocal = %v, want ErrNotFound", err)
							}
						} else {
							if path, rel, err := s.Pin(t.Context(), d); !errors.Is(err, errNotRegular) || path != "" || rel != nil {
								t.Fatalf("Pin returned (%q, nil=%t, %v), want errNotRegular", path, rel == nil, err)
							}
							if _, _, err := s.Pin(t.Context(), d); !errors.Is(err, ErrNotFound) {
								t.Fatalf("second Pin = %v, want ErrNotFound", err)
							}
						}
						if _, err := os.Lstat(blobPath); err != nil {
							t.Errorf("quarantined symlink was deleted: %v", err)
						}
						s.mu.Lock()
						held, used := s.tiers[0].held, s.tiers[0].used
						s.mu.Unlock()
						if held != int64(len(good)) || used != 0 {
							t.Errorf("held=%d used=%d, want %d and 0", held, used, len(good))
						}
					})
				})
			}
		}
	})

	t.Run("Pin, PinLocal, Open, OpenDirect fall back from SSD symlink to HDD copy", func(t *testing.T) {
		for _, mode := range []string{"Pin", "PinLocal", "Open", "OpenDirect"} {
			t.Run(mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fast, slow := t.TempDir(), t.TempDir()
					good := content(211, 2*mib)
					s, _ := open(t, logTo(new(bytes.Buffer)), ssd(fast, 50*mib), hdd(slow, 50*mib))
					d := add(t, s, good)
					s.mu.Lock()
					p := s.blobs[d].ssd
					s.mu.Unlock()
					check(t, s.demote(t.Context(), p, false))
					synctest.Wait()

					ssdPath := filepath.Join(fast, filepath.FromSlash(name(d, true)))
					check(t, os.Remove(ssdPath))
					check(t, os.Symlink("../../missing", ssdPath))

					switch mode {
					case "Pin":
						gotPath, rel, err := s.Pin(t.Context(), d)
						if err != nil {
							t.Fatalf("Pin failed instead of falling back to HDD: %v", err)
						}
						got, err := os.ReadFile(gotPath)
						check(t, err)
						if !bytes.Equal(got, good) {
							rel()
							t.Fatal("Pin returned wrong content")
						}
						// Promoted .new is active while the broken final symlink stays reserved in held.
						s.mu.Lock()
						ssdHeld, ssdUsed := s.tiers[0].held, s.tiers[0].used
						hddUsed := s.tiers[1].used
						s.mu.Unlock()
						if ssdHeld != int64(len(good)) || ssdUsed != int64(len(good)) || hddUsed != int64(len(good)) {
							rel()
							t.Fatalf("while pinned: ssd(held=%d used=%d) hdd(used=%d), want %d, %d, %d",
								ssdHeld, ssdUsed, hddUsed, len(good), len(good), len(good))
						}
						rel()
						synctest.Wait()
						s.mu.Lock()
						ssdHeld, ssdUsed = s.tiers[0].held, s.tiers[0].used
						hddUsed = s.tiers[1].used
						s.mu.Unlock()
						if ssdHeld != 0 || ssdUsed != int64(len(good)) || hddUsed != int64(len(good)) {
							t.Fatalf("after unpin settle: ssd(held=%d used=%d) hdd(used=%d), want 0, %d, %d",
								ssdHeld, ssdUsed, hddUsed, len(good), len(good))
						}
					case "PinLocal":
						rel, err := s.PinLocal(t.Context(), d)
						if err != nil {
							t.Fatalf("PinLocal failed instead of falling back to HDD: %v", err)
						}
						rel()
						s.mu.Lock()
						ssdHeld, ssdUsed := s.tiers[0].held, s.tiers[0].used
						hddUsed := s.tiers[1].used
						s.mu.Unlock()
						if ssdHeld != int64(len(good)) || ssdUsed != 0 || hddUsed != int64(len(good)) {
							t.Fatalf("ssd(held=%d used=%d) hdd(used=%d), want ssd(%d, 0) hdd(%d)",
								ssdHeld, ssdUsed, hddUsed, len(good), len(good))
						}
					case "Open":
						f, err := s.OpenContext(t.Context(), d)
						if err != nil {
							t.Fatalf("OpenContext failed instead of falling back to HDD: %v", err)
						}
						got, err := io.ReadAll(f)
						f.Close()
						check(t, err)
						if !bytes.Equal(got, good) {
							t.Fatal("OpenContext returned wrong content")
						}
						synctest.Wait()
						s.mu.Lock()
						ssdHeld, ssdUsed := s.tiers[0].held, s.tiers[0].used
						hddUsed := s.tiers[1].used
						s.mu.Unlock()
						if ssdHeld != 0 || ssdUsed != int64(len(good)) || hddUsed != int64(len(good)) {
							t.Fatalf("after Open promote settle: ssd(held=%d used=%d) hdd(used=%d), want 0, %d, %d",
								ssdHeld, ssdUsed, hddUsed, len(good), len(good))
						}
					case "OpenDirect":
						f, err := s.OpenDirect(d)
						if err != nil {
							t.Fatalf("OpenDirect failed instead of falling back to HDD: %v", err)
						}
						got, err := io.ReadAll(f)
						f.Close()
						check(t, err)
						if !bytes.Equal(got, good) {
							t.Fatal("OpenDirect returned wrong content")
						}
						s.mu.Lock()
						ssdHeld, ssdUsed := s.tiers[0].held, s.tiers[0].used
						hddUsed := s.tiers[1].used
						s.mu.Unlock()
						if ssdHeld != int64(len(good)) || ssdUsed != 0 || hddUsed != int64(len(good)) {
							t.Fatalf("ssd(held=%d used=%d) hdd(used=%d), want ssd(%d, 0) hdd(%d)",
								ssdHeld, ssdUsed, hddUsed, len(good), len(good))
						}
					}
				})
			})
		}
	})

	t.Run("both tiers symlinks return errNotRegular then ErrNotFound", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			good := content(212, 2*mib)
			s, _ := open(t, logTo(new(bytes.Buffer)), ssd(fast, 50*mib), hdd(slow, 50*mib))
			d := add(t, s, good)
			s.mu.Lock()
			p := s.blobs[d].ssd
			s.mu.Unlock()
			check(t, s.demote(t.Context(), p, false))
			synctest.Wait()

			for _, dir := range []string{fast, slow} {
				path := filepath.Join(dir, filepath.FromSlash(name(d, true)))
				check(t, os.Remove(path))
				check(t, os.Symlink("../../missing", path))
			}
			if _, err := s.OpenDirect(d); !errors.Is(err, errNotRegular) {
				t.Fatalf("OpenDirect = %v, want errNotRegular", err)
			}
			if _, err := s.OpenDirect(d); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second OpenDirect = %v, want ErrNotFound", err)
			}
		})
	})
}

// hold rolls back reservation when preallocate fails so grow does not
// over-reserve or drift from w.room.
func TestHoldRollbackOnPreallocateFailure(t *testing.T) {
	orig := preallocateFn
	t.Cleanup(func() { preallocateFn = orig })

	var calls int
	var failUntil int
	preallocateFn = func(f *os.File, from, to int64) (bool, error) {
		calls++
		if calls <= failUntil {
			return false, diskFull[0]
		}
		return orig(f, from, to)
	}

	t.Run("all grow retries fail without leaking reserve", func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 64*mib))
		calls, failUntil = 0, 0
		w, err := s.Create(0)
		check(t, err)
		s.mu.Lock()
		initHeld, initUnseen := w.t.held, w.t.unseen
		initReserved, initWUnseen := w.reserved, w.unseen
		s.mu.Unlock()

		calls, failUntil = 0, 10
		if err := w.grow(minStep + mib); !errors.Is(err, ErrFull) {
			t.Fatalf("grow err = %v, want ErrFull", err)
		}
		s.mu.Lock()
		gotHeld, gotUnseen := w.t.held, w.t.unseen
		gotReserved, gotWUnseen := w.reserved, w.unseen
		s.mu.Unlock()
		if gotHeld != initHeld || gotUnseen != initUnseen || gotReserved != initReserved || gotWUnseen != initWUnseen {
			t.Fatalf("after failed grow: held=%d/%d unseen=%d/%d reserved=%d/%d wUnseen=%d/%d",
				gotHeld, initHeld, gotUnseen, initUnseen, gotReserved, initReserved, gotWUnseen, initWUnseen)
		}
		if w.room != minStep {
			t.Fatalf("w.room = %d, want %d", w.room, minStep)
		}
		w.Abort()
		s.mu.Lock()
		afterHeld, afterUnseen := w.t.held, w.t.unseen
		s.mu.Unlock()
		if afterHeld != 0 || afterUnseen != 0 {
			t.Fatalf("after Abort: held=%d unseen=%d, want 0, 0", afterHeld, afterUnseen)
		}
	})

	t.Run("third grow attempt succeeds with exact reserved and room", func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 64*mib))
		calls, failUntil = 0, 0
		w, err := s.Create(0)
		check(t, err)

		// First two calls (step=minStep) fail; third call (step=end-room=mib) succeeds.
		calls, failUntil = 0, 2
		want := int64(minStep + mib)
		if err := w.grow(want); err != nil {
			t.Fatalf("grow err = %v, want nil", err)
		}
		s.mu.Lock()
		gotHeld, gotReserved := w.t.held, w.reserved
		s.mu.Unlock()
		if w.room != want || gotReserved != want || gotHeld != want {
			t.Fatalf("got room=%d reserved=%d held=%d, want all %d", w.room, gotReserved, gotHeld, want)
		}
		w.Abort()
		s.mu.Lock()
		afterHeld, afterUnseen := w.t.held, w.t.unseen
		s.mu.Unlock()
		if afterHeld != 0 || afterUnseen != 0 {
			t.Fatalf("after Abort: held=%d unseen=%d, want 0, 0", afterHeld, afterUnseen)
		}
	})
}

// saveQuarantine fsyncs the tier directory and retries dirty state/dir
// sync on tidy and shutdown.
func TestQuarantineDirSyncAndRetry(t *testing.T) {
	orig := syncDirFn
	t.Cleanup(func() { syncDirFn = orig })

	var mu sync.Mutex
	var syncCalls int
	var failDirSync error
	syncDirFn = func(root *os.Root) error {
		mu.Lock()
		syncCalls++
		err := failDirSync
		mu.Unlock()
		if err != nil {
			return err
		}
		return orig(root)
	}
	getSyncCalls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return syncCalls
	}

	dir := t.TempDir()
	var log bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, 50*mib)}, Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
	check(t, err)
	defer func() {
		cancel()
		<-s.Done()
	}()

	d := add(t, s, content(220, mib))
	s.work.Wait()

	// Quarantine triggers saveQuarantine + dir sync.
	before := getSyncCalls()
	s.mu.Lock()
	p := s.blobs[d].ssd
	s.mu.Unlock()
	if !s.quarantinePlace(p) {
		t.Fatal("quarantinePlace returned false")
	}
	if got := getSyncCalls(); got <= before {
		t.Fatalf("syncDirFn calls = %d, want > %d after quarantine write", got, before)
	}

	// Dir sync failure sets quarantineNeedDirSync and tidy retries it.
	mu.Lock()
	failDirSync = errors.New("transient dir sync failure")
	mu.Unlock()
	tr := s.tiers[0]
	s.mu.Lock()
	tr.quarantineDirty = true
	s.mu.Unlock()
	tr.mu.Lock()
	s.saveQuarantine(tr)
	tr.mu.Unlock()

	s.mu.Lock()
	dirty, needSync := tr.quarantineDirty, tr.quarantineNeedDirSync
	s.mu.Unlock()
	if dirty || !needSync {
		t.Fatalf("got dirty=%v needSync=%v, want false, true", dirty, needSync)
	}
	mu.Lock()
	failDirSync = nil
	mu.Unlock()
	before = getSyncCalls()
	s.tidy(ctx)
	s.mu.Lock()
	dirty, needSync = tr.quarantineDirty, tr.quarantineNeedDirSync
	s.mu.Unlock()
	if dirty || needSync || getSyncCalls() <= before {
		t.Fatalf("after tidy retry: dirty=%v needSync=%v calls=%d (before=%d)", dirty, needSync, getSyncCalls(), before)
	}

	// Write failure leaves quarantineDirty=true; shutdown retries and persists it.
	qPath := filepath.Join(dir, quarantineFile)
	check(t, os.Remove(qPath))
	check(t, os.Mkdir(qPath, 0o700)) // blocks Rename over quarantine.json
	s.mu.Lock()
	s.quarantineKeyLocked(tr, d, true, 1234)
	s.mu.Unlock()
	tr.mu.Lock()
	s.saveQuarantine(tr)
	tr.mu.Unlock()
	s.mu.Lock()
	dirty = tr.quarantineDirty
	s.mu.Unlock()
	if !dirty {
		t.Fatal("expected quarantineDirty=true after failed rename")
	}

	// Remove obstacle; shutdown must flush quarantine.json before letting go.
	check(t, os.Remove(qPath))
	cancel()
	<-s.Done()

	raw, err := os.ReadFile(qPath)
	check(t, err)
	var entries []quarantineEntry
	check(t, json.Unmarshal(raw, &entries))
	if len(entries) != 1 || entries[0].Digest != d || entries[0].Size != 1234 || !entries[0].Synced {
		t.Fatalf("shutdown did not flush updated quarantine.json: %+v", entries)
	}
}

// hardlinked .new on the same tier is unlinked and its quarantine reserve
// is cleared while the final file remains intact.
func TestDropSameTierHardlinkedNew(t *testing.T) {
	run := func(t *testing.T, viaResolve bool) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(230, mib)
			d := digestOf(good)
			finalRel := name(d, true)
			newRel := name(d, false)
			finalPath := filepath.Join(dir, filepath.FromSlash(finalRel))
			newPath := filepath.Join(dir, filepath.FromSlash(newRel))
			check(t, os.MkdirAll(filepath.Dir(finalPath), 0o700))
			check(t, os.MkdirAll(filepath.Join(dir, "tmp"), 0o700))
			check(t, os.WriteFile(finalPath, good, 0o600))
			check(t, os.Link(finalPath, newPath))

			s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
			s.ctx = t.Context()
			tr := &tier{path: dir, max: 50 * mib, limit: 50 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			var err error
			tr.root, err = os.OpenRoot(dir)
			check(t, err)
			defer tr.letGo()
			s.tiers = append(s.tiers, tr)

			newInfo, err := os.Lstat(newPath)
			check(t, err)

			s.mu.Lock()
			p := s.put(tr, d, int64(len(good)), s.now(), true)
			p.verified = !viaResolve
			s.quarantineKeyLocked(tr, d, false, int64(len(good)))
			tr.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: false, quarantined: true}}
			s.mu.Unlock()

			if viaResolve {
				s.resolveVerified(tr, tr.old[0], newRel, int64(len(good)), newInfo, p)
			} else {
				s.verify(tr)
			}
			synctest.Wait()

			if _, err := os.Lstat(newPath); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("hardlinked .new was not removed: %v", err)
			}
			got, err := os.ReadFile(finalPath)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatal("final blob was damaged")
			}
			s.mu.Lock()
			held := tr.held
			qLen := len(tr.quarantined)
			s.mu.Unlock()
			if held != 0 || qLen != 0 {
				t.Fatalf("held=%d qLen=%d, want 0, 0", held, qLen)
			}
			if _, err := os.Stat(filepath.Join(dir, quarantineFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("quarantine.json remained after dropping hardlinked .new: %v", err)
			}
		})
	}
	t.Run("verify path", func(t *testing.T) { run(t, false) })
	t.Run("resolveVerified path", func(t *testing.T) { run(t, true) })
}

// saveUses must not overwrite mtime of a blob deleted and recreated on
// the same tier between collecting uses and acquiring t.mu.
func TestSaveUsesSkipsReplacedBlob(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	s, _ := open(t, func(s *Store) { s.now = func() time.Time { return now } }, ssd(dir, 50*mib))
	data := content(240, mib)
	d := add(t, s, data)
	s.work.Wait()

	// Make b.used differ from p.saved by > 1 hour so saveUses collects oldPlace.
	staleTime := now.Add(2 * time.Hour)
	now = staleTime
	f, err := s.Open(d)
	check(t, err)
	f.Close()

	// Hold t.mu so saveUses pauses right after releasing s.mu.
	tr := s.tiers[0]
	tr.mu.Lock()
	done := make(chan struct{})
	go func() {
		s.saveUses()
		close(done)
	}()

	// Wait until saveUses has updated oldPlace.saved (meaning it released s.mu
	// and is now blocked on tr.mu.Lock).
	for {
		s.mu.Lock()
		saved := s.blobs[d].ssd.saved
		s.mu.Unlock()
		if saved.Equal(staleTime) {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Replace the blob with a newer place and newer mtime while holding tr.mu.
	freshTime := now.Add(5 * time.Hour)
	now = freshTime
	s.mu.Lock()
	oldPlace := s.blobs[d].ssd
	s.take(oldPlace)
	newPlace := s.put(tr, d, int64(len(data)), freshTime, true)
	newPlace.verified = true
	s.mu.Unlock()
	blobPath := filepath.Join(dir, filepath.FromSlash(newPlace.name()))
	check(t, os.Chtimes(blobPath, freshTime, freshTime))

	tr.mu.Unlock()
	<-done

	info, err := os.Stat(blobPath)
	check(t, err)
	if !info.ModTime().Equal(freshTime) {
		t.Fatalf("saveUses overwrote replaced blob mtime: got %v, want %v", info.ModTime(), freshTime)
	}
}

func TestMalformedQuarantineIsolatesTier(t *testing.T) {
	goodData := content(301, mib)
	goodDigest := digestOf(goodData)
	badTierData := content(302, mib)
	badTierDigest := digestOf(badTierData)

	seedBlob := func(t *testing.T, dir string, data []byte) {
		t.Helper()
		d := digestOf(data)
		p := filepath.Join(dir, filepath.FromSlash(name(d, true)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, data, 0o600))
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{"corrupt json", func(t *testing.T, dir string) {
			check(t, os.WriteFile(filepath.Join(dir, quarantineFile), []byte("{not json"), 0o600))
		}},
		{"json null", func(t *testing.T, dir string) {
			check(t, os.WriteFile(filepath.Join(dir, quarantineFile), []byte("null"), 0o600))
		}},
		{"invalid digest entry", func(t *testing.T, dir string) {
			check(t, os.WriteFile(filepath.Join(dir, quarantineFile), []byte(`[{"digest":"bad","size":10,"synced":true}]`), 0o600))
		}},
		{"negative size after valid entry", func(t *testing.T, dir string) {
			raw, err := json.Marshal([]quarantineEntry{
				{Digest: goodDigest, Size: 100, Synced: true},
				{Digest: badTierDigest, Size: -1, Synced: true},
			})
			check(t, err)
			check(t, os.WriteFile(filepath.Join(dir, quarantineFile), raw, 0o600))
		}},
		{"duplicate key entry", func(t *testing.T, dir string) {
			raw, err := json.Marshal([]quarantineEntry{
				{Digest: badTierDigest, Size: 100, Synced: true},
				{Digest: badTierDigest, Size: 200, Synced: true},
			})
			check(t, err)
			check(t, os.WriteFile(filepath.Join(dir, quarantineFile), raw, 0o600))
		}},
		{"size total overflow", func(t *testing.T, dir string) {
			raw := `[{"digest":"` + goodDigest + `","size":9223372036854775807,"synced":true},{"digest":"` + badTierDigest + `","size":1,"synced":true}]`
			check(t, os.WriteFile(filepath.Join(dir, quarantineFile), []byte(raw), 0o600))
		}},
		{"directory", func(t *testing.T, dir string) {
			check(t, os.Mkdir(filepath.Join(dir, quarantineFile), 0o700))
		}},
		{"symlink", func(t *testing.T, dir string) {
			check(t, os.Symlink("other.json", filepath.Join(dir, quarantineFile)))
		}},
	}

	for _, tc := range cases {
		t.Run("degraded startup/"+tc.name, func(t *testing.T) {
			badDir, goodDir := t.TempDir(), t.TempDir()
			seedBlob(t, badDir, badTierData)
			seedBlob(t, goodDir, goodData)
			tc.setup(t, badDir)

			var log bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			s, err := Open(ctx, Options{
				Tiers: []config.Tier{ssd(badDir, 50*mib), ssd(goodDir, 50*mib)},
				Log:   slog.New(slog.NewTextHandler(&log, nil)),
				Space: plenty,
			})
			check(t, err)
			defer func() {
				cancel()
				<-s.Done()
			}()

			if tiers := s.Tiers(); len(tiers) != 1 || tiers[0].Path != goodDir {
				t.Fatalf("Tiers = %+v, want only %s", tiers, goodDir)
			}
			if _, err := s.Open(badTierDigest); !errors.Is(err, ErrNotFound) {
				t.Fatalf("bad tier blob Open = %v, want ErrNotFound", err)
			}
			f, err := s.Open(goodDigest)
			if err != nil {
				t.Fatalf("good tier blob Open = %v", err)
			}
			got, err := io.ReadAll(f)
			f.Close()
			check(t, err)
			if !bytes.Equal(got, goodData) {
				t.Fatal("good tier blob content mismatch")
			}
			if !strings.Contains(log.String(), "going on without it") {
				t.Errorf("expected degraded startup error log, got: %s", log.String())
			}
			// Bad tier lock must have been released so another caller can lock it.
			unlock, err := lockFile(t.Context(), filepath.Join(badDir, "lock"))
			if err != nil {
				t.Fatalf("bad tier remained locked: %v", err)
			}
			unlock()
		})
	}

	t.Run("partial loadQuarantine leaves tier state untouched", func(t *testing.T) {
		dir := t.TempDir()
		raw, err := json.Marshal([]quarantineEntry{
			{Digest: goodDigest, Size: 100, Synced: true},
			{Digest: "invalid", Size: 50, Synced: true},
		})
		check(t, err)
		check(t, os.WriteFile(filepath.Join(dir, quarantineFile), raw, 0o600))
		root, err := os.OpenRoot(dir)
		check(t, err)
		defer root.Close()
		s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		tr := &tier{path: dir, root: root}
		if err := s.loadQuarantine(tr); !errors.Is(err, errBadQuarantine) {
			t.Fatalf("loadQuarantine err = %v, want errBadQuarantine", err)
		}
		if len(tr.quarantined) != 0 || tr.held != 0 {
			t.Fatalf("partial state leaked: quarantined=%v held=%d", tr.quarantined, tr.held)
		}
	})

	t.Run("all-bad tiers fail Open", func(t *testing.T) {
		bad1, bad2 := t.TempDir(), t.TempDir()
		check(t, os.WriteFile(filepath.Join(bad1, quarantineFile), []byte("{bad"), 0o600))
		check(t, os.WriteFile(filepath.Join(bad2, quarantineFile), []byte("null"), 0o600))
		if _, err := Open(t.Context(), Options{
			Tiers: []config.Tier{ssd(bad1, 50*mib)},
			Log:   slog.New(slog.DiscardHandler),
			Space: plenty,
		}); !errors.Is(err, errBadQuarantine) {
			t.Fatalf("single bad tier Open err = %v, want errBadQuarantine", err)
		}
		if _, err := Open(t.Context(), Options{
			Tiers: []config.Tier{ssd(bad1, 50*mib), ssd(bad2, 50*mib)},
			Log:   slog.New(slog.DiscardHandler),
			Space: plenty,
		}); !errors.Is(err, errBadQuarantine) {
			t.Fatalf("all-bad tiers Open err = %v, want errBadQuarantine", err)
		}
	})

	t.Run("control valid quarantine.json opens normally", func(t *testing.T) {
		dir1, dir2 := t.TempDir(), t.TempDir()
		seedBlob(t, dir1, badTierData)
		seedBlob(t, dir2, goodData)
		raw, err := json.Marshal([]quarantineEntry{{Digest: badTierDigest, Size: int64(len(badTierData)), Synced: true}})
		check(t, err)
		check(t, os.WriteFile(filepath.Join(dir1, quarantineFile), raw, 0o600))
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, Options{
			Tiers: []config.Tier{ssd(dir1, 50*mib), ssd(dir2, 50*mib)},
			Log:   slog.New(slog.DiscardHandler),
			Space: plenty,
		})
		check(t, err)
		defer func() {
			cancel()
			<-s.Done()
		}()
		s.work.Wait()
		if len(s.Tiers()) != 2 {
			t.Fatalf("Tiers = %d, want 2", len(s.Tiers()))
		}
		f, err := s.Open(goodDigest)
		check(t, err)
		f.Close()
	})
}

func TestSettleTransientErrorsAndRetry(t *testing.T) {
	origSync := syncFileFn
	t.Cleanup(func() { syncFileFn = origSync })

	t.Run("transient sync error keeps unpinned blob and retries via tidy", func(t *testing.T) {
		var mu sync.Mutex
		failSync := errors.New("transient sync error")
		syncFileFn = func(f *os.File) error {
			mu.Lock()
			err := failSync
			mu.Unlock()
			if err != nil {
				return err
			}
			return origSync(f)
		}

		dir := t.TempDir()
		data := content(310, mib)
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, 50*mib)}, Log: slog.New(slog.DiscardHandler), Space: plenty})
		check(t, err)
		defer func() {
			cancel()
			<-s.Done()
		}()

		d := add(t, s, data)
		s.work.Wait()

		tr := s.tiers[0]
		s.mu.Lock()
		p := s.blobs[d].ssd
		_, queued := tr.settleRetry[p]
		synced := p != nil && p.synced
		s.mu.Unlock()
		if p == nil || synced || !queued {
			t.Fatalf("after transient sync error: present=%v synced=%v queued=%v, want true false true", p != nil, synced, queued)
		}
		f, err := s.Open(d)
		if err != nil {
			t.Fatalf("committed blob became unreadable after transient sync error: %v", err)
		}
		got, err := io.ReadAll(f)
		f.Close()
		check(t, err)
		if !bytes.Equal(got, data) {
			t.Fatal("blob content mismatch")
		}
		if _, err := os.Stat(filepath.Join(dir, name(d, false))); err != nil {
			t.Fatalf(".new file missing after transient sync error: %v", err)
		}

		mu.Lock()
		failSync = nil
		mu.Unlock()
		s.tidy(ctx)
		s.work.Wait()

		s.mu.Lock()
		p = s.blobs[d].ssd
		_, queued = tr.settleRetry[p]
		synced = p != nil && p.synced
		s.mu.Unlock()
		if p == nil || !synced || queued {
			t.Fatalf("after tidy retry: present=%v synced=%v queued=%v, want true true false", p != nil, synced, queued)
		}
		if _, err := os.Stat(filepath.Join(dir, name(d, true))); err != nil {
			t.Fatalf("final file missing after tidy retry: %v", err)
		}
	})

	t.Run("diskBroken sync error still fails tier", func(t *testing.T) {
		syncFileFn = func(*os.File) error { return diskBroken[0] }
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, 50*mib)}, Log: slog.New(slog.DiscardHandler), Space: plenty})
		check(t, err)
		defer func() {
			cancel()
			<-s.Done()
		}()

		d := add(t, s, content(311, mib))
		s.work.Wait()
		if !s.tiers[0].failed.Load() {
			t.Fatal("expected tier to fail on diskBroken sync error")
		}
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Open on failed tier = %v, want ErrNotFound", err)
		}
	})

	t.Run("rename failure queues retry and succeeds on tidy", func(t *testing.T) {
		syncFileFn = origSync
		dir := t.TempDir()
		data := content(312, mib)
		d := digestOf(data)
		finalPath := filepath.Join(dir, filepath.FromSlash(name(d, true)))
		check(t, os.MkdirAll(filepath.Join(finalPath, "block"), 0o700))

		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, 50*mib)}, Log: slog.New(slog.DiscardHandler), Space: plenty})
		check(t, err)
		defer func() {
			cancel()
			<-s.Done()
		}()

		if got := add(t, s, data); got != d {
			t.Fatalf("got digest %s, want %s", got, d)
		}
		s.work.Wait()

		tr := s.tiers[0]
		s.mu.Lock()
		p := s.blobs[d].ssd
		_, queued := tr.settleRetry[p]
		synced := p != nil && p.synced
		s.mu.Unlock()
		if p == nil || synced || !queued {
			t.Fatalf("after rename failure: present=%v synced=%v queued=%v, want true false true", p != nil, synced, queued)
		}

		check(t, os.RemoveAll(finalPath))
		s.tidy(ctx)
		s.work.Wait()

		s.mu.Lock()
		p = s.blobs[d].ssd
		_, queued = tr.settleRetry[p]
		synced = p != nil && p.synced
		s.mu.Unlock()
		if p == nil || !synced || queued {
			t.Fatalf("after tidy retry: present=%v synced=%v queued=%v, want true true false", p != nil, synced, queued)
		}
		if _, err := os.Stat(finalPath); err != nil {
			t.Fatalf("final file missing after rename retry: %v", err)
		}
	})
}

func TestHoldDoesNotEvictOnPreallocateFailure(t *testing.T) {
	origPrealloc := preallocateFn
	t.Cleanup(func() { preallocateFn = origPrealloc })

	t.Run("transient diskFull with free space does not evict", func(t *testing.T) {
		preallocateFn = origPrealloc
		dir := t.TempDir()
		s, _ := open(t, nil, ssd(dir, 5*mib))
		d := add(t, s, content(320, 3*mib))

		preallocateFn = func(*os.File, int64, int64) (bool, error) {
			return false, diskFull[0]
		}
		if _, err := s.Create(3 * mib); !errors.Is(err, ErrFull) {
			t.Fatalf("Create err = %v, want ErrFull", err)
		}
		f, err := s.Open(d)
		if err != nil {
			t.Fatalf("idle blob was evicted on failed preallocate: %v", err)
		}
		f.Close()
		s.mu.Lock()
		held, unseen := s.tiers[0].held, s.tiers[0].unseen
		s.mu.Unlock()
		if held != 0 || unseen != 0 {
			t.Fatalf("leaked reserve: held=%d unseen=%d", held, unseen)
		}
	})

	t.Run("non-diskFull preallocate error does not evict", func(t *testing.T) {
		preallocateFn = origPrealloc
		dir := t.TempDir()
		s, _ := open(t, nil, ssd(dir, 5*mib))
		d := add(t, s, content(321, 3*mib))

		wantErr := errors.New("unexpected preallocate failure")
		preallocateFn = func(*os.File, int64, int64) (bool, error) {
			return false, wantErr
		}
		if _, err := s.Create(3 * mib); !errors.Is(err, wantErr) {
			t.Fatalf("Create err = %v, want %v", err, wantErr)
		}
		if f, err := s.Open(d); err != nil {
			t.Fatalf("idle blob was evicted on non-diskFull error: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("control evicts when preallocate succeeds", func(t *testing.T) {
		preallocateFn = origPrealloc
		dir := t.TempDir()
		s, _ := open(t, nil, ssd(dir, 5*mib))
		d := add(t, s, content(322, 3*mib))

		w, err := s.Create(3 * mib)
		if err != nil {
			t.Fatalf("Create err = %v, want nil", err)
		}
		w.Abort()
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Fatalf("idle blob was not evicted after successful preallocate: %v", err)
		}
	})

	t.Run("control evicts and retries on physical disk full", func(t *testing.T) {
		preallocateFn = origPrealloc
		dir := t.TempDir()
		var mu sync.Mutex
		var calls int
		space := func(string) (hostinfo.Disk, error) {
			mu.Lock()
			c := calls
			mu.Unlock()
			if c == 0 {
				return hostinfo.Disk{Total: 100 * mib, Free: 100 * mib}, nil
			}
			return hostinfo.Disk{Total: 100 * mib, Free: 1 * mib}, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, 5*mib)}, Log: slog.New(slog.DiscardHandler), Space: space})
		check(t, err)
		defer func() {
			cancel()
			<-s.Done()
		}()
		d := add(t, s, content(323, 3*mib))
		s.work.Wait()

		preallocateFn = func(f *os.File, from, to int64) (bool, error) {
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			if c == 1 {
				return false, diskFull[0]
			}
			return origPrealloc(f, from, to)
		}
		w, err := s.Create(3 * mib)
		if err != nil {
			t.Fatalf("Create err = %v, want nil (calls=%d)", err, calls)
		}
		w.Abort()
		if calls != 2 {
			t.Fatalf("preallocate calls = %d, want 2", calls)
		}
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Fatalf("idle blob was not evicted on physical disk full: %v", err)
		}
	})
}

func TestSaveQuarantineIndependentOfTierMutex(t *testing.T) {
	dir := t.TempDir()
	d := digestOf(content(330, mib))
	ctx, cancel := context.WithCancel(t.Context())
	s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, 50*mib)}, Log: slog.New(slog.DiscardHandler), Space: plenty})
	check(t, err)
	defer func() {
		cancel()
		<-s.Done()
	}()

	tr := s.tiers[0]
	s.mu.Lock()
	s.quarantineKeyLocked(tr, d, true, 123)
	s.mu.Unlock()

	tr.mu.Lock()
	done := make(chan struct{})
	go func() {
		s.saveQuarantine(tr)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		tr.mu.Unlock()
		t.Fatal("saveQuarantine blocked on tier.mu")
	}
	tr.mu.Unlock()

	if _, err := os.Stat(filepath.Join(dir, quarantineFile)); err != nil {
		t.Fatalf("quarantine.json not written: %v", err)
	}
}

func TestPermissionErrorKeepsBothCopies(t *testing.T) {
	s, _ := open(t, logTo(new(bytes.Buffer)), ssd(t.TempDir(), 50*mib), hdd(t.TempDir(), 50*mib))
	d := add(t, s, content(341, mib))
	s.mu.Lock()
	fast := s.blobs[d].ssd
	s.mu.Unlock()
	check(t, s.demote(t.Context(), fast, false))
	s.work.Wait()

	denied := &fs.PathError{Op: "open", Path: fast.name(), Err: fs.ErrPermission}
	if retry, err := s.recheckOpenError(fast, fast.name(), denied); retry || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("permission error: retry=%t err=%v", retry, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.blobs[d]
	if b == nil || b.ssd != fast || b.hdd == nil {
		t.Fatal("transient access error removed a copy")
	}
	failed := map[*place]bool{fast: true}
	if nextPlace(b, fast, failed) != b.hdd {
		t.Fatal("the readable HDD copy was not selected")
	}
	failed[b.hdd] = true
	if nextPlace(b, fast, failed) != nil {
		t.Fatal("retried a failed copy")
	}
}

func TestOpenAndPinFallbackOnPermissionError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows chmod changes the read-only attribute and cannot deny reads")
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not fail as root")
	}
	for _, mode := range []string{"OpenContext", "OpenDirect", "Pin", "PinLocal"} {
		t.Run(mode, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			data := content(340, 2*mib)
			s, _ := open(t, logTo(new(bytes.Buffer)), ssd(fast, 50*mib), hdd(slow, 50*mib))
			d := add(t, s, data)
			s.mu.Lock()
			p := s.blobs[d].ssd
			s.mu.Unlock()
			check(t, s.demote(t.Context(), p, false))
			s.work.Wait()

			ssdPath := filepath.Join(fast, filepath.FromSlash(name(d, true)))
			hddPath := filepath.Join(slow, filepath.FromSlash(name(d, true)))
			ssdTarget, hddTarget := ssdPath, hddPath
			restoreMode := os.FileMode(0o600)
			if mode == "Pin" || mode == "PinLocal" {
				// checkPinPlace uses Lstat, which fails with EACCES when the parent dir is unreadable.
				ssdTarget, hddTarget = filepath.Dir(ssdPath), filepath.Dir(hddPath)
				restoreMode = 0o700
			}
			check(t, os.Chmod(ssdTarget, 0))
			t.Cleanup(func() { _ = os.Chmod(ssdTarget, restoreMode) })

			switch mode {
			case "OpenContext":
				f, err := s.OpenContext(t.Context(), d)
				if err != nil {
					t.Fatalf("OpenContext failed instead of falling back to HDD: %v", err)
				}
				got, err := io.ReadAll(f)
				f.Close()
				check(t, err)
				if !bytes.Equal(got, data) {
					t.Fatal("content mismatch")
				}
			case "OpenDirect":
				f, err := s.OpenDirect(d)
				if err != nil {
					t.Fatalf("OpenDirect failed instead of falling back to HDD: %v", err)
				}
				got, err := io.ReadAll(f)
				f.Close()
				check(t, err)
				if !bytes.Equal(got, data) {
					t.Fatal("content mismatch")
				}
			case "Pin":
				gotPath, rel, err := s.Pin(t.Context(), d)
				if err != nil {
					t.Fatalf("Pin failed instead of falling back to HDD: %v", err)
				}
				defer rel()
				if gotPath != hddPath {
					t.Fatalf("Pin path = %q, want HDD %q", gotPath, hddPath)
				}
			case "PinLocal":
				rel, err := s.PinLocal(t.Context(), d)
				if err != nil {
					t.Fatalf("PinLocal failed instead of falling back to HDD: %v", err)
				}
				rel()
			}

			// Control: when both copies are unreadable, return fs.ErrPermission.
			check(t, os.Chmod(hddTarget, 0))
			t.Cleanup(func() { _ = os.Chmod(hddTarget, restoreMode) })
			switch mode {
			case "OpenContext":
				if _, err := s.OpenContext(t.Context(), d); !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("OpenContext with both unreadable = %v, want ErrPermission", err)
				}
			case "OpenDirect":
				if _, err := s.OpenDirect(d); !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("OpenDirect with both unreadable = %v, want ErrPermission", err)
				}
			case "Pin":
				if _, _, err := s.Pin(t.Context(), d); !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("Pin with both unreadable = %v, want ErrPermission", err)
				}
			case "PinLocal":
				if _, err := s.PinLocal(t.Context(), d); !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("PinLocal with both unreadable = %v, want ErrPermission", err)
				}
			}
		})
	}
}

func TestShutdownWaitsForWriterQuarantineSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(t.TempDir(), 50*mib)}, Log: slog.New(slog.DiscardHandler), Space: plenty})
		check(t, err)
		synctest.Wait()
		w, err := s.Create(1)
		check(t, err)
		defer w.Abort()
		_, err = w.Write([]byte{1})
		check(t, err)
		s.mu.Lock()
		w.t.settling = true // Isolate the writer from the background settle worker.
		w.t.quarantineNeedDirSync = true
		s.mu.Unlock()

		orig := syncDirFn
		defer func() { syncDirFn = orig }()
		synced := false
		syncDirFn = func(root *os.Root) error {
			synced = true
			cancel()
			synctest.Wait()
			select {
			case <-s.Done():
				t.Error("store closed before the writer finished syncing quarantine metadata")
			default:
			}
			return orig(root)
		}
		_, err = w.Commit(1)
		check(t, err)
		if !synced {
			t.Fatal("writer did not sync pending quarantine metadata")
		}
		<-s.Done()
	})
}
