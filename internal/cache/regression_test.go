package cache

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// TestAzureDuplicateBlockOverwrite verifies B-H20: duplicate Put Block requests
// with the same ID and size must apply last-complete-write-wins without keeping
// stale bytes or mixing partial bytes.
func TestAzureDuplicateBlockOverwrite(t *testing.T) {
	t.Parallel()
	const size = 100 << 10
	aData := bytes.Repeat([]byte("A"), size)
	bData := bytes.Repeat([]byte("B"), size)
	cData := bytes.Repeat([]byte("C"), size)

	t.Run("overwrite completed block", func(t *testing.T) {
		t.Parallel()
		m := newMachine(t, newServer(), nil)
		addr := m.create("k")
		if st := m.putBlock(addr, jsBlockID(0), aData); st != http.StatusCreated {
			t.Fatal(st)
		}
		if st := m.putBlock(addr, jsBlockID(0), bData); st != http.StatusCreated {
			t.Fatal(st)
		}
		if st, body := m.putList(addr, jsBlockID(0)); st != http.StatusCreated {
			t.Fatalf("%d %s", st, body)
		}
		if a := m.finalize("k", size); !a.OK {
			t.Fatal(a.Message)
		}
		equal(t, "restored", m.restore("k"), bData)
		v := m.vm(guestVM)
		v.mu.Lock()
		defer v.mu.Unlock()
		if len(v.room) != 0 || len(v.extra) != 0 || v.blocks != 0 {
			t.Errorf("leaked room=%v extra=%v blocks=%d", v.room, v.extra, v.blocks)
		}
	})

	t.Run("overwrite partial block without mixing bytes", func(t *testing.T) {
		t.Parallel()
		m := newMachine(t, newServer(), nil)
		addr := m.create("k")
		m.putPart(addr, jsBlockID(0), aData[:30_000], size)
		eventually(t, "partial block finished", func() bool {
			u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
			u.mu.Lock()
			defer u.mu.Unlock()
			return len(u.blocks) == 1 && u.busy == 0
		})
		if st := m.putBlock(addr, jsBlockID(0), bData); st != http.StatusCreated {
			t.Fatal(st)
		}
		if st, body := m.putList(addr, jsBlockID(0)); st != http.StatusCreated {
			t.Fatalf("%d %s", st, body)
		}
		if a := m.finalize("k", size); !a.OK {
			t.Fatal(a.Message)
		}
		equal(t, "restored", m.restore("k"), bData)
	})

	t.Run("failed duplicate does not corrupt existing block", func(t *testing.T) {
		t.Parallel()
		m := newMachine(t, newServer(), nil)
		addr := m.create("k")
		if st := m.putBlock(addr, jsBlockID(0), aData); st != http.StatusCreated {
			t.Fatal(st)
		}
		conn := m.begin(addr, jsBlockID(0), cData[:40_000], size)
		eventually(t, "failed duplicate started", func() bool {
			u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
			u.mu.Lock()
			defer u.mu.Unlock()
			return u.busy == 1
		})
		conn.Close()
		eventually(t, "failed duplicate ended", func() bool {
			u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
			u.mu.Lock()
			defer u.mu.Unlock()
			return u.busy == 0
		})
		if st, body := m.putList(addr, jsBlockID(0)); st != http.StatusCreated {
			t.Fatalf("%d %s", st, body)
		}
		if a := m.finalize("k", size); !a.OK {
			t.Fatal(a.Message)
		}
		equal(t, "restored", m.restore("k"), aData)
	})

	t.Run("multiple overwrites and repeated block list", func(t *testing.T) {
		t.Parallel()
		m := newMachine(t, newServer(), nil)
		addr := m.create("k")
		for _, payload := range [][]byte{aData, bData, cData} {
			if st := m.putBlock(addr, jsBlockID(0), payload); st != http.StatusCreated {
				t.Fatal(st)
			}
		}
		if st, body := m.putList(addr, jsBlockID(0), jsBlockID(0)); st != http.StatusCreated {
			t.Fatalf("%d %s", st, body)
		}
		if a := m.finalize("k", 2*size); !a.OK {
			t.Fatal(a.Message)
		}
		equal(t, "restored", m.restore("k"), append(bytes.Clone(cData), cData...))
	})

	t.Run("concurrent overwrite has no torn bytes", func(t *testing.T) {
		t.Parallel()
		m := newMachine(t, newServer(), nil)
		addr := m.create("k")
		var wg sync.WaitGroup
		for _, payload := range [][]byte{aData, bData, cData} {
			wg.Go(func() {
				if st := m.putBlock(addr, jsBlockID(0), payload); st != http.StatusCreated {
					t.Errorf("putBlock: %d", st)
				}
			})
		}
		wg.Wait()
		if st, body := m.putList(addr, jsBlockID(0)); st != http.StatusCreated {
			t.Fatalf("%d %s", st, body)
		}
		if a := m.finalize("k", size); !a.OK {
			t.Fatal(a.Message)
		}
		got := m.restore("k")
		if !bytes.Equal(got, aData) && !bytes.Equal(got, bData) && !bytes.Equal(got, cData) {
			t.Fatalf("concurrent duplicate produced mixed content (%d bytes)", len(got))
		}
	})

	t.Run("duplicate single block allowed at max entry size", func(t *testing.T) {
		t.Parallel()
		const mib = 1 << 20
		s := newServer()
		s.max = 20 * mib
		m := newMachineWith(t, s, nil, config.Tier{Kind: "ssd", Max: 100 * mib})
		addr := m.create("big")
		first := bytes.Repeat([]byte("X"), 20*mib)
		second := bytes.Repeat([]byte("Y"), 20*mib)
		if st := m.putBlock(addr, jsBlockID(0), first); st != http.StatusCreated {
			t.Fatal(st)
		}
		if st := m.putBlock(addr, jsBlockID(0), second); st != http.StatusCreated {
			t.Fatal(st)
		}
		if st, body := m.putList(addr, jsBlockID(0)); st != http.StatusCreated {
			t.Fatalf("%d %s", st, body)
		}
		if a := m.finalize("big", len(second)); !a.OK {
			t.Fatal(a.Message)
		}
		equal(t, "restored", m.restore("big"), second)
		v := m.vm(guestVM)
		v.mu.Lock()
		defer v.mu.Unlock()
		if len(v.room) != 0 || len(v.extra) != 0 {
			t.Errorf("leaked room=%v extra=%v", v.room, v.extra)
		}
	})

	t.Run("duplicate retry keeps extra budget separate from room", func(t *testing.T) {
		t.Parallel()
		const mib = 1 << 20
		s := newServer()
		s.max = 20 * mib
		m := newMachineWith(t, s, nil, config.Tier{Kind: "ssd", Max: 100 * mib})
		const most = 25 * mib

		addrA := m.create("a")
		aFirst := bytes.Repeat([]byte("A"), 20*mib)
		aSecond := bytes.Repeat([]byte("B"), 20*mib)
		if st := m.putBlock(addrA, jsBlockID(0), aFirst); st != http.StatusCreated {
			t.Fatal(st)
		}

		// Hold a 20 MiB duplicate retry in flight on upload A.
		conn := m.begin(addrA, jsBlockID(0), aSecond[:10*mib], len(aSecond))
		defer conn.Close()
		v := m.vm(guestVM)
		eventually(t, "duplicate retry in flight", func() bool {
			v.mu.Lock()
			defer v.mu.Unlock()
			return v.extra[""] == 20*mib
		})
		v.mu.Lock()
		roomDuring, extraDuring := v.room[""], v.extra[""]
		v.mu.Unlock()
		if roomDuring != 20*mib || extraDuring != 20*mib {
			t.Fatalf("during retry: room=%d extra=%d, want 20MiB each", roomDuring, extraDuring)
		}

		// Concurrent upload B using the remaining 5 MiB of room must succeed.
		addrB := m.create("b")
		bFirst := bytes.Repeat([]byte("C"), 5*mib)
		bSecond := bytes.Repeat([]byte("D"), 5*mib)
		if st := m.putBlock(addrB, jsBlockID(0), bFirst); st != http.StatusCreated {
			t.Fatalf("concurrent upload B rejected: %d", st)
		}
		v.mu.Lock()
		roomWithB, extraWithB := v.room[""], v.extra[""]
		v.mu.Unlock()
		if roomWithB != most || extraWithB != 20*mib {
			t.Fatalf("with B: room=%d extra=%d, want room=%d extra=%d", roomWithB, extraWithB, most, 20*mib)
		}

		// Strict room ceiling is still enforced.
		addrC := m.create("c")
		if st := m.putBlock(addrC, jsBlockID(0), []byte("x")); st != http.StatusBadRequest {
			t.Fatalf("upload C above room ceiling: got %d, want 400", st)
		}

		// Strict extra ceiling is still enforced.
		uB := client{vm: v, kind: api.CacheActions}.find("b", "v")
		if err := uB.occupyExtra(m.blobs, 5*mib+1); err == nil {
			uB.releaseExtra(5*mib + 1)
			t.Fatal("occupyExtra exceeded ceiling")
		}
		// A 5 MiB duplicate retry on B fits exactly in the remaining extra budget.
		if st := m.putBlock(addrB, jsBlockID(0), bSecond); st != http.StatusCreated {
			t.Fatalf("duplicate retry on B within extra ceiling: %d", st)
		}

		// Finish upload A's duplicate retry and finalize both A and B.
		if _, err := conn.Write(aSecond[10*mib:]); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("reading duplicate retry response: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("duplicate retry status: %d", resp.StatusCode)
		}
		for _, tc := range []struct {
			key, addr string
			want      []byte
		}{{"a", addrA, aSecond}, {"b", addrB, bSecond}} {
			if st, body := m.putList(tc.addr, jsBlockID(0)); st != http.StatusCreated {
				t.Fatalf("%s blocklist: %d %s", tc.key, st, body)
			}
			if a := m.finalize(tc.key, len(tc.want)); !a.OK {
				t.Fatalf("%s finalize: %s", tc.key, a.Message)
			}
			equal(t, tc.key, m.restore(tc.key), tc.want)
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		if len(v.room) != 0 || len(v.extra) != 0 || v.blocks != 0 {
			t.Errorf("leaked room=%v extra=%v blocks=%d", v.room, v.extra, v.blocks)
		}
	})
}

// TestVersion1ReservedSize verifies B-H21: when GitHub Cache v1 reserves a
// positive cacheSize, reserved size, uploaded total, and finalized size must all match.
func TestVersion1ReservedSize(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	base := m.url + "/_apis/artifactcache/"
	reserve := func(key string, cacheSize int) (int, int) {
		t.Helper()
		resp, b := m.do(http.MethodPost, base+"caches", strings.NewReader(fmt.Sprintf(`{"key":%q,"version":"v","cacheSize":%d}`, key, cacheSize)))
		if resp.StatusCode != http.StatusCreated {
			return resp.StatusCode, 0
		}
		var out struct{ CacheID int }
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out.CacheID
	}
	patch := func(id, from, to int, data []byte) int {
		t.Helper()
		body := struct{ *bytes.Reader }{bytes.NewReader(data)}
		resp, _ := m.do(http.MethodPatch, fmt.Sprintf("%scaches/%d", base, id), body, "Content-Range", fmt.Sprintf("bytes %d-%d/*", from, to-1))
		return resp.StatusCode
	}
	commit := func(id, size int) (int, string) {
		t.Helper()
		resp, b := m.do(http.MethodPost, fmt.Sprintf("%scaches/%d", base, id), strings.NewReader(fmt.Sprintf(`{"size":%d}`, size)))
		return resp.StatusCode, string(b)
	}

	if st, _ := reserve("neg", -1); st != http.StatusBadRequest {
		t.Errorf("negative cacheSize: got %d, want 400", st)
	}

	// Short upload finalized with the shorter size must be rejected and reservation freed.
	st, id := reserve("short", 1000)
	if st != http.StatusCreated {
		t.Fatal(st)
	}
	if st := patch(id, 0, 500, bytes.Repeat([]byte("a"), 500)); st != http.StatusNoContent {
		t.Fatal(st)
	}
	if st, body := commit(id, 500); st != http.StatusBadRequest || !strings.Contains(body, "reserved") {
		t.Errorf("short finalize: %d %s", st, body)
	}
	if len(s.uploads) != 0 || m.restore("short") != nil {
		t.Errorf("short finalize leaked upload=%v or saved entry", s.uploads)
	}

	// Full upload finalized with wrong/zero size must be rejected.
	for _, finSize := range []int{500, 0, -5} {
		st, id = reserve("mismatch", 1000)
		if st != http.StatusCreated {
			t.Fatal(st)
		}
		if st := patch(id, 0, 1000, bytes.Repeat([]byte("b"), 1000)); st != http.StatusNoContent {
			t.Fatal(st)
		}
		if st, body := commit(id, finSize); st != http.StatusBadRequest {
			t.Errorf("finalize %d for reserved 1000: %d %s", finSize, st, body)
		}
		if len(s.uploads) != 0 {
			t.Errorf("finalize %d leaked reservation %v", finSize, s.uploads)
		}
	}

	// Chunk exceeding reserved cacheSize must be rejected.
	st, id = reserve("over", 1000)
	if st != http.StatusCreated {
		t.Fatal(st)
	}
	if st := patch(id, 500, 1001, bytes.Repeat([]byte("c"), 501)); st != http.StatusBadRequest {
		t.Errorf("oversized chunk: got %d, want 400", st)
	}

	// Three-way match succeeds, and unknown cacheSize (0) still works.
	for _, tc := range []struct {
		key      string
		reserved int
		actual   int
	}{{"exact", 1000, 1000}, {"unknown", 0, 500}} {
		st, id = reserve(tc.key, tc.reserved)
		if st != http.StatusCreated {
			t.Fatalf("%s: reserve %d", tc.key, st)
		}
		data := randomBytes(tc.actual)
		if st := patch(id, 0, tc.actual, data); st != http.StatusNoContent {
			t.Fatalf("%s: patch %d", tc.key, st)
		}
		if st, body := commit(id, tc.actual); st != http.StatusNoContent {
			t.Fatalf("%s: commit %d %s", tc.key, st, body)
		}
		equal(t, tc.key, m.restore(tc.key), data)
	}

	// Negative v2 JSON size_bytes and overflowing protobuf varint are malformed.
	if st, _, body := m.call("FinalizeCacheEntryUpload", `{"key":"k","version":"v","size_bytes":-1}`); st != http.StatusBadRequest {
		t.Errorf("negative v2 JSON size: %d %s", st, body)
	}
	pb := protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.VarintType), 1<<63)
	resp, b := m.do(http.MethodPost, m.url+"/twirp/github.actions.results.api.v1.CacheService/FinalizeCacheEntryUpload", bytes.NewReader(pb), "Content-Type", protobuf)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("overflow protobuf size: %s %s", resp.Status, b)
	}
}

