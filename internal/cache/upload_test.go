package cache

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// jsBlockID is what @azure/storage-blob sends: a UUID and twelve digits.
func jsBlockID(n int) string {
	return url.QueryEscape(base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "9f1c37e4-1d3a-4d6e-9c0a-000000000042%012d", n)))
}

// goBlockID is what azblob's UploadStream sends: 64 bytes, of which 16 are a UUID
// and four the number.
func goBlockID(n int) string {
	var b [64]byte
	copy(b[:], "0123456789abcdef")
	binary.BigEndian.PutUint32(b[16:], uint32(n))
	return url.QueryEscape(base64.StdEncoding.EncodeToString(b[:]))
}

// randomBlockID is what azblob's UploadFile and OpenDAL send.
func randomBlockID(n int) string {
	r := rand.New(rand.NewPCG(uint64(n), 7))
	return url.QueryEscape(base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, r.Uint64()), r.Uint64())))
}

func TestBlockNumber(t *testing.T) {
	for _, format := range []func(int) string{jsBlockID, goBlockID, func(n int) string {
		return url.QueryEscape(base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%08d", n)))
	}} {
		for _, n := range []int{0, 1, 42, maxBlocks - 1} {
			id, _ := url.QueryUnescape(format(n))
			if got, ok := blockNumber(id); !ok || got != int64(n) {
				t.Errorf("%s: %d, %v; want %d", id, got, ok, n)
			}
		}
		id, _ := url.QueryUnescape(format(maxBlocks))
		if n, ok := blockNumber(id); ok {
			t.Errorf("%d is more than any upload may have", n)
		}
	}
	for _, id := range []string{"", "!", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef-")), base64.StdEncoding.EncodeToString([]byte("-1"))} {
		if n, ok := blockNumber(id); ok {
			t.Errorf("%q became %d", id, n)
		}
	}
}

func blockList(ids ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8" standalone="yes"?><BlockList>`)
	for _, id := range ids {
		id, _ = url.QueryUnescape(id)
		fmt.Fprintf(&b, "<Latest>%s</Latest>", id)
	}
	return b.String() + "</BlockList>"
}

// putBlock uploads one block and returns the status.
func (m *machine) putBlock(address, id string, content []byte) int {
	m.t.Helper()
	resp, _ := m.do(http.MethodPut, address+"&comp=block&blockid="+id, bytes.NewReader(content))
	return resp.StatusCode
}

func (m *machine) putList(address string, ids ...string) (int, string) {
	m.t.Helper()
	resp, b := m.do(http.MethodPut, address+"&comp=blocklist", strings.NewReader(blockList(ids...)))
	return resp.StatusCode, string(b)
}

func TestBlocks(t *testing.T) {
	t.Parallel()
	const size = 1 << 20
	content := randomBytes(9*size + 12345)
	var blocks [][]byte
	for b := range slices.Chunk(content, size) {
		blocks = append(blocks, b)
	}
	inOrder := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	for _, test := range []struct {
		name     string
		id       func(int) string
		order    []int
		parallel int
		// moved is whether the blocks have to be put in order at the end.
		moved bool
	}{
		{name: "JavaScript", id: jsBlockID, order: inOrder, parallel: 8},
		{name: "JavaScript, the short last block first", id: jsBlockID, order: []int{9, 3, 8, 0, 1, 2, 7, 6, 5, 4}, parallel: 4},
		{name: "JavaScript, backwards", id: jsBlockID, order: []int{9, 8, 7, 6, 5, 4, 3, 2, 1, 0}, parallel: 2},
		{name: "Go", id: goBlockID, order: inOrder, parallel: 1},
		{name: "random, one after the other", id: randomBlockID, order: inOrder, parallel: 1},
		{name: "random, mixed up", id: randomBlockID, order: []int{3, 1, 9, 0, 2, 8, 5, 4, 7, 6}, parallel: 1, moved: true},
		{name: "one alone that is not the first", id: jsBlockID, order: []int{1, 0, 2, 3, 4, 5, 6, 7, 8, 9}, parallel: 1, moved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, newServer(), nil)
			address := m.create("k")
			var wg sync.WaitGroup
			slots := make(chan struct{}, test.parallel)
			for _, n := range test.order {
				slots <- struct{}{}
				wg.Go(func() {
					defer func() { <-slots }()
					if status := m.putBlock(address, test.id(n), blocks[n]); status != http.StatusCreated {
						t.Errorf("block %d: %d", n, status)
					}
				})
			}
			wg.Wait()
			var ids []string
			for n := range blocks {
				ids = append(ids, test.id(n))
			}
			for range 2 { // the answer to the first may get lost
				if status, b := m.putList(address, ids...); status != http.StatusCreated {
					t.Fatalf("block list: %d %s", status, b)
				}
			}
			first, second := m.finalize("k", len(content)), m.finalize("k", len(content))
			if !first.OK || first != second || first.EntryID == 0 {
				t.Fatalf("finalize: %+v, then %+v", first, second)
			}
			equal(t, "restored", m.restore("k"), content)
			if _, blobs, _, _ := m.blobs.Changes(0); len(blobs) != 1 && !test.moved || len(blobs) != 2 && test.moved {
				t.Errorf("%d blobs, moved = %v", len(blobs), test.moved)
			}
			if n := m.vm(guestVM).blocks; n != 0 {
				t.Errorf("%d blocks are still counted", n)
			}
		})
	}
}

