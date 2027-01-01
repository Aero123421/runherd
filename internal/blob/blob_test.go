package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ssd(dir string, limit int64) config.Tier {
	return config.Tier{Path: dir, Kind: "ssd", Max: config.Bytes(limit)}
}

func hdd(dir string, limit int64) config.Tier {
	return config.Tier{Path: dir, Kind: "hdd", Max: config.Bytes(limit)}
}

// calm is the log of a store that has nothing to complain about.
type calm struct{ t testing.TB }

func (c calm) Write(line []byte) (int, error) {
	c.t.Helper()
	if bytes.Contains(line, []byte("level=INFO")) {
		return c.t.Output().Write(line)
	}
	c.t.Errorf("logged: %s", line)
	return len(line), nil
}

// logTo is for tests in which more than that is logged.
func logTo(b *bytes.Buffer) func(*Store) {
	return func(s *Store) { s.log = slog.New(slog.NewTextHandler(b, nil)) }
}

// plenty is a disk that is empty, whatever this machine has.
func plenty(string) (hostinfo.Disk, error) {
	return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil
}

// open starts a store that ends with the test, or earlier with stop.
func open(t testing.TB, tune func(*Store), tiers ...config.Tier) (s *Store, stop func()) {
	t.Helper()
	s = newStore(Options{Tiers: tiers, Log: slog.New(slog.NewTextHandler(calm{t}, nil)), Space: plenty})
	if tune != nil {
		tune(s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	check(t, s.start(ctx))
	stop = sync.OnceFunc(func() { cancel(); <-s.closed })
	t.Cleanup(stop)
	return s, stop
}

// content is the same for the same seed.
func content(seed uint64, size int) []byte {
	b := make([]byte, size)
	r := rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8), byte(seed >> 16)})
	_, _ = r.Read(b)
	return b
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func add(t testing.TB, s *Store, b []byte) (digest string) {
	t.Helper()
	w, err := s.Create(int64(len(b)))
	check(t, err)
	_, err = w.Write(b)
	check(t, err)
	state, err := w.Commit(int64(len(b)))
	check(t, err)
	if state.Digest != digestOf(b) || state.Size != int64(len(b)) {
		t.Fatalf("Commit returned %+v", state)
	}
	return state.Digest
}

func read(s *Store, digest string) ([]byte, error) {
	f, err := s.Open(digest)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// where maps each blob to its tier.
func where(s *Store) map[string]string {
	_, blobs, _, _ := s.Changes(0)
	m := map[string]string{}
	for _, b := range blobs {
		m[b.Digest] = b.Tier
	}
	return m
}

// files lists what a tier has on the disk, apart from its lock and sidecar
// chunk recipes.
func files(t testing.TB, dir string) (all []string) {
	t.Helper()
	check(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == "manifests" {
			return filepath.SkipDir
		}
		if err == nil && !d.IsDir() && d.Name() != "lock" {
			rel, _ := filepath.Rel(dir, path)
			all = append(all, filepath.ToSlash(rel))
		}
		return err
	}))
	return all
}

func TestWriteAtInAnyOrder(t *testing.T) {
	s, _ := open(t, nil, ssd(t.TempDir(), 1<<30))
	for i, size := range []int{0, 1, 4096, chunk - 1, chunk, 3*chunk + 17, 9*chunk + 1} {
		for _, known := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d bytes, known: %v", size, known), func(t *testing.T) {
				want := content(uint64(i), size)
				var hint int64
				if known {
					hint = int64(size)
				}
				w, err := s.Create(hint)
				check(t, err)
				type part struct{ off, end int }
				var parts []part
				for off := 0; off < size; {
					end := min(size, off+1+rand.IntN(300_000))
					parts = append(parts, part{off, end})
					off = end
				}
				rand.Shuffle(len(parts), func(i, j int) { parts[i], parts[j] = parts[j], parts[i] })
				var wg sync.WaitGroup
				for n := range 4 {
					wg.Go(func() {
						for i := n; i < len(parts); i += 4 {
							if _, err := w.WriteAt(want[parts[i].off:parts[i].end], int64(parts[i].off)); err != nil {
								t.Error(err)
							}
						}
					})
				}
				wg.Wait()
				state, err := w.Commit(int64(size))
				check(t, err)
				if d := cmp.Diff(api.BlobState{Digest: digestOf(want), Size: int64(size), Tier: "ssd"}, state); d != "" {
					t.Error(d)
				}
				got, err := read(s, state.Digest)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("read back %d bytes, %v", len(got), err)
				}
				s.Delete(state.Digest)
			})
		}
	}
}

