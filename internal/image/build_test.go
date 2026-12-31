package image

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/vm"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBuildRejectsOversizeBeforeConvert(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
		t.Fatal(err)
	}
	// Valid standalone QCOW2 declaring a 65 GiB virtual disk.
	tmp := t.TempDir()
	raw := filepath.Join(tmp, "small.raw")
	head := make([]byte, 512)
	head[510], head[511] = 0x55, 0xaa
	if err := os.WriteFile(raw, head, 0o600); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(tmp, "big.qcow2")
	if err := disk.Convert(t.Context(), bigPath, disk.QCOW2, raw); err != nil {
		t.Fatal(err)
	}
	if err := disk.Grow(bigPath, (diskGiB+1)<<30); err != nil {
		t.Fatal(err)
	}
	qcow, err := os.ReadFile(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	x.files["/debian/big.qcow2"] = qcow
	x.files["/debian/SHA256SUMS"] = fmt.Appendf(nil, "%x *big.qcow2\n", sha256.Sum256(qcow))
	called := false
	x.initManager()
	x.SetBuilder(builder(func(context.Context, vm.Build) error {
		called = true
		return nil
	}), func() api.Resources { return x.room })

	order := api.ImageSpec{
		Name: "linux", Platform: linuxX64,
		Build: &api.ImageBuild{ID: "img-big", Source: x.web.URL + "/debian/big.qcow2"},
	}
	_, _, err = x.make(t.Context(), order)
	if err == nil || !strings.Contains(err.Error(), "at most 64 GiB") {
		t.Fatalf("expected oversize error before convert, got: %v", err)
	}
	if called {
		t.Error("builder should not have been called")
	}
}

func TestBuildSpaceChecksAndCleanupBeforeStore(t *testing.T) {
	t.Parallel()
	const total = int64(1 << 40)
	reserve := hostinfo.DiskReserve(total)

	t.Run("pre-convert space check", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		order := x.cloud("img-preconvert")
		base := x.web.Client().Transport
		x.Manager = New(Options{
			Dir: x.dir, Blobs: x.blobs, Bring: x.fetchFrom, Server: x, Log: slog.New(slog.DiscardHandler),
			HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(r)
				if strings.HasSuffix(r.URL.Path, "/cloud.img") {
					// Simulate download filling disk below spaceOverhead.
					x.free.Store(reserve + spaceOverhead/2)
				}
				return resp, err
			})},
		})
		x.SetBuilder(builder(func(context.Context, vm.Build) error {
			t.Error("builder should not run")
			return nil
		}), func() api.Resources { return x.room })

		_, _, err := x.make(t.Context(), order)
		if !errors.Is(err, blob.ErrFull) {
			t.Fatalf("expected ErrFull before convert, got: %v", err)
		}
	})

	t.Run("pre-install space check", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		order := x.cloud("img-preinstall")
		var checks atomic.Int32
		blobs, err := blob.Open(t.Context(), blob.Options{
			Tiers: []config.Tier{{Path: t.TempDir()}}, Log: slog.New(slog.DiscardHandler),
			Space: func(string) (hostinfo.Disk, error) {
				n := checks.Add(1)
				if n >= 3 { // 1: initial workSpace, 2: pre-convert, 3: pre-install
					return hostinfo.Disk{Total: total, Free: reserve + installSpace - 1}, nil
				}
				return hostinfo.Disk{Total: total, Free: total}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { <-blobs.Done() })
		x.blobs = blobs
		x.initManager()
		x.SetBuilder(builder(func(context.Context, vm.Build) error {
			t.Error("builder should not run")
			return nil
		}), func() api.Resources { return x.room })

		_, _, err = x.make(t.Context(), order)
		if !errors.Is(err, blob.ErrFull) || !strings.Contains(err.Error(), "16GiB") {
			t.Fatalf("expected ErrFull for installSpace, got: %v", err)
		}
	})

	t.Run("pre-repack space check", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		order := x.cloud("img-prerepack")
		x.initManager()
		x.SetBuilder(builder(func(_ context.Context, b vm.Build) error {
			if err := installs(b); err != nil {
				return err
			}
			// Drop free space below spaceOverhead before repacking.
			x.free.Store(reserve + spaceOverhead/2)
			return nil
		}), func() api.Resources { return x.room })

		_, _, err := x.make(t.Context(), order)
		if !errors.Is(err, blob.ErrFull) {
			t.Fatalf("expected ErrFull before repack, got: %v", err)
		}
	})

	t.Run("removes root seed console before store", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		order := x.cloud("img-cleanup")
		var sawBuildDir atomic.Bool
		var leftNames []string
		blobs, err := blob.Open(t.Context(), blob.Options{
			Tiers: []config.Tier{{Path: t.TempDir()}}, Log: slog.New(slog.DiscardHandler),
			Space: func(string) (hostinfo.Disk, error) {
				entries, _ := os.ReadDir(filepath.Join(x.dir, workDir))
				for _, e := range entries {
					if strings.HasPrefix(e.Name(), "build-") {
						sub, _ := os.ReadDir(filepath.Join(x.dir, workDir, e.Name()))
						var names []string
						for _, s := range sub {
							names = append(names, s.Name())
						}
						if slices.Contains(names, "packed.qcow2") &&
							!slices.Contains(names, "disk.qcow2") &&
							!slices.Contains(names, "seed.iso") &&
							!slices.Contains(names, "console.log") {
							sawBuildDir.Store(true)
						}
						leftNames = names
					}
				}
				return hostinfo.Disk{Total: total, Free: total}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { <-blobs.Done() })
		x.blobs = blobs
		x.initManager()
		x.SetBuilder(builder(func(_ context.Context, b vm.Build) error { return installs(b) }), func() api.Resources { return x.room })

		_, release, err := x.make(t.Context(), order)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if !sawBuildDir.Load() {
			t.Fatalf("expected disk.qcow2, seed.iso, and console.log removed before store, last seen: %v", leftNames)
		}
	})
}

