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
		// One copy on each kind of disk is enough.
		if got := s.Tiers(); len(got) != 3 || got[0].Blobs != 1 || got[1].Kind == "ssd" && got[1].Blobs != 0 || got[1].Blobs+got[2].Blobs != 1 {
			t.Errorf("%+v", got)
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
