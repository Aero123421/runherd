package cache

import (
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
)

const (
	// silence is how long a guest may pause in the middle of an upload.
	silence = 2 * time.Minute
	// maxBlock is only there to keep sums of sizes from overflowing.
	maxBlock = 1 << 40
)

// receive answers what the Azure SDKs send to upload a block blob.
func (c *Cache) receive(w http.ResponseWriter, r *http.Request, u *upload) {
	body := newIncoming(w, r)
	err := c.take(u, body, func() error {
		q := r.URL.Query()
		comp, name, size := q.Get("comp"), q.Get("blockid"), r.ContentLength
		switch {
		case comp == "blocklist":
			return u.list(body)
		case size < 0 || size > maxBlock:
			return httpjson.Errorf(api.CodeBadRequest, "an upload needs a Content-Length")
		case comp == "":
			return u.whole(r.Context(), c.o.Blobs, size, body)
		case comp == "block" && size > 0 && name != "" && len(name) <= 88:
			return u.put(r.Context(), c.o.Blobs, name, -1, size, body)
		}
		return httpjson.Errorf(api.CodeBadRequest, "only block blobs can be uploaded")
	})
	if err != nil {
		// Never one of the codes that make clients try again for minutes.
		refuseUpload(w, r, http.StatusBadRequest, "UploadFailed", reason(err))
		return
	}
	created(w, r)
}

func created(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC().Format(http.TimeFormat)
	h := w.Header()
	h.Set("Date", now)
	h.Set("Last-Modified", now)
	h.Set("ETag", `"`+id.New("etag")+`"`)
	h.Set("X-Ms-Request-Id", id.New("req")) // BuildKit crashes without one
	h.Set("X-Ms-Version", cmp.Or(r.Header.Get("X-Ms-Version"), "2021-12-02"))
	h.Set("X-Ms-Request-Server-Encrypted", "true")
	w.WriteHeader(http.StatusCreated)
}

// list takes the order of the blocks.
func (u *upload) list(body io.Reader) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	var in struct {
		Blocks []struct {
			ID string `xml:",chardata"`
		} `xml:",any"`
	}
	if err := xml.NewDecoder(io.LimitReader(body, int64(4096+256*len(u.blocks)))).Decode(&in); err != nil {
		return httpjson.Errorf(api.CodeBadRequest, "the list of blocks is not valid: %v", err)
	}
	order := make([]*block, len(in.Blocks))
	for i, listed := range in.Blocks {
		if order[i] = u.blocks[strings.TrimSpace(listed.ID)]; order[i] == nil {
			return httpjson.Errorf(api.CodeBadRequest, "a block of the list was not uploaded")
		}
	}
	u.order = order
	return nil
}

// blockNumber finds the number in a block's ID. The JavaScript SDK puts twelve
// digits behind a UUID, the Go SDK a binary number and zeros. Others use nothing
// but digits, or random IDs.
func blockNumber(id string) (int64, bool) {
	b, err := base64.StdEncoding.DecodeString(id)
	if err != nil {
		return 0, false
	}
	digits := string(b)
	if len(b) == 48 {
		digits = digits[36:]
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil && len(b) == 64 {
		n, err = int64(binary.BigEndian.Uint32(b[16:])), nil
	}
	return n, err == nil && 0 <= n && n < maxBlocks
}

// incoming is a body that must keep coming. It remembers whether the client failed
// to send it.
type incoming struct {
	r     *http.Request
	conn  *http.ResponseController
	heard *atomic.Pointer[time.Time] // of the upload that it is for, if any
	err   error
}

func newIncoming(w http.ResponseWriter, r *http.Request) *incoming {
	return &incoming{r: r, conn: http.NewResponseController(w)}
}

func (i *incoming) Read(p []byte) (int, error) {
	now := time.Now()
	_ = i.conn.SetReadDeadline(now.Add(silence))
	if i.heard != nil {
		i.heard.Store(&now)
	}
	if i.err = i.r.Context().Err(); i.err != nil {
		return 0, i.err // the new deadline has replaced the one from the end of the VM
	}
	n, err := i.r.Body.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		i.err = err
	}
	return n, err
}