// TestUnauthenticatedRejections verifies S-M8: forged tokens never trust Strict
// and rejected/unauthenticated PUTs never drain up to 256 MiB.
func TestUnauthenticatedRejections(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	m.vm(guestVM)

	// Forged token claiming Strict=true.
	rawGrant, _ := json.Marshal(grant{VM: guestVM, Upload: "1", Strict: true, Until: int64(addressLife.Seconds())})
	forged := addressPath + base64.RawURLEncoding.EncodeToString(rawGrant) + "?sig=forged"

	u, _ := url.Parse(m.url + forged)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// Send headers claiming 10 MiB but only write 1 KiB. If the server tried to
	// drain the body, this would hang until deadline.
	fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n", u.RequestURI(), u.Host, 10<<20)
	_, _ = conn.Write(bytes.Repeat([]byte("x"), 1024))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("forged PUT did not fail fast: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !resp.Close {
		t.Fatalf("forged Strict PUT: status=%d close=%v body=%s", resp.StatusCode, resp.Close, body)
	}

	// Validly signed non-strict URL for an ended VM still fails fast without draining a large body.
	signedNonStrict := m.create("nonstrict-end", "User-Agent", "actions/cache-6.3.0")
	// Validly signed Strict URL for an ended VM drains a legitimate large block cleanly.
	signedStrict := m.create("strict-end", "User-Agent", "buildkit/v0.26")
	m.Ended(guestVM)

	nsu, _ := url.Parse(signedNonStrict)
	connNS, err := net.Dial("tcp", nsu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer connNS.Close()
	_ = connNS.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(connNS, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n", nsu.RequestURI(), nsu.Host, 10<<20)
	_, _ = connNS.Write(bytes.Repeat([]byte("x"), 1024))
	respNS, err := http.ReadResponse(bufio.NewReader(connNS), nil)
	if err != nil {
		t.Fatalf("ended-VM signed non-strict PUT did not fail fast: %v", err)
	}
	respNS.Body.Close()
	if respNS.StatusCode != http.StatusForbidden || !respNS.Close {
		t.Fatalf("ended-VM signed non-strict PUT: status=%d close=%v", respNS.StatusCode, respNS.Close)
	}

	// Send two legitimate 1 MiB (> smallDrain) PUTs on one keep-alive connection.
	su, _ := url.Parse(signedStrict)
	conn2, err := net.Dial("tcp", su.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	_ = conn2.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn2)
	bigBlock := bytes.Repeat([]byte("s"), 1<<20)
	for i := range 2 {
		fmt.Fprintf(conn2, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n", su.RequestURI(), su.Host, len(bigBlock))
		if _, err := conn2.Write(bigBlock); err != nil {
			t.Fatalf("write %d failed: %v", i, err)
		}
		resp2, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("ended-VM signed Strict PUT %d reset or failed: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusCreated || resp2.Close {
			t.Fatalf("ended-VM signed Strict PUT %d: status=%d close=%v", i, resp2.StatusCode, resp2.Close)
		}
	}

	// Oversized validly signed Strict PUT marks Connection: close and bounds reads.
	overReq := httptest.NewRequest(http.MethodPut, signedStrict, strings.NewReader("short"))
	overReq.ContentLength = maxDrain + 1
	overRW := httptest.NewRecorder()
	m.ServeHTTP(overRW, overReq)
	if overRW.Code != http.StatusCreated || overRW.Header().Get("Connection") != "close" {
		t.Fatalf("oversized signed Strict PUT: code=%d conn=%q", overRW.Code, overRW.Header().Get("Connection"))
	}

	// Unauthenticated S3 path is rate-limited by enter() before checking signature.
	m.mu.Lock()
	m.busy["127.0.0.1"] = maxRequests
	m.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/cache/unsigned", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rw := httptest.NewRecorder()
	m.ServeHTTP(rw, req)
	if rw.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsigned S3 request above rate limit: got %d, want 503", rw.Code)
	}
	m.mu.Lock()
	delete(m.busy, "127.0.0.1")
	m.mu.Unlock()
}

// TestReapStaleUploads verifies B-M33: abandoned uploads are reclaimed after
// uploadIdle without waiting for the VM to end.
func TestReapStaleUploads(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	m.uploadStartIdle = 100 * time.Millisecond
	m.uploadIdle = 100 * time.Millisecond

	// 1. Reservation with no blocks written.
	emptyAddr := m.create("empty")
	// 2. Partial block upload leaving temp writer and room allocated.
	partAddr := m.create("partial")
	m.putPart(partAddr, jsBlockID(0), randomBytes(4096), 65536)
	eventually(t, "partial block exited", func() bool {
		u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("partial", "v")
		u.mu.Lock()
		defer u.mu.Unlock()
		return len(u.blocks) == 1 && u.busy == 0
	})

	// Fresh uploads must not be reaped yet.
	m.reapStaleUploads(t.Context(), time.Now())
	if len(s.uploads) != 2 {
		t.Fatalf("fresh uploads reaped early: %v", s.uploads)
	}

	// Mark both idle past uploadIdle and reap.
	old := time.Now().Add(-time.Second)
	for _, key := range []string{"empty", "partial"} {
		u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find(key, "v")
		u.heard.Store(&old)
	}
	m.reapStaleUploads(t.Context(), time.Now())
	if len(s.uploads) != 0 {
		t.Fatalf("stale reservations leaked: %v", s.uploads)
	}
	v := m.vm(guestVM)
	v.mu.Lock()
	roomLen, blocks := len(v.room), v.blocks
	v.mu.Unlock()
	if roomLen != 0 || blocks != 0 {
		t.Fatalf("stale resources leaked: room=%d blocks=%d", roomLen, blocks)
	}
	m.nothingLeft()

	if st := m.putBlock(emptyAddr, jsBlockID(0), []byte("x")); st != http.StatusBadRequest {
		t.Errorf("put to reaped upload: got %d, want 400", st)
	}

	// An upload with an in-flight block must not be reaped.
	activeAddr := m.create("active")
	conn := m.begin(activeAddr, jsBlockID(0), []byte("ab"), 100)
	defer conn.Close()
	eventually(t, "active block started", func() bool {
		u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("active", "v")
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.busy == 1
	})
	active := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("active", "v")
	active.heard.Store(&old)
	m.reapStaleUploads(t.Context(), time.Now())
	if len(s.uploads) != 1 {
		t.Fatalf("active upload was reaped: %v", s.uploads)
	}
}

// TestDelayedFinalizeProtectsRereservedUpload verifies B-M34: a delayed v2
// Finalize from an earlier attempt does not tear down a newer re-reserved upload
// that is still uploading or has a different byte total.
func TestDelayedFinalizeProtectsRereservedUpload(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"actions/cache-6.3.0", "buildkit/v0.26"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, newServer(), nil)
			content := randomBytes(120_000)

			// First attempt stalls and becomes eligible for replacement.
			_ = m.create("k", "User-Agent", agent)
			u1 := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
			before := time.Now().Add(-silence - time.Second)
			u1.heard.Store(&before)

			// Second attempt supersedes the first.
			addr2 := m.create("k", "User-Agent", agent)
			if st := m.putBlock(addr2, goBlockID(0), content[:60_000]); st != http.StatusCreated {
				t.Fatal(st)
			}

			// Delayed finalize from attempt 1 arrives before block list.
			a := m.finalize("k", 999, "User-Agent", agent)
			if agent == "actions/cache-6.3.0" && a.OK {
				t.Fatalf("expected delayed finalize to fail while u2 has no block list: %+v", a)
			}

			// Delayed finalize arrives while a block of u2 is actively in flight.
			conn := m.begin(addr2, goBlockID(1), content[60_000:80_000], 60_000)
			eventually(t, "u2 block 1 in flight", func() bool {
				u2 := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
				u2.mu.Lock()
				defer u2.mu.Unlock()
				return u2.busy == 1
			})
			_ = m.finalize("k", 999, "User-Agent", agent)
			conn.Close()
			eventually(t, "u2 block 1 stopped", func() bool {
				u2 := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
				u2.mu.Lock()
				defer u2.mu.Unlock()
				return u2.busy == 0
			})

			// Complete u2, send another delayed finalize with wrong size, then u2's real finalize.
			if st := m.putBlock(addr2, goBlockID(1), content[60_000:]); st != http.StatusCreated {
				t.Fatal(st)
			}
			if st, body := m.putList(addr2, goBlockID(0), goBlockID(1)); st != http.StatusCreated {
				t.Fatalf("%d %s", st, body)
			}
			_ = m.finalize("k", 999, "User-Agent", agent)
			if a := m.finalize("k", len(content), "User-Agent", agent); !a.OK || a.EntryID == 0 {
				t.Fatalf("u2 finalize failed after delayed finalize: %+v", a)
			}
			equal(t, "restored", m.restore("k"), content)
			if agent == "buildkit/v0.26" {
				for _, line := range m.Lines(guestVM) {
					if strings.Contains(line, "was not saved") {
						t.Errorf("unexpected lost log line for protected u2: %s", line)
					}
				}
			}
		})
	}
}