// begin sends only the beginning of a block.
func (m *machine) begin(address, id string, content []byte, size int) net.Conn {
	m.t.Helper()
	u, _ := url.Parse(address)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		m.t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT %s&comp=block&blockid=%s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", u.RequestURI(), id, size)
	if _, err := conn.Write(content); err != nil {
		m.t.Fatal(err)
	}
	return conn
}

// putPart sends the beginning of a block and hangs up.
func (m *machine) putPart(address, id string, content []byte, size int) {
	m.t.Helper()
	m.begin(address, id, content, size).Close()
}

func TestBrokenConnection(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(3 << 20)
	address := m.create("k")
	if status := m.putBlock(address, jsBlockID(0), content[:1<<20]); status != http.StatusCreated {
		t.Fatal(status)
	}
	block := content[1<<20 : 2<<20]
	m.putPart(address, jsBlockID(1), block[:300_000], len(block))
	m.putPart(address, jsBlockID(1), block[:700_000], len(block))
	m.putPart(address, jsBlockID(1), block[:10], len(block))
	for range 2 {
		if status := m.putBlock(address, jsBlockID(1), block); status != http.StatusCreated {
			t.Fatal(status)
		}
	}
	if status := m.putBlock(address, jsBlockID(2), content[2<<20:]); status != http.StatusCreated {
		t.Fatal(status)
	}
	if status, body := m.putList(address, jsBlockID(0), jsBlockID(1), jsBlockID(2)); status != http.StatusCreated {
		t.Fatalf("%d %s", status, body)
	}
	if a := m.finalize("k", len(content)); !a.OK {
		t.Fatal(a.Message)
	}
	equal(t, "restored", m.restore("k"), content)
}

func TestFinalizeWhileRetriedBlockDrains(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	address := m.create("k")
	data := []byte("complete")
	conn := m.begin(address, jsBlockID(0), []byte("old"), len(data))
	defer conn.Close()
	u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("k", "v")
	eventually(t, "the original block", func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.busy == 1
	})
	if status := m.putBlock(address, jsBlockID(0), data); status != http.StatusCreated {
		t.Fatal(status)
	}
	if status, body := m.putList(address, jsBlockID(0)); status != http.StatusCreated {
		t.Fatalf("%d %s", status, body)
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.finishByKey(t.Context(), u, int64(len(data)))
		done <- err
	}()
	eventually(t, "finalize waiting for the original request", func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.idle != nil
	})
	conn.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	equal(t, "restored retry", m.restore("k"), data)
}

// TestLateBlock repeats everything after the entry was saved.
func TestLateBlock(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	address := m.create("k", "User-Agent", "buildkit/v0.26")
	var entry int64
	for range 2 {
		m.putBlock(address, jsBlockID(0), []byte("content"))
		m.putList(address, jsBlockID(0))
		a := m.finalize("k", 7, "User-Agent", "buildkit/v0.26")
		if !a.OK || a.EntryID == 0 || entry != 0 && a.EntryID != entry {
			t.Errorf("got %+v", a)
		}
		entry = a.EntryID
	}
	if lines := m.Lines(guestVM); len(lines) != 1 || !strings.Contains(lines[0], `saved "k"`) {
		t.Errorf("the job's log says %q", lines)
	}
	equal(t, "restored", m.restore("k"), []byte("content"))
}

