package blob

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestDeleteIfUnchanged(t *testing.T) {
	t.Parallel()

	t.Run("preserves blob deleted and re-saved after snapshot", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib))
		data := []byte("resaved after delete")
		d := add(t, s, data)
		gen := s.SaveGen()

		s.Delete(d)
		if got := add(t, s, data); got != d {
			t.Fatalf("got digest %s, want %s", got, d)
		}
		s.DeleteIfUnchanged(gen, d)
		if f, err := s.Open(d); err != nil {
			t.Fatalf("re-saved blob was deleted: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("preserves blob re-saved in place after snapshot", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib))
		data := []byte("resaved in place")
		d := add(t, s, data)
		gen := s.SaveGen()

		if got := add(t, s, data); got != d {
			t.Fatalf("got digest %s, want %s", got, d)
		}
		s.DeleteIfUnchanged(gen, d)
		if f, err := s.Open(d); err != nil {
			t.Fatalf("in-place re-saved blob was deleted: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("preserves pinned blob doomed then re-saved before unpin", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib))
		data := []byte("pinned then resaved")
		d := add(t, s, data)
		gen := s.SaveGen()

		_, unpin, err := s.Pin(t.Context(), d)
		check(t, err)
		s.DeleteIfUnchanged(gen, d)
		add(t, s, data)
		unpin()

		if f, err := s.Open(d); err != nil {
			t.Fatalf("blob re-saved while pinned was deleted on unpin: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("deletes untouched blob and read-only opened blob", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib))
		d1 := add(t, s, []byte("untouched"))
		d2 := add(t, s, []byte("read only"))
		gen := s.SaveGen()

		f, err := s.Open(d2)
		check(t, err)
		f.Close()

		s.DeleteIfUnchanged(gen, d1, d2)
		for _, d := range []string{d1, d2} {
			if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
				t.Errorf("blob %s still exists after DeleteIfUnchanged: %v", d, err)
			}
		}
	})

	t.Run("deletes blob demoted after snapshot without re-save", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib), hdd(t.TempDir(), 64*mib))
		data := content(7, 2*mib)
		d := add(t, s, data)
		gen := s.SaveGen()

		s.mu.Lock()
		p := s.blobs[d].ssd
		s.mu.Unlock()
		check(t, s.demote(t.Context(), p, false))

		s.DeleteIfUnchanged(gen, d)
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Fatalf("demoted blob was not deleted: %v", err)
		}
	})

	t.Run("preserves blob saved after empty store snapshot", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib))
		gen := s.SaveGen()
		d := add(t, s, []byte("brand new"))
		s.DeleteIfUnchanged(gen, d)
		if f, err := s.Open(d); err != nil {
			t.Fatalf("new blob was deleted: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("explicit Delete remains unconditional", func(t *testing.T) {
		t.Parallel()
		s, _ := open(t, nil, ssd(t.TempDir(), 16*mib))
		d := add(t, s, []byte("force delete"))
		s.Delete(d)
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Fatalf("explicit Delete did not remove blob: %v", err)
		}
	})
}