type recordingLookupServer struct {
	*fakeServer
	mu      sync.Mutex
	lookups []api.CacheLookupRequest
}

func (s *recordingLookupServer) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	if req, ok := in.(api.CacheLookupRequest); ok {
		s.mu.Lock()
		s.lookups = append(s.lookups, req)
		s.mu.Unlock()
	}
	return s.fakeServer.Do(ctx, method, path, in, out)
}

// TestLookupOnlySkipsTransferAndHold verifies B-M42 agent support: requests
// carrying X-Runherd-Lookup-Only: 1 return metadata without starting a peer
// transfer or holding the blob in v.held.
func TestLookupOnlySkipsTransferAndHold(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	rec := &recordingLookupServer{fakeServer: s}
	m := newMachine(t, s, conf())
	m.o.Server = rec
	payload := randomBytes(64 << 10)
	digest := digestOf(payload)

	var peerHits atomic.Int32
	peerConf := conf()
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		peerHits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	})
	s.set(func() {
		s.entries = append(s.entries, &api.CacheEntry{
			ID: 1, Kind: api.CacheActions, Scope: "refs/heads/main", Key: "remote-1", Version: "v", Digest: digest, Size: int64(len(payload)), CreatedAt: time.Now(),
		})
		s.entries = append(s.entries, &api.CacheEntry{
			ID: 2, Kind: api.CacheVolume, Scope: "", Key: "vol-shared", Version: "v", Digest: digest, Size: int64(len(payload)), CreatedAt: time.Now(),
		})
		s.sources = []api.BlobSource{{Agent: peerAgentID(t, peerConf), Tier: "ssd", URL: peerURL}}
	})

	// v2 lookup-only (actions cache, own-repo scope).
	st, a, raw := m.call("GetCacheEntryDownloadURL", `{"key":"remote-1","version":"v"}`, lookupOnlyHeader, "1")
	if st != http.StatusOK || !a.OK || a.MatchedKey != "remote-1" || a.DownloadURL != "" || a.Scope == nil || *a.Scope != "refs/heads/main" {
		t.Fatalf("v2 lookup-only: %d %s", st, raw)
	}
	// v1 lookup-only (actions cache, own-repo scope).
	resp, b := m.do(http.MethodGet, m.url+"/_apis/artifactcache/cache?keys=remote-1&version=v", nil, lookupOnlyHeader, "1")
	var v1 map[string]string
	if err := json.Unmarshal(b, &v1); err != nil || resp.StatusCode != http.StatusOK || v1["cacheKey"] != "remote-1" || v1["archiveLocation"] != "" || v1["scope"] != "refs/heads/main" {
		t.Fatalf("v1 lookup-only: %s %s", resp.Status, b)
	}
	// v2 lookup-only (volume cache, shared empty scope must be explicitly present in JSON).
	resp, b = m.do(http.MethodPost, m.url+"/guest/v1/cache/volume/twirp/github.actions.results.api.v1.CacheService/GetCacheEntryDownloadURL",
		strings.NewReader(`{"key":"vol-shared","version":"v"}`), lookupOnlyHeader, "1")
	var volAns map[string]any
	if err := json.Unmarshal(b, &volAns); err != nil || resp.StatusCode != http.StatusOK || volAns["ok"] != true || volAns["matched_key"] != "vol-shared" {
		t.Fatalf("v2 volume lookup-only: %s %s", resp.Status, b)
	}
	if scopeVal, hasScope := volAns["scope"]; !hasScope || scopeVal != "" {
		t.Fatalf("v2 volume lookup-only scope = %#v (present=%v), want explicit empty string", scopeVal, hasScope)
	}
	if _, hasURL := volAns["signed_download_url"]; hasURL {
		t.Fatalf("v2 volume lookup-only unexpectedly returned download URL: %s", b)
	}
	if peerHits.Load() != 0 {
		t.Fatalf("lookup-only triggered %d peer requests, want 0", peerHits.Load())
	}
	v := m.vm(guestVM)
	v.mu.Lock()
	held := len(v.held)
	v.mu.Unlock()
	if held != 0 {
		t.Fatalf("lookup-only held %d blobs, want 0", held)
	}

	// Normal lookup (external toolkit clients) still fetches, holds the blob, and omits scope.
	st, a, raw = m.call("GetCacheEntryDownloadURL", `{"key":"remote-1","version":"v"}`)
	if st != http.StatusOK || !a.OK || a.DownloadURL == "" || a.Scope != nil {
		t.Fatalf("normal lookup failed: %d %s", st, raw)
	}
	if peerHits.Load() == 0 {
		t.Fatal("normal lookup did not contact peer")
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.lookups) != 4 {
		t.Fatalf("recorded %d lookups, want 4", len(rec.lookups))
	}
	for i := range 3 {
		if !rec.lookups[i].LookupOnly {
			t.Errorf("lookup %d: LookupOnly = false, want true", i)
		}
	}
	if rec.lookups[3].LookupOnly {
		t.Errorf("normal lookup: LookupOnly = true, want false")
	}
}