func TestIncompleteBlobs(t *testing.T) {
	dir := t.TempDir()
	s, _ := open(t, nil, ssd(dir, 1<<30))
	type write struct{ off, n int64 }
	for name, c := range map[string]struct {
		writes []write
		size   int64
		want   string
	}{
		"nothing":       {nil, 10, "byte 0 was not written"},
		"no end":        {[]write{{0, 5}}, 10, "byte 5 was not written"},
		"no beginning":  {[]write{{5, 5}}, 10, "byte 0 was not written"},
		"a hole":        {[]write{{7, 3}, {0, 5}}, 10, "byte 5 was not written"},
		"too much":      {[]write{{0, 5}, {5, 6}}, 10, "more were written"},
		"far away":      {[]write{{0, 10}, {20, 1}}, 10, "more were written"},
		"twice":         {[]write{{0, 10}, {0, 10}}, 10, "byte 0 of the blob was written twice"},
		"overlapping":   {[]write{{4, 6}, {0, 5}}, 10, "byte 4 of the blob was written twice"},
		"around":        {[]write{{4, 1}, {0, 10}}, 10, "byte 4 of the blob was written twice"},
		"before it all": {[]write{{-1, 5}}, 4, "no byte -1"},
	} {
		t.Run(name, func(t *testing.T) {
			w, err := s.Create(c.size)
			check(t, err)
			for _, x := range c.writes {
				_, _ = w.WriteAt(make([]byte, x.n), x.off)
			}
			if _, err := w.Commit(c.size); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Commit = %v, want something with %q", err, c.want)
			}
			if _, err := w.Commit(c.size); err == nil {
				t.Error("a second Commit must not work")
			}
		})
	}
	w, err := s.Create(0)
	check(t, err)
	for i := range int64(maxSpans + 1) {
		if _, err = w.WriteAt([]byte("x"), 2*i); err != nil {
			break
		}
	}
	if err == nil || !strings.Contains(err.Error(), "too far apart") {
		t.Errorf("a blob full of holes: %v", err)
	}
	w.Abort()

	w, err = s.Create(0)
	check(t, err)
	_, err = w.Write([]byte("unfinished"))
	check(t, err)
	w.Abort()
	w.Abort()
	if _, err := w.Write([]byte("x")); err == nil {
		t.Error("writing after Abort must not work")
	}
	if got := files(t, dir); len(got) > 0 {
		t.Errorf("left behind: %v", got)
	}
	if tier := s.tiers[0]; tier.held != 0 || tier.unseen != 0 || tier.used != 0 || len(s.blobs) > 0 {
		t.Errorf("still reserved: %d bytes, used: %d", tier.held, tier.used)
	}
}

func TestSameContentTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s, _ := open(t, nil, ssd(dir, 1<<30))
		b := content(1, 5000)
		d := add(t, s, b)
		first, err := os.Stat(filepath.Join(dir, name(d, false)))
		check(t, err)
		os.SameFile(first, first) // on Windows this looks up by its name which file it is, and the name changes
		add(t, s, b)
		synctest.Wait()
		add(t, s, b)
		second, err := os.Stat(filepath.Join(dir, name(d, true)))
		check(t, err)
		if !os.SameFile(first, second) {
			t.Error("the first file was replaced")
		}
		want := []api.TierState{{Kind: "ssd", Path: dir, Capacity: 1 << 30, Used: 5000, Blobs: 1}}
		if d := cmp.Diff(want, s.Tiers()); d != "" {
			t.Error(d)
		}
		if got := files(t, dir); !slices.Equal(got, []string{name(d, true)}) {
			t.Errorf("files: %v", got)
		}
	})
}