func TestDemoteOldSkipsWhenNoHDDOrFull(t *testing.T) {
	t.Parallel()

	run := func(name string, test func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, test)
		})
	}

	run("SSD-only tidy and demoteOld do not open old blobs", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Unix(1_700_000_000, 0)
		var logs bytes.Buffer
		s, _ := open(t, func(s *Store) {
			s.now = func() time.Time { return now }
			logTo(&logs)(s)
		}, ssd(dir, 64*mib))
		d := add(t, s, content(1, 2*mib))
		// Wait for the background rename before replacing the file. A second
		// settleAll could see an empty queue while the first is still working.
		synctest.Wait()
		now = now.Add(s.o.DemoteAfter + time.Hour)

		s.mu.Lock()
		pName := s.blobs[d].ssd.name()
		s.mu.Unlock()
		// Replace the backing file with a directory so any openPlace call
		// would quarantine it and remove it from s.blobs.
		p := filepath.Join(dir, filepath.FromSlash(pName))
		check(t, os.Remove(p))
		check(t, os.Mkdir(p, 0o700))

		s.tidy(t.Context())
		s.demoteOld(t.Context(), s.tiers[0])

		s.mu.Lock()
		stillThere := s.blobs[d] != nil
		var place *place
		if stillThere {
			place = s.blobs[d].ssd
		}
		s.mu.Unlock()
		if !stillThere {
			t.Fatalf("SSD-only tidy/demoteOld opened and dropped the old blob (logs: %s)", logs.String())
		}
		if err := s.demote(t.Context(), place, true); !errors.Is(err, ErrFull) {
			t.Fatalf("SSD-only demote returned %v, want ErrFull", err)
		}
		s.mu.Lock()
		stillThere = s.blobs[d] != nil
		s.mu.Unlock()
		if !stillThere {
			t.Fatalf("SSD-only demote opened and dropped the blob (logs: %s)", logs.String())
		}
	})

	run("full HDD skips blobs without HDD peer without opening them", func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		now := time.Unix(1_700_000_000, 0)
		s, _ := open(t, func(s *Store) {
			s.now = func() time.Time { return now }
		}, ssd(fast, 64*mib), hdd(slow, 4*mib))
		d := add(t, s, content(2, 2*mib))
		synctest.Wait()
		// Fill the HDD past its 90% threshold so no new demotion fits.
		s.mu.Lock()
		s.tiers[1].used = s.tiers[1].limit
		s.mu.Unlock()
		now = now.Add(s.o.DemoteAfter + time.Hour)

		s.mu.Lock()
		pName := s.blobs[d].ssd.name()
		s.mu.Unlock()
		p := filepath.Join(fast, filepath.FromSlash(pName))
		check(t, os.Remove(p))
		check(t, os.Mkdir(p, 0o700))

		s.demoteOld(t.Context(), s.tiers[0])

		s.mu.Lock()
		stillThere := s.blobs[d] != nil
		s.mu.Unlock()
		if !stillThere {
			t.Fatal("demoteOld opened a blob even though no HDD had room")
		}
	})

	run("full HDD still drops SSD copy when HDD peer already exists", func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		now := time.Unix(1_700_000_000, 0)
		s, _ := open(t, func(s *Store) {
			s.now = func() time.Time { return now }
		}, ssd(fast, 64*mib), hdd(slow, 8*mib))
		d := add(t, s, content(3, 2*mib))

		s.mu.Lock()
		ssdPlace := s.blobs[d].ssd
		s.mu.Unlock()
		check(t, s.demote(t.Context(), ssdPlace, false))
		synctest.Wait()
		// Mark HDD full so no new blob would fit, while d already has an HDD copy.
		s.mu.Lock()
		s.tiers[1].used = s.tiers[1].limit
		s.mu.Unlock()
		now = now.Add(s.o.DemoteAfter + time.Hour)

		s.demoteOld(t.Context(), s.tiers[0])

		s.mu.Lock()
		b := s.blobs[d]
		hasSSD, hasHDD := b != nil && b.ssd != nil, b != nil && b.hdd != nil
		s.mu.Unlock()
		if hasSSD || !hasHDD {
			t.Fatalf("got hasSSD=%v hasHDD=%v, want hasSSD=false hasHDD=true", hasSSD, hasHDD)
		}
	})

	run("partial HDD room skips oversized blob and demotes fitting blob", func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		now := time.Unix(1_700_000_000, 0)
		s, _ := open(t, func(s *Store) {
			s.now = func() time.Time { return now }
		}, ssd(fast, 64*mib), hdd(slow, 10*mib))
		big := add(t, s, content(4, 4*mib))
		small := add(t, s, content(5, 2*mib))
		synctest.Wait()
		// Leave only 3 MiB below the 90% (9 MiB) mark.
		s.mu.Lock()
		s.tiers[1].used = 6 * mib
		s.mu.Unlock()
		now = now.Add(s.o.DemoteAfter + time.Hour)

		s.mu.Lock()
		bigName := s.blobs[big].ssd.name()
		s.mu.Unlock()
		bigPath := filepath.Join(fast, filepath.FromSlash(bigName))
		check(t, os.Remove(bigPath))
		check(t, os.Mkdir(bigPath, 0o700))

		s.demoteOld(t.Context(), s.tiers[0])

		s.mu.Lock()
		bigStillOnSSD := s.blobs[big] != nil && s.blobs[big].ssd != nil
		smallOnHDD := s.blobs[small] != nil && s.blobs[small].hdd != nil && s.blobs[small].ssd == nil
		s.mu.Unlock()
		if !bigStillOnSSD {
			t.Fatal("oversized blob was opened/dropped even though it could not fit on any HDD")
		}
		if !smallOnHDD {
			t.Fatal("fitting blob was not demoted to HDD")
		}
	})
}