func TestDownloadSHA512AndValidation(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.initManager()
	data := []byte("debian cloud image bytes")
	sum512 := sha512.Sum512(data)
	want := fmt.Sprintf("sha512:%x", sum512)
	x.files["/bookworm/debian.qcow2"] = data
	// Uppercase hex must be accepted and normalized to lowercase.
	x.files["/bookworm/SHA512SUMS"] = fmt.Appendf(nil, "%X  debian.qcow2\n", sum512)

	dst := filepath.Join(t.TempDir(), "debian.qcow2")
	got, err := x.download(t.Context(), x.web.URL+"/bookworm/debian.qcow2", dst)
	if err != nil {
		t.Fatal(err)
	}
	if got != want || len(got) != len("sha512:")+128 {
		t.Fatalf("got %q (len %d), want %q (len %d)", got, len(got), want, len(want))
	}

	// Non-hex checksum entry of correct length must be rejected before downloading image.
	var imgHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad/SHA256SUMS":
			fmt.Fprintln(w, strings.Repeat("z", 64)+"  img.qcow2")
		case "/bad/img.qcow2":
			imgHits.Add(1)
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	x.o.HTTP = srv.Client()
	if _, err := x.download(t.Context(), srv.URL+"/bad/img.qcow2", filepath.Join(t.TempDir(), "bad")); err == nil {
		t.Fatal("expected error for non-hex checksum")
	}
	if imgHits.Load() != 0 {
		t.Fatalf("image should not be downloaded when checksum entry is non-hex, got %d hits", imgHits.Load())
	}
}

