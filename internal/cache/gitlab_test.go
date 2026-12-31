package cache

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const signed = "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=5d41402abc4b2a76b9719d911017c592"

func TestObjects(t *testing.T) {
	s := newServer()
	m := newMachine(t, s, nil)
	content := randomBytes(200_000)
	address := m.url + "/cache/runner/project/7/a%20key%2Fmain" + signed
	if resp, b := m.do(http.MethodGet, address, nil); resp.StatusCode != http.StatusNotFound || !strings.Contains(string(b), "<Code>NoSuchKey</Code>") {
		t.Fatalf("a miss: %s %s", resp.Status, b)
	}
	resp, b := m.do(http.MethodPut, address, bytes.NewReader(content), "Content-Type", "application/octet-stream", "X-Amz-Meta-Cachekey", "a key/main")
	etag := `"` + digestOf(content)[7:] + `"`
	if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") != etag {
		t.Fatalf("PUT: %s %s", resp.Status, b)
	}
	in := s.lastSeen
	if in.Method != http.MethodPut || "http://"+in.Host != m.url || in.Path != "/cache/runner/project/7/a%20key%2Fmain" || "?"+in.RawQuery != signed ||
		in.Header["content-type"] != "application/octet-stream" || in.Header["content-length"] != "200000" || in.Header["x-amz-meta-cachekey"] != "a key/main" {
		t.Errorf("the server cannot check the signature of %+v", in)
	}

	check := func(resp *http.Response) {
		t.Helper()
		if resp.Header.Get("ETag") != etag || resp.Header.Get("X-Amz-Meta-Cachekey") != "a key/main" {
			t.Errorf("headers: %v", resp.Header)
		}
		if _, err := http.ParseTime(resp.Header.Get("Last-Modified")); err != nil {
			t.Error(err)
		}
	}
	resp, b = m.do(http.MethodGet, address, nil)
	check(resp)
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(content)) {
		t.Errorf("GET: %s, %d bytes", resp.Status, resp.ContentLength)
	}
	equal(t, "GET", b, content)
	resp, _ = m.do(http.MethodHead, address, nil)
	check(resp)
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(content)) {
		t.Errorf("HEAD: %s, %d bytes", resp.Status, resp.ContentLength)
	}
	resp, b = m.do(http.MethodGet, address, nil, "Range", "bytes=0-0")
	check(resp)
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != "bytes 0-0/200000" || len(b) != 1 {
		t.Errorf("the runner's first look: %s %v", resp.Status, resp.Header)
	}
	resp, b = m.do(http.MethodGet, address, nil, "Range", "bytes=100000-199999", "If-Match", etag)
	if resp.StatusCode != http.StatusPartialContent {
		t.Errorf("a range: %s", resp.Status)
	}
	equal(t, "a range", b, content[100_000:])
	if resp, _ = m.do(http.MethodGet, address, nil, "Range", "bytes=0-9", "If-Match", `"old"`); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("an object that changed: %s", resp.Status)
	}

	// The key can be written again.
	other := randomBytes(70_000)
	m.do(http.MethodPut, address, bytes.NewReader(other))
	_, b = m.do(http.MethodGet, address, nil)
	equal(t, "GET after another PUT", b, other)
	if len(s.uploads) != 0 {
		t.Errorf("reservations are left: %v", s.uploads)
	}
}

func TestObjectTrouble(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	address := m.url + "/cache/key"
	want := func(what string, status int, code, method, url string, body io.Reader) {
		t.Helper()
		if resp, b := m.do(method, url, body); resp.StatusCode != status || method != http.MethodHead && !strings.Contains(string(b), "<Code>"+code+"</Code>") {
			t.Errorf("%s: %s %s", what, resp.Status, b)
		}
	}
	want("no signature", 403, "AccessDenied", http.MethodGet, address, nil)
	if s.lastSeen.Method != "" {
		t.Error("the server was asked about a request without a signature")
	}
	want("something else", 405, "MethodNotAllowed", http.MethodDelete, address+signed, nil)
	want("no length", 400, "UploadFailed", http.MethodPut, address+signed, io.MultiReader(strings.NewReader("x")))
	s.max = 10
	want("too large", 400, "UploadFailed", http.MethodPut, address+signed, strings.NewReader("eleven byte"))
	if len(s.uploads) != 0 || len(s.aborted) != 2 {
		t.Errorf("reservations left: %v, given back: %v", s.uploads, s.aborted)
	}
	u, _ := url.Parse(address + signed)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nhalf", u.RequestURI())
	conn.Close()
	eventually(t, "the end of a broken upload", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.uploads) == 0 && len(s.aborted) == 3
	})
	s.entries = []*api.CacheEntry{{Kind: api.CacheObject, Key: "/cache/key", Digest: digestOf([]byte("lost")), Size: 4}}
	want("no bytes", 404, "NoSuchKey", http.MethodGet, address+signed, nil)
	want("no bytes", 404, "NoSuchKey", http.MethodHead, address+signed, nil)

	s.err = errors.New("connection refused")
	want("no server", 404, "NoSuchKey", http.MethodGet, address+signed, nil)
	want("no server", 503, "ServiceUnavailable", http.MethodPut, address+signed, strings.NewReader("content"))
	s.err = httpjson.Errorf(api.CodeForbidden, "the signature does not match")
	want("a wrong signature", 403, "AccessDenied", http.MethodGet, address+signed, nil)
	want("a wrong signature", 403, "AccessDenied", http.MethodPut, address+signed, strings.NewReader("content"))

	eventually(t, "the last request to end", func() bool { // its answer comes a little before
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.busy) == 0
	})
	for range maxRequests {
		if !m.enter("127.0.0.1") {
			t.Fatal("refused too early")
		}
	}
	want("a VM with too many requests", 503, "SlowDown", http.MethodGet, address+signed, nil)
	if !m.enter("127.0.0.2") {
		t.Error("one VM keeps another from its cache")
	}
	m.leave("127.0.0.1")
	want("a VM with one request less", 403, "AccessDenied", http.MethodGet, address+signed, nil)
}
