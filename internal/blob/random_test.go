package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"math/rand/v2"
	"os"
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
)

// consistent checks that the index, its sums and the files on the disks agree. It
// can only be used while nothing is going on.
func consistent(t *testing.T, s *Store) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tier := range s.tiers {
		var want []string
		var used int64
		var blobs int
		for _, b := range s.blobs {
			if p := b.on(tier); p != nil {
				want = append(want, p.names()...)
				used += b.size
				blobs++
			}
		}
		if d := cmp.Diff(want, files(t, tier.path), cmpopts.SortSlices(strings.Compare), cmpopts.EquateEmpty()); d != "" {
			t.Errorf("the index and the %s differ: %s", tier.kind(), d)
		}
		if tier.used != used || tier.blobs != blobs || tier.held != 0 || tier.unseen != 0 {
			t.Errorf("%s: %d blobs with %d bytes, held %d, unseen %d; but there are %d with %d bytes", tier.kind(), tier.blobs, tier.used, tier.held, tier.unseen, blobs, used)
		}
	}
	if len(s.transfers) > 0 {
		t.Errorf("%d transfers go on", len(s.transfers))
	}
}

// replica is what somebody knows who asks for changes from time to time.
type replica struct {
	seq   uint64
	blobs map[string]api.BlobState
}

func (r *replica) update(s *Store) {
	seq, blobs, removed, full := s.Changes(r.seq)
	if full {
		r.blobs = map[string]api.BlobState{}
	}
	for _, b := range blobs {
		r.blobs[b.Digest] = b
	}
	for _, d := range removed {
		delete(r.blobs, d)
	}
	r.seq = seq
}

// source hands out b in pieces of random size.
type source struct{ b []byte }

func (s *source) Read(p []byte) (int, error) {
	if len(s.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), 1+rand.IntN(200_000))], s.b)
	s.b = s.b[n:]
	return n, nil
}

func (s *source) Close() error { return nil }

func save(s *Store, b []byte) error {
	w, err := s.Create(int64(len(b)) * rand.Int64N(2)) // or unknown
	if err != nil {
		return err
	}
	defer w.Abort()
	half := rand.IntN(len(b) + 1)
	if _, err := w.WriteAt(b[half:], int64(half)); err != nil {
		return err
	}
	if _, err := w.WriteAt(b[:half], 0); err != nil {
		return err
	}
	_, err = w.Commit(int64(len(b)))
	return err
}

// TestAgainstModel does random things one after the other. There is room for
// everything, so it is known which blobs have to be there.
func TestAgainstModel(t *testing.T) {
	for range 3 {
		t.Run("", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tiers := []config.Tier{ssd(t.TempDir(), 1<<30), hdd(t.TempDir(), 1<<30)}
				var passed time.Duration
				var logged bytes.Buffer // wrong content from other machines
				tune := func(s *Store) {
					logTo(&logged)(s)
					s.now = func() time.Time { return time.Now().Add(passed) }
				}
				s, stop := open(t, tune, tiers...)
				var all [][]byte
				for i, size := range []int{0, 1, 5000, heldBack, heldBack + 1, mib - 1, mib, mib + 1, 2 * mib, 3*mib + 5} {
					all = append(all, content(uint64(i), size))
				}
				type held struct {
					f    *File
					want []byte
				}
				var (
					have     = map[string]bool{}
					pins     = map[string][]func(){}
					doomed   = map[string]bool{}
					kept     []held
					known    replica
					did      []string
					readsAll = func(f *File, want []byte) {
						t.Helper()
						if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, want) {
							t.Fatalf("read %d of %d bytes, %v", len(got), len(want), err)
						}
						check(t, f.Close())
					}
				)
				defer func() {
					if t.Failed() {
						t.Log(strings.Join(did, "\n"))
					}
				}()
				for range 150 {
					b := all[rand.IntN(len(all))]
					d := digestOf(b)
					op := []string{"save", "save", "read", "read", "keep open", "read kept", "delete", "pin", "unpin", "fetch", "bad fetch", "wait", "wait", "restart"}[rand.IntN(14)]
					did = append(did, op+" "+d[7:15])
					switch op {
					case "save":
						check(t, save(s, b))
						have[d] = true
						delete(doomed, d)
					case "read", "keep open":
						f, err := s.Open(d)
						if have[d] != (err == nil) || err != nil && !errors.Is(err, ErrNotFound) {
							t.Fatalf("Open = %v, but it is %v that the blob is there", err, have[d])
						}
						if err == nil && op == "read" {
							readsAll(f, b)
						} else if err == nil {
							kept = append(kept, held{f, b})
						}
					case "read kept":
						if len(kept) > 0 {
							readsAll(kept[0].f, kept[0].want)
							kept = kept[1:]
						}
					case "delete":
						s.Delete(d)
						if len(pins[d]) > 0 {
							doomed[d] = true
						} else {
							delete(have, d)
						}
					case "pin":
						path, release, err := s.Pin(t.Context(), d)
						if have[d] != (err == nil) {
							t.Fatalf("Pin = %v, but it is %v that the blob is there", err, have[d])
						}
						if err == nil {
							pins[d] = append(pins[d], release)
							if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, b) {
								t.Fatalf("pinned %d of %d bytes, %v", len(got), len(b), err)
							}
						}
					case "unpin":
						if n := len(pins[d]); n > 0 {
							pins[d][n-1]()
							if pins[d] = pins[d][:n-1]; n == 1 && doomed[d] {
								delete(have, d)
								delete(doomed, d)
							}
						}
					case "fetch", "bad fetch":
						from := bytes.Clone(b)
						if op == "bad fetch" {
							from = append(from[min(len(from), 1):], 1)
						}
						f, err := s.Fetch(t.Context(), d, int64(len(b)), func(context.Context) (io.ReadCloser, error) { return &source{from}, nil })
						if err == nil && (op == "fetch" || have[d]) {
							readsAll(f, b)
							have[d] = true
						} else if op == "fetch" || have[d] {
							t.Fatal(err)
						} else if err == nil {
							if _, err := io.ReadAll(f); !errors.Is(err, ErrDigest) {
								t.Fatalf("reading wrong content: %v", err)
							}
							check(t, f.Close())
						}
					case "wait":
						passed += rand.N(5 * 24 * time.Hour)
						s.tidy(t.Context())
					case "restart":
						stop()
						for _, x := range kept {
							check(t, x.f.Close())
						}
						kept = nil
						clear(pins)
						clear(doomed)
						s, stop = open(t, tune, tiers...)
						known = replica{}
					}
					synctest.Wait()
					consistent(t, s)
					if d := cmp.Diff(slices.Collect(maps.Keys(have)), slices.Collect(maps.Keys(where(s))), cmpopts.SortSlices(strings.Compare), cmpopts.EquateEmpty()); d != "" {
						t.Error(d)
					}
					if rand.IntN(3) == 0 {
						known.update(s)
						fresh := replica{}
						fresh.update(s)
						if d := cmp.Diff(fresh.blobs, known.blobs); d != "" {
							t.Errorf("the changes do not lead to what is there: %s", d)
						}
					}
					if t.Failed() {
						return
					}
				}
				for _, x := range kept {
					readsAll(x.f, x.want)
				}
			})
		})
	}
}

