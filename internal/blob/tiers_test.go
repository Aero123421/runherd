package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

const mib = 1 << 20

func TestEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 5*mib))
		var d []string
		for i := range 5 {
			d = append(d, add(t, s, content(uint64(i), mib)))
			time.Sleep(time.Second)
		}
		_, err := read(s, d[0]) // now 1 is the oldest
		check(t, err)
		_, release, err := s.Pin(t.Context(), d[1]) // but it has to stay
		check(t, err)
		time.Sleep(time.Second)

		if _, err := s.Create(5 * mib); !errors.Is(err, ErrFull) || !strings.HasSuffix(err.Error(), ": 5MiB are needed, but no disk of the cache can take more than 4MiB") {
			t.Errorf("more than there can be: %v", err)
		}
		if got := where(s); len(got) != 5 {
			t.Errorf("%d blobs are left, although dropping them did not help", len(got))
		}
		d = append(d, add(t, s, content(5, 2*mib)))
		if diff := cmp.Diff([]string{d[0], d[1], d[4], d[5]}, slices.Collect(maps.Keys(where(s))), cmpopts.SortSlices(strings.Compare)); diff != "" {
			t.Error(diff)
		}
		// Until now, 1 was in use.
		release()
		release() // counts once
		for i, oldest := range []string{d[4], d[0], d[5], d[1]} {
			size := mib
			if oldest == d[5] {
				size *= 2
			}
			if got := where(s); got[oldest] == "" {
				t.Errorf("%d: gone too early", i)
			}
			time.Sleep(time.Second)
			add(t, s, content(uint64(6+i), size))
			if got := where(s); got[oldest] != "" {
				t.Errorf("%d: still there", i)
			}
		}
	})
}

func TestLimits(t *testing.T) {
	const gib, tib = 1 << 30, 1 << 40
	free := int64(tib)
	s, _ := open(t, func(s *Store) {
		s.o.Space = func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: tib, Free: free}, nil }
	}, ssd(t.TempDir(), 0), hdd(t.TempDir(), 0), hdd(t.TempDir(), 5*gib))
	want := func(limits ...int64) {
		t.Helper()
		for i, tier := range s.Tiers() {
			if got := tier.Capacity; got < limits[i]-100 || got > limits[i] {
				t.Errorf("%s %d has a limit of %d, want %d", tier.Kind, i, got, limits[i])
			}
		}
	}
	want(tib/10*4, tib/10*9, 5*gib)
	free = 50 * gib // the rest belongs to somebody else
	s.tidy(t.Context())
	want(10*gib, 10*gib, 5*gib)
	free = gib
	s.tidy(t.Context())
	want(0, 0, 0)
	if _, err := s.Create(1); !errors.Is(err, ErrFull) {
		t.Errorf("Create on full disks: %v", err)
	}
}

func TestDisksAtStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bad, fast, other, slow := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		b := content(1, 5000)
		for _, dir := range []string{fast, other, slow} {
			file := filepath.Join(dir, name(digestOf(b), true))
			check(t, os.MkdirAll(filepath.Dir(file), 0o700))
			check(t, os.WriteFile(file, b, 0o600))
		}
		var log bytes.Buffer
		tune := func(s *Store) {
			logTo(&log)(s)
			s.o.Space = func(dir string) (hostinfo.Disk, error) {
				if dir == bad {
					return hostinfo.Disk{}, &os.PathError{Op: "statfs", Path: dir, Err: diskBroken[0]}
				}
				return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil
			}
		}
		away := filepath.Join(t.TempDir(), "not", "mounted")
		s, stop := open(t, tune, ssd(bad, 0), ssd(fast, 0), config.Tier{Path: other, Kind: "auto"}, hdd(away, 0), hdd(slow, 0))
		if n := strings.Count(log.String(), "going on without it"); n != 2 || strings.Count(log.String(), "level=ERROR") != 2 || !strings.Contains(log.String(), "mount its disk") {
			t.Errorf("logged: %s", &log)
		}
		if _, err := os.Stat(filepath.Dir(away)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the directory of a disk that is not mounted: %v", err)
		}
		// Duplicate copies on the same kind of disk are verified before dropping one.
		synctest.Wait()
		if got := s.Tiers(); len(got) != 3 || got[0].Blobs+got[1].Blobs+got[2].Blobs != 2 || got[0].Blobs+got[1].Blobs < 1 || got[2].Blobs > 1 {
			t.Errorf("%+v", got)
		} else if got[1].Kind == "ssd" && (got[0].Blobs+got[1].Blobs != 1 || got[2].Blobs != 1) {
			t.Errorf("expected 1 ssd copy and 1 hdd copy: %+v", got)
		} else if got[1].Kind == "hdd" && (got[0].Blobs != 1 || got[1].Blobs+got[2].Blobs != 1) {
			t.Errorf("expected 1 ssd copy and 1 hdd copy: %+v", got)
		}
		consistent(t, s)
		stop()

		s = newStore(Options{Tiers: []config.Tier{ssd(bad, 0)}, Space: plenty})
		tune(s)
		if err := s.start(t.Context()); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("without any disk that works: %v", err)
		}
		notDir := filepath.Join(fast, "file")
		check(t, os.WriteFile(notDir, nil, 0o600))
		o := Options{Tiers: []config.Tier{ssd(fast, 0), ssd(notDir, 0)}, Log: slog.New(slog.DiscardHandler), Space: plenty}
		if _, err := Open(t.Context(), o); err == nil || !strings.Contains(err.Error(), "cannot keep cached data in "+notDir) {
			t.Errorf("a tier that is a file: %v", err)
		}
		// The one that was fine is free again.
		_, stop = open(t, nil, ssd(fast, 0))
		stop()
	})
}

// disk pretends that each tier has a file system of its own, of which others use
// some.
func disk(s *Store, total int64, others func(dir string) int64) {
	s.o.Space = func(dir string) (hostinfo.Disk, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		free := total - others(dir)
		for _, t := range s.tiers {
			if t.path == dir {
				free -= t.used + t.held - t.unseen
			}
		}
		return hostinfo.Disk{Total: total, Free: free}, nil
	}
}

func TestReservations(t *testing.T) {
	s, _ := open(t, func(s *Store) {
		disk(s, 1000*mib, func(string) int64 { return 890 * mib })
	}, ssd(t.TempDir(), 100*mib))
	// 10% of the file system stay free, so there is room for 10 MiB.
	if got := s.Tiers()[0].Capacity; got != 10*mib {
		t.Errorf("the capacity is %d", got)
	}
	var mu sync.Mutex
	var writers []*Writer
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			w, err := s.Create(3 * mib)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				writers = append(writers, w)
			} else if !errors.Is(err, ErrFull) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(writers) != 3 {
		t.Errorf("%d blobs of 3 MiB had room in 10 MiB", len(writers))
	}
	for _, w := range writers {
		w.Abort()
	}

	// Blobs of unknown size get room while they grow.
	w, err := s.Create(0)
	check(t, err)
	defer w.Abort()
	b := content(1, mib)
	for range 10 {
		_, err := w.Write(b)
		check(t, err)
	}
	if _, err := w.Write(b); !errors.Is(err, ErrFull) {
		t.Errorf("the eleventh of ten MiB: %v", err)
	}
	if _, err := w.Commit(10 * mib); !errors.Is(err, ErrFull) {
		t.Errorf("committing a blob that ran out of room: %v", err)
	}
	if tier := s.tiers[0]; tier.held != 0 || tier.unseen != 0 {
		t.Errorf("held %d, unseen %d", tier.held, tier.unseen)
	}
}

// TestGrowingOnAFullDisk writes a large blob where many old ones have to leave.
func TestGrowingOnAFullDisk(t *testing.T) {
	measured := 0
	s, _ := open(t, func(s *Store) {
		s.o.Space = func(dir string) (hostinfo.Disk, error) { measured++; return plenty(dir) }
	}, ssd(t.TempDir(), 100*mib))
	for i := range 90 {
		add(t, s, content(uint64(i), mib))
	}
	w, err := s.Create(0)
	check(t, err)
	defer w.Abort()
	measured = 0
	b := content(1, 64<<10)
	for range 50 * mib / len(b) {
		_, err := w.Write(b)
		check(t, err)
	}
	// Whoever has written this much may take as much again, but not more.
	if left := len(where(s)); left < 30 || left > 50 {
		t.Errorf("%d of 90 old blobs are left", left)
	}
	if measured > 20 {
		t.Errorf("made room %d times", measured)
	}
}

func TestDemotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		s, _ := open(t, nil, ssd(fast, 100*mib), hdd(slow, 10*mib))
		small := add(t, s, content(1, mib-1))
		medium := add(t, s, content(2, 3*mib))
		large := add(t, s, content(3, 5*mib))
		larger := add(t, s, content(4, 6*mib))
		time.Sleep(2 * 24 * time.Hour)
		_, err := read(s, larger)
		check(t, err)
		s.tidy(t.Context())
		if slices.Contains(slices.Collect(maps.Values(where(s))), "hdd") {
			t.Error("moved a blob after two days")
		}

		// The largest goes first, and then there is only room for a small one, which
		// had better stay.
		time.Sleep(24 * time.Hour)
		s.tidy(t.Context())
		want := map[string]string{small: "ssd", medium: "hdd", large: "hdd", larger: "ssd"}
		if d := cmp.Diff(want, where(s)); d != "" {
			t.Error(d)
		}
		if d := cmp.Diff([]string{name(large, true), name(medium, true)}, files(t, slow), cmpopts.SortSlices(strings.Compare)); d != "" {
			t.Error(d)
		}
		time.Sleep(3 * 24 * time.Hour)
		s.tidy(t.Context())
		if d := cmp.Diff(want, where(s)); d != "" {
			t.Errorf("nothing else has room: %s", d)
		}

		// The file remembers when the blob was used, not when it was moved.
		s.tidy(t.Context())
		info, err := os.Stat(filepath.Join(slow, name(large, true)))
		check(t, err)
		if age := time.Since(info.ModTime()); age != 6*24*time.Hour {
			t.Errorf("the file is from %v ago", age)
		}
	})
}

func TestTrim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 20*mib), hdd(t.TempDir(), 10*mib))
		var d []string
		for i := range uint64(9) {
			d = append(d, add(t, s, content(i, 2*mib)))
			time.Sleep(time.Second)
		}
		s.tidy(t.Context())
		if got := s.Tiers(); got[0].Used != 18*mib || got[1].Used != 0 {
			t.Errorf("moved something at 90%%: %+v", got)
		}
		tiny := add(t, s, content(99, 1000))
		s.tidy(t.Context())
		want := map[string]string{tiny: "ssd"}
		for i := range d {
			want[d[i]] = "ssd"
			if i < 2 {
				want[d[i]] = "hdd"
			}
		}
		if d := cmp.Diff(want, where(s)); d != "" {
			t.Error(d)
		}

		// The HDD drops its oldest blobs, and has 80% afterwards.
		for i := range uint64(6) {
			d = append(d, add(t, s, content(100+i, 2*mib)))
			time.Sleep(time.Second)
			s.tidy(t.Context())
		}
		s.tidy(t.Context())
		got := s.Tiers()
		if got[0].Used > 18*mib || got[1].Used > 9*mib {
			t.Errorf("too full: %+v", got)
		}
		if _, err := s.Open(d[0]); !errors.Is(err, ErrNotFound) {
			t.Errorf("the oldest blob: %v", err)
		}
	})
}

func TestTidyLeavesWhatIsUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		s, _ := open(t, nil, ssd(fast, 100*mib), hdd(slow, 100*mib))
		d, next := add(t, s, content(1, 2*mib)), add(t, s, content(3, mib))
		time.Sleep(4 * 24 * time.Hour)

		// While the first is on its way to the HDD, somebody opens both.
		s.tiers[1].turns <- struct{}{}
		s.tiers[1].turns <- struct{}{}
		var wg sync.WaitGroup
		wg.Go(func() { s.tidy(t.Context()) })
		synctest.Wait()
		time.Sleep(time.Second)
		_, err := read(s, d)
		check(t, err)
		_, err = read(s, next)
		check(t, err)
		<-s.tiers[1].turns
		<-s.tiers[1].turns
		wg.Wait()
		if got := where(s); got[d] != "ssd" || got[next] != "ssd" {
			t.Errorf("left the SSD although they were used: %v", got)
		}
		if got := s.Tiers()[1].Blobs; got != 1 {
			t.Errorf("the HDD has %d blobs", got)
		}

		// The next time there is nothing to copy any more.
		s.Delete(next)
		copied, err := os.Stat(filepath.Join(slow, name(d, true)))
		check(t, err)
		time.Sleep(4 * 24 * time.Hour)
		s.tidy(t.Context())
		moved, err := os.Stat(filepath.Join(slow, name(d, true)))
		check(t, err)
		if !os.SameFile(copied, moved) || where(s)[d] != "hdd" || len(files(t, fast)) > 0 {
			t.Errorf("on the SSD: %v", files(t, fast))
		}

		// Deleted on the way.
		d = add(t, s, content(2, 2*mib))
		time.Sleep(4 * 24 * time.Hour)
		s.tiers[1].turns <- struct{}{}
		s.tiers[1].turns <- struct{}{}
		wg.Go(func() { s.tidy(t.Context()) })
		synctest.Wait()
		s.Delete(d)
		<-s.tiers[1].turns
		<-s.tiers[1].turns
		wg.Wait()
		if _, ok := where(s)[d]; ok || len(files(t, slow)) != 1 {
			t.Errorf("a deleted blob came back: %v", files(t, slow))
		}
	})
}

func TestDemotionThatFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := t.TempDir()
		var log bytes.Buffer
		s, _ := open(t, logTo(&log), ssd(t.TempDir(), 100*mib), hdd(slow, 100*mib))
		for i := range uint64(3) {
			add(t, s, content(i, mib))
		}
		time.Sleep(4 * 24 * time.Hour)
		check(t, os.Remove(filepath.Join(slow, "tmp")))
		s.tidy(t.Context())
		if got := s.Tiers(); got[0].Blobs != 3 || got[1].Blobs != 0 {
			t.Errorf("%+v", got)
		}
		text := strings.ReplaceAll(log.String(), `\\`, `\`) // of Windows' paths
		if n := strings.Count(text, "level=WARN"); n != 1 || !strings.Contains(text, filepath.Join(slow, "tmp")) {
			t.Errorf("logged: %s", &log)
		}
	})
}

func TestDemotionPrefersEmptyDisks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 20*mib), hdd(t.TempDir(), 10*mib), hdd(t.TempDir(), 10*mib))
		for i := range uint64(20) {
			add(t, s, content(i, 2*mib))
			time.Sleep(time.Second)
			s.tidy(t.Context())
		}
		s.tidy(t.Context())
		// 40 MiB would be too much for all of them, but no disk stays half empty.
		for _, tier := range s.Tiers() {
			if tier.Used < tier.Capacity/10*7 || tier.Used > tier.Capacity/10*9 {
				t.Errorf("%+v", tier)
			}
		}
	})
}

// cold returns a store with an SSD and an HDD, and a blob that only the HDD has.
func cold(t *testing.T, tune func(*Store), b []byte) (s *Store, fast, slow, digest string) {
	fast, slow = t.TempDir(), t.TempDir()
	s, _ = open(t, tune, ssd(fast, 100*mib), hdd(slow, 100*mib))
	digest = add(t, s, b)
	time.Sleep(4 * 24 * time.Hour)
	s.tidy(t.Context())
	if where(s)[digest] != "hdd" {
		t.Fatal("the blob did not go to the HDD")
	}
	return s, fast, slow, digest
}

func TestPromotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(1, 9*mib+5)
		s, fast, slow, d := cold(t, nil, want)
		before, _, _, _ := s.Changes(0)

		// Both turns are taken, so the copy cannot begin before the readers are there.
		s.tiers[1].turns <- struct{}{}
		s.tiers[1].turns <- struct{}{}
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				f, err := s.Open(d)
				if err != nil {
					t.Error(err)
					return
				}
				if k := f.Kind(); k != "hdd" {
					t.Errorf("read from %q", k)
				}
				if i == 0 { // reads only a part, as ranges of a download do
					check(t, f.Close())
					return
				}
				got, err := io.ReadAll(f)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("read %d bytes, %v", len(got), err)
				}
				check(t, f.Close())
			})
		}
		synctest.Wait()
		if len(s.transfers) != 1 {
			t.Errorf("%d copies at the same time", len(s.transfers))
		}
		time.Sleep(time.Hour) // no HDD is that slow, but nobody gives up
		<-s.tiers[1].turns
		<-s.tiers[1].turns
		wg.Wait()
		synctest.Wait()
		if got := [][]string{files(t, fast), files(t, slow)}; !cmp.Equal(got, [][]string{{name(d, true)}, {name(d, true)}}) {
			t.Errorf("files on the SSD and the HDD: %v", got)
		}
		f, err := s.Open(d)
		check(t, err)
		if k := f.Kind(); k != "ssd" {
			t.Errorf("read from %q after the copy", k)
		}
		check(t, f.Close())
		_, moved, _, full := s.Changes(before)
		if diff := cmp.Diff([]api.BlobState{{Digest: d, Size: int64(len(want)), Tier: "ssd"}}, moved); diff != "" || full {
			t.Error(diff)
		}

		// Nobody has to stay until the end.
		time.Sleep(4 * 24 * time.Hour)
		s.tidy(t.Context())
		f, err = s.Open(d)
		check(t, err)
		check(t, f.Close())
		synctest.Wait()
		if where(s)[d] != "ssd" {
			t.Error("the copy stopped halfway")
		}
	})
}

func TestPromotionWithoutRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(1, 9*mib+5)
		s, fast, slow, d := cold(t, nil, want)
		s.tiers[0].max = 5 * mib
		if got, err := read(s, d); err != nil || !bytes.Equal(got, want) {
			t.Errorf("read %d bytes, %v", len(got), err)
		}
		path, release, err := s.Pin(t.Context(), d)
		check(t, err)
		defer release()
		if path != filepath.Join(slow, name(d, true)) || len(files(t, fast)) > 0 {
			t.Errorf("pinned %s", path)
		}
	})
}

// rotten are ways in which a file can go bad.
var rotten = map[string]func(b []byte) []byte{
	"another byte": func(b []byte) []byte { b[mib]++; return b },
	"shorter":      func(b []byte) []byte { return b[:len(b)/2] },
	"longer":       func(b []byte) []byte { return append(b, 0) },
	"empty":        func(b []byte) []byte { return nil },
}

func TestRotOnAnHDD(t *testing.T) {
	for what, rot := range rotten {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := content(1, 3*mib)
				var log bytes.Buffer
				s, _, slow, d := cold(t, logTo(&log), b)
				check(t, os.WriteFile(filepath.Join(slow, name(d, true)), rot(b), 0o600))
				// Both turns are taken, so the copy cannot be over before the reader is there.
				s.tiers[1].turns <- struct{}{}
				s.tiers[1].turns <- struct{}{}
				f, err := s.Open(d)
				check(t, err)
				defer f.Close()
				<-s.tiers[1].turns
				<-s.tiers[1].turns
				if got, err := io.ReadAll(f); !errors.Is(err, ErrDigest) || len(got) > len(b)-heldBack {
					t.Errorf("read %d bytes, %v", len(got), err)
				}
				synctest.Wait()
				if _, err := s.Open(d); !errors.Is(err, ErrNotFound) || len(files(t, slow)) > 0 {
					t.Errorf("the blob is still there: %v, %v", err, files(t, slow))
				}
				if n := strings.Count(log.String(), "its content has changed on the disk"); n != 1 {
					t.Errorf("logged: %s", &log)
				}
			})
		})
	}
}

func TestRotOnAnSSD(t *testing.T) {
	for what, rot := range rotten {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fast, slow := t.TempDir(), t.TempDir()
				var log bytes.Buffer
				s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
				b := content(1, 3*mib)
				bad, good := add(t, s, b), add(t, s, content(2, 2*mib))
				time.Sleep(4 * 24 * time.Hour)
				check(t, os.WriteFile(filepath.Join(fast, name(bad, true)), rot(b), 0o600))
				s.tidy(t.Context())
				if d := cmp.Diff(map[string]string{good: "hdd"}, where(s)); d != "" {
					t.Error(d)
				}
				if left := append(files(t, fast), files(t, slow)...); !slices.Equal(left, []string{name(good, true)}) {
					t.Errorf("files: %v", left)
				}
				if n := strings.Count(log.String(), "its content has changed on the disk"); n != 1 || strings.Contains(log.String(), "could not") {
					t.Errorf("logged: %s", &log)
				}
			})
		})
	}
}

func TestHDDOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, hdd(t.TempDir(), 100*mib))
		want := content(1, 2*window+100)
		d := add(t, s, want)
		synctest.Wait() // The upload's recipe scan also takes an HDD read slot.
		if where(s)[d] != "hdd" {
			t.Error("a blob on an SSD that does not exist")
		}
		files := make([]*File, 5)
		for i := range files {
			f, err := s.Open(d)
			check(t, err)
			files[i] = f
		}
		// Files that are only open are in nobody's way, but no more than two are
		// read at a time.
		s.tiers[0].turns <- struct{}{}
		if n, err := files[0].ReadAt(make([]byte, 100), 2*window+50); n != 50 || err != io.EOF {
			t.Errorf("the end: %d bytes, %v", n, err)
		}
		s.tiers[0].turns <- struct{}{}
		if _, err := files[0].ReadAt(make([]byte, 10), 2*window); err != nil {
			t.Errorf("what is in memory already: %v", err)
		}
		done := make(chan error)
		go func() {
			_, err := files[1].Read(make([]byte, 1))
			done <- err
		}()
		synctest.Wait()
		check(t, files[1].Close())
		if err := <-done; !errors.Is(err, os.ErrClosed) {
			t.Errorf("Close did not end the wait for a turn: %v", err)
		}
		<-s.tiers[0].turns
		<-s.tiers[0].turns
		for _, f := range files[2:] {
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("read %d bytes, %v", len(got), err)
			}
			check(t, f.Close())
		}
		check(t, files[0].Close())
		if len(s.tiers[0].turns) != 0 {
			t.Error("a turn was not given back")
		}
	})
}

func TestPin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(1, 3*mib)
		s, fast, slow, d := cold(t, nil, want)

		// The way to the SSD can be waited for, or not.
		s.tiers[1].turns <- struct{}{}
		s.tiers[1].turns <- struct{}{}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, _, err := s.Pin(ctx, d); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Pin that is not patient: %v", err)
		}
		<-s.tiers[1].turns
		<-s.tiers[1].turns
		path, release, err := s.Pin(t.Context(), d)
		check(t, err)
		again, releaseAgain, err := s.Pin(t.Context(), d)
		check(t, err)
		if path != again || !strings.HasPrefix(path, fast) {
			t.Errorf("pinned %s and %s", path, again)
		}
		same := func(when string) {
			t.Helper()
			synctest.Wait()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: %d bytes, %v", when, len(got), err)
			}
		}
		same("while it is pinned")
		time.Sleep(10 * 24 * time.Hour)
		s.tidy(t.Context())
		same("although nobody uses it")
		s.tiers[0].max = mib
		s.tidy(t.Context())
		same("although the SSD is full")
		s.tiers[0].max = 100 * mib
		s.Delete(d)
		same("although it was deleted")
		release()
		release()
		same("pinned once more")
		releaseAgain()
		if len(files(t, fast))+len(files(t, slow)) > 0 || len(where(s)) > 0 {
			t.Error("the blob was not deleted when it was released")
		}

		if _, _, err := s.Pin(t.Context(), d); !errors.Is(err, ErrNotFound) {
			t.Errorf("a blob that is not there: %v", err)
		}
		if _, _, err := s.Pin(t.Context(), "nonsense"); !errors.Is(err, ErrNotFound) {
			t.Errorf("nonsense: %v", err)
		}
	})
}

func TestPinNewBlob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s, _ := open(t, nil, ssd(dir, 100*mib))
		b := content(1, 3*mib)
		s.tiers[0].settling = true // or so it seems, and nobody does it
		d := add(t, s, b)
		// Nobody waits for the disk. The name stays what it is instead.
		path, release, err := s.Pin(t.Context(), d)
		check(t, err)
		s.settleAll(s.tiers[0])
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, b) {
			t.Errorf("pinned: %d bytes, %v", len(got), err)
		}
		// It has reached the disk, and the next one is given the final name.
		synctest.Wait() // Let the manifest writer finish its temporary file.
		if got := files(t, dir); !slices.Equal(got, []string{name(d, true), name(d, false)}) {
			t.Errorf("pinned: %v", got)
		}
		final, releaseFinal, err := s.Pin(t.Context(), d)
		check(t, err)
		if final != filepath.Join(dir, filepath.FromSlash(name(d, true))) {
			t.Errorf("pinned again: %s", final)
		}
		releaseFinal()
		release()
		synctest.Wait()
		if got := files(t, dir); !slices.Equal(got, []string{name(d, true)}) {
			t.Errorf("released: %v", got)
		}

		// A new upload of the same content outlives an older wish to delete it.
		_, release, err = s.Pin(t.Context(), d)
		check(t, err)
		s.Delete(d)
		add(t, s, b)
		release()
		if _, ok := where(s)[d]; !ok {
			t.Error("a blob that was just saved is gone")
		}

		// One that is still on its way can be pinned as well.
		b = content(2, mib)
		r, w := io.Pipe()
		f, err := s.Fetch(t.Context(), digestOf(b), mib, func(context.Context) (io.ReadCloser, error) { return r, nil })
		check(t, err)
		go func() {
			_, _ = w.Write(b)
			w.Close()
		}()
		path, release, err = s.Pin(t.Context(), digestOf(b))
		check(t, err)
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, b) {
			t.Errorf("fetched and pinned: %d bytes, %v", len(got), err)
		}
		release()
		check(t, f.Close())
	})
}

func TestDeleteWhileReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(1, 9*mib)
		s, _, _, d := cold(t, nil, want)
		half := make([]byte, 4*mib)
		check2 := func(f *File) {
			t.Helper()
			rest, err := io.ReadAll(f)
			if got := append(half[:len(half):len(half)], rest...); err != nil || !bytes.Equal(got, want) {
				t.Errorf("read %d bytes, %v", len(got), err)
			}
			check(t, f.Close())
		}
		f, err := s.Open(d) // follows a copy
		check(t, err)
		_, err = io.ReadFull(f, half)
		check(t, err)
		s.Delete(d)
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Errorf("deleted, but %v", err)
		}
		check2(f)
		synctest.Wait()
		if len(where(s)) > 0 || s.tiers[0].held+s.tiers[0].used+s.tiers[1].used > 0 {
			t.Errorf("came back: %v", where(s))
		}

		add(t, s, want)
		f, err = s.Open(d) // reads from the SSD
		check(t, err)
		_, err = io.ReadFull(f, half)
		check(t, err)
		s.Delete(d)
		check2(f)
	})
}

func TestChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 100*mib))
		start, blobs, removed, full := s.Changes(0)
		if start == 0 || len(blobs)+len(removed) > 0 || !full {
			t.Errorf("in the beginning: %d, %v, %v, %v", start, blobs, removed, full)
		}
		a, b := add(t, s, []byte("a")), add(t, s, []byte("b"))
		s.Delete(a)
		add(t, s, []byte("b"))
		now, blobs, removed, full := s.Changes(start)
		if d := cmp.Diff([]api.BlobState{{Digest: b, Size: 1, Tier: "ssd"}}, blobs); d != "" || full || !slices.Equal(removed, []string{a}) {
			t.Errorf("%s, %v, %v", d, removed, full)
		}
		if again, blobs, removed, full := s.Changes(now); again != now || len(blobs)+len(removed) > 0 || full {
			t.Errorf("nothing new: %d, %v, %v, %v", again, blobs, removed, full)
		}
		for i := range 3 * keptChanges {
			s.mu.Lock()
			s.changed(strings.Repeat("x", i%2))
			s.mu.Unlock()
		}
		if _, blobs, _, full := s.Changes(now); !full || len(blobs) != 1 {
			t.Errorf("too far behind: %v, %v", blobs, full)
		}
		if _, _, removed, full := s.Changes(now + 3*keptChanges - 100); full || len(removed) != 2 {
			t.Errorf("not too far behind: %v, %v", removed, full)
		}
		if _, _, _, full := s.Changes(1 << 40); !full {
			t.Error("a number that this store never gave out")
		}
	})
}

func TestRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		now := time.Now().Add(100 * 365 * 24 * time.Hour) // later than the files the test writes
		clock := func(s *Store) { s.now = func() time.Time { return now } }
		s, stop := open(t, clock, ssd(dir, 100*mib))
		var d []string
		for i := range uint64(4) {
			d = append(d, add(t, s, content(i, mib)))
			now = now.Add(time.Minute)
		}
		saved := func(d string) time.Time {
			t.Helper()
			info, err := os.Stat(filepath.Join(dir, name(d, true)))
			check(t, err)
			return info.ModTime()
		}
		synctest.Wait()
		s.tidy(t.Context())
		before := saved(d[0])
		now = now.Add(30 * time.Minute)
		_, err := read(s, d[0])
		check(t, err)
		s.tidy(t.Context())
		if !saved(d[0]).Equal(before) {
			t.Error("the last use was written twice within an hour")
		}
		now = now.Add(time.Hour)
		for _, d := range []string{d[2], d[0]} {
			now = now.Add(time.Minute)
			_, err := read(s, d)
			check(t, err)
		}
		s.tidy(t.Context())
		if !saved(d[0]).Equal(now) {
			t.Errorf("the file says it was used %v, not %v", saved(d[0]), now)
		}

		// Another process has to wait, and gives up after some time.
		if _, err := Open(t.Context(), Options{Tiers: s.o.Tiers}); err == nil || !strings.Contains(err.Error(), "another agent may be using it") {
			t.Errorf("a second store: %v", err)
		}
		unfinished, err := s.Create(100)
		check(t, err)
		stop()
		if got := files(t, dir); len(got) != 4 {
			t.Errorf("left behind: %v", got)
		}
		if _, err := unfinished.Write([]byte("x")); err == nil {
			t.Error("writing after the end")
		}
		if _, err := s.Create(100); err == nil {
			t.Error("creating after the end")
		}
		if _, err := s.Fetch(t.Context(), digestOf(nil), 0, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("fetching after the end: %v", err)
		}

		// The files say how old everything is: 1, 3, 2, 0.
		check(t, os.Chtimes(filepath.Join(dir, name(d[3], true)), now, now.Add(-time.Minute*50)))
		check(t, os.Chtimes(filepath.Join(dir, name(d[1], true)), now, now.Add(-time.Minute*55)))
		// A clock that was wrong once does not matter for long.
		check(t, os.Chtimes(filepath.Join(dir, name(d[0], true)), now, now.Add(365*24*time.Hour)))
		s, _ = open(t, clock, ssd(dir, 4*mib))
		s.saveUses()
		if !saved(d[0]).Equal(now) {
			t.Errorf("a file from the future is now from %v, not %v", saved(d[0]), now)
		}
		now = now.Add(time.Minute)
		for i, oldest := range []string{d[1], d[3], d[2], d[0]} {
			if got := where(s); len(got) != 4 || got[oldest] == "" {
				t.Errorf("%d: %v", i, got)
			}
			add(t, s, content(uint64(10+i), mib))
			if _, err := s.Open(oldest); !errors.Is(err, ErrNotFound) {
				t.Errorf("%d: the oldest one is still there: %v", i, err)
			}
			now = now.Add(time.Minute)
		}
	})
}

func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 10*mib), hdd(t.TempDir(), 100*mib))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- s.Run(ctx) }()
		for i := range uint64(9) {
			add(t, s, content(i, mib))
			time.Sleep(time.Second)
		}
		// Nobody has to wait for a minute when the SSD gets full.
		d := add(t, s, content(9, mib))
		synctest.Wait()
		if got := s.Tiers(); got[0].Blobs != 8 || got[1].Blobs != 2 {
			t.Errorf("%+v", got)
		}
		time.Sleep(3 * 24 * time.Hour)
		if where(s)[d] != "ssd" {
			t.Error("moved too early")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := s.Tiers(); got[0].Blobs != 0 || got[1].Blobs != 10 {
			t.Errorf("%+v", got)
		}
		cancel()
		check(t, <-done)
	})
}

// TestMakingRoom has VMs on the same disk as the blobs, and later also other files.
func TestMakingRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		var others atomic.Int64
		s, _ := open(t, func(s *Store) {
			disk(s, 1000*mib, func(dir string) int64 {
				if dir == slow {
					return 3
				}
				return others.Load()
			})
			s.diskID = func(dir string) (string, bool) {
				if dir == fast || dir == slow {
					return dir, true
				}
				return "", false
			}
		}, ssd(fast, 100*mib), hdd(slow, 100*mib))
		go func() { _ = s.Run(t.Context()) }()
		var d []string
		for i := range uint64(20) {
			d = append(d, add(t, s, content(i, mib)))
			time.Sleep(time.Second)
		}
		_, release, err := s.Pin(t.Context(), d[0])
		check(t, err)
		// What nobody uses counts as free, but only on the disk in question.
		if got := s.Idle(fast); got != 19*mib {
			t.Errorf("%d MiB can go from the SSD", got/mib)
		}
		if got, err := s.Space(fast); err != nil || got.Free != 999*mib {
			t.Errorf("%d MiB count as free, %v", got.Free/mib, err)
		}
		if got := s.Idle(slow); got != 0 {
			t.Errorf("%d MiB can go from the HDD", got/mib)
		}
		if got := s.Idle(filepath.Join(fast, "of", "a", "VM")); got != 0 { // the test's disks know no other directories
			t.Errorf("%d MiB can go from elsewhere", got/mib)
		}

		// VMs fill the disk. They always find some of it free, and the blobs that go
		// are those that nobody used for the longest time.
		others.Store(890 * mib) // 90 are left, with 100 to be free
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := where(s); got[d[0]] == "" || got[d[1]] != "" || got[d[10]] != "" || got[d[11]] == "" || len(got) != 10 {
			t.Errorf("%d blobs are left: %v", len(got), got)
		}
		others.Store(1000 * mib)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := where(s); len(got) != 1 || got[d[0]] == "" {
			t.Errorf("a full disk has %v", got)
		}
		if got := s.Idle(fast); got != 0 {
			t.Errorf("%d MiB can still go", got/mib)
		}
		release()
		others.Store(0)
		add(t, s, content(100, mib))
	})
}

func TestRunReleasesTheDisks(t *testing.T) {
	dir := t.TempDir()
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Open(ctx, Options{Tiers: []config.Tier{ssd(dir, mib)}, Log: slog.New(slog.DiscardHandler), Space: plenty})
		check(t, err)
		done := make(chan error)
		go func() { done <- s.Run(ctx) }()
		add(t, s, content(1, 1000))
		cancel()
		check(t, <-done)
		unlock, err := lockFile(t.Context(), filepath.Join(dir, "lock"))
		check(t, err)
		unlock()
	}
}

func TestFailingDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		bad, good := t.TempDir(), t.TempDir()
		s, _ := open(t, logTo(&log), ssd(bad, 100*mib), hdd(good, 100*mib))
		lost, kept := add(t, s, content(1, mib)), add(t, s, content(2, mib))
		synctest.Wait()
		check(t, s.demote(t.Context(), s.blobs[kept].ssd, false))
		path, release, err := s.Pin(t.Context(), lost)
		check(t, err)
		w, err := s.Create(100)
		check(t, err)
		before, _, _, _ := s.Changes(0)
		log.Reset()
		for range 3 {
			_ = s.check(s.tiers[0], &os.PathError{Op: "read", Path: path, Err: diskBroken[0]})
		}
		if n := strings.Count(log.String(), "\n"); n != 1 || !strings.Contains(log.String(), bad) {
			t.Errorf("logged %d lines: %s", n, &log)
		}
		_, blobs, removed, _ := s.Changes(before)
		if len(blobs) != 1 || blobs[0].Digest != kept || blobs[0].Tier != "hdd" || !slices.Equal(removed, []string{lost}) {
			t.Errorf("changes: %v, %v", blobs, removed)
		}
		if _, err := w.Commit(0); err == nil {
			t.Error("committed a blob to a disk that failed")
		}
		if got, err := read(s, kept); err != nil || digestOf(got) != kept {
			t.Errorf("the copy on the other disk: %d bytes, %v", len(got), err)
		}
		// The next ones go to the other disk, and the old pin does no harm.
		if d := add(t, s, content(1, mib)); where(s)[d] != "hdd" {
			t.Error("still using the disk that failed")
		}
		release()
		if got := s.Tiers(); got[0] != (api.TierState{Kind: "ssd", Path: bad}) || got[1].Blobs != 2 {
			t.Errorf("%+v", got)
		}
	})
}

// counted counts what net/http reads by itself.
type counted struct {
	*File
	read *int
}

func (c counted) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)
	*c.read += n
	return n, err
}

func TestServe(t *testing.T) {
	want := content(1, 9*mib)
	var log bytes.Buffer
	s, _ := open(t, logTo(&log), ssd(t.TempDir(), 100*mib))
	d := add(t, s, want)
	n := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := s.Open(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, counted{f, &n})
	}))
	defer server.Close()
	get := func(ranges string) ([]byte, error) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/"+d, nil)
		check(t, err)
		if ranges != "" {
			req.Header.Set("Range", ranges)
		}
		resp, err := server.Client().Do(req)
		check(t, err)
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}
	got, err := get("")
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("got %d bytes, %v", len(got), err)
	}
	if n > 1000 && runtime.GOOS != "windows" { // Windows 11 only sends two files at a time, so Go copies them
		t.Errorf("net/http has copied %d bytes that the kernel could send", n)
	}
	got, err = get("bytes=5000000-6999999")
	if err != nil || !bytes.Equal(got, want[5_000_000:7_000_000]) {
		t.Errorf("a range has %d bytes, %v", len(got), err)
	}

	// A blob that is still on its way: the beginning arrives before the end is here,
	// and wrong content is never complete.
	for _, right := range []bool{true, false} {
		s.Delete(d)
		r, w := io.Pipe()
		f, err := s.Fetch(t.Context(), d, int64(len(want)), func(context.Context) (io.ReadCloser, error) { return r, nil })
		check(t, err)
		_, err = w.Write(want[:5*mib])
		check(t, err)
		resp, err := server.Client().Get(server.URL + "/" + d)
		check(t, err)
		got := make([]byte, 5*mib)
		_, err = io.ReadFull(resp.Body, got)
		check(t, err)
		rest := bytes.Clone(want[5*mib:])
		if !right {
			rest[len(rest)-1]++
		}
		_, err = w.Write(rest)
		check(t, err)
		w.Close()
		tail, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if whole := bytes.Equal(append(got, tail...), want); whole != right || (err == nil) != right {
			t.Errorf("right: %v, but got %d bytes, %v", right, len(got)+len(tail), err)
		}
		check(t, f.Close())
	}
}

func TestMismatchedTiersOnLoad(t *testing.T) {
	writeRaw := func(t *testing.T, tierDir, digest string, synced bool, b []byte) string {
		t.Helper()
		p := filepath.Join(tierDir, filepath.FromSlash(name(digest, synced)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, b, 0o600))
		return p
	}
	for _, tc := range []struct {
		name      string
		ssdFirst  bool
		badTier   string
		badData   func([]byte) []byte
		wantFinal string
	}{
		{"truncated SSD, SSD first", true, "ssd", func(b []byte) []byte { return b[:500] }, "hdd"},
		{"truncated SSD, HDD first", false, "ssd", func(b []byte) []byte { return b[:500] }, "hdd"},
		{"longer SSD, SSD first", true, "ssd", func(b []byte) []byte { return append(bytes.Clone(b), 1, 2, 3) }, "hdd"},
		{"empty SSD, SSD first", true, "ssd", func([]byte) []byte { return nil }, "hdd"},
		{"truncated HDD, SSD first", true, "hdd", func(b []byte) []byte { return b[:500] }, "ssd"},
		{"truncated HDD, HDD first", false, "hdd", func(b []byte) []byte { return b[:500] }, "ssd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fast, slow := t.TempDir(), t.TempDir()
				good := content(11, 3*mib)
				d := digestOf(good)
				ssdData, hddData := good, good
				if tc.badTier == "ssd" {
					ssdData = tc.badData(good)
				} else {
					hddData = tc.badData(good)
				}
				writeRaw(t, fast, d, true, ssdData)
				writeRaw(t, slow, d, true, hddData)
				tiers := []config.Tier{ssd(fast, 100*mib), hdd(slow, 100*mib)}
				if !tc.ssdFirst {
					slices.Reverse(tiers)
				}
				var log bytes.Buffer
				s, _ := open(t, logTo(&log), tiers...)
				path, release, err := s.Pin(t.Context(), d)
				check(t, err)
				defer release()
				got, err := os.ReadFile(path)
				check(t, err)
				if !bytes.Equal(got, good) {
					t.Fatalf("Pin returned %d bytes, want %d", len(got), len(good))
				}
				synctest.Wait()
				if tc.badTier == "ssd" {
					if _, err := os.Stat(filepath.Join(fast, name(d, true))); err == nil {
						// Pin may have promoted the healthy copy back to SSD; verify its content.
						promoted, rerr := os.ReadFile(filepath.Join(fast, name(d, true)))
						if rerr != nil || !bytes.Equal(promoted, good) {
							t.Errorf("SSD copy is still bad: %d bytes, %v", len(promoted), rerr)
						}
					}
					if hddGot, err := os.ReadFile(filepath.Join(slow, name(d, true))); err != nil || !bytes.Equal(hddGot, good) {
						t.Errorf("healthy HDD copy was lost or altered: %d bytes, %v", len(hddGot), err)
					}
				} else {
					if ssdGot, err := os.ReadFile(filepath.Join(fast, name(d, true))); err != nil || !bytes.Equal(ssdGot, good) {
						t.Errorf("healthy SSD copy was lost or altered: %d bytes, %v", len(ssdGot), err)
					}
					if len(files(t, slow)) != 0 {
						t.Errorf("corrupt HDD file remained: %v", files(t, slow))
					}
				}
				for _, tier := range s.Tiers() {
					if tier.Used < 0 {
						t.Errorf("negative tier usage: %+v", tier)
					}
				}
				if got := where(s)[d]; got != "ssd" {
					t.Errorf("expected blob on ssd after Pin, got %q (wantInitial=%s)", got, tc.wantFinal)
				}
				release()
				// Dropping the last pin schedules removal of the .new link.
				synctest.Wait()
				consistent(t, s)
			})
		})
	}

	t.Run("mismatched same-kind tiers keep healthy copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2 := t.TempDir(), t.TempDir()
			good := content(12, 3*mib)
			d := digestOf(good)
			writeRaw(t, ssd1, d, true, good[:500])
			writeRaw(t, ssd2, d, true, good)
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(ssd1, 100*mib), ssd(ssd2, 100*mib))
			path, release, err := s.Pin(t.Context(), d)
			check(t, err)
			defer release()
			got, err := os.ReadFile(path)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatalf("got %d bytes, want %d", len(got), len(good))
			}
			synctest.Wait()
			if len(files(t, ssd1)) != 0 || !slices.Equal(files(t, ssd2), []string{name(d, true)}) {
				t.Errorf("ssd1=%v ssd2=%v", files(t, ssd1), files(t, ssd2))
			}
			release()
			synctest.Wait()
			consistent(t, s)
		})
	})

	t.Run("mismatched unsynced SSD and synced HDD", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			good := content(13, 3*mib)
			d := digestOf(good)
			writeRaw(t, fast, d, false, good)
			writeRaw(t, slow, d, true, good[:500])
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
			path, release, err := s.Pin(t.Context(), d)
			check(t, err)
			defer release()
			got, err := os.ReadFile(path)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatalf("got %d bytes, want %d", len(got), len(good))
			}
			synctest.Wait()
			if len(files(t, slow)) != 0 {
				t.Errorf("corrupt HDD copy remained: %v", files(t, slow))
			}
			release()
			synctest.Wait()
			consistent(t, s)
		})
	})

	t.Run("read error during verify never deletes file", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(14, mib)
			d := digestOf(good)
			p := writeRaw(t, dir, d, false, good)
			var log bytes.Buffer
			s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			s.ctx = t.Context()
			one, err := s.openTier(t.Context(), ssd(dir, 100*mib))
			check(t, err)
			defer one.letGo()
			s.tiers = append(s.tiers, one)
			// Replace the file with a directory so Read fails with EISDIR (non-fatal transient read error).
			check(t, os.Remove(p))
			check(t, os.Mkdir(p, 0o700))
			s.verify(one)
			if _, err := os.Stat(p); err != nil {
				t.Errorf("verify deleted entry on read error: %v", err)
			}
			if !strings.Contains(log.String(), "leaving it on disk") {
				t.Errorf("expected warning about leaving file on disk, got: %s", &log)
			}
		})
	})
}

func TestCorruptPromotionAndDemotionVerifySource(t *testing.T) {
	t.Run("promotion with stale small size preserves healthy HDD copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			want := content(21, 3*mib)
			var log bytes.Buffer
			s, _, slow, d := cold(t, logTo(&log), want)
			s.mu.Lock()
			p := s.blobs[d].hdd
			s.tiers[1].used += 500 - p.size
			p.size = 500
			p.b.size = 500
			transfer := s.promote(p)
			s.mu.Unlock()

			// Open may fall back to the repaired HDD if promotion finishes before
			// its reader attaches. Check the failed transfer itself.
			if err := transfer.wait(t.Context(), func() bool { return transfer.done }); !errors.Is(err, ErrDigest) {
				t.Fatalf("promotion with stale size = %v, want ErrDigest", err)
			}
			synctest.Wait()
			if hddGot, err := os.ReadFile(filepath.Join(slow, name(d, true))); err != nil || !bytes.Equal(hddGot, want) {
				t.Fatalf("healthy HDD copy was deleted or altered: %d bytes, %v", len(hddGot), err)
			}
			s.mu.Lock()
			gotSize := s.blobs[d].hdd.size
			gotUsed := s.tiers[1].used
			s.mu.Unlock()
			if gotSize != int64(len(want)) || gotUsed != int64(len(want)) {
				t.Errorf("HDD place size = %d, used = %d, want %d", gotSize, gotUsed, len(want))
			}
			if !strings.Contains(log.String(), "hard disk copy is intact") {
				t.Errorf("expected intact-source warning, got: %s", &log)
			}
			if got, err := read(s, d); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("read after repair: %d bytes, %v", len(got), err)
			}
		})
	})

	t.Run("demotion re-copies when existing HDD copy is truncated", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			want := content(22, 3*mib)
			fast, slow := t.TempDir(), t.TempDir()
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
			d := add(t, s, want)
			synctest.Wait()
			check(t, s.demote(t.Context(), s.blobs[d].ssd, false))
			// Truncate the HDD copy after startup while the SSD copy is healthy.
			check(t, os.WriteFile(filepath.Join(slow, name(d, true)), want[:500], 0o600))
			time.Sleep(4 * 24 * time.Hour)
			s.tidy(t.Context())
			if hddGot, err := os.ReadFile(filepath.Join(slow, name(d, true))); err != nil || !bytes.Equal(hddGot, want) {
				t.Fatalf("HDD copy after demotion: %d bytes, %v", len(hddGot), err)
			}
			if got := where(s)[d]; got != "hdd" {
				t.Errorf("expected blob on hdd, got %q", got)
			}
			consistent(t, s)
		})
	})

	t.Run("demotion keeps healthy SSD copy when existing HDD copy is missing or unreadable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			want := content(23, 3*mib)
			fast, slow := t.TempDir(), t.TempDir()
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
			d := add(t, s, want)
			synctest.Wait()
			check(t, s.demote(t.Context(), s.blobs[d].ssd, false))

			// Replace HDD file with a directory to force a read error on verification.
			hddPath := filepath.Join(slow, name(d, true))
			check(t, os.Remove(hddPath))
			check(t, os.Mkdir(hddPath, 0o700))
			time.Sleep(4 * 24 * time.Hour)
			s.tidy(t.Context())
			if ssdGot, err := os.ReadFile(filepath.Join(fast, name(d, true))); err != nil || !bytes.Equal(ssdGot, want) {
				t.Fatalf("healthy SSD copy was dropped on unreadable HDD peer: %d bytes, %v", len(ssdGot), err)
			}
			if _, err := os.Stat(hddPath); err != nil {
				t.Errorf("HDD entry was deleted on read error: %v", err)
			}

			// If the HDD copy is actually gone, evacuate re-demotes the healthy SSD copy.
			check(t, os.Remove(hddPath))
			s.tidy(t.Context())
			if hddGot, err := os.ReadFile(hddPath); err != nil || !bytes.Equal(hddGot, want) {
				t.Fatalf("HDD copy was not recreated from healthy SSD: %d bytes, %v", len(hddGot), err)
			}
			consistent(t, s)
		})
	})

	t.Run("verifyCorrupt never deletes on healthy copy or read error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			want := content(24, mib)
			fast := t.TempDir()
			s, _ := open(t, nil, ssd(fast, 100*mib))
			d := add(t, s, want)
			synctest.Wait()
			p := s.blobs[d].ssd
			s.mu.Lock()
			s.tiers[0].used += 100 - p.size
			p.size = 100
			p.b.size = 100
			s.mu.Unlock()
			corrupt, err := s.verifyCorrupt(p)
			if corrupt || err != nil {
				t.Fatalf("verifyCorrupt on healthy blob: corrupt=%v err=%v", corrupt, err)
			}
			if p.size != int64(len(want)) || s.tiers[0].used != int64(len(want)) {
				t.Errorf("size=%d used=%d, want %d", p.size, s.tiers[0].used, len(want))
			}

			path := filepath.Join(fast, name(d, true))
			check(t, os.Remove(path))
			check(t, os.Mkdir(path, 0o700))
			corrupt, err = s.verifyCorrupt(p)
			if corrupt || err == nil {
				t.Fatalf("verifyCorrupt on read error: corrupt=%v err=%v", corrupt, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("entry removed on read error: %v", err)
			}
		})
	})
}

func TestSameDiskUsesIdentityNotFreeSpace(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	var tick atomic.Int64
	s, _ := open(t, func(s *Store) {
		s.o.Space = func(string) (hostinfo.Disk, error) {
			// Identical and constantly changing readings must never imply sameDisk.
			return hostinfo.Disk{Total: 1 << 40, Free: (1 << 40) - tick.Add(1)}, nil
		}
		s.diskID = func(dir string) (string, bool) {
			switch dir {
			case dirA:
				return "disk-a", true
			case dirB:
				return "disk-b", true
			}
			return "", false
		}
	}, ssd(dirA, 100*mib))
	add(t, s, content(31, 2*mib))
	pinned := add(t, s, content(32, mib))
	_, release, err := s.Pin(t.Context(), pinned)
	check(t, err)
	defer release()

	if s.sameDisk(dirA, dirB) {
		t.Error("distinct disk IDs with coincident/changing free space reported as same disk")
	}
	if got := s.Idle(dirB); got != 0 {
		t.Errorf("Idle(other disk) = %d, want 0", got)
	}
	if s.sameDisk(dirA, filepath.Join(dirA, "unknown")) {
		t.Error("unknown disk ID reported as same disk")
	}
	if got := s.Idle(filepath.Join(dirA, "unknown")); got != 0 {
		t.Errorf("Idle(unknown disk) = %d, want 0", got)
	}
	if !s.sameDisk(dirA, dirA) {
		t.Error("matching disk IDs reported as different disks")
	}
	if got := s.Idle(dirA); got != 2*mib {
		t.Errorf("Idle(dirA) = %d, want %d", got, 2*mib)
	}

	s.o.Space = func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Free: 999}, errors.New("statfs failed") }
	if d, err := s.Space(dirA); err == nil || d.Free != 999 {
		t.Errorf("Space on error returned (%+v, %v), want (Free=999, error)", d, err)
	}
}

func TestSpaceClampsFreePlusIdleToTotal(t *testing.T) {
	dir := t.TempDir()
	diskReading := hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}
	s, _ := open(t, func(s *Store) {
		s.o.Space = func(string) (hostinfo.Disk, error) { return diskReading, nil }
		s.diskID = func(d string) (string, bool) { return "disk-a", d == dir }
	}, ssd(dir, 100*mib))
	add(t, s, content(41, 2*mib))
	for _, tc := range []struct {
		name string
		disk hostinfo.Disk
		want int64
	}{
		{"normal sum", hostinfo.Disk{Total: 10 * mib, Free: 5 * mib}, 7 * mib},
		{"clamps free plus idle", hostinfo.Disk{Total: 10 * mib, Free: 9 * mib}, 10 * mib},
		{"clamps free above total", hostinfo.Disk{Total: 10 * mib, Free: 12 * mib}, 10 * mib},
		{"unknown total not clamped", hostinfo.Disk{Total: 0, Free: 9 * mib}, 11 * mib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diskReading = tc.disk
			got, err := s.Space(dir)
			check(t, err)
			if got.Free != tc.want {
				t.Errorf("Space(%+v).Free = %d, want %d", tc.disk, got.Free, tc.want)
			}
		})
	}
}

func TestVerifyPeerAndEvacuatePreserveLastSSDCopy(t *testing.T) {
	t.Run("peer removed concurrently after verifyPeer", func(t *testing.T) {
		for _, force := range []bool{false, true} {
			mode := "demote"
			if force {
				mode = "trim"
			}
			t.Run(mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fast, slow := t.TempDir(), t.TempDir()
					want := content(51, 3*mib)
					s, _ := open(t, nil, ssd(fast, 100*mib), hdd(slow, 100*mib))
					d := add(t, s, want)
					synctest.Wait()
					s.mu.Lock()
					ssdPlace := s.blobs[d].ssd
					settled := ssdPlace != nil && ssdPlace.synced
					s.mu.Unlock()
					if !settled {
						t.Fatal("SSD copy did not settle before evacuate")
					}
					check(t, s.demote(t.Context(), ssdPlace, false))

					s.mu.Lock()
					peer := s.blobs[d].hdd
					since := s.now()
					s.mu.Unlock()

					// Remove the HDD copy at the exact boundary between its successful
					// verification and the attempt to drop the last SSD copy.
					verified := false
					s.evacuateWith(t.Context(), []*place{ssdPlace}, since, force, func(p, src *place) (bool, error) {
						safe, err := s.verifyPeer(p, src)
						check(t, err)
						if !safe || p != peer {
							t.Fatal("expected a healthy HDD peer")
						}
						verified = true
						s.drop(p, func() bool { return true })
						return true, nil
					})
					if !verified {
						t.Fatal("evacuate skipped the HDD check")
					}

					if got, err := os.ReadFile(filepath.Join(fast, name(d, true))); err != nil || !bytes.Equal(got, want) {
						t.Fatalf("last healthy SSD copy was dropped: %d bytes, %v", len(got), err)
					}
					if where(s)[d] != "ssd" {
						t.Fatalf("blob tier = %q, want ssd", where(s)[d])
					}
					consistent(t, s)
				})
			})
		}
	})

	t.Run("peer removed before verifyPeer completes redemotes without data loss", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			want := content(53, 3*mib)
			s, _ := open(t, nil, ssd(fast, 100*mib), hdd(slow, 100*mib))
			d := add(t, s, want)
			synctest.Wait()
			s.mu.Lock()
			ssdPlace := s.blobs[d].ssd
			s.mu.Unlock()
			check(t, s.demote(t.Context(), ssdPlace, false))
			s.mu.Lock()
			peer := s.blobs[d].hdd
			since := s.now()
			s.mu.Unlock()

			s.evacuateWith(t.Context(), []*place{ssdPlace}, since, false, func(p, src *place) (bool, error) {
				s.drop(p, func() bool { return true })
				safe, err := s.verifyPeer(p, src)
				if safe || err != nil {
					t.Fatalf("verifyPeer = (%v, %v), want (false, nil)", safe, err)
				}
				return safe, err
			})
			if got, err := os.ReadFile(filepath.Join(slow, name(d, true))); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("HDD copy missing after re-demote: %d bytes, %v", len(got), err)
			}
			if where(s)[d] != "hdd" {
				t.Fatalf("blob tier = %q, want hdd", where(s)[d])
			}
			s.mu.Lock()
			alivePeer := s.blobs[d].hdd
			s.mu.Unlock()
			if alivePeer == nil || alivePeer == peer || !alivePeer.synced || !alivePeer.verified {
				t.Fatalf("expected fresh synced verified HDD copy, got %+v", alivePeer)
			}
			consistent(t, s)
		})
	})

	t.Run("verifyPeer returns false when peer is already gone or failed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			want := content(52, 3*mib)
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
			d := add(t, s, want)
			synctest.Wait()
			s.mu.Lock()
			ssdPlace := s.blobs[d].ssd
			s.mu.Unlock()
			check(t, s.demote(t.Context(), ssdPlace, false))
			s.mu.Lock()
			peer := s.blobs[d].hdd
			s.mu.Unlock()

			// Missing file on disk clears peer and returns false.
			check(t, os.Remove(filepath.Join(slow, name(d, true))))
			safe, err := s.verifyPeer(peer, ssdPlace)
			if safe || err != nil {
				t.Fatalf("verifyPeer(missing) = (%v, %v), want (false, nil)", safe, err)
			}
			// Calling again once peer was taken still returns false.
			safe, err = s.verifyPeer(peer, ssdPlace)
			if safe || err != nil {
				t.Fatalf("verifyPeer(taken) = (%v, %v), want (false, nil)", safe, err)
			}

			// Re-demote, then fail the HDD tier: verifyPeer must return false and
			// evacuate (force=false) must preserve the SSD copy.
			check(t, s.demote(t.Context(), ssdPlace, false))
			s.mu.Lock()
			peer = s.blobs[d].hdd
			since := s.now()
			s.mu.Unlock()
			s.fail(s.tiers[1], diskBroken[0])
			safe, err = s.verifyPeer(peer, ssdPlace)
			if safe || err != nil {
				t.Fatalf("verifyPeer(failed) = (%v, %v), want (false, nil)", safe, err)
			}
			s.evacuate(t.Context(), []*place{ssdPlace}, since, false)
			if got, err := os.ReadFile(filepath.Join(fast, name(d, true))); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("last healthy SSD copy was dropped: %d bytes, %v", len(got), err)
			}
			if where(s)[d] != "ssd" {
				t.Fatalf("blob tier = %q, want ssd", where(s)[d])
			}
		})
	})
}

func TestLoadMultipleNewFilesWithDifferentSizesSetsConflicted(t *testing.T) {
	writeRaw := func(t *testing.T, tierDir, digest string, synced bool, b []byte) {
		t.Helper()
		p := filepath.Join(tierDir, filepath.FromSlash(name(digest, synced)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, b, 0o600))
	}

	t.Run("two mismatched .new files quarantine a third synced file matching the first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2, slow := t.TempDir(), t.TempDir(), t.TempDir()
			good := content(61, 3*mib)
			d := digestOf(good)
			writeRaw(t, ssd1, d, false, good[:500])
			writeRaw(t, ssd2, d, false, good)
			writeRaw(t, slow, d, true, good[:500])

			early := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
			early.ctx = t.Context()
			for _, cfg := range []config.Tier{ssd(ssd1, 100*mib), ssd(ssd2, 100*mib), hdd(slow, 100*mib)} {
				tier, err := early.openTier(t.Context(), cfg)
				check(t, err)
				defer tier.letGo()
				early.tiers = append(early.tiers, tier)
			}
			if !early.conflicted[d] {
				t.Fatalf("conflicted[%s] = false, want true", d)
			}
			if early.blobs[d] != nil {
				t.Fatalf("corrupt synced copy was loaded before verification: %+v", early.blobs[d])
			}
			totalOld := len(early.tiers[0].old) + len(early.tiers[1].old) + len(early.tiers[2].old)
			if totalOld != 3 {
				t.Fatalf("quarantined entries = %d, want 3", totalOld)
			}
			early.letGo()

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(ssd1, 100*mib), ssd(ssd2, 100*mib), hdd(slow, 100*mib))
			path, release, err := s.Pin(t.Context(), d)
			check(t, err)
			defer release()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, good) {
				t.Fatalf("Pin returned %d bytes, %v", len(got), err)
			}
			synctest.Wait()
			if len(files(t, ssd1)) != 0 || len(files(t, slow)) != 0 {
				t.Errorf("corrupt files remained: ssd1=%v slow=%v", files(t, ssd1), files(t, slow))
			}
			consistent(t, s)
		})
	})

	t.Run("mismatched .new file quarantines earlier synced copy matching first .new", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2, slow := t.TempDir(), t.TempDir(), t.TempDir()
			good := content(62, 3*mib)
			d := digestOf(good)
			writeRaw(t, ssd1, d, true, good[:500])
			writeRaw(t, ssd2, d, false, good[:500])
			writeRaw(t, slow, d, false, good)

			early := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
			early.ctx = t.Context()
			for _, cfg := range []config.Tier{ssd(ssd1, 100*mib), ssd(ssd2, 100*mib), hdd(slow, 100*mib)} {
				tier, err := early.openTier(t.Context(), cfg)
				check(t, err)
				defer tier.letGo()
				early.tiers = append(early.tiers, tier)
			}
			if !early.conflicted[d] || early.blobs[d] != nil {
				t.Fatalf("conflicted=%v blobs=%v, want conflicted=true and nil blob", early.conflicted[d], early.blobs[d])
			}
			early.letGo()

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(ssd1, 100*mib), ssd(ssd2, 100*mib), hdd(slow, 100*mib))
			path, release, err := s.Pin(t.Context(), d)
			check(t, err)
			defer release()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, good) {
				t.Fatalf("Pin returned %d bytes, %v", len(got), err)
			}
			synctest.Wait()
			// Pin may have promoted the healthy copy onto ssd1; if present, it must match good.
			if len(files(t, ssd1)) > 0 {
				if got, err := os.ReadFile(filepath.Join(ssd1, name(d, true))); err != nil || !bytes.Equal(got, good) {
					t.Errorf("ssd1 copy is still corrupt: %d bytes, %v (files=%v)", len(got), err, files(t, ssd1))
				}
			}
			if len(files(t, ssd2)) != 0 {
				t.Errorf("corrupt files remained on ssd2: %v", files(t, ssd2))
			}
			consistent(t, s)
		})
	})
}

func TestVerifyDoesNotStrandHealthyCopyOnSizeDisagreement(t *testing.T) {
	writeRaw := func(t *testing.T, tierDir, digest string, synced bool, b []byte) string {
		t.Helper()
		p := filepath.Join(tierDir, filepath.FromSlash(name(digest, synced)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, b, 0o600))
		return p
	}

	t.Run("removes corrupt alternate and puts verified copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			good := content(71, 3*mib)
			d := digestOf(good)
			writeRaw(t, fast, d, true, good[:500])
			writeRaw(t, slow, d, true, good)

			var log bytes.Buffer
			s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			s.ctx = t.Context()
			ssdTier, err := s.openTier(t.Context(), ssd(fast, 100*mib))
			check(t, err)
			defer ssdTier.letGo()
			s.tiers = append(s.tiers, ssdTier)

			// Manually open slow tier with good copy queued in slowTier.old while
			// corrupt ssdTier copy is already in s.blobs with size 500.
			slowTier := &tier{path: slow, hdd: true, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			slowTier.root, err = os.OpenRoot(slow)
			check(t, err)
			defer slowTier.letGo()
			slowTier.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: true}}
			slowTier.held = int64(len(good))
			s.tiers = append(s.tiers, slowTier)

			s.verify(slowTier)
			synctest.Wait()

			if len(files(t, fast)) != 0 {
				t.Errorf("corrupt SSD copy remained: %v", files(t, fast))
			}
			if slowTier.held != 0 {
				t.Errorf("slowTier.held = %d, want 0", slowTier.held)
			}
			got, err := read(s, d)
			if err != nil || !bytes.Equal(got, good) {
				t.Fatalf("verified copy stranded: %d bytes, %v", len(got), err)
			}
			// Reading from the HDD promotes the blob back to the SSD. Wait for
			// the final rename before comparing disk names with the index.
			synctest.Wait()
			consistent(t, s)
		})
	})

	t.Run("transient read error on alternate still exposes verified copy on other tier kind", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			good := content(72, 3*mib)
			d := digestOf(good)
			badPath := writeRaw(t, slow, d, true, good[:500])
			writeRaw(t, fast, d, true, good)

			var log bytes.Buffer
			s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			s.ctx = t.Context()
			hddTier, err := s.openTier(t.Context(), hdd(slow, 100*mib))
			check(t, err)
			defer hddTier.letGo()
			s.tiers = append(s.tiers, hddTier)

			// Replace HDD file with a directory so verifyPlace hits a non-destructive read error.
			check(t, os.Remove(badPath))
			check(t, os.Mkdir(badPath, 0o700))

			ssdTier := &tier{path: fast, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			ssdTier.root, err = os.OpenRoot(fast)
			check(t, err)
			defer ssdTier.letGo()
			ssdTier.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: true}}
			ssdTier.held = int64(len(good))
			s.tiers = append(s.tiers, ssdTier)

			s.verify(ssdTier)
			synctest.Wait()

			if _, err := os.Stat(badPath); err != nil {
				t.Errorf("unreadable HDD entry was removed: %v", err)
			}
			if ssdTier.held != 0 {
				t.Errorf("ssdTier.held = %d, want 0", ssdTier.held)
			}
			got, err := read(s, d)
			if err != nil || !bytes.Equal(got, good) {
				t.Fatalf("verified SSD copy was stranded: %d bytes, %v", len(got), err)
			}
			if where(s)[d] != "ssd" {
				t.Errorf("expected blob on ssd, got %q", where(s)[d])
			}
		})
	})

	t.Run("transient read error on same-kind alternate preserves verified copy on disk", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2 := t.TempDir(), t.TempDir()
			good := content(73, 3*mib)
			d := digestOf(good)
			badPath := writeRaw(t, ssd1, d, true, good[:500])
			goodPath := writeRaw(t, ssd2, d, true, good)

			var log bytes.Buffer
			s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			s.ctx = t.Context()
			first, err := s.openTier(t.Context(), ssd(ssd1, 100*mib))
			check(t, err)
			defer first.letGo()
			s.tiers = append(s.tiers, first)

			check(t, os.Remove(badPath))
			check(t, os.Mkdir(badPath, 0o700))

			second := &tier{path: ssd2, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			second.root, err = os.OpenRoot(ssd2)
			check(t, err)
			defer second.letGo()
			second.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: true}}
			second.held = int64(len(good))
			s.tiers = append(s.tiers, second)

			s.verify(second)
			synctest.Wait()

			if _, err := os.Stat(badPath); err != nil {
				t.Errorf("unreadable ssd1 entry was removed: %v", err)
			}
			if got, err := os.ReadFile(goodPath); err != nil || !bytes.Equal(got, good) {
				t.Errorf("verified ssd2 copy was removed or altered: %d bytes, %v", len(got), err)
			}
			if second.held != 0 {
				t.Errorf("second.held = %d, want 0", second.held)
			}
		})
	})
}

func TestSameSizeDuplicateVerification(t *testing.T) {
	writeRaw := func(t *testing.T, tierDir, digest string, synced bool, b []byte) string {
		t.Helper()
		p := filepath.Join(tierDir, filepath.FromSlash(name(digest, synced)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, b, 0o600))
		return p
	}

	t.Run("same-size corrupt SSD1 and healthy SSD2 keep SSD2", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2 := t.TempDir(), t.TempDir()
			good := content(81, 2*mib)
			bad := slices.Clone(good)
			bad[len(bad)/2] ^= 0xff
			d := digestOf(good)
			writeRaw(t, ssd1, d, true, bad)
			writeRaw(t, ssd2, d, true, good)

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(ssd1, 100*mib), ssd(ssd2, 100*mib))
			path, release, err := s.Pin(t.Context(), d)
			check(t, err)
			defer release()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, good) {
				t.Fatalf("Pin returned wrong content: %d bytes, %v", len(got), err)
			}
			synctest.Wait()
			if len(files(t, ssd1)) != 0 {
				t.Errorf("corrupt ssd1 copy remained: %v", files(t, ssd1))
			}
			if got, err := os.ReadFile(filepath.Join(ssd2, name(d, true))); err != nil || !bytes.Equal(got, good) {
				t.Errorf("healthy ssd2 copy missing or altered: %d bytes, %v", len(got), err)
			}
			consistent(t, s)
		})
	})

	t.Run("same-size corrupt synced and healthy distinct .new on same tier", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1 := t.TempDir()
			good := content(82, 2*mib)
			bad := slices.Clone(good)
			bad[10] ^= 0xff
			d := digestOf(good)
			writeRaw(t, ssd1, d, true, bad)
			writeRaw(t, ssd1, d, false, good)

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(ssd1, 100*mib))
			path, release, err := s.Pin(t.Context(), d)
			check(t, err)
			defer release()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, good) {
				t.Fatalf("Pin returned wrong content: %d bytes, %v", len(got), err)
			}
			release()
			synctest.Wait()
			if got, err := os.ReadFile(filepath.Join(ssd1, name(d, true))); err != nil || !bytes.Equal(got, good) {
				t.Errorf("healthy settled copy missing: %d bytes, %v (files=%v)", len(got), err, files(t, ssd1))
			}
			consistent(t, s)
		})
	})

	t.Run("same-inode hardlinked .new on same tier is safely unlinked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1 := t.TempDir()
			good := content(83, mib)
			d := digestOf(good)
			finalPath := writeRaw(t, ssd1, d, true, good)
			check(t, os.Link(finalPath, filepath.Join(ssd1, name(d, false))))

			s, _ := open(t, nil, ssd(ssd1, 100*mib))
			synctest.Wait()
			if got := files(t, ssd1); !slices.Equal(got, []string{name(d, true)}) {
				t.Errorf("files = %v, want only final name", got)
			}
			consistent(t, s)
		})
	})

	t.Run("resolveVerified checks unverified same-size copy before dropping verified copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2 := t.TempDir(), t.TempDir()
			good := content(84, 2*mib)
			bad := slices.Clone(good)
			bad[100] ^= 0xff
			d := digestOf(good)
			writeRaw(t, ssd1, d, true, bad)
			writeRaw(t, ssd2, d, true, good)

			s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
			s.ctx = t.Context()
			first, err := s.openTier(t.Context(), ssd(ssd1, 100*mib))
			check(t, err)
			defer first.letGo()
			s.tiers = append(s.tiers, first)

			second := &tier{path: ssd2, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			second.root, err = os.OpenRoot(ssd2)
			check(t, err)
			defer second.letGo()
			second.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: true}}
			second.held = int64(len(good))
			s.tiers = append(s.tiers, second)

			s.verify(second)
			synctest.Wait()

			if len(files(t, ssd1)) != 0 {
				t.Errorf("corrupt ssd1 remained: %v", files(t, ssd1))
			}
			got, err := read(s, d)
			if err != nil || !bytes.Equal(got, good) {
				t.Fatalf("healthy ssd2 was dropped: %d bytes, %v", len(got), err)
			}
			consistent(t, s)
		})
	})

	t.Run("resolveVerified settles verified unsynced copy before dropping synced duplicate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2 := t.TempDir(), t.TempDir()
			good := content(85, 2*mib)
			d := digestOf(good)
			writeRaw(t, ssd1, d, false, good)
			writeRaw(t, ssd2, d, true, good)

			s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
			s.ctx = t.Context()
			first := &tier{path: ssd1, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			var err error
			first.root, err = os.OpenRoot(ssd1)
			check(t, err)
			defer first.letGo()
			s.tiers = append(s.tiers, first)

			// Manually put ssd1 as verified but unsynced.
			s.mu.Lock()
			p1 := s.put(first, d, int64(len(good)), s.now(), false)
			p1.verified = true
			s.mu.Unlock()

			second := &tier{path: ssd2, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
			second.root, err = os.OpenRoot(ssd2)
			check(t, err)
			defer second.letGo()
			second.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: true}}
			second.held = int64(len(good))
			s.tiers = append(s.tiers, second)

			s.verify(second)
			synctest.Wait()

			if got := files(t, ssd1); !slices.Equal(got, []string{name(d, true)}) {
				t.Errorf("ssd1 was not settled before dropping ssd2: %v", got)
			}
			if len(files(t, ssd2)) != 0 {
				t.Errorf("ssd2 duplicate remained after ssd1 settled: %v", files(t, ssd2))
			}
			consistent(t, s)
		})
	})
}

func TestDemoteVerifiesSameSizePeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		want := content(91, 3*mib)
		var log bytes.Buffer
		s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
		d := add(t, s, want)
		synctest.Wait()
		check(t, s.demote(t.Context(), s.blobs[d].ssd, false))

		// Flip a byte in HDD copy while keeping the exact same size.
		bad := slices.Clone(want)
		bad[len(bad)/2] ^= 0xff
		check(t, os.WriteFile(filepath.Join(slow, name(d, true)), bad, 0o600))

		time.Sleep(4 * 24 * time.Hour)
		s.tidy(t.Context())

		hddGot, err := os.ReadFile(filepath.Join(slow, name(d, true)))
		if err != nil || !bytes.Equal(hddGot, want) {
			t.Fatalf("normal demotion trusted corrupt same-size HDD peer: %d bytes, %v", len(hddGot), err)
		}
		if where(s)[d] != "hdd" {
			t.Errorf("tier = %q, want hdd", where(s)[d])
		}
		consistent(t, s)
	})
}

func TestFailedPromotionQuarantinesUnverifiedHDD(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(92, 3*mib)
		var log bytes.Buffer
		s, _, slow, d := cold(t, logTo(&log), want)
		hddPath := filepath.Join(slow, name(d, true))
		target := filepath.Join(slow, "real-target")
		check(t, os.Rename(hddPath, target))
		check(t, os.Symlink("../../real-target", hddPath))

		// Force carry to hit ErrDigest on size mismatch while verifyPlace rejects
		// the symlink non-destructively, simulating an unverifiable HDD copy.
		s.mu.Lock()
		p := s.blobs[d].hdd
		s.tiers[1].used += 500 - p.size
		p.size = 500
		p.b.size = 500
		s.mu.Unlock()

		if path, release, err := s.Pin(t.Context(), d); !errors.Is(err, errNotRegular) || path != "" || release != nil {
			if release != nil {
				release()
			}
			t.Fatalf("Pin returned (%q, %v), want error wrapping errNotRegular", path, err)
		}
		// Subsequent reads and pins must not serve the quarantined copy.
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Errorf("Open after quarantine = %v, want ErrNotFound", err)
		}
		if _, err := s.OpenDirect(d); !errors.Is(err, ErrNotFound) {
			t.Errorf("OpenDirect after quarantine = %v, want ErrNotFound", err)
		}
		if _, _, err := s.Pin(t.Context(), d); !errors.Is(err, ErrNotFound) {
			t.Errorf("Pin after quarantine = %v, want ErrNotFound", err)
		}
		if _, err := os.Lstat(hddPath); err != nil {
			t.Errorf("quarantined entry was deleted: %v", err)
		}
		s.mu.Lock()
		held, used := s.tiers[1].held, s.tiers[1].used
		s.mu.Unlock()
		if held != 500 || used != 0 {
			t.Errorf("hdd held=%d used=%d, want held=500 used=0", held, used)
		}
	})
}

func TestOpenDirectDoesNotPromote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(93, 2*mib)
		s, fast, _, d := cold(t, nil, want)
		f, err := s.OpenDirect(d)
		check(t, err)
		defer f.Close()
		if f.Kind() != "hdd" {
			t.Errorf("Kind = %q, want hdd", f.Kind())
		}
		got, err := io.ReadAll(f)
		check(t, err)
		if !bytes.Equal(got, want) {
			t.Fatalf("OpenDirect returned wrong bytes: %d", len(got))
		}
		synctest.Wait()
		if len(files(t, fast)) != 0 {
			t.Errorf("OpenDirect promoted blob onto SSD: %v", files(t, fast))
		}
		if where(s)[d] != "hdd" {
			t.Errorf("tier = %q, want hdd", where(s)[d])
		}
		consistent(t, s)
	})
}

func TestHoldProtectsVerifyingLeftover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fast := t.TempDir()
		good := content(94, 2*mib)
		bad := content(95, mib)
		dGood, dBad := digestOf(good), digestOf(bad)
		for d, b := range map[string][]byte{dGood: good, dBad: append([]byte{0xff}, bad[1:]...)} {
			p := filepath.Join(fast, name(d, false))
			check(t, os.MkdirAll(filepath.Dir(p), 0o700))
			check(t, os.WriteFile(p, b, 0o600))
		}

		s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		s.ctx = t.Context()
		tier, err := s.openTier(t.Context(), ssd(fast, 4*mib))
		check(t, err)
		defer tier.letGo()
		s.tiers = append(s.tiers, tier)

		releaseGood := s.Hold(dGood)
		if releaseGood == nil {
			t.Fatal("Hold on verifying .new blob returned nil")
		}
		releaseBad := s.Hold(dBad)
		if releaseBad == nil {
			t.Fatal("Hold on verifying corrupt .new blob returned nil")
		}

		s.verify(tier)
		synctest.Wait()

		// Writing another 2 MiB blob must not evict the held verified blob.
		add(t, s, content(96, 2*mib))
		if where(s)[dGood] != "ssd" {
			t.Fatalf("held .new blob was evicted after verification: %+v", where(s))
		}
		if got := s.Idle(fast); got != 2*mib {
			t.Errorf("Idle = %d, want %d (only the unheld blob)", got, 2*mib)
		}
		releaseGood()
		releaseBad()
		s.mu.Lock()
		pending := len(s.pendingPins)
		s.mu.Unlock()
		if pending != 0 {
			t.Errorf("pendingPins leaked: %d", pending)
		}
		if got := s.Idle(fast); got != 4*mib {
			t.Errorf("Idle after release = %d, want %d", got, 4*mib)
		}
	})
}

func TestVerifyPlaceRejectsSymlink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := content(97, mib)
		fast := t.TempDir()
		s, _ := open(t, nil, ssd(fast, 100*mib))
		d := add(t, s, want)
		synctest.Wait()
		p := s.blobs[d].ssd
		blobPath := filepath.Join(fast, name(d, true))
		target := filepath.Join(fast, "target")
		check(t, os.Rename(blobPath, target))
		check(t, os.Symlink(target, blobPath))

		intact, corrupt, err := s.verifyPlace(p)
		if intact || corrupt || err == nil {
			t.Fatalf("verifyPlace(live symlink) = (%v, %v, %v), want error", intact, corrupt, err)
		}
		if _, statErr := os.Lstat(blobPath); statErr != nil {
			t.Errorf("live symlink was deleted: %v", statErr)
		}

		// Dangling symlink must also return promptly without deleting.
		check(t, os.Remove(target))
		intact, corrupt, err = s.verifyPlace(p)
		if intact || corrupt || err == nil {
			t.Fatalf("verifyPlace(dangling symlink) = (%v, %v, %v), want error", intact, corrupt, err)
		}
		if _, statErr := os.Lstat(blobPath); statErr != nil {
			t.Errorf("dangling symlink was deleted: %v", statErr)
		}
	})
}

func TestPinWaitsForLeftoverWithoutRace(t *testing.T) {
	for range 20 {
		fast := t.TempDir()
		good := content(98, mib)
		d := digestOf(good)
		p := filepath.Join(fast, name(d, false))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, good, 0o600))

		s, stop := open(t, nil, ssd(fast, 100*mib))
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Go(func() {
				path, rel, err := s.Pin(t.Context(), d)
				if err != nil {
					errs <- err
					return
				}
				_, statErr := os.Stat(path)
				rel()
				if statErr != nil {
					errs <- statErr
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			stop()
			t.Fatalf("Pin raced with verify: %v", err)
		}
		stop()
	}
}

func TestVerifyPlaceConcurrentSizeUpdates(t *testing.T) {
	fast, slow := t.TempDir(), t.TempDir()
	want := content(99, 2*mib)
	var log bytes.Buffer
	s, _ := open(t, logTo(&log), ssd(fast, 100*mib), hdd(slow, 100*mib))
	d := add(t, s, want)
	s.mu.Lock()
	p := s.blobs[d].ssd
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 10 {
			s.mu.Lock()
			s.tiers[0].used += 500 - p.size
			p.size = 500
			p.b.size = 500
			s.mu.Unlock()
			_, _, _ = s.verifyPlace(p)
		}
	})
	wg.Go(func() {
		for range 10 {
			s.demoteOld(ctx, s.tiers[0])
			s.settle(p)
		}
	})
	wg.Go(func() {
		for range 10 {
			s.evacuate(ctx, []*place{p}, s.now(), false)
		}
	})
	wg.Wait()
}

func TestPinLocalWaitsAndDoesNotPromote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fast, slow := t.TempDir(), t.TempDir()
		goodHDD := content(101, 2*mib)
		badSSD := content(102, mib)
		syncedHDD := content(103, mib)
		dGood, dBad, dSynced := digestOf(goodHDD), digestOf(badSSD), digestOf(syncedHDD)
		write := func(dir, d string, synced bool, b []byte) string {
			p := filepath.Join(dir, name(d, synced))
			check(t, os.MkdirAll(filepath.Dir(p), 0o700))
			check(t, os.WriteFile(p, b, 0o600))
			return p
		}
		write(slow, dGood, false, goodHDD)
		write(fast, dBad, false, append([]byte{0xff}, badSSD[1:]...))
		syncedPath := write(slow, dSynced, true, syncedHDD)

		s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		s.ctx = t.Context()
		ssdTier, err := s.openTier(t.Context(), ssd(fast, 10*mib))
		check(t, err)
		defer ssdTier.letGo()
		hddTier, err := s.openTier(t.Context(), hdd(slow, 100*mib))
		check(t, err)
		defer hddTier.letGo()
		s.tiers = append(s.tiers, ssdTier, hddTier)

		// Demoted synced HDD blob pins in place without promoting to SSD.
		releaseSynced, err := s.PinLocal(t.Context(), dSynced)
		check(t, err)
		synctest.Wait()
		if slices.Contains(files(t, fast), name(dSynced, true)) || slices.Contains(files(t, fast), name(dSynced, false)) || where(s)[dSynced] != "hdd" {
			t.Fatalf("PinLocal promoted synced HDD blob: ssd=%v where=%+v", files(t, fast), where(s))
		}
		releaseSynced()

		// Canceled PinLocal stops waiting on unchecked leftover verification.
		cctx, cancel := context.WithCancel(t.Context())
		cancelCh := make(chan error, 1)
		go func() {
			_, err := s.PinLocal(cctx, dGood)
			cancelCh <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-cancelCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled PinLocal err = %v, want context.Canceled", err)
		}

		// Hold both .new leftovers before verification starts, then ensure PinLocal
		// waits for verify on both valid HDD and corrupt SSD leftovers.
		holdGood := s.Hold(dGood)
		holdBad := s.Hold(dBad)
		if holdGood == nil || holdBad == nil {
			t.Fatal("expected Hold on verifying leftovers to succeed")
		}
		type res struct {
			rel func()
			err error
		}
		goodCh := make(chan res, 1)
		badCh := make(chan res, 1)
		go func() { rel, err := s.PinLocal(t.Context(), dGood); goodCh <- res{rel, err} }()
		go func() { rel, err := s.PinLocal(t.Context(), dBad); badCh <- res{rel, err} }()
		synctest.Wait()
		select {
		case r := <-goodCh:
			t.Fatalf("PinLocal(valid .new) returned before verify: %+v", r)
		case r := <-badCh:
			t.Fatalf("PinLocal(corrupt .new) returned before verify: %+v", r)
		default:
		}

		s.verify(ssdTier)
		s.verify(hddTier)
		synctest.Wait()

		goodRes := <-goodCh
		if goodRes.err != nil {
			t.Fatalf("PinLocal(valid .new HDD) failed: %v", goodRes.err)
		}
		holdGood()
		if slices.Contains(files(t, fast), name(dGood, true)) || slices.Contains(files(t, fast), name(dGood, false)) || where(s)[dGood] != "hdd" {
			t.Fatalf("valid .new HDD blob was promoted to SSD: ssd=%v where=%+v", files(t, fast), where(s))
		}
		if got := s.Idle(slow); got != int64(len(syncedHDD)) {
			t.Errorf("Idle(slow) = %d, want %d (good blob pinned, synced idle)", got, len(syncedHDD))
		}
		goodRes.rel()
		if got := s.Idle(slow); got != int64(len(syncedHDD)+len(goodHDD)) {
			t.Errorf("Idle(slow) after release = %d, want %d", got, len(syncedHDD)+len(goodHDD))
		}

		badRes := <-badCh
		if !errors.Is(badRes.err, ErrNotFound) {
			t.Fatalf("PinLocal(corrupt .new) err = %v, want ErrNotFound", badRes.err)
		}
		holdBad()
		s.mu.Lock()
		pending := len(s.pendingPins)
		s.mu.Unlock()
		if pending != 0 {
			t.Fatalf("pendingPins leaked after corrupt leftover release: %d", pending)
		}
		// Committing the real bytes for dBad afterwards must not inherit a stale pin.
		add(t, s, badSSD)
		s.mu.Lock()
		badPins := s.blobs[dBad].pins
		s.mu.Unlock()
		if badPins != 0 {
			t.Errorf("re-added dBad pins = %d, want 0 (stale pendingPin?)", badPins)
		}
		if got, want := s.Idle(fast), int64(len(syncedHDD)+len(goodHDD)+len(badSSD)); got != want {
			t.Errorf("Idle(fast) after re-adding dBad = %d, want %d", got, want)
		}

		// Physically deleted synced blob is forgotten and returns ErrNotFound.
		check(t, os.Remove(syncedPath))
		if _, err := s.PinLocal(t.Context(), dSynced); !errors.Is(err, ErrNotFound) {
			t.Fatalf("PinLocal(deleted) err = %v, want ErrNotFound", err)
		}
		// The upload of dBad settles asynchronously. Compare disk and index
		// only after the .new file has been renamed and its entry updated.
		synctest.Wait()
		consistent(t, s)
	})
}

func TestConcurrentSettleDoesNotDropSyncedBlob(t *testing.T) {
	t.Run("stale synced flag after concurrent settle succeeds without warning", func(t *testing.T) {
		fast := t.TempDir()
		good := content(110, mib)
		d := digestOf(good)
		pPath := filepath.Join(fast, name(d, false))
		check(t, os.MkdirAll(filepath.Dir(pPath), 0o700))
		check(t, os.WriteFile(pPath, good, 0o600))

		var log bytes.Buffer
		s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
		s.ctx = t.Context()
		ssdTier := &tier{path: fast, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
		var err error
		ssdTier.root, err = os.OpenRoot(fast)
		check(t, err)
		defer ssdTier.letGo()
		s.tiers = append(s.tiers, ssdTier)

		s.mu.Lock()
		p := s.put(ssdTier, d, int64(len(good)), s.now(), false)
		p.verified = true
		s.mu.Unlock()

		// Hold t.mu so both settle calls read synced=false before either enters the critical section.
		ssdTier.mu.Lock()
		done := make(chan struct{}, 2)
		started := make(chan struct{}, 2)
		go func() { started <- struct{}{}; s.settle(p); done <- struct{}{} }()
		go func() { started <- struct{}{}; s.settle(p); done <- struct{}{} }()
		<-started
		<-started
		time.Sleep(25 * time.Millisecond)
		ssdTier.mu.Unlock()
		<-done
		<-done

		if got := files(t, fast); !slices.Equal(got, []string{name(d, true)}) {
			t.Errorf("files = %v, want only final name", got)
		}
		if log.Len() != 0 {
			t.Errorf("unexpected warnings during concurrent settle: %s", log.String())
		}
		s.mu.Lock()
		alive := p.b.on(ssdTier) == p && p.synced && !p.twice
		s.mu.Unlock()
		if !alive {
			t.Errorf("blob lost or stale flags after concurrent settle")
		}
		consistent(t, s)
	})

	t.Run("concurrent settle clears twice after unpin", func(t *testing.T) {
		fast := t.TempDir()
		good := content(111, mib)
		d := digestOf(good)
		pPath := filepath.Join(fast, name(d, false))
		check(t, os.MkdirAll(filepath.Dir(pPath), 0o700))
		check(t, os.WriteFile(pPath, good, 0o600))

		var log bytes.Buffer
		s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
		s.ctx = t.Context()
		ssdTier := &tier{path: fast, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
		var err error
		ssdTier.root, err = os.OpenRoot(fast)
		check(t, err)
		defer ssdTier.letGo()
		s.tiers = append(s.tiers, ssdTier)

		s.mu.Lock()
		p := s.put(ssdTier, d, int64(len(good)), s.now(), false)
		p.verified = true
		p.b.pins = 1
		s.mu.Unlock()

		// First settle links while pinned (synced=true, twice=true).
		s.settle(p)
		s.mu.Lock()
		if !p.synced || !p.twice {
			s.mu.Unlock()
			t.Fatalf("expected synced=true, twice=true after pinned settle")
		}
		p.b.pins = 0
		s.mu.Unlock()

		// Two concurrent settles after unpin must remove .new cleanly once.
		ssdTier.mu.Lock()
		done := make(chan struct{}, 2)
		started := make(chan struct{}, 2)
		go func() { started <- struct{}{}; s.settle(p); done <- struct{}{} }()
		go func() { started <- struct{}{}; s.settle(p); done <- struct{}{} }()
		<-started
		<-started
		time.Sleep(25 * time.Millisecond)
		ssdTier.mu.Unlock()
		<-done
		<-done

		if got := files(t, fast); !slices.Equal(got, []string{name(d, true)}) {
			t.Errorf("files = %v, want only final name", got)
		}
		s.mu.Lock()
		synced, twice := p.synced, p.twice
		s.mu.Unlock()
		if !synced || twice {
			t.Errorf("synced=%v twice=%v, want synced=true twice=false", synced, twice)
		}
		if log.Len() != 0 {
			t.Errorf("unexpected warnings: %s", log.String())
		}
		consistent(t, s)
	})

	t.Run("stale settle does not drop already-synced copy", func(t *testing.T) {
		fast := t.TempDir()
		good := content(112, mib)
		d := digestOf(good)
		pPath := filepath.Join(fast, name(d, false))
		check(t, os.MkdirAll(filepath.Dir(pPath), 0o700))
		check(t, os.WriteFile(pPath, good, 0o600))

		var log bytes.Buffer
		s := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
		s.ctx = t.Context()
		ssdTier := &tier{path: fast, max: 100 * mib, limit: 100 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
		var err error
		ssdTier.root, err = os.OpenRoot(fast)
		check(t, err)
		defer ssdTier.letGo()
		s.tiers = append(s.tiers, ssdTier)

		s.mu.Lock()
		p := s.put(ssdTier, d, int64(len(good)), s.now(), false)
		p.verified = true
		s.mu.Unlock()

		// Simulate another settle completing while this one waited on t.mu after reading synced=false.
		ssdTier.mu.Lock()
		done := make(chan struct{}, 1)
		started := make(chan struct{}, 1)
		go func() { started <- struct{}{}; s.settle(p); done <- struct{}{} }()
		<-started
		time.Sleep(25 * time.Millisecond)
		// Complete the settle manually while the goroutine is blocked at t.mu.
		check(t, ssdTier.root.Rename(name(d, false), name(d, true)))
		s.mu.Lock()
		p.synced = true
		p.twice = false
		s.mu.Unlock()
		ssdTier.mu.Unlock()
		<-done

		s.mu.Lock()
		alive := p.b.on(ssdTier) == p && p.synced && !p.twice
		s.mu.Unlock()
		if !alive {
			t.Fatalf("synced copy was dropped by stale settle")
		}
		if log.Len() != 0 {
			t.Errorf("unexpected warnings: %s", log.String())
		}
		consistent(t, s)
	})
}

func TestSameSizeDuplicatesAllLoadOrders(t *testing.T) {
	writeRaw := func(t *testing.T, dir, d string, synced bool, b []byte) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(name(d, synced)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, b, 0o600))
	}
	good := content(120, mib)
	bad := bytes.Clone(good)
	bad[0] ^= 0xff
	d := digestOf(good)

	type entry struct {
		hdd    bool
		synced bool
		good   bool
		same   bool // put on same dir as previous
	}
	cases := []struct {
		name    string
		entries []entry
	}{
		{"ssd_bad_then_ssd_good", []entry{{good: false, synced: true}, {good: true, synced: true}}},
		{"ssd_good_then_ssd_bad", []entry{{good: true, synced: true}, {good: false, synced: true}}},
		{"ssd_good_new_then_ssd_bad_final", []entry{{good: true, synced: false}, {good: false, synced: true}}},
		{"ssd_bad_final_then_ssd_good_new", []entry{{good: false, synced: true}, {good: true, synced: false}}},
		{"ssd_bad_then_hdd_good", []entry{{good: false, synced: true}, {hdd: true, good: true, synced: true}}},
		{"hdd_good_then_ssd_bad", []entry{{hdd: true, good: true, synced: true}, {good: false, synced: true}}},
		{"hdd_bad_then_ssd_good", []entry{{hdd: true, good: false, synced: true}, {good: true, synced: true}}},
		{"ssd_good_then_hdd_bad", []entry{{good: true, synced: true}, {hdd: true, good: false, synced: true}}},
		{"ssd_good_new_then_hdd_bad_final", []entry{{good: true, synced: false}, {hdd: true, good: false, synced: true}}},
		{"hdd_bad_final_then_ssd_good_new", []entry{{hdd: true, good: false, synced: true}, {good: true, synced: false}}},
		{"hdd_good_new_then_ssd_bad_final", []entry{{hdd: true, good: true, synced: false}, {good: false, synced: true}}},
		{"ssd_bad_final_then_hdd_good_new", []entry{{good: false, synced: true}, {hdd: true, good: true, synced: false}}},
		{"ssd_good_new_then_ssd_bad_new", []entry{{good: true, synced: false}, {good: false, synced: false}}},
		{"same_tier_bad_final_and_good_new", []entry{{good: false, synced: true}, {good: true, synced: false, same: true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tiers []config.Tier
				var dirs []string
				for _, e := range tc.entries {
					var dir string
					if e.same {
						dir = dirs[len(dirs)-1]
					} else {
						dir = t.TempDir()
						dirs = append(dirs, dir)
						if e.hdd {
							tiers = append(tiers, hdd(dir, 50*mib))
						} else {
							tiers = append(tiers, ssd(dir, 50*mib))
						}
					}
					data := bad
					if e.good {
						data = good
					}
					writeRaw(t, dir, d, e.synced, data)
				}
				var log bytes.Buffer
				s, _ := open(t, logTo(&log), tiers...)
				path, done, err := s.Pin(t.Context(), d)
				check(t, err)
				got, err := os.ReadFile(path)
				check(t, err)
				done()
				if !bytes.Equal(got, good) {
					t.Fatalf("Pin returned corrupt data (match bad=%v)", bytes.Equal(got, bad))
				}
				synctest.Wait()
				// Every remaining copy of d on any tier must match good.
				for _, dir := range dirs {
					for _, f := range files(t, dir) {
						b, err := os.ReadFile(filepath.Join(dir, f))
						check(t, err)
						if !bytes.Equal(b, good) {
							t.Errorf("corrupt file remained at %s/%s", dir, f)
						}
					}
				}
				consistent(t, s)
			})
		})
	}
}

func TestReimportVerifiesExisting(t *testing.T) {
	writeRaw := func(t *testing.T, dir, d string, synced bool, b []byte) string {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(name(d, synced)))
		check(t, os.MkdirAll(filepath.Dir(p), 0o700))
		check(t, os.WriteFile(p, b, 0o600))
		return p
	}

	t.Run("same-size corrupt copy on single SSD is replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(130, mib)
			bad := bytes.Clone(good)
			bad[17] ^= 0xff
			d := digestOf(good)
			writeRaw(t, dir, d, true, bad)

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			if add(t, s, good) != d {
				t.Fatal("wrong digest")
			}
			synctest.Wait()
			got, err := read(s, d)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatalf("re-import kept corrupt copy on SSD")
			}
			consistent(t, s)
		})
	})

	t.Run("healthy copy on single SSD is preserved", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(131, mib)
			d := digestOf(good)
			writeRaw(t, dir, d, true, good)

			s, _ := open(t, nil, ssd(dir, 50*mib))
			if add(t, s, good) != d {
				t.Fatal("wrong digest")
			}
			synctest.Wait()
			got, err := read(s, d)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatalf("re-import altered healthy copy")
			}
			consistent(t, s)
		})
	})

	t.Run("corrupt copy on SSD1 is dropped when re-import lands on SSD2", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ssd1, ssd2 := t.TempDir(), t.TempDir()
			good := content(132, mib)
			bad := bytes.Clone(good)
			bad[9] ^= 0xff
			d := digestOf(good)
			writeRaw(t, ssd1, d, true, bad)

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(ssd1, 50*mib), ssd(ssd2, 50*mib))
			w, err := s.newWriter(s.tiers[1], int64(len(good)), false)
			check(t, err)
			_, err = w.Write(good)
			check(t, err)
			_, err = w.Commit(int64(len(good)))
			check(t, err)
			synctest.Wait()
			if len(files(t, ssd1)) != 0 {
				t.Errorf("corrupt ssd1 remained: %v", files(t, ssd1))
			}
			got, err := read(s, d)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatalf("re-import did not serve healthy copy from SSD2")
			}
			consistent(t, s)
		})
	})

	t.Run("unreadable existing symlink is quarantined and replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(133, mib)
			d := digestOf(good)
			pPath := writeRaw(t, dir, d, true, good)

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			target := filepath.Join(t.TempDir(), "target")
			check(t, os.Rename(pPath, target))
			check(t, os.Symlink(target, pPath))

			if add(t, s, good) != d {
				t.Fatal("wrong digest")
			}
			synctest.Wait()
			got, err := read(s, d)
			check(t, err)
			if !bytes.Equal(got, good) {
				t.Fatalf("re-import did not replace unreadable symlink")
			}
			if _, err := os.Stat(filepath.Join(dir, quarantineFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("quarantine.json remained after healthy replacement settled: %v", err)
			}
			consistent(t, s)
		})
	})
}

func TestPutPreservesQuarantineReserveWhenSlotOccupied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ssd1, ssd2 := t.TempDir(), t.TempDir()
		good := content(140, mib)
		d := digestOf(good)
		s, _ := open(t, nil, ssd(ssd1, 50*mib), ssd(ssd2, 50*mib))

		s.mu.Lock()
		p2 := s.put(s.tiers[1], d, int64(len(good)), s.now(), true)
		if p2 == nil {
			s.mu.Unlock()
			t.Fatal("expected put on ssd2 to succeed")
		}
		s.quarantineKeyLocked(s.tiers[0], d, true, 500)
		// Calling put on ssd1 while ssd2 already occupies b.ssd must return nil
		// and preserve ssd1's quarantine reserve.
		if got := s.put(s.tiers[0], d, 500, s.now(), true); got != nil {
			s.mu.Unlock()
			t.Fatalf("expected put to return nil when slot is occupied, got %+v", got)
		}
		held := s.tiers[0].held
		qSize, ok := s.tiers[0].quarantined[quarantineKey{digest: d, synced: true}]
		s.mu.Unlock()
		if !ok || qSize != 500 || held != 500 {
			t.Fatalf("quarantine reserve lost: ok=%v qSize=%d held=%d, want true 500 500", ok, qSize, held)
		}
	})
}

func TestOpenDirectRejectsNonRegularAndBrokenSymlink(t *testing.T) {
	t.Run("startup ignores pre-existing broken and live symlinks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(150, mib)
			dBroken := digestOf(good)
			dLive := digestOf(content(151, mib))
			target := filepath.Join(dir, "live-target")
			check(t, os.WriteFile(target, good, 0o600))

			brokenPath := filepath.Join(dir, name(dBroken, true))
			livePath := filepath.Join(dir, name(dLive, true))
			check(t, os.MkdirAll(filepath.Dir(brokenPath), 0o700))
			check(t, os.MkdirAll(filepath.Dir(livePath), 0o700))
			check(t, os.Symlink("../../does-not-exist", brokenPath))
			check(t, os.Symlink(target, livePath))

			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			for _, d := range []string{dBroken, dLive} {
				if _, err := s.OpenDirect(d); !errors.Is(err, ErrNotFound) {
					t.Errorf("OpenDirect(%s) = %v, want ErrNotFound", d, err)
				}
			}
			for _, p := range []string{brokenPath, livePath} {
				if _, err := os.Lstat(p); err != nil {
					t.Errorf("symlink %s was deleted: %v", p, err)
				}
			}
		})
	})

	t.Run("runtime broken relative symlink fails promptly without looping", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(152, mib)
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			d := add(t, s, good)
			synctest.Wait()

			blobPath := filepath.Join(dir, name(d, true))
			check(t, os.Remove(blobPath))
			check(t, os.Symlink("../../missing-rel", blobPath))

			if _, err := s.OpenDirect(d); !errors.Is(err, errNotRegular) {
				t.Fatalf("OpenDirect(broken symlink) err = %v, want errNotRegular", err)
			}
			if _, err := s.OpenDirect(d); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second OpenDirect err = %v, want ErrNotFound", err)
			}
			if _, err := os.Lstat(blobPath); err != nil {
				t.Errorf("broken symlink was deleted: %v", err)
			}
			s.mu.Lock()
			held, used := s.tiers[0].held, s.tiers[0].used
			s.mu.Unlock()
			if held != int64(len(good)) || used != 0 {
				t.Errorf("held=%d used=%d, want held=%d used=0", held, used, len(good))
			}
		})
	})

	t.Run("runtime live symlink is rejected and quarantined", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(153, mib)
			var log bytes.Buffer
			s, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			d := add(t, s, good)
			synctest.Wait()

			blobPath := filepath.Join(dir, name(d, true))
			target := filepath.Join(dir, "live-target")
			check(t, os.Rename(blobPath, target))
			check(t, os.Symlink("../../live-target", blobPath))

			if _, err := s.OpenDirect(d); !errors.Is(err, errNotRegular) {
				t.Fatalf("OpenDirect(live symlink) err = %v, want errNotRegular", err)
			}
			if _, err := os.Lstat(blobPath); err != nil {
				t.Errorf("live symlink was deleted: %v", err)
			}
		})
	})
}

func TestQuarantinePersistsAcrossRestart(t *testing.T) {
	t.Run("quarantined corrupt file is never served on restart and is removed after check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(160, mib)
			var log bytes.Buffer
			s, stop := open(t, logTo(&log), ssd(dir, 50*mib))
			d := add(t, s, good)
			synctest.Wait()

			s.mu.Lock()
			p := s.blobs[d].ssd
			s.mu.Unlock()
			if !s.quarantinePlace(p) {
				t.Fatal("quarantinePlace returned false")
			}
			stop()

			// Corrupt the file on disk while preserving size.
			bad := bytes.Clone(good)
			bad[0] ^= 0xff
			check(t, os.WriteFile(filepath.Join(dir, name(d, true)), bad, 0o600))

			// Before verify runs, the quarantined blob must NOT be in s2.blobs.
			s2 := newStore(Options{Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			s2.ctx = t.Context()
			t2, err := s2.openTier(t.Context(), ssd(dir, 50*mib))
			check(t, err)
			defer t2.letGo()
			s2.tiers = append(s2.tiers, t2)
			if s2.blobs[d] != nil {
				t.Fatalf("quarantined blob was published before verify on restart")
			}
			if t2.held != int64(len(good)) {
				t.Fatalf("t2.held = %d, want %d", t2.held, len(good))
			}

			s2.verify(t2)
			synctest.Wait()
			if _, err := s2.Open(d); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Open after verify = %v, want ErrNotFound", err)
			}
			if _, err := os.Stat(filepath.Join(dir, quarantineFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("quarantine.json remained after corrupt file removal: %v", err)
			}
			consistent(t, s2)
		})
	})

	t.Run("quarantined symlink stays quarantined across restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(161, mib)
			var log bytes.Buffer
			s, stop := open(t, logTo(&log), ssd(dir, 50*mib))
			d := add(t, s, good)
			synctest.Wait()

			blobPath := filepath.Join(dir, name(d, true))
			target := filepath.Join(dir, "target")
			check(t, os.Rename(blobPath, target))
			check(t, os.Symlink("../../target", blobPath))
			if _, err := s.OpenDirect(d); !errors.Is(err, errNotRegular) {
				t.Fatalf("OpenDirect err = %v, want errNotRegular", err)
			}
			stop()

			s2, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			synctest.Wait()
			if _, err := s2.Open(d); !errors.Is(err, ErrNotFound) {
				t.Errorf("Open after restart = %v, want ErrNotFound", err)
			}
			if _, err := os.Stat(filepath.Join(dir, quarantineFile)); err != nil {
				t.Errorf("quarantine.json lost across restart: %v", err)
			}
		})
	})

	t.Run("quarantined file removed before restart clears quarantine.json", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(162, mib)
			var log bytes.Buffer
			s, stop := open(t, logTo(&log), ssd(dir, 50*mib))
			d := add(t, s, good)
			synctest.Wait()

			s.mu.Lock()
			p := s.blobs[d].ssd
			s.mu.Unlock()
			if !s.quarantinePlace(p) {
				t.Fatal("quarantinePlace returned false")
			}
			stop()
			check(t, os.Remove(filepath.Join(dir, name(d, true))))

			s2, _ := open(t, logTo(&log), ssd(dir, 50*mib))
			synctest.Wait()
			if _, err := os.Stat(filepath.Join(dir, quarantineFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("quarantine.json remained after file was deleted: %v", err)
			}
			consistent(t, s2)
		})
	})

	t.Run("quarantined final and .new keep independent reserves", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			good := content(163, mib)
			d := digestOf(good)
			s, _ := open(t, nil, ssd(dir, 50*mib))

			s.mu.Lock()
			s.quarantineKeyLocked(s.tiers[0], d, true, 500)
			s.quarantineKeyLocked(s.tiers[0], d, false, 700)
			held := s.tiers[0].held
			s.mu.Unlock()
			if held != 1200 {
				t.Fatalf("held = %d, want 1200", held)
			}
			s.mu.Lock()
			s.clearQuarantinedLocked(s.tiers[0], d, true)
			held = s.tiers[0].held
			s.mu.Unlock()
			if held != 700 {
				t.Fatalf("held after clearing final = %d, want 700", held)
			}
		})
	})

	t.Run("corrupt quarantine.json fails openTier", func(t *testing.T) {
		dir := t.TempDir()
		check(t, os.WriteFile(filepath.Join(dir, quarantineFile), []byte("{not json"), 0o600))
		s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		if _, err := s.openTier(t.Context(), ssd(dir, 50*mib)); err == nil {
			t.Fatal("expected openTier to fail on corrupt quarantine.json")
		}
	})
}

func TestVerifyEarlyReturnAndTransferShutdown(t *testing.T) {
	t.Run("verify early return decrements held for remaining non-quarantined leftovers", func(t *testing.T) {
		dir := t.TempDir()
		good := content(170, mib)
		d := digestOf(good)
		pPath := filepath.Join(dir, name(d, false))
		check(t, os.MkdirAll(filepath.Dir(pPath), 0o700))
		check(t, os.WriteFile(pPath, good, 0o600))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		s.ctx = ctx
		t1 := &tier{path: dir, max: 50 * mib, limit: 50 * mib, turns: make(chan struct{}, 2), checked: make(chan struct{})}
		var err error
		t1.root, err = os.OpenRoot(dir)
		check(t, err)
		defer t1.letGo()
		t1.old = []leftover{{digest: d, size: int64(len(good)), used: s.now(), synced: false}}
		t1.held = int64(len(good))
		s.tiers = append(s.tiers, t1)

		s.verify(t1)
		if t1.held != 0 {
			t.Fatalf("t1.held = %d after canceled verify, want 0", t1.held)
		}
	})

	t.Run("shutdown cancellation during failed promotion does not quarantine or warn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fast, slow := t.TempDir(), t.TempDir()
			good := content(171, mib)
			d := digestOf(good)
			slowPath := filepath.Join(slow, name(d, true))
			check(t, os.MkdirAll(filepath.Dir(slowPath), 0o700))
			check(t, os.WriteFile(slowPath, good, 0o600))

			var log bytes.Buffer
			ctx, cancel := context.WithCancel(context.Background())
			s := newStore(Options{Tiers: []config.Tier{ssd(fast, 50*mib), hdd(slow, 50*mib)}, Log: slog.New(slog.NewTextHandler(&log, nil)), Space: plenty})
			check(t, s.start(ctx))
			synctest.Wait()

			s.mu.Lock()
			p := s.blobs[d].hdd
			tr := &transfer{digest: d, size: int64(len(good)), source: p}
			s.begin(tr, func(context.Context) (io.ReadCloser, error) {
				cancel()
				return nil, ErrDigest
			})
			s.mu.Unlock()
			synctest.Wait()
			<-s.closed

			if strings.Contains(log.String(), "quarantining") {
				t.Errorf("unexpected quarantine warning on shutdown: %s", log.String())
			}
			if _, err := os.Stat(filepath.Join(slow, quarantineFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("quarantine.json created on shutdown: %v", err)
			}
		})
	})
}

func TestLeftoverReadFailureDoesNotReservePublishedBytesTwice(t *testing.T) {
	dir := t.TempDir()
	data := content(141, 4096)
	d := digestOf(data)
	path := filepath.Join(dir, name(d, false))
	check(t, os.MkdirAll(filepath.Dir(path), 0o700))
	check(t, os.WriteFile(path, data, 0o600))
	s := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
	s.ctx = t.Context()
	disk, err := s.openTier(t.Context(), ssd(dir, 50*mib))
	check(t, err)
	defer disk.letGo()
	s.tiers = []*tier{disk}
	size := int64(len(data))
	if disk.held != size || len(disk.old) != 1 {
		t.Fatal("missing leftover")
	}
	// At reconciliation a publisher already owns this name, but the scan
	// failed to open it. A directory simulates a read error even as root.
	if s.put(disk, d, size, s.now(), false) == nil {
		t.Fatal("failed to publish")
	}
	check(t, os.Rename(path, path+".saved"))
	check(t, os.Mkdir(path, 0o700))
	s.verify(disk)
	check(t, os.Remove(path))
	check(t, os.Rename(path+".saved", path))
	if disk.held != 0 || disk.used != size || len(disk.quarantined) != 0 {
		t.Fatalf("held=%d used=%d quarantined=%v", disk.held, disk.used, disk.quarantined)
	}
	consistent(t, s)
}
