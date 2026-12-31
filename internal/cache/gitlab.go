package cache

import (
	"context"
	"net"
	"net/http"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// object answers the presigned S3 requests of GitLab's runner. The server has the
// key to check them with.
func (c *Cache) object(w http.ResponseWriter, r *http.Request) {
	address, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		address = r.RemoteAddr
	}
	if !c.enter(address) {
		refuse(w, r, http.StatusServiceUnavailable, "SlowDown", "this VM sends too many requests at a time")
		return
	}
	defer c.leave(address)
	if !r.URL.Query().Has("X-Amz-Signature") {
		refuse(w, r, http.StatusForbidden, "AccessDenied", "only presigned requests are answered")
		return
	}
	in := api.ObjectRequest{Method: r.Method, Host: r.Host, Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery, Header: map[string]string{}}
	for name, values := range r.Header {
		in.Header[strings.ToLower(name)] = strings.Join(values, ",")
	}
	var out api.ObjectResponse
	err = c.ask(r.Context(), "object", in, &out)
	if err != nil {
		c.trouble(c.vm(""), "a GitLab cache request failed", err)
	}
	switch {
	case httpjson.IsCode(err, api.CodeForbidden):
		refuse(w, r, http.StatusForbidden, "AccessDenied", reason(err))
	case r.Method == http.MethodPut && err == nil:
		c.putObject(w, r, address, out)
	case r.Method == http.MethodPut:
		// The runner tries again after this one, and goes on without a cache then.
		refuse(w, r, http.StatusServiceUnavailable, "ServiceUnavailable", reason(err))
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		refuse(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "objects can be read and written, nothing else")
	case err != nil || out.Entry == nil || !c.getObject(w, r, out):
		refuse(w, r, http.StatusNotFound, "NoSuchKey", "there is no such object")
	}
}

// enter counts a request, unless the VM has too many. VMs must not be able to keep
// each other from their caches.
func (c *Cache) enter(address string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy[address] >= maxRequests {
		return false
	}
	c.busy[address]++
	return true
}

func (c *Cache) leave(address string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy[address]--; c.busy[address] == 0 {
		delete(c.busy, address)
	}
}

// getObject answers a GET or HEAD, or returns false when the bytes cannot be had.
func (c *Cache) getObject(w http.ResponseWriter, r *http.Request, o api.ObjectResponse) bool {
	e, v := o.Entry, c.vm("")
	// The runner comes for one part after the other, and a transfer must go on
	// between them.
	h, ok := v.holding(e.Digest)
	var err error
	if !ok {
		h, err = c.hold(r.Context(), v, e, o.Sources)
	}
	var f *blob.File
	if err == nil {
		f, _, err = c.open(r.Context(), e.Digest, e.Size, o.Sources)
	}
	if err != nil {
		c.trouble(v, "could not get a GitLab cache", err)
		return false
	}
	defer f.Close()
	for name, value := range e.Meta {
		w.Header().Set("X-Amz-Meta-"+strings.TrimPrefix(strings.ToLower(name), "x-amz-meta-"), value)
	}
	span, ok, err := serveRange(w, r, e.Digest, e.CreatedAt, f)
	c.sent(v, h, span, ok, err)
	return true
}

func (c *Cache) putObject(w http.ResponseWriter, r *http.Request, address string, o api.ObjectResponse) {
	size := r.ContentLength
	u := client{vm: c.vm(""), kind: api.CacheObject}.newUpload(r.URL.Path, "", size)
	u.from, u.reservation, u.max = address, o.Upload, o.MaxBytes
	body := newIncoming(w, r)
	err := c.take(u, body, func() error {
		if size < 0 || size > maxBlock {
			return httpjson.Errorf(api.CodeBadRequest, "an upload needs a Content-Length")
		}
		return u.whole(r.Context(), c.o.Blobs, size, body)
	})
	if err == nil {
		_, err = c.finish(r.Context(), u, size)
	}
	if err != nil {
		c.abort(context.WithoutCancel(r.Context()), u)
		refuseUpload(w, r, http.StatusBadRequest, "UploadFailed", reason(err))
		return
	}
	w.Header().Set("ETag", `"`+strings.TrimPrefix(u.digest, "sha256:")+`"`)
	w.WriteHeader(http.StatusOK)
}