func TestFollowers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 1<<30))
		want := content(2, 3*chunk+777)
		size := int64(len(want))
		r, w := io.Pipe()
		gets := 0
		get := func(context.Context) (io.ReadCloser, error) {
			gets++
			return r, nil
		}
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() {
				f, err := s.Fetch(t.Context(), digestOf(want), size, get)
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				if n, err := f.Seek(0, io.SeekEnd); n != size || err != nil || f.Size() != size {
					t.Errorf("Seek to the end = %d, %v", n, err)
				}
				var got []byte
				switch i % 4 {
				case 0: // everything
					_, err = f.Seek(0, io.SeekStart)
					check(t, err)
					got, err = io.ReadAll(f)
				case 1: // starting in the middle
					var tail []byte
					if _, err = f.Seek(size/2, io.SeekStart); err == nil {
						tail, err = io.ReadAll(f)
					}
					got = append(want[:size/2:size/2], tail...)
				case 2: // in parallel parts
					got = make([]byte, size)
					var parts sync.WaitGroup
					for off := int64(0); off < size; off += 500_000 {
						parts.Go(func() {
							if _, err := f.ReadAt(got[off:min(size, off+500_000)], off); err != nil {
								t.Error(err)
							}
						})
					}
					parts.Wait()
				case 3: // only the beginning
					got = make([]byte, 1000)
					if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, want[:1000]) {
						t.Errorf("the beginning: %v", err)
					}
					return
				}
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("reader %d got %d bytes, %v", i, len(got), err)
				}
			})
		}
		synctest.Wait()
		if gets != 1 {
			t.Errorf("%d transfers", gets)
		}
		for part := range slices.Chunk(want, 100_000) {
			_, err := w.Write(part)
			check(t, err)
		}
		// Everything has been sent, but nobody can know yet that it is right.
		synctest.Wait()
		f, err := s.Open(digestOf(want))
		check(t, err)
		if n, err := f.ReadAt(make([]byte, 1), size-heldBack-1); n != 1 {
			t.Errorf("the part before the end: %v", err)
		}
		early := make(chan error, 1)
		go func() {
			_, err := f.ReadAt(make([]byte, 1), size-heldBack)
			early <- err
		}()
		synctest.Wait()
		select {
		case <-early:
			t.Error("the end can be read before the hash is known")
		default:
		}
		w.Close()
		check(t, <-early)
		check(t, f.Close())
		wg.Wait()
		if got, err := read(s, digestOf(want)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("afterwards: %d bytes, %v", len(got), err)
		}
	})
}

func TestTransferEndsWithItsLastFollower(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s, _ := open(t, nil, ssd(dir, 1<<30))
		want := content(3, 300_000)
		var transfer context.Context
		r, w := io.Pipe()
		get := func(ctx context.Context) (io.ReadCloser, error) {
			transfer = ctx
			return r, nil
		}
		// The first one gives up, but the transfer is also the second one's.
		ctx, cancel := context.WithCancel(t.Context())
		first, err := s.Fetch(ctx, digestOf(want), 300_000, get)
		check(t, err)
		second, err := s.Fetch(t.Context(), digestOf(want), 300_000, get)
		check(t, err)
		if k := second.Kind(); k != "" {
			t.Errorf("another machine's blob comes from %q", k)
		}
		cancel()
		check(t, first.Close())
		_, err = w.Write(want[:200_000])
		check(t, err)
		_, err = second.ReadAt(make([]byte, 1000), 100_000)
		check(t, err)

		// Close ends a read that waits.
		done := make(chan error)
		go func() {
			_, err := second.ReadAt(make([]byte, 1), 299_999)
			done <- err
		}()
		synctest.Wait()
		check(t, second.Close())
		if err := <-done; !errors.Is(err, os.ErrClosed) {
			t.Errorf("reading from a closed file: %v", err)
		}
		synctest.Wait()
		if transfer.Err() == nil {
			t.Error("the transfer goes on")
		}
		if _, err := w.Write(want[200_000:]); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("the source is still open: %v", err)
		}
		if got := files(t, dir); len(got) > 0 {
			t.Errorf("left behind: %v", got)
		}
		f, err := s.Fetch(t.Context(), digestOf(want), 300_000, func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(want)), nil
		})
		check(t, err)
		if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, want) {
			t.Errorf("the next transfer: %d bytes, %v", len(got), err)
		}
		check(t, f.Close())
	})
}

