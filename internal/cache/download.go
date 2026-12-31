package cache

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
)

const (
	addressPath = "/blobs/v1/"
	smallDrain  = 64 << 10
	maxDrain    = 256 << 20
	maxRanges   = 256
)

// grant is what a signed address allows: to PUT an upload, or to GET a blob.
type grant struct {
	VM     string `json:"v"`
	Upload string `json:"u,omitempty"`
	Strict bool   `json:"s,omitempty"` // of the client that uploads
	Digest string `json:"d,omitempty"`
	// Until counts seconds since the agent started, because clocks jump.
	Until int64 `json:"t"`
}

// address signs a grant. The Azure SDKs take the path apart as account, container
// and blob. The signature is a query parameter because sccache insists on a query,
// and because GitHub's toolkit keeps one of this name out of its logs.
func (c *Cache) address(host string, g grant) string {
	g.Until = int64((time.Since(c.start) + addressLife).Seconds())
	b, _ := json.Marshal(g)
	token := base64.RawURLEncoding.EncodeToString(b)
	return "http://" + host + addressPath + token + "?sig=" + c.sign(token)
}

func (c *Cache) sign(token string) string {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(token))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// claims reads what an address says that it allows. Anybody can write one.
func claims(token string) (g grant) {
	b, _ := base64.RawURLEncoding.DecodeString(token)
	_ = json.Unmarshal(b, &g)
	return g
}