// TestRangeRetryDoesNotCompleteEarly verifies the Low download.go:233 fix:
// resending the same byte range must not sum to entry.Size and prematurely
// release the held blob or emit the restored log line.
func TestRangeRetryDoesNotCompleteEarly(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(2 << 20)
	m.save("r", content)
	a := m.lookup2("r")
	if !a.OK {
		t.Fatal("miss")
	}
	digest := digestOf(content)

	// Send the first 1 MiB twice (2 MiB total transferred, but second MiB never sent).
	for range 2 {
		resp, b := m.do(http.MethodGet, a.DownloadURL, nil, "Range", "bytes=0-1048575")
		if resp.StatusCode != http.StatusPartialContent || len(b) != 1<<20 {
			t.Fatalf("range 1: %s (%d bytes)", resp.Status, len(b))
		}
	}
	// HEAD must not complete it either.
	resp, _ := m.do(http.MethodHead, a.DownloadURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD: %s", resp.Status)
	}
	v := m.vm(guestVM)
	v.mu.Lock()
	h := v.held[digest]
	told, fileNil := h.told, h.file == nil
	v.mu.Unlock()
	if told || fileNil {
		t.Fatalf("retried range prematurely completed entry: told=%v fileNil=%v", told, fileNil)
	}
	if got := restoredLines(m.Lines(guestVM)); len(got) != 0 {
		t.Fatalf("premature restored log: %q", got)
	}

	// Send the second 1 MiB; now the entry is genuinely complete.
	resp, b := m.do(http.MethodGet, a.DownloadURL, nil, "Range", "bytes=1048576-2097151")
	if resp.StatusCode != http.StatusPartialContent || len(b) != 1<<20 {
		t.Fatalf("range 2: %s (%d bytes)", resp.Status, len(b))
	}
	eventually(t, "entry released and logged after full coverage", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return h.told && h.file == nil
	})
	if got := restoredLines(m.Lines(guestVM)); len(got) != 1 {
		t.Fatalf("expected 1 restored log line, got %q", got)
	}
}