func TestOpenRejectsHTTPIntermediateRedirect(t *testing.T) {
	t.Parallel()
	var httpHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		http.Redirect(w, r, "https://example.invalid/final", http.StatusFound)
	}))
	defer plain.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/hop", http.StatusFound)
	}))
	defer tlsSrv.Close()

	x := newMachine(t)
	x.initManager()
	x.o.HTTP = tlsSrv.Client()
	u, err := url.Parse(tlsSrv.URL + "/start")
	if err != nil {
		t.Fatal(err)
	}
	_, err = x.open(t.Context(), u.String())
	if err == nil || !strings.Contains(err.Error(), "not https") {
		t.Fatalf("expected non-https redirect error, got: %v", err)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("plain HTTP hop should never be requested, got %d hits", httpHits.Load())
	}
}

func TestBuildRejectsInvalidID(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	order := x.cloud("img-1\nlocal-hostname: evil")
	x.initManager()
	x.SetBuilder(builder(func(context.Context, vm.Build) error {
		t.Error("builder should not run")
		return nil
	}), func() api.Resources { return x.room })

	_, _, err := x.make(t.Context(), order)
	if err == nil || !strings.Contains(err.Error(), "invalid ID") {
		t.Fatalf("expected invalid ID error, got: %v", err)
	}
}