// TestSameEntry has builds in one VM that share a layer and save it at the same time.
func TestSameEntry(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(100_000)
	for _, agent := range []string{"actions/cache-6.3.0", "buildkit/v0.26"} {
		addresses := make(chan string, 8)
		var wg sync.WaitGroup
		create := func() {
			status, a, raw := m.call("CreateCacheEntry", fmt.Sprintf(`{"key":%q,"version":"v"}`, agent), "User-Agent", agent)
			if a.OK {
				addresses <- a.UploadURL
			} else if status != http.StatusConflict || !strings.Contains(raw, `"code":"already_exists"`) {
				t.Errorf("%s: %d %s", agent, status, raw)
			}
		}
		for range cap(addresses) {
			wg.Go(create)
		}
		wg.Wait()
		address := <-addresses
		m.putBlock(address, goBlockID(0), content[:50_000])
		create()
		m.putBlock(address, goBlockID(1), content[50_000:])
		m.putList(address, goBlockID(0), goBlockID(1))
		if a := m.finalize(agent, len(content), "User-Agent", agent); !a.OK || len(addresses) != 0 {
			t.Errorf("%s: %+v, and %d others may save it too", agent, a, len(addresses))
		}
		equal(t, agent, m.restore(agent), content)
	}

	// Others get the entry once nothing has come for long, however long it takes.
	address := m.create("slow")
	u, before := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("slow", "v"), time.Now().Add(-silence)
	u.heard.Store(&before)
	m.putBlock(address, goBlockID(0), content)
	if status, _, raw := m.call("CreateCacheEntry", `{"key":"slow","version":"v"}`); status != http.StatusConflict {
		t.Errorf("an upload that goes on loses its entry: %d %s", status, raw)
	}
	u.heard.Store(&before)
	m.save("slow", content)
	equal(t, "the second attempt", m.restore("slow"), content)
	if v := m.vm(guestVM); len(v.room) != 0 {
		t.Errorf("the first attempt still takes %v bytes", v.room)
	}
	m.nothingLeft()
}

func TestIncomplete(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	for name, upload := range map[string]func(address string){
		"nothing":      func(string) {},
		"no list":      func(address string) { m.putBlock(address, jsBlockID(0), []byte("0123456789")) },
		"another size": func(address string) { m.do(http.MethodPut, address, strings.NewReader("012345678")) },
		"half a block": func(address string) {
			m.putPart(address, jsBlockID(0), []byte("01"), 5)
			m.putBlock(address, jsBlockID(1), []byte("56789"))
			eventually(t, "the end of the broken request", func() bool {
				u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("half a block", "v")
				u.mu.Lock()
				defer u.mu.Unlock()
				return len(u.blocks) == 2 && u.busy == 0
			})
			if status, b := m.putList(address, jsBlockID(0), jsBlockID(1)); status != http.StatusCreated {
				t.Errorf("%d %s", status, b)
			}
		},
		"a block on its way": func(address string) {
			m.putBlock(address, jsBlockID(0), []byte("0123456789"))
			conn := m.begin(address, jsBlockID(1), []byte("0"), 5)
			t.Cleanup(func() { conn.Close() })
			eventually(t, "the beginning of the block", func() bool {
				u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("a block on its way", "v")
				u.mu.Lock()
				defer u.mu.Unlock()
				return u.busy == 1
			})
			m.putList(address, jsBlockID(0))
		},
		"an empty list": func(address string) { m.putBlock(address, jsBlockID(0), []byte("0123456789")); m.putList(address) },
	} {
		upload(m.create(name))
		if a := m.finalize(name, 10); a.OK || a.Message == "" {
			t.Errorf("%s: %+v", name, a)
		}
		if m.restore(name) != nil {
			t.Errorf("%s: an incomplete entry was saved", name)
		}
	}
	if a := m.finalize("never reserved", 10); a.OK || a.Message == "" {
		t.Errorf("never reserved: %+v", a)
	}
}