func TestBadSources(t *testing.T) {
	want := content(4, 300_000)
	wrong := bytes.Clone(want)
	wrong[12_345]++
	broken := errors.New("the cable was pulled")
	for name, c := range map[string]struct {
		source io.Reader
		size   int64
		want   error
	}{
		"wrong content": {bytes.NewReader(wrong), 300_000, ErrDigest},
		"too long":      {bytes.NewReader(append(want[:300_000:300_000], 1)), 300_000, ErrDigest},
		"too short":     {bytes.NewReader(want[:299_999]), 300_000, io.ErrUnexpectedEOF},
		"broken":        {io.MultiReader(bytes.NewReader(want[:200_000]), failing{broken}), 300_000, broken},
		"wrong size":    {bytes.NewReader(want), 299_999, ErrDigest},
		"not empty":     {bytes.NewReader(nil), 0, ErrDigest},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				var log bytes.Buffer
				s, _ := open(t, logTo(&log), ssd(dir, 1<<30))
				begin := make(chan struct{})
				f, err := s.Fetch(t.Context(), digestOf(want), c.size, func(context.Context) (io.ReadCloser, error) {
					return io.NopCloser(waiting{begin, c.source}), nil
				})
				check(t, err)
				defer f.Close()
				close(begin)
				got, err := io.ReadAll(f)
				if !errors.Is(err, c.want) {
					t.Errorf("reading everything: %v, want %v", err, c.want)
				}
				if int64(len(got)) > max(0, c.size-heldBack) {
					t.Errorf("%d bytes of wrong content were handed out", len(got))
				}
				if _, err := f.Seek(0, io.SeekStart); !errors.Is(err, c.want) {
					t.Errorf("Seek: %v", err)
				}
				synctest.Wait()
				if n := strings.Count(log.String(), "another machine sent wrong content"); n > 1 || (n == 1) != (c.want == ErrDigest) {
					t.Errorf("logged: %s", &log)
				}
				if _, err := s.Open(digestOf(want)); !errors.Is(err, ErrNotFound) {
					t.Errorf("Open: %v", err)
				}
				if got := files(t, dir); len(got) > 0 || s.tiers[0].held != 0 {
					t.Errorf("left behind: %v, %d bytes reserved", got, s.tiers[0].held)
				}
			})
		})
	}
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// waiting does not hand out anything before begin is closed.
type waiting struct {
	begin chan struct{}
	io.Reader
}

func (w waiting) Read(p []byte) (int, error) {
	<-w.begin
	return w.Reader.Read(p)
}

func TestFetchThatDoesNotStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := open(t, nil, ssd(t.TempDir(), 1<<20))
		d := digestOf(nil)
		refused := errors.New("connection refused")
		answer := make(chan struct{})
		gets := 0
		get := func(ctx context.Context) (io.ReadCloser, error) {
			gets++
			select {
			case <-answer:
				return nil, refused
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// Whoever gives up does not end it for the others.
		impatient, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 3)
		for _, ctx := range []context.Context{impatient, t.Context(), t.Context()} {
			go func() {
				_, err := s.Fetch(ctx, d, 100, get)
				errs <- err
			}()
			synctest.Wait()
		}
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
			t.Errorf("Open before the source has answered: %v", err)
		}
		cancel()
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Errorf("the impatient one: %v", err)
		}
		close(answer)
		for range 2 {
			if err := <-errs; !errors.Is(err, refused) {
				t.Errorf("a patient one: %v", err)
			}
		}
		if gets != 1 {
			t.Errorf("%d transfers", gets)
		}

		// A source that never answers, and one that stops in the middle.
		answer = nil
		begin := time.Now()
		if _, err := s.Fetch(t.Context(), d, 100, get); err == nil || !strings.Contains(err.Error(), "sent nothing for 30s") {
			t.Errorf("a source that does not answer: %v", err)
		}
		r, w := io.Pipe()
		f, err := s.Fetch(t.Context(), d, 100_000, func(context.Context) (io.ReadCloser, error) { return r, nil })
		check(t, err)
		defer f.Close()
		_, err = w.Write(make([]byte, 99_999))
		check(t, err)
		if _, err := io.ReadAll(f); err == nil || !strings.Contains(err.Error(), "sent nothing for 30s") {
			t.Errorf("a source that stops: %v", err)
		}
		if waited := time.Since(begin); waited != 2*s.stall {
			t.Errorf("waited %v", waited)
		}

		if _, err := s.Fetch(t.Context(), d, 2<<20, get); err == nil {
			t.Error("fetched a blob that has no room")
		}
		if _, err := s.Fetch(t.Context(), "sha256:../../etc/passwd", 1, get); err == nil {
			t.Error("fetched something that is no blob")
		}
	})
}

func TestCrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		put := func(path string, b []byte) {
			path = filepath.Join(dir, path)
			check(t, os.MkdirAll(filepath.Dir(path), 0o700))
			check(t, os.WriteFile(path, b, 0o600))
		}
		synced, right, wrong := content(5, 1000), content(6, 2000), content(7, 3000)
		put(name(digestOf(synced), true), synced)
		put(name(digestOf(right), false), right)
		put(name(digestOf(wrong), false), make([]byte, 3000)) // the size came through, the content did not
		put("tmp/blob-0123456789abcdef", content(8, 4000))
		foreign := []string{"blobs/README", "blobs/zz/notes.new", "photo.jpg", "tmp/thesis.txt"}
		for _, f := range foreign {
			put(f, []byte("not ours"))
		}

		// Before its content was checked, nobody gets a blob that was not synced.
		early := newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		early.ctx = t.Context()
		tier, err := early.openTier(t.Context(), ssd(dir, 1<<30))
		check(t, err)
		if d := cmp.Diff(map[string]string{digestOf(synced): "ssd"}, where(early)); d != "" {
			t.Error(d)
		}
		if tier.held != 5000 {
			t.Errorf("%d bytes are reserved for the others", tier.held)
		}
		tier.letGo()

		var log bytes.Buffer
		s, _ := open(t, logTo(&log), ssd(dir, 1<<30))
		synctest.Wait()
		if n := strings.Count(log.String(), "level=WARN"); n != 1 || !strings.Contains(log.String(), digestOf(wrong)) {
			t.Errorf("logged: %s", &log)
		}
		if d := cmp.Diff(map[string]string{digestOf(synced): "ssd", digestOf(right): "ssd"}, where(s)); d != "" {
			t.Error(d)
		}
		want := append([]string{name(digestOf(synced), true), name(digestOf(right), true)}, foreign...)
		if d := cmp.Diff(want, files(t, dir), cmpopts.SortSlices(strings.Compare)); d != "" {
			t.Error(d)
		}
		if tier := s.tiers[0]; tier.held != 0 || tier.used != 3000 {
			t.Errorf("held %d, used %d", tier.held, tier.used)
		}
	})
}