// Sanity-check byteSpan interval merging with overlaps and cap.
func TestByteSpanMerge(t *testing.T) {
	h := &held{entry: &api.CacheEntry{Size: 100}}
	if h.addRange(byteSpan{50, 100}) {
		t.Fatal("partial tail completed")
	}
	if h.addRange(byteSpan{20, 60}) {
		t.Fatal("partial middle+tail completed")
	}
	if h.addRange(byteSpan{20, 100}) {
		t.Fatal("duplicate range completed")
	}
	if !h.addRange(byteSpan{0, 20}) {
		t.Fatal("full coverage did not complete")
	}

	// Disjoint spans are bounded by maxRanges.
	capped := &held{entry: &api.CacheEntry{Size: 10000}}
	for i := int64(0); i < maxRanges+50; i++ {
		capped.addRange(byteSpan{i * 2, i*2 + 1})
	}
	if len(capped.ranges) != maxRanges {
		t.Fatalf("ranges len = %d, want capped at %d", len(capped.ranges), maxRanges)
	}
}

// TestUploadStartIdleSeparatedFromMidUploadIdle verifies that an upload that
// has not begun receiving its first block (e.g. while mkfs.erofs prepares a
// large volume) is not reaped by the shorter mid-upload silence timeout, while
// an already-started upload is reaped after uploadIdle and an unstarted upload
// is still reaped after uploadStartIdle.
func TestUploadStartIdleSeparatedFromMidUploadIdle(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	if m.uploadStartIdle <= m.uploadIdle {
		t.Fatalf("uploadStartIdle (%v) must exceed uploadIdle (%v)", m.uploadStartIdle, m.uploadIdle)
	}

	// 1. Reservation idle past uploadIdle (e.g. 5 min) but below uploadStartIdle survives.
	prepAddr := m.create("vol-prep")
	prep := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("vol-prep", "v")
	fiveMinAgo := time.Now().Add(-5 * time.Minute)
	prep.heard.Store(&fiveMinAgo)
	m.reapStaleUploads(t.Context(), time.Now())
	if len(s.uploads) != 1 {
		t.Fatalf("unstarted upload was reaped prematurely: uploads=%v", s.uploads)
	}

	// Once preparation completes, the first block and finalize succeed normally.
	payload := randomBytes(8192)
	if st := m.putBlock(prepAddr, jsBlockID(0), payload); st != http.StatusCreated {
		t.Fatalf("first block after slow prep: status %d, want 201", st)
	}
	if st, body := m.putList(prepAddr, jsBlockID(0)); st != http.StatusCreated {
		t.Fatalf("blocklist after slow prep: %d %s", st, body)
	}
	if a := m.finalize("vol-prep", len(payload)); !a.OK {
		t.Fatalf("finalize after slow prep failed: %+v", a)
	}
	if got := m.restore("vol-prep"); !bytes.Equal(got, payload) {
		t.Fatalf("restored bytes mismatch after slow prep")
	}

	// 2. An upload that has started receiving a block is reaped after uploadIdle.
	_ = m.create("started-idle")
	startedAddr := m.create("started-only")
	m.putPart(startedAddr, jsBlockID(0), randomBytes(1024), 4096)
	eventually(t, "started block exited", func() bool {
		u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("started-only", "v")
		u.mu.Lock()
		defer u.mu.Unlock()
		return len(u.blocks) == 1 && u.busy == 0 && !u.begun.IsZero()
	})
	pastSilence := time.Now().Add(-silence - time.Second)
	client{vm: m.vm(guestVM), kind: api.CacheActions}.find("started-only", "v").heard.Store(&pastSilence)
	client{vm: m.vm(guestVM), kind: api.CacheActions}.find("started-idle", "v").heard.Store(&pastSilence)
	m.reapStaleUploads(t.Context(), time.Now())
	if len(s.uploads) != 1 {
		t.Fatalf("expected only unstarted upload to remain, got %d reservations", len(s.uploads))
	}

	// 3. The unstarted upload IS reaped once idle past uploadStartIdle.
	pastStart := time.Now().Add(-m.uploadStartIdle - time.Second)
	client{vm: m.vm(guestVM), kind: api.CacheActions}.find("started-idle", "v").heard.Store(&pastStart)
	m.reapStaleUploads(t.Context(), time.Now())
	if len(s.uploads) != 0 {
		t.Fatalf("unstarted upload leaked past uploadStartIdle: %v", s.uploads)
	}
	m.nothingLeft()
}