// verify returns what an address allows, its VM (nil when expired or ended), and
// whether the HMAC signature itself was valid.
func (c *Cache) verify(token, sig string) (g grant, v *vm, sigOK bool) {
	if !hmac.Equal([]byte(sig), []byte(c.sign(token))) {
		return g, nil, false
	}
	sigOK = true
	if g = claims(token); time.Since(c.start).Seconds() > float64(g.Until) {
		return g, nil, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if v = c.vms[g.VM]; v == nil || v.ctx.Err() != nil {
		return g, nil, true
	}
	return g, v, true
}

// ServeHTTP answers signed addresses and GitLab's S3 requests.
func (c *Cache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, signed := strings.CutPrefix(r.URL.Path, addressPath)
	if !signed {
		c.object(w, r)
		return
	}
	g, v, sigOK := c.verify(token, r.URL.Query().Get("sig"))
	if v == nil {
		// Only trust Strict after the signature has been verified.
		if sigOK && r.Method == http.MethodPut && g.Strict {
			// The agent may have restarted or the VM ended since signing; drain
			// legitimate large blocks so the client reads 201 without a reset.
			drain(w, r)
			created(w, r)
			return
		}
		refuse(w, r, http.StatusForbidden, "AuthenticationFailed", "this address is not valid, or not any more")
		return
	}
	v.within(w, r, func(r *http.Request) {
		switch {
		case g.Upload != "" && r.Method == http.MethodPut:
			c.receive(w, r, client{vm: v, strict: g.Strict}.upload(g.Upload))
		case g.Digest != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			c.send(w, r, v, g.Digest)
		default:
			refuse(w, r, http.StatusMethodNotAllowed, "UnsupportedHttpVerb", "this address is for something else")
		}
	})
}

// refuse answers like Azure and S3 while reading at most a small body from
// rejected or unauthenticated callers.
func refuse(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	drainSmall(w, r)
	writeRefusal(w, status, code, message)
}

// refuseUpload answers an authenticated upload error after draining up to what
// Azure's SDKs send at once so clients read the XML response cleanly.
func refuseUpload(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	drain(w, r)
	writeRefusal(w, status, code, message)
}

func writeRefusal(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Ms-Error-Code", code)
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(struct {
		XMLName xml.Name `xml:"Error"`
		Code    string
		Message string
	}{Code: code, Message: message})
}

// drainSmall reads a small body cleanly so keep-alive clients see the refusal,
// and closes the connection immediately for larger or unknown-length bodies.
func drainSmall(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodHead || r.ContentLength == 0 {
		return
	}
	if r.ContentLength < 0 || r.ContentLength > smallDrain {
		w.Header().Set("Connection", "close")
		return
	}
	conn := http.NewResponseController(w)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.CopyN(io.Discard, r.Body, smallDrain)
	_ = conn.SetReadDeadline(time.Time{})
}

// drain reads a body that is of no use, up to the most that Azure's SDKs send at once.
func drain(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.ContentLength == 0 {
		return
	}
	if r.ContentLength < 0 || r.ContentLength > maxDrain {
		w.Header().Set("Connection", "close")
	}
	_, _ = io.CopyN(io.Discard, newIncoming(w, r), maxDrain)
}

// byteSpan is a half-open byte range [from, to) delivered to a guest.
type byteSpan struct {
	from, to int64
}

// held is a blob that a guest was told about.
type held struct {
	entry   *api.CacheEntry
	sources []api.BlobSource
	from    string
	found   time.Time

	// The VM's lock guards the rest.
	file   *blob.File  // keeps the transfer going, or the blob here; nil once released
	idle   *time.Timer // releases it when nobody comes
	ranges []byteSpan  // merged delivered intervals [from, to)
	full   bool        // true once [0, entry.Size) has been sent
	told   bool
}

// addRange records that [s.from, s.to) was delivered and reports whether the
// whole entry has now been sent. The caller holds the VM's lock.
func (h *held) addRange(s byteSpan) bool {
	if h.full {
		return true
	}
	if s.from == 0 && s.to >= h.entry.Size {
		h.full = true
		h.ranges = nil
		return true
	}
	if s.to <= s.from {
		return false
	}
	pos := 0
	for pos < len(h.ranges) && h.ranges[pos].to < s.from {
		pos++
	}
	if pos < len(h.ranges) && h.ranges[pos].from <= s.to {
		merged := pos
		if s.from < h.ranges[merged].from {
			h.ranges[merged].from = s.from
		}
		if s.to > h.ranges[merged].to {
			h.ranges[merged].to = s.to
		}
		end := merged + 1
		for end < len(h.ranges) && h.ranges[end].from <= h.ranges[merged].to {
			if h.ranges[end].to > h.ranges[merged].to {
				h.ranges[merged].to = h.ranges[end].to
			}
			end++
		}
		if end > merged+1 {
			h.ranges = slices.Delete(h.ranges, merged+1, end)
		}
	} else if len(h.ranges) < maxRanges {
		h.ranges = slices.Insert(h.ranges, pos, s)
	} else {
		return false
	}
	if len(h.ranges) == 1 && h.ranges[0].from == 0 && h.ranges[0].to >= h.entry.Size {
		h.full = true
		h.ranges = nil
		return true
	}
	return false
}

// release lets go of the blob. The caller holds the VM's lock.
func (h *held) release() {
	h.idle.Stop()
	if h.file != nil {
		_ = h.file.Close()
		h.file = nil
	}
}

// hold gets hold of an entry's bytes for a guest that is about to ask for them.
func (c *Cache) hold(ctx context.Context, v *vm, e *api.CacheEntry, sources []api.BlobSource) (*held, error) {
	h := &held{entry: e, sources: sources, found: time.Now()}
	var err error
	if h.file, h.from, err = c.open(ctx, e.Digest, e.Size, sources); err != nil {
		return nil, err
	}
	h.idle = time.AfterFunc(holdFor, func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		h.release()
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ctx.Err() != nil {
		h.release()
		return nil, v.ctx.Err()
	}
	old := v.held[e.Digest]
	if old == nil && len(v.held) >= maxHeld {
		for _, candidate := range v.held {
			if old == nil || candidate.found.Before(old.found) {
				old = candidate
			}
		}
	}
	if old != nil {
		old.release()
		delete(v.held, old.entry.Digest)
	}
	v.held[e.Digest] = h
	return h, nil
}

// holding returns what a guest was told about a blob, if anything, and whether the
// blob is still held. If so, it will be for another while.
func (v *vm) holding(digest string) (h *held, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	h = v.held[digest]
	if ok = h != nil && h.file != nil; ok {
		h.idle.Reset(holdFor)
	}
	return h, ok
}

// lookupOnly finds an entry's metadata without starting a peer transfer or
// holding the blob. It returns nil on a miss.
func (c *Cache) lookupOnly(ctx context.Context, j client, keys []string, version string) *api.CacheEntry {
	e, _ := c.find(ctx, j.vm, api.CacheLookupRequest{Kind: j.kind, RuntimeToken: j.token, Keys: keys, Version: version, LookupOnly: true})
	return e
}

// lookup finds an entry for a job and starts to bring its bytes here. It returns
// nil on a miss.
func (c *Cache) lookup(ctx context.Context, j client, keys []string, version string) *held {
	e, sources := c.find(ctx, j.vm, api.CacheLookupRequest{Kind: j.kind, RuntimeToken: j.token, Keys: keys, Version: version})
	if e == nil {
		return nil
	}
	h, err := c.hold(ctx, j.vm, e, sources)
	if err != nil {
		c.trouble(j.vm, "could not get a cache entry", err)
		return nil
	}
	return h
}

// send answers a GET or HEAD of a signed address.
func (c *Cache) send(w http.ResponseWriter, r *http.Request, v *vm, digest string) {
	// Azure's Go SDK, and BuildKit with it, asks for ranges in its own way.
	if x := r.Header.Get("X-Ms-Range"); x != "" {
		r.Header.Set("Range", x)
	}
	h, _ := v.holding(digest)
	if h == nil {
		h = &held{entry: &api.CacheEntry{}, told: true}
	}
	f, _, err := c.open(r.Context(), digest, h.entry.Size, h.sources)
	if err != nil {
		// Whoever kept the address for long may look the entry up again.
		refuse(w, r, http.StatusForbidden, "AuthenticationFailed", "this machine does not have the blob any more")
		return
	}
	defer f.Close()
	span, ok, err := serveRange(w, r, digest, time.Time{}, f)
	c.sent(v, h, span, ok, err)
}

// sent notes what a guest received. Once it has everything, the blob is let go and
// the job's log can tell.
func (c *Cache) sent(v *vm, h *held, span byteSpan, ok bool, err error) {
	if err != nil {
		c.trouble(v, "could only send a part of a cache entry", err)
	}
	if !ok {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if h.told || !h.addRange(span) || v.ctx.Err() != nil {
		return
	}
	h.told = true
	h.release()
	v.tell(entry{key: h.entry.Key, size: h.entry.Size, took: time.Since(h.found), from: h.from})
}

// serve answers GET and HEAD with ranges. It returns how many bytes it sent, and why
// the blob could not be read if that was so.
func serve(w http.ResponseWriter, r *http.Request, digest string, modified time.Time, f *blob.File) (int64, error) {
	span, ok, err := serveRange(w, r, digest, modified, f)
	if !ok {
		return 0, err
	}
	return span.to - span.from, err
}

// serveRange answers GET and HEAD with ranges. It returns the delivered byte range
// (ok when meaningful for completion tracking), and why the blob could not be read
// if that was so.
func serveRange(w http.ResponseWriter, r *http.Request, digest string, modified time.Time, f *blob.File) (byteSpan, bool, error) {
	content := &reading{File: f}
	// Who reads slower than this on average does not read.
	conn := http.NewResponseController(w)
	_ = conn.SetWriteDeadline(time.Now().Add(5*time.Minute + time.Duration(f.Size()>>20)*time.Second))
	defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
	if r.Context().Err() != nil {
		// The new deadline has replaced the one from the end of the VM.
		panic(http.ErrAbortHandler)
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+strings.TrimPrefix(digest, "sha256:")+`"`)
	m := &meter{ResponseWriter: w}
	http.ServeContent(m, r, "", modified, content)
	if r.Method == http.MethodHead {
		return byteSpan{}, false, content.err
	}
	switch m.status {
	case http.StatusOK:
		return byteSpan{from: 0, to: m.sent}, true, content.err
	case http.StatusPartialContent:
		if strings.HasPrefix(w.Header().Get("Content-Type"), "multipart/") {
			return byteSpan{}, false, content.err
		}
		start, end, ok := parseContentRange(w.Header().Get("Content-Range"))
		if !ok || m.sent <= 0 {
			return byteSpan{}, false, content.err
		}
		n := min(m.sent, end-start+1)
		return byteSpan{from: start, to: start + n}, true, content.err
	}
	return byteSpan{}, false, content.err
}

func parseContentRange(h string) (start, end int64, ok bool) {
	s, found := strings.CutPrefix(h, "bytes ")
	if !found {
		return 0, 0, false
	}
	rng, _, found := strings.Cut(s, "/")
	if !found {
		return 0, 0, false
	}
	a, b, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	end, err = strconv.ParseInt(b, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	return start, end, true
}

// reading remembers why a blob could not be read, which http.ServeContent does not
// tell. It leaves the way to sendfile open: net/http finds the SyscallConn of the
// blob's file.
type reading struct {
	*blob.File
	err error
}

func (r *reading) Seek(offset int64, whence int) (int64, error) {
	n, err := r.File.Seek(offset, whence)
	if err != nil {
		r.err = err
	}
	return n, err
}

func (r *reading) Read(p []byte) (int, error) {
	n, err := r.File.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// meter counts the bytes of an answer and leaves the way to sendfile open.
type meter struct {
	http.ResponseWriter
	status int
	sent   int64
}

func (m *meter) WriteHeader(code int) {
	m.status = code
	m.ResponseWriter.WriteHeader(code)
}

func (m *meter) Write(p []byte) (int, error) {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	n, err := m.ResponseWriter.Write(p)
	m.sent += int64(n)
	return n, err
}

func (m *meter) ReadFrom(r io.Reader) (int64, error) {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	n, err := io.Copy(m.ResponseWriter, r)
	m.sent += n
	return n, err
}
