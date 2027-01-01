package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

func newInventoryCache(t *testing.T, srv *blockingInventoryServer) (*Cache, *blob.Store) {
	t.Helper()
	blobs, err := blob.Open(t.Context(), blob.Options{
		Tiers: []config.Tier{{Path: t.TempDir(), Kind: "ssd"}},
		Log:   slog.New(slog.DiscardHandler),
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	// Cancellation starts shutdown. Wait for background renames to finish
	// before TempDir removes the tier.
	t.Cleanup(func() { <-blobs.Done() })
	c := New(Options{Blobs: blobs, Server: srv, Log: slog.New(slog.DiscardHandler)})
	return c, blobs
}

func saveBlob(t *testing.T, blobs *blob.Store, data []byte) string {
	t.Helper()
	w, err := blobs.Create(int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	st, err := w.Commit(int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return st.Digest
}

type blockingInventoryServer struct {
	mu      sync.Mutex
	reports []api.InventoryRequest
	onDo    func(ctx context.Context, req api.InventoryRequest) (api.InventoryResponse, error)
}

func (s *blockingInventoryServer) Do(ctx context.Context, _, path string, in, out any) (bool, error) {
	if path != "/agent/v1/cache/inventory" {
		return false, fmt.Errorf("unexpected path %s", path)
	}
	req := in.(api.InventoryRequest)
	s.mu.Lock()
	s.reports = append(s.reports, req)
	fn := s.onDo
	s.mu.Unlock()
	var resp api.InventoryResponse
	if fn != nil {
		var err error
		resp, err = fn(ctx, req)
		if err != nil {
			return false, err
		}
	}
	if out != nil {
		*(out.(*api.InventoryResponse)) = resp
	}
	return true, nil
}

func TestInventoryStaleDeletePreservesResavedBlob(t *testing.T) {
	t.Parallel()

	t.Run("Run preserves blob re-saved while inventory response is in flight", func(t *testing.T) {
		t.Parallel()
		data := []byte("re-saved while inventory is in flight")
		digest := digestOf(data)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		srv := &blockingInventoryServer{
			onDo: func(ctx context.Context, req api.InventoryRequest) (api.InventoryResponse, error) {
				if req.Full && len(req.Blobs) == 1 {
					once.Do(func() { close(entered) })
					select {
					case <-release:
					case <-ctx.Done():
						return api.InventoryResponse{}, ctx.Err()
					}
					return api.InventoryResponse{Delete: []string{digest}}, nil
				}
				return api.InventoryResponse{}, nil
			},
		}
		m, blobs := newInventoryCache(t, srv)
		saveBlob(t, blobs, data)

		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for inventory request")
		}

		// Delete and re-save the same digest while the report is blocked.
		blobs.Delete(digest)
		saveBlob(t, blobs, data)
		close(release)

		stop()
		if err := <-done; err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if f, err := blobs.Open(digest); err != nil {
			t.Fatalf("re-saved blob was wrongly deleted by stale inventory response: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("Run preserves blob re-saved in place while inventory response is in flight", func(t *testing.T) {
		t.Parallel()
		data := []byte("re-saved in place while inventory is in flight")
		digest := digestOf(data)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		srv := &blockingInventoryServer{
			onDo: func(ctx context.Context, req api.InventoryRequest) (api.InventoryResponse, error) {
				if req.Full && len(req.Blobs) == 1 {
					once.Do(func() { close(entered) })
					select {
					case <-release:
					case <-ctx.Done():
						return api.InventoryResponse{}, ctx.Err()
					}
					return api.InventoryResponse{Delete: []string{digest}}, nil
				}
				return api.InventoryResponse{}, nil
			},
		}
		m, blobs := newInventoryCache(t, srv)
		saveBlob(t, blobs, data)

		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for inventory request")
		}

		// Re-save identical content without deleting first.
		saveBlob(t, blobs, data)
		close(release)

		stop()
		if err := <-done; err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if f, err := blobs.Open(digest); err != nil {
			t.Fatalf("in-place re-saved blob was wrongly deleted by stale inventory response: %v", err)
		} else {
			f.Close()
		}
	})

	t.Run("untouched blob returned as unused is still deleted", func(t *testing.T) {
		t.Parallel()
		data := []byte("genuinely unused")
		digest := digestOf(data)
		srv := &blockingInventoryServer{
			onDo: func(context.Context, api.InventoryRequest) (api.InventoryResponse, error) {
				return api.InventoryResponse{Delete: []string{digest}}, nil
			},
		}
		m, blobs := newInventoryCache(t, srv)
		saveBlob(t, blobs, data)

		if err := m.report(t.Context(), api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: digest, Size: int64(len(data)), Tier: "ssd"}}}); err != nil {
			t.Fatalf("report failed: %v", err)
		}
		if _, err := blobs.Open(digest); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("untouched unused blob was not deleted: %v", err)
		}
	})
}

