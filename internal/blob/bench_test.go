package blob

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const benchSize = 512 << 20

// BenchmarkWrite saves blobs of 512 MiB like a cache upload does, with the hash
// but without waiting for the disk.
func BenchmarkWrite(b *testing.B) {
	for _, c := range []struct {
		name    string
		writers int
		piece   int64
	}{
		{"1 writer", 1, 1 << 20},
		{"4 writers", 4, 1 << 20},
		{"4 writers, 32 KiB", 4, 32 << 10},
	} {
		b.Run(c.name, func(b *testing.B) {
			s, _ := open(b, nil, ssd(b.TempDir(), 3*benchSize))
			b.SetBytes(benchSize)
			for i := range b.N {
				piece := content(uint64(i), int(c.piece))
				w, err := s.Create(benchSize)
				check(b, err)
				var next atomic.Int64
				var wg sync.WaitGroup
				for range c.writers {
					wg.Go(func() {
						// Like the blocks of an upload, each writer has 32 MiB at a time.
						for {
							off := (next.Add(1) - 1) * (32 << 20)
							if off >= benchSize {
								return
							}
							for end := off + 32<<20; off < end; off += c.piece {
								if _, err := w.WriteAt(piece, off); err != nil {
									b.Error(err)
									return
								}
							}
						}
					})
				}
				wg.Wait()
				state, err := w.Commit(benchSize)
				check(b, err)
				b.StopTimer()
				s.Delete(state.Digest)
				b.StartTimer()
			}
		})
	}
}

// BenchmarkServe sends a blob over HTTP on the loopback, as another machine or a
// guest would get it, and once without the kernel's help for comparison.
func BenchmarkServe(b *testing.B) {
	for _, c := range []struct {
		name string
		wrap func(f *File) io.ReadSeeker
	}{
		{"sendfile", func(f *File) io.ReadSeeker { return f }},
		{"copying", func(f *File) io.ReadSeeker { return struct{ io.ReadSeeker }{f} }},
	} {
		b.Run(c.name, func(b *testing.B) {
			s, _ := open(b, nil, ssd(b.TempDir(), 3*benchSize))
			d := add(b, s, content(1, benchSize))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f, err := s.Open(d)
				if err != nil {
					http.Error(w, err.Error(), http.StatusNotFound)
					return
				}
				defer f.Close()
				w.Header().Set("Content-Type", "application/octet-stream")
				http.ServeContent(w, r, "", time.Time{}, c.wrap(f))
			}))
			defer server.Close()
			b.SetBytes(benchSize)
			buf := make([]byte, 1<<20)
			for range b.N {
				resp, err := server.Client().Get(server.URL)
				check(b, err)
				n, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, resp.Body, buf)
				check(b, err)
				check(b, resp.Body.Close())
				if n != benchSize {
					b.Fatalf("got %d bytes", n)
				}
			}
		})
	}
}