// TestRefusedUploads sends what no upload may contain. Each time, the reservation
// is given back at once, so that the key can be saved again.
func TestRefusedUploads(t *testing.T) {
	t.Parallel()
	s := newServer()
	s.max = 1000
	m := newMachine(t, s, nil)
	for name, test := range map[string]struct {
		body        io.Reader
		query, said string
	}{
		"a blob above the limit": {bytes.NewReader(randomBytes(1001)), "", "larger than 1000 B"},
		"blocks above the limit": {bytes.NewReader(randomBytes(401)), "&comp=block&blockid=" + jsBlockID(1), "larger than 1000 B"},
		"a place far behind":     {strings.NewReader("x"), "&comp=block&blockid=" + jsBlockID(49_999), "larger than 1000 B"},
		"another size":           {strings.NewReader("x"), "&comp=block&blockid=" + jsBlockID(0), "repeated with another size"},
		"a very long ID":         {strings.NewReader("x"), "&comp=block&blockid=" + strings.Repeat("A", 92), "only block blobs"},
		"an append blob":         {strings.NewReader("x"), "&comp=appendblock", "only block blobs"},
		"no length":              {io.MultiReader(strings.NewReader("x")), "", "needs a Content-Length"},
		"a list of strangers":    {strings.NewReader(blockList(jsBlockID(0), jsBlockID(7))), "&comp=blocklist", "was not uploaded"},
		"no list":                {strings.NewReader("<BlockList><Latest>"), "&comp=blocklist", "is not valid"},
	} {
		address := m.create("k")
		if status := m.putBlock(address, jsBlockID(0), randomBytes(600)); status != http.StatusCreated {
			t.Fatal(status)
		}
		resp, b := m.do(http.MethodPut, address+test.query, test.body)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), test.said) {
			t.Errorf("%s: %s %s", name, resp.Status, b)
		}
		if len(s.uploads) != 0 {
			t.Errorf("%s: the reservation is still there", name)
		}
		if status := m.putBlock(address, jsBlockID(1), []byte("x")); status != http.StatusBadRequest {
			t.Errorf("%s: the upload goes on with %d", name, status)
		}
	}
	address := m.create("k")
	m.putBlock(address, jsBlockID(0), randomBytes(600))
	m.putList(address, jsBlockID(0), jsBlockID(0))
	if a := m.finalize("k", 1200); !strings.Contains(a.Message, "larger than 1000 B") || len(s.uploads) != 0 {
		t.Errorf("a block that counts twice: %+v", a)
	}
	if n := m.vm(guestVM).blocks; n != 0 {
		t.Errorf("%d blocks are still counted", n)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	v := m.vm(guestVM)
	u := client{vm: v}.newUpload("many", "v", 0)
	for v.claim(1) {
	}
	if _, _, err := u.place(t.Context(), m.blobs, jsBlockID(0), -1, 10); err == nil || len(u.blocks) != 0 {
		t.Errorf("one block too many: %v", err)
	}
	u.close()
	for n := range maxUploads {
		if err := v.add(&upload{vm: v, key: fmt.Sprint(n)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.add(&upload{vm: v, key: "one more"}); err == nil {
		t.Error("there is no limit for unfinished uploads")
	}
	v.latest(&upload{key: "7"}).over.Store(true)
	if err := v.add(&upload{vm: v, key: "one more"}); err != nil {
		t.Errorf("finished uploads take up room: %v", err)
	}
	v.uploads = nil // they are not real
}

// TestRoom has a job that sends one byte for each of several large entries. The caches
// of other jobs must not go for that.
func TestRoom(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	for name, tiers := range map[string][]config.Tier{
		"SSD":         {{Kind: "ssd", Max: 100 * mib}},
		"HDD":         {{Kind: "hdd", Max: 100 * mib}},
		"SSD and HDD": {{Kind: "ssd", Max: 100 * mib}, {Kind: "hdd", Max: 1000 * mib}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServer()
			s.max = 20 * mib
			m := newMachineWith(t, s, nil, tiers...)
			for i := range 8 {
				m.save(fmt.Sprint("others-", i), randomBytes(10*mib+i))
			}
			send := func(key string, announced int, bytes string) (status int, message string) {
				resp, b := m.do(http.MethodPost, m.url+"/_apis/artifactcache/caches",
					strings.NewReader(fmt.Sprintf(`{"key":%q,"version":"v","cacheSize":%d}`, key, announced)), "X-VM", "greedy", "Content-Type", "application/json")
				var created struct{ CacheID int }
				if err := json.Unmarshal(b, &created); err != nil || resp.StatusCode != http.StatusCreated {
					t.Fatalf("%s %s", resp.Status, b)
				}
				resp, b = m.do(http.MethodPatch, fmt.Sprint(m.url, "/_apis/artifactcache/caches/", created.CacheID), strings.NewReader("x"), "X-VM", "greedy", "Content-Range", bytes)
				return resp.StatusCode, string(b)
			}
			if status, b := send("large", 20*mib, "bytes 0-0/*"); status != http.StatusNoContent {
				t.Fatalf("the first entry: %d %s", status, b)
			}
			const refused = "at the same time"
			for range 4 {
				if status, b := send("announced", 20*mib, "bytes 0-0/*"); status != http.StatusBadRequest || !strings.Contains(b, refused) {
					t.Errorf("an announced entry: %d %s", status, b)
				}
				if status, b := send("not announced", 0, "bytes 20971519-20971519/*"); status != http.StatusBadRequest || !strings.Contains(b, refused) {
					t.Errorf("the end of an entry: %d %s", status, b)
				}
			}
			if status, b := send("small", 4*mib, "bytes 0-0/*"); status != http.StatusNoContent {
				t.Errorf("a quarter of the disk is not used up yet: %d %s", status, b)
			}
			address := m.create("repeated", "X-VM", "greedy")
			m.putBlock(address, jsBlockID(0), randomBytes(mib/2))
			m.putList(address, slices.Repeat([]string{jsBlockID(0)}, 30)...)
			if a := m.finalize("repeated", 15*mib, "X-VM", "greedy"); a.OK || !strings.Contains(a.Message, refused) {
				t.Errorf("a small block that is named 30 times: %+v", a)
			}

			// GitLab's requests only show the address that they come from.
			gitlab := m.vm("")
			busy := func() bool {
				gitlab.mu.Lock()
				defer gitlab.mu.Unlock()
				return len(gitlab.room) > 0
			}
			object, _ := url.Parse(m.url + "/cache/key" + signed)
			conn, err := net.Dial("tcp", object.Host)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\nx", object.RequestURI(), 20*mib)
			eventually(t, "an upload of GitLab", busy)
			if resp, b := m.do(http.MethodPut, object.String(), bytes.NewReader(make([]byte, 20*mib))); resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), refused) {
				t.Errorf("the same VM of GitLab again: %s %s", resp.Status, b)
			}
			other := &upload{vm: gitlab, from: "10.0.0.9", max: 20 * mib}
			if err := other.occupy(m.blobs, 20*mib); err != nil {
				t.Errorf("another VM of GitLab: %v", err)
			}
			other.close()
			conn.Close()
			eventually(t, "the end of GitLab's uploads", func() bool { return !busy() })

			kept := 0
			for i := range 8 {
				if m.restore(fmt.Sprint("others-", i)) != nil {
					kept++
				}
			}
			if kept < 3 {
				t.Errorf("%d of 8 caches of others are left", kept)
			}
			m.save("mine", randomBytes(mib))

			v := m.vm("greedy")
			for _, u := range slices.Collect(maps.Values(v.uploads)) {
				m.abort(t.Context(), u)
			}
			if len(v.room) != 0 || v.blocks != 0 {
				t.Errorf("after the end of all uploads they still have %v bytes and %d blocks", v.room, v.blocks)
			}
			if status, b := send("again", 20*mib, "bytes 0-0/*"); status != http.StatusNoContent {
				t.Errorf("another entry later: %d %s", status, b)
			}
			m.Ended("greedy")
			m.nothingLeft()
		})
	}
}