// TestStrictRefusedReservationsDoNotExhaustMaxUploads verifies that refused
// strict reservations where the client never sends Finalize are evictable when
// maxUploads is reached, are marked over by reapStaleUploads after uploadIdle,
// and still avoid duplicate log lines on an immediate follow-up PUT.
func TestStrictRefusedReservationsDoNotExhaustMaxUploads(t *testing.T) {
	t.Parallel()
	const buildkit = "buildkit/v0.26"
	s := newServer()
	m := newMachine(t, s, nil)
	s.set(func() { s.err = fmt.Errorf("temporary server outage") })

	// Immediate follow-up PUT on a refused strict upload still emits only one lost line.
	refusedAddr := m.create("single-refused", "User-Agent", buildkit)
	if st := m.putBlock(refusedAddr, goBlockID(0), []byte("x")); st != http.StatusCreated {
		t.Fatalf("PUT on refused strict upload: got %d, want 201", st)
	}
	if lines := m.Lines(guestVM); len(lines) != 1 || !strings.Contains(lines[0], `"single-refused" was not saved`) {
		t.Fatalf("unexpected log lines after single refused strict upload: %q", lines)
	}

	// Refusing more than maxUploads reservations without Finalize must not wedge the VM.
	for i := range maxUploads + 10 {
		key := fmt.Sprintf("refused-%d", i)
		st, a, raw := m.call("CreateCacheEntry", fmt.Sprintf(`{"key":%q,"version":"v"}`, key), "User-Agent", buildkit)
		if st != http.StatusOK || !a.OK || a.UploadURL == "" {
			t.Fatalf("refused strict create %d: status=%d raw=%s", i, st, raw)
		}
	}
	v := m.vm(guestVM)
	v.mu.Lock()
	uploadCount := len(v.uploads)
	roomLen := len(v.room)
	blocks := v.blocks
	v.mu.Unlock()
	if uploadCount > maxUploads {
		t.Fatalf("uploads len = %d, want <= %d", uploadCount, maxUploads)
	}
	if roomLen != 0 || blocks != 0 {
		t.Fatalf("leaked resources after refused strict creates: room=%d blocks=%d", roomLen, blocks)
	}

	// A legitimate upload succeeds immediately after the refusal burst.
	s.set(func() { s.err = nil })
	payload := randomBytes(4096)
	okAddr := m.create("after-burst", "User-Agent", buildkit)
	if st := m.putBlock(okAddr, goBlockID(0), payload); st != http.StatusCreated {
		t.Fatalf("putBlock after refusal burst: %d", st)
	}
	if st, body := m.putList(okAddr, goBlockID(0)); st != http.StatusCreated {
		t.Fatalf("putList after refusal burst: %d %s", st, body)
	}
	if a := m.finalize("after-burst", len(payload), "User-Agent", buildkit); !a.OK {
		t.Fatalf("finalize after refusal burst failed: %+v", a)
	}
	if got := m.restore("after-burst"); !bytes.Equal(got, payload) {
		t.Fatalf("restore after refusal burst mismatch")
	}

	// Re-creating a previously refused strict key does not return Conflict.
	s.set(func() { s.err = fmt.Errorf("refuse again") })
	retryAddr := m.create("retry-key", "User-Agent", buildkit)
	_ = retryAddr
	s.set(func() { s.err = nil })
	st, a, raw := m.call("CreateCacheEntry", `{"key":"retry-key","version":"v"}`, "User-Agent", buildkit)
	if st != http.StatusOK || !a.OK {
		t.Fatalf("retry of refused strict key failed: %d %s", st, raw)
	}

	// Reaper marks idle disposable strict uploads over so v.add clears them.
	s.set(func() { s.err = fmt.Errorf("refuse for reap") })
	_ = m.create("reap-strict", "User-Agent", buildkit)
	s.set(func() { s.err = nil })
	reapU := client{vm: v, kind: api.CacheActions}.find("reap-strict", "v")
	if !reapU.disposable.Load() {
		t.Fatal("expected refused strict upload to be marked disposable")
	}
	if reapU.over.Load() {
		t.Fatal("expected refused strict upload not to be over before idle timeout")
	}
	old := time.Now().Add(-silence - time.Second)
	reapU.heard.Store(&old)
	m.reapStaleUploads(t.Context(), time.Now())
	if !reapU.over.Load() {
		t.Fatal("expected reaper to mark idle disposable strict upload over")
	}
}