// TestAtTheSameTime does random things in parallel on disks that are too small.
// Blobs come and go, but whatever can be read has to be right.
func TestAtTheSameTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var passed atomic.Int64
		s, _ := open(t, func(s *Store) {
			s.now = func() time.Time { return time.Now().Add(time.Duration(passed.Load())) }
		}, ssd(t.TempDir(), 5*mib), ssd(t.TempDir(), 4*mib), hdd(t.TempDir(), 12*mib))
		var all [][]byte
		for i := range 24 {
			all = append(all, content(uint64(i), rand.IntN(2*mib)))
		}
		stop := make(chan struct{})
		var background, users sync.WaitGroup
		background.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					passed.Add(int64(rand.N(24 * time.Hour)))
					s.tidy(t.Context())
				}
			}
		})
		var known replica
		background.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					known.update(s)
				}
			}
		})
		var done [6]atomic.Int64
		for range 8 {
			users.Go(func() {
				for range 60 {
					b := all[rand.IntN(len(all))]
					d := digestOf(b)
					op := rand.IntN(6)
					var err error
					switch op {
					case 0:
						err = save(s, b)
					case 1, 2:
						var f *File
						if op == 1 {
							f, err = s.Open(d)
						} else {
							f, err = s.Fetch(t.Context(), d, int64(len(b)), func(context.Context) (io.ReadCloser, error) { return &source{b}, nil })
						}
						if err != nil {
							break
						}
						if rand.IntN(4) > 0 {
							var got []byte
							if got, err = io.ReadAll(f); err == nil && !bytes.Equal(got, b) {
								t.Errorf("read %d of %d bytes", len(got), len(b))
							}
						}
						check(t, f.Close())
					case 3:
						s.Delete(d)
					case 4:
						var release func()
						var path string
						if path, release, err = s.Pin(t.Context(), d); err == nil {
							for range 3 {
								if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, b) {
									t.Errorf("pinned %d of %d bytes, %v", len(got), len(b), err)
								}
							}
							release()
						}
					case 5:
						s.Tiers()
					}
					switch {
					case err == nil:
						done[op].Add(1)
					case !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrFull):
						t.Errorf("%d: %v", op, err)
					}
				}
			})
		}
		users.Wait()
		close(stop)
		background.Wait()
		synctest.Wait()
		consistent(t, s)
		known.update(s)
		fresh := replica{}
		fresh.update(s)
		if d := cmp.Diff(fresh.blobs, known.blobs); d != "" {
			t.Errorf("the changes do not lead to what is there: %s", d)
		}
		for i := range done {
			if done[i].Load() == 0 {
				t.Errorf("operation %d never worked", i)
			}
		}
		for i, tier := range s.Tiers() {
			if tier.Used > int64(s.o.Tiers[i].Max) {
				t.Errorf("%+v is too full", tier)
			}
		}
	})
}