// nothingLeft wants no file of an unfinished upload. A blob may still be on its way
// from an SSD to an HDD.
func (m *machine) nothingLeft() {
	m.t.Helper()
	for _, tier := range m.blobs.Tiers() {
		eventually(m.t, "the end of all unfinished files in "+tier.Path, func() bool {
			files, err := filepath.Glob(filepath.Join(tier.Path, "tmp", "blob-*"))
			return err == nil && len(files) == 0
		})
	}
}

// overtaken is a server that is slower than what comes next from the guest.
type overtaken struct {
	*fakeServer
	next func()
}

func (s *overtaken) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	if strings.HasSuffix(path, "/reserve") {
		s.next()
	}
	return s.fakeServer.Do(ctx, method, path, in, out)
}

// TestEarlyBlock has a block for an upload that the server then refuses.
func TestEarlyBlock(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	m.save("there", []byte("content"))
	v := m.vm(guestVM)
	m.o.Server = &overtaken{s, func() {
		resp, b := m.do(http.MethodPatch, fmt.Sprint(m.url, "/_apis/artifactcache/caches/", v.made), strings.NewReader("x"), "Content-Range", "bytes 0-0/*")
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("the block: %s %s", resp.Status, b)
		}
	}}
	for _, key := range []string{"there", "never"} {
		if key == "never" {
			s.set(func() { s.err = errors.New("connection refused") })
		}
		if resp, b := m.do(http.MethodPost, m.url+"/_apis/artifactcache/caches", strings.NewReader(fmt.Sprintf(`{"key":%q,"version":"v"}`, key)), "Content-Type", "application/json"); resp.StatusCode < 400 {
			t.Errorf("%s: %s %s", key, resp.Status, b)
		}
		if len(v.room) != 0 || v.blocks != 0 {
			t.Errorf("%s: %v bytes and %d blocks are still counted", key, v.room, v.blocks)
		}
		m.nothingLeft()
	}
}