func TestBuildValidatesAndBoundsConversion(t *testing.T) {
	t.Parallel()
	const total = int64(1 << 40)
	reserve := hostinfo.DiskReserve(total)

	makeCompressedQCOW2 := func(t *testing.T, sizeBytes int64) []byte {
		t.Helper()
		tmp := t.TempDir()
		raw := filepath.Join(tmp, "rep.raw")
		// Repeating non-zero bytes compress tightly while expanding to sizeBytes.
		buf := make([]byte, sizeBytes)
		for i := 0; i < len(buf); i += 64 << 10 {
			buf[i] = byte(i>>16) + 1
			buf[i+1] = 0x55
		}
		if err := os.WriteFile(raw, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		qcow := filepath.Join(tmp, "comp.qcow2")
		if err := disk.Convert(t.Context(), qcow, disk.QCOW2, raw); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(qcow)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("rejects corrupt standalone QCOW2 via Validate", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		raw := filepath.Join(tmp, "disk.raw")
		data := make([]byte, 1<<20)
		data[0], data[510], data[511] = 1, 0x55, 0xaa
		if err := os.WriteFile(raw, data, 0o600); err != nil {
			t.Fatal(err)
		}
		qcow := filepath.Join(tmp, "good.qcow2")
		if err := disk.Convert(t.Context(), qcow, disk.QCOW2, raw); err != nil {
			t.Fatal(err)
		}
		qb, err := os.ReadFile(qcow)
		if err != nil {
			t.Fatal(err)
		}
		const pieceSize = 64 << 10
		l2At := int(uint64(qb[pieceSize])<<56|uint64(qb[pieceSize+1])<<48|uint64(qb[pieceSize+2])<<40|uint64(qb[pieceSize+3])<<32|
			uint64(qb[pieceSize+4])<<24|uint64(qb[pieceSize+5])<<16|uint64(qb[pieceSize+6])<<8|uint64(qb[pieceSize+7])) & 0x00fffffffffffe00
		bad := append([]byte(nil), qb[:l2At+pieceSize]...)
		// Point L2 entry 0 past EOF.
		past := uint64(len(qb))
		bad[l2At+0] = byte(past >> 56)
		bad[l2At+1] = byte(past >> 48)
		bad[l2At+2] = byte(past >> 40)
		bad[l2At+3] = byte(past >> 32)
		bad[l2At+4] = byte(past >> 24)
		bad[l2At+5] = byte(past >> 16)
		bad[l2At+6] = byte(past >> 8)
		bad[l2At+7] = byte(past)

		x.files["/debian/bad.qcow2"] = bad
		x.files["/debian/SHA256SUMS"] = fmt.Appendf(nil, "%x *bad.qcow2\n", sha256.Sum256(bad))
		x.initManager()
		x.SetBuilder(builder(func(context.Context, vm.Build) error {
			t.Error("builder should not run for corrupt QCOW2")
			return nil
		}), func() api.Resources { return x.room })

		order := api.ImageSpec{
			Name: "linux", Platform: linuxX64,
			Build: &api.ImageBuild{ID: "img-bad", Source: x.web.URL + "/debian/bad.qcow2"},
		}
		_, _, err = x.make(t.Context(), order)
		if err == nil || !strings.Contains(err.Error(), "ends too early") {
			t.Fatalf("expected Validate error, got: %v", err)
		}
	})

	t.Run("stops source conversion via CheckSpace", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		// Raw disk (2 MiB) converts to QCOW2 (2 MiB + metadata).
		// Drop free space right after the pre-convert check (which only saw
		// srcInfo.Size()+64MiB on a 1 TiB disk) using a custom Space func.
		src := make([]byte, 2<<20)
		for i := range src {
			src[i] = byte(i*13 + 7)
		}
		x.files["/debian/src.raw"] = src
		x.files["/debian/SHA256SUMS"] = fmt.Appendf(nil, "%x *src.raw\n", sha256.Sum256(src))
		var checks atomic.Int32
		blobs, err := blob.Open(t.Context(), blob.Options{
			Tiers: []config.Tier{{Path: t.TempDir()}}, Log: slog.New(slog.DiscardHandler),
			Space: func(string) (hostinfo.Disk, error) {
				n := checks.Add(1)
				if n >= 3 { // 1: workSpace, 2: pre-convert, 3: ConvertWithOptions CheckSpace
					return hostinfo.Disk{Total: total, Free: reserve + (1 << 20)}, nil
				}
				return hostinfo.Disk{Total: total, Free: total}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { <-blobs.Done() })
		x.blobs = blobs
		x.initManager()
		x.SetBuilder(builder(func(context.Context, vm.Build) error {
			t.Error("builder should not run when conversion hits CheckSpace")
			return nil
		}), func() api.Resources { return x.room })

		order := api.ImageSpec{
			Name: "linux", Platform: linuxX64,
			Build: &api.ImageBuild{ID: "img-full-src", Source: x.web.URL + "/debian/src.raw"},
		}
		_, _, err = x.make(t.Context(), order)
		if !errors.Is(err, blob.ErrFull) {
			t.Fatalf("expected ErrFull from ConvertWithOptions CheckSpace, got: %v", err)
		}
	})

	t.Run("stops packing conversion via CheckSpace", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		if err := os.MkdirAll(filepath.Join(x.dir, workDir), 0o700); err != nil {
			t.Fatal(err)
		}
		qcow := makeCompressedQCOW2(t, 2<<20)
		x.files["/debian/good.qcow2"] = qcow
		x.files["/debian/SHA256SUMS"] = fmt.Appendf(nil, "%x *good.qcow2\n", sha256.Sum256(qcow))
		var packing atomic.Bool
		var packChecks atomic.Int32
		blobs, err := blob.Open(t.Context(), blob.Options{
			Tiers: []config.Tier{{Path: t.TempDir()}}, Log: slog.New(slog.DiscardHandler),
			Space: func(string) (hostinfo.Disk, error) {
				if packing.Load() {
					n := packChecks.Add(1)
					if n >= 2 { // 1: pre-repack, 2: packing ConvertWithOptions CheckSpace
						return hostinfo.Disk{Total: total, Free: reserve + (1 << 20)}, nil
					}
				}
				return hostinfo.Disk{Total: total, Free: total}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { <-blobs.Done() })
		x.blobs = blobs
		x.initManager()
		x.SetBuilder(builder(func(_ context.Context, b vm.Build) error {
			if err := installs(b); err != nil {
				return err
			}
			packing.Store(true)
			return nil
		}), func() api.Resources { return x.room })

		order := api.ImageSpec{
			Name: "linux", Platform: linuxX64,
			Build: &api.ImageBuild{ID: "img-full-pack", Source: x.web.URL + "/debian/good.qcow2"},
		}
		_, _, err = x.make(t.Context(), order)
		if !errors.Is(err, blob.ErrFull) {
			t.Fatalf("expected ErrFull from packing ConvertWithOptions CheckSpace, got: %v", err)
		}
	})
}