func TestInventoryChunkSizeAndFullSemantics(t *testing.T) {
	t.Parallel()

	t.Run("100k full inventory stays small per request and covers full keyspace", func(t *testing.T) {
		t.Parallel()
		const total = 100_000
		const maxWireBytes = 512 << 10
		srv := &blockingInventoryServer{}
		m, _ := newInventoryCache(t, srv)

		blobs := make([]api.BlobState, total)
		for i := range blobs {
			blobs[i] = api.BlobState{
				Digest: fmt.Sprintf("sha256:%064x", total-1-i),
				Size:   math.MaxInt64,
				Tier:   "ssd",
			}
		}
		if err := m.report(t.Context(), api.InventoryRequest{Full: true, Blobs: blobs}); err != nil {
			t.Fatalf("report failed: %v", err)
		}
		if len(srv.reports) != (total+maxReport-1)/maxReport {
			t.Fatalf("got %d parts, want %d", len(srv.reports), (total+maxReport-1)/maxReport)
		}
		var from string
		seen := 0
		for i, r := range srv.reports {
			if !r.Full {
				t.Fatalf("part %d lost Full=true", i)
			}
			if len(r.Blobs) > maxReport {
				t.Fatalf("part %d has %d blobs > maxReport %d", i, len(r.Blobs), maxReport)
			}
			if r.From != from {
				t.Fatalf("part %d From=%q, want %q", i, r.From, from)
			}
			isLast := i == len(srv.reports)-1
			if (r.To == "") != isLast {
				t.Fatalf("part %d To=%q isLast=%v", i, r.To, isLast)
			}
			wire, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if len(wire) > maxWireBytes {
				t.Fatalf("part %d wire size %d exceeds %d bytes", i, len(wire), maxWireBytes)
			}
			for j, b := range r.Blobs {
				if b.Digest < r.From || (r.To != "" && b.Digest >= r.To) {
					t.Fatalf("part %d blob %d digest %q outside [%q, %q)", i, j, b.Digest, r.From, r.To)
				}
				seen++
			}
			from = r.To
		}
		if seen != total {
			t.Fatalf("reported %d blobs, want %d", seen, total)
		}
	})

	t.Run("mid-stream failure stops without claiming empty rest", func(t *testing.T) {
		t.Parallel()
		calls := 0
		srv := &blockingInventoryServer{
			onDo: func(context.Context, api.InventoryRequest) (api.InventoryResponse, error) {
				calls++
				if calls == 2 {
					return api.InventoryResponse{}, context.DeadlineExceeded
				}
				return api.InventoryResponse{}, nil
			},
		}
		m, _ := newInventoryCache(t, srv)
		blobs := make([]api.BlobState, 2*maxReport+10)
		for i := range blobs {
			blobs[i] = api.BlobState{Digest: fmt.Sprintf("sha256:%064x", i), Size: 1, Tier: "ssd"}
		}
		err := m.report(t.Context(), api.InventoryRequest{Full: true, Blobs: blobs})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got error %v, want DeadlineExceeded", err)
		}
		if len(srv.reports) != 2 {
			t.Fatalf("got %d requests after failure, want 2", len(srv.reports))
		}
		if srv.reports[0].To == "" || srv.reports[1].To == "" {
			t.Fatalf("partial batch had open-ended To: part0=%q part1=%q", srv.reports[0].To, srv.reports[1].To)
		}
	})

	t.Run("duplicate digests in full report keep last entry without splitting across boundary", func(t *testing.T) {
		t.Parallel()
		srv := &blockingInventoryServer{}
		m, _ := newInventoryCache(t, srv)
		dup := fmt.Sprintf("sha256:%064x", maxReport-1)
		blobs := make([]api.BlobState, 0, maxReport+2)
		for i := range maxReport {
			blobs = append(blobs, api.BlobState{Digest: fmt.Sprintf("sha256:%064x", i), Size: 1, Tier: "ssd"})
		}
		blobs = append(blobs,
			api.BlobState{Digest: dup, Size: 2, Tier: "hdd"},
			api.BlobState{Digest: fmt.Sprintf("sha256:%064x", maxReport), Size: 1, Tier: "ssd"},
		)
		if err := m.report(t.Context(), api.InventoryRequest{Full: true, Blobs: blobs}); err != nil {
			t.Fatalf("report failed: %v", err)
		}
		if len(srv.reports) != 2 {
			t.Fatalf("got %d parts, want 2", len(srv.reports))
		}
		last := srv.reports[0].Blobs[len(srv.reports[0].Blobs)-1]
		if last.Digest != dup || last.Size != 2 || last.Tier != "hdd" {
			t.Fatalf("unexpected deduplicated entry: %+v", last)
		}
		if srv.reports[1].From <= dup {
			t.Fatalf("duplicate digest crossed boundary: part1.From=%q <= dup=%q", srv.reports[1].From, dup)
		}
	})

	t.Run("large delta chunks both blobs and removed", func(t *testing.T) {
		t.Parallel()
		srv := &blockingInventoryServer{}
		m, _ := newInventoryCache(t, srv)
		blobs := make([]api.BlobState, maxReport+500)
		removed := make([]string, maxReport+300)
		for i := range blobs {
			blobs[i] = api.BlobState{Digest: fmt.Sprintf("sha256:%064x", i), Size: 1, Tier: "ssd"}
		}
		for i := range removed {
			removed[i] = fmt.Sprintf("sha256:%064x", i+len(blobs))
		}
		if err := m.report(t.Context(), api.InventoryRequest{Blobs: blobs, Removed: removed}); err != nil {
			t.Fatalf("report failed: %v", err)
		}
		var gotBlobs int
		var gotRemoved []string
		for i, r := range srv.reports {
			if r.Full {
				t.Fatalf("delta part %d had Full=true", i)
			}
			if n := len(r.Blobs) + len(r.Removed); n > maxReport {
				t.Fatalf("delta part %d has %d items > maxReport %d", i, n, maxReport)
			}
			gotBlobs += len(r.Blobs)
			gotRemoved = append(gotRemoved, r.Removed...)
		}
		if gotBlobs != len(blobs) {
			t.Fatalf("got %d blobs, want %d", gotBlobs, len(blobs))
		}
		if !slices.Equal(gotRemoved, removed) {
			t.Fatalf("removed mismatch: got %d, want %d", len(gotRemoved), len(removed))
		}
	})
}