func TestRecheckOpenError(t *testing.T) {
	t.Parallel()

	newUnsynced := func(t *testing.T) (*Store, *place, string, string) {
		t.Helper()
		dir := t.TempDir()
		data := []byte("blob behind stale permission error")
		d := digestOf(data)
		newName := name(d, false)
		newPath := filepath.Join(dir, filepath.FromSlash(newName))
		check(t, os.MkdirAll(filepath.Dir(newPath), 0o700))
		check(t, os.WriteFile(newPath, data, 0o600))

		s := newStore(Options{Space: plenty})
		s.ctx = t.Context()
		ssdTier := &tier{path: dir, max: 16 * mib, limit: 16 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
		var err error
		ssdTier.root, err = os.OpenRoot(dir)
		check(t, err)
		t.Cleanup(ssdTier.letGo)
		s.tiers = append(s.tiers, ssdTier)

		s.mu.Lock()
		p := s.put(ssdTier, d, int64(len(data)), s.now(), false)
		p.verified = true
		s.mu.Unlock()
		return s, p, d, newName
	}

	permErr := func(file string) error {
		return &fs.PathError{Op: "openat", Path: file, Err: fs.ErrPermission}
	}

	t.Run("returns not exist after eviction", func(t *testing.T) {
		t.Parallel()
		s, p, _, staleName := newUnsynced(t)
		s.mu.Lock()
		s.take(p)
		s.mu.Unlock()
		check(t, p.t.root.Remove(staleName))

		retry, err := s.recheckOpenError(p, staleName, permErr(staleName))
		if retry || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got retry=%v err=%v, want retry=false fs.ErrNotExist", retry, err)
		}
	})

	t.Run("returns not exist after eviction and replacement", func(t *testing.T) {
		t.Parallel()
		s, p, d, staleName := newUnsynced(t)
		s.mu.Lock()
		s.take(p)
		replacement := s.put(p.t, d, p.size, s.now(), false)
		s.mu.Unlock()

		retry, err := s.recheckOpenError(p, staleName, permErr(staleName))
		if retry || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got retry=%v err=%v, want retry=false fs.ErrNotExist", retry, err)
		}
		s.mu.Lock()
		stillReplaced := s.blobs[d].on(p.t) == replacement
		s.mu.Unlock()
		if !stillReplaced {
			t.Fatal("recheck disturbed replacement place")
		}
	})

	t.Run("retries under current name after rename", func(t *testing.T) {
		t.Parallel()
		s, p, d, staleName := newUnsynced(t)
		finalName := name(d, true)
		check(t, p.t.root.Rename(staleName, finalName))
		s.mu.Lock()
		p.synced = true
		s.mu.Unlock()

		retry, err := s.recheckOpenError(p, staleName, permErr(staleName))
		if !retry || err != nil {
			t.Fatalf("got retry=%v err=%v, want retry=true nil", retry, err)
		}
	})

	t.Run("returns not exist and drops place when renamed copy is missing", func(t *testing.T) {
		t.Parallel()
		s, p, d, staleName := newUnsynced(t)
		check(t, p.t.root.Remove(staleName))
		s.mu.Lock()
		p.synced = true
		s.mu.Unlock()

		retry, err := s.recheckOpenError(p, staleName, permErr(staleName))
		if retry || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got retry=%v err=%v, want retry=false fs.ErrNotExist", retry, err)
		}
		s.mu.Lock()
		stillThere := s.blobs[d] != nil
		s.mu.Unlock()
		if stillThere {
			t.Fatal("missing blob stayed in index")
		}
	})

	t.Run("quarantines non-regular file at renamed path", func(t *testing.T) {
		t.Parallel()
		s, p, d, staleName := newUnsynced(t)
		finalName := name(d, true)
		check(t, p.t.root.Remove(staleName))
		check(t, p.t.root.Mkdir(finalName, 0o700))
		s.mu.Lock()
		p.synced = true
		s.mu.Unlock()

		retry, err := s.recheckOpenError(p, staleName, permErr(staleName))
		if retry || !errors.Is(err, errNotRegular) {
			t.Fatalf("got retry=%v err=%v, want retry=false errNotRegular", retry, err)
		}
		s.mu.Lock()
		stillThere := s.blobs[d] != nil
		s.mu.Unlock()
		if stillThere {
			t.Fatal("non-regular blob stayed in index")
		}
	})

	t.Run("preserves genuine permission error when live under same name", func(t *testing.T) {
		t.Parallel()
		s, p, d, staleName := newUnsynced(t)

		retry, err := s.recheckOpenError(p, staleName, permErr(staleName))
		if retry || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("got retry=%v err=%v, want retry=false fs.ErrPermission", retry, err)
		}
		s.mu.Lock()
		stillThere := s.blobs[d].on(p.t) == p
		s.mu.Unlock()
		if !stillThere {
			t.Fatal("place was dropped on genuine permission error")
		}
	})
}