// TestPinnedAtTheEnd has VMs that use a blob while the agent restarts.
func TestPinnedAtTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, b := t.TempDir(), content(1, 3*mib)
		s, stop := open(t, nil, ssd(dir, 100*mib))
		s.tiers[0].settling = true // or so it seems, and nobody does it
		d := add(t, s, b)
		path, _, err := s.Pin(t.Context(), d)
		check(t, err)
		s.settleAll(s.tiers[0])
		// With os.Open nobody could rename the file on Windows.
		vm, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
		check(t, err)
		defer vm.Close()
		stop()

		// There is nothing to check before it can be used again.
		s, stop = open(t, nil, ssd(dir, 100*mib))
		if where(s)[d] == "" || len(s.tiers[0].old) > 0 {
			t.Errorf("after the start there are %v, to check: %v", where(s), s.tiers[0].old)
		}
		if got := files(t, dir); !slices.Equal(got, []string{name(d, true)}) {
			t.Errorf("after the start: %v", got)
		}
		if got, err := io.ReadAll(vm); err != nil || !bytes.Equal(got, b) {
			t.Errorf("a VM reads %d bytes, %v", len(got), err)
		}
		// A blob that is pinned and deleted leaves none of its names behind.
		s.tiers[0].settling = true
		d = add(t, s, content(2, mib))
		_, release, err := s.Pin(t.Context(), d)
		check(t, err)
		s.settleAll(s.tiers[0])
		s.Delete(d)
		release()
		synctest.Wait()
		if got := files(t, dir); len(got) != 1 {
			t.Errorf("after deleting one: %v", got)
		}
		stop()

		// After a crash its content is checked first. Whoever needs it waits for that.
		good, bad := digestOf(b), digestOf(content(3, mib))
		check(t, os.Rename(filepath.Join(dir, name(good, true)), filepath.Join(dir, name(good, false))))
		check(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name(bad, false))), 0o700))
		check(t, os.WriteFile(filepath.Join(dir, name(bad, false)), make([]byte, mib), 0o600))
		s = newStore(Options{Log: slog.New(slog.DiscardHandler), Space: plenty})
		s.ctx = t.Context()
		one, err := s.openTier(t.Context(), ssd(dir, 100*mib))
		check(t, err)
		defer one.letGo()
		s.tiers = append(s.tiers, one)
		short, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if _, _, err := s.Pin(short, good); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("before it was checked: %v", err)
		}
		if _, _, err := s.Pin(t.Context(), d); !errors.Is(err, ErrNotFound) {
			t.Errorf("a blob that nobody has: %v", err)
		}
		go s.verify(one)
		if _, _, err := s.Pin(t.Context(), good); err != nil {
			t.Errorf("after it was checked: %v", err)
		}
		if _, _, err := s.Pin(t.Context(), bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("one whose content is wrong: %v", err)
		}
	})
}

func TestLeftoverThatComesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, b := t.TempDir(), content(1, 3000)
		file := filepath.Join(dir, name(digestOf(b), false))
		check(t, os.MkdirAll(filepath.Dir(file), 0o700))
		check(t, os.WriteFile(file, make([]byte, 3000), 0o600))
		var log bytes.Buffer
		s := newStore(Options{Tiers: []config.Tier{hdd(dir, 1<<30)}, Space: plenty})
		logTo(&log)(s)
		ctx, cancel := context.WithCancel(context.Background())
		defer func() { cancel(); <-s.closed }()
		check(t, s.start(ctx))
		// The old file may be read before or after the new one takes its place.
		add(t, s, b)
		synctest.Wait()
		if got, err := read(s, digestOf(b)); err != nil || !bytes.Equal(got, b) {
			t.Errorf("read %d bytes, %v", len(got), err)
		}
		if got := files(t, dir); !slices.Equal(got, []string{name(digestOf(b), true)}) || s.tiers[0].held != 0 {
			t.Errorf("files: %v, reserved: %d", got, s.tiers[0].held)
		}
	})
}

func TestNameThatIsTaken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, b := t.TempDir(), content(1, 3000)
		check(t, os.MkdirAll(filepath.Join(dir, name(digestOf(b), true), "what is this"), 0o700))
		var log bytes.Buffer
		s, _ := open(t, logTo(&log), ssd(dir, 1<<30))
		add(t, s, b)
		synctest.Wait()
		if !strings.Contains(log.String(), "could not make a blob permanent") {
			t.Errorf("logged: %s", &log)
		}
		if got, err := read(s, digestOf(b)); err != nil || !bytes.Equal(got, b) {
			t.Errorf("read %d bytes, %v", len(got), err)
		}
	})
}
