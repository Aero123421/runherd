// Package httpjson is the JSON-over-HTTP convention that all of Runherd's own
// interfaces share: a JSON body in, a JSON body out, api.Error for failures.
package httpjson

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/version"
)

// MaxBody bounds request and response bodies.
const MaxBody = 16 << 20

// Handler answers with a value, nil for 204, or an error.
type Handler func(r *http.Request) (any, error)

var statuses = map[string]int{
	api.CodeBadRequest:   http.StatusBadRequest,
	api.CodeUnauthorized: http.StatusUnauthorized,
	api.CodeRemoved:      http.StatusGone,
	api.CodeForbidden:    http.StatusForbidden,
	api.CodeNotFound:     http.StatusNotFound,
	api.CodeConflict:     http.StatusConflict,
	api.CodeNotLeader:    http.StatusServiceUnavailable,
	api.CodeUnavailable:  http.StatusServiceUnavailable,
	api.CodeUnsupported:  http.StatusNotImplemented,
	api.CodeInternal:     http.StatusInternalServerError,
}

// Errorf makes an error with one of the api.Code values. The message is shown to
// the caller.
func Errorf(code, format string, args ...any) error {
	return &api.Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

type appliedKey struct{}

// Applied records that a step has already taken effect. Retrying the whole
// request on a new leader could repeat it.
func Applied(ctx context.Context) {
	if applied, ok := ctx.Value(appliedKey{}).(*atomic.Bool); ok {
		applied.Store(true)
	}
}

// Handle turns fn into an http.Handler. Errors that are not api.Errors are
// logged and hidden from the caller.
func Handle(log *slog.Logger, fn Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
		var applied atomic.Bool
		r = r.WithContext(context.WithValue(r.Context(), appliedKey{}, &applied))
		v, err := fn(r)
		if err != nil {
			if applied.Load() && (errors.Is(err, api.ErrNotLeader) || IsCode(err, api.CodeNotLeader) ||
				IsCode(err, api.CodeUnavailable) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				log.Error("request stopped after a completed step", "method", r.Method, "path", r.URL.Path, "error", err)
				write(w, http.StatusInternalServerError, &api.Error{
					Code: api.CodeInternal, Message: "part of the request took effect. Check the result before trying again",
				})
				return
			}
			WriteError(log, w, r, err)
			return
		}
		if v == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		write(w, http.StatusOK, v)
	})
}

// isUncertain reports whether err indicates a side effect may have committed
// without confirming the outcome.
func isUncertain(err error) bool {
	var u interface{ Uncertain() bool }
	return errors.As(err, &u) && u.Uncertain()
}

// WriteError answers with an error.
func WriteError(log *slog.Logger, w http.ResponseWriter, r *http.Request, err error) {
	var e *api.Error
	hasAPI := errors.As(err, &e)
	if isUncertain(err) && (!hasAPI || e.Code == api.CodeNotLeader || e.Code == api.CodeUnavailable) {
		log.Error("request failed with uncertain outcome", "method", r.Method, "path", r.URL.Path, "error", err)
		write(w, http.StatusInternalServerError, &api.Error{
			Code: api.CodeInternal, Message: "the request outcome is unknown. Check the result before trying again",
		})
		return
	}
	if !hasAPI {
		ctx := r.Context()
		canceled := ctx.Err() != nil && errors.Is(err, ctx.Err())
		switch {
		case errors.Is(err, api.ErrNotLeader) || (canceled && errors.Is(context.Cause(ctx), api.ErrNotLeader)):
			e = &api.Error{Code: api.CodeNotLeader, Message: "another server leads, this one stands by"}
		case canceled:
			// The server may be shutting down with the client still connected.
			// An empty return would send 200. The operation's outcome is unknown.
			e = &api.Error{Code: api.CodeInternal, Message: "request interrupted. Check the result before trying again"}
		default:
			log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
			e = &api.Error{Code: api.CodeInternal, Message: "something went wrong, see the server's log"}
		}
	}
	status := statuses[e.Code]
	if status == 0 {
		status = http.StatusInternalServerError
	}
	write(w, status, e)
}

func write(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var errBodyTooLarge = errors.New("body exceeds maximum size")

// defaultClient is used when Client.HTTP is nil so requests do not hang
// indefinitely without a deadline.
var defaultClient = &http.Client{Timeout: 60 * time.Second}

type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if l.n <= 0 {
		var extra [1]byte
		n, err := l.r.Read(extra[:])
		if n > 0 {
			return 0, errBodyTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

func decodeStrict(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing data")
		}
		return err
	}
	return nil
}

// drainJSON verifies that r is empty (or whitespace only) or contains exactly
// one valid JSON value followed by EOF, without buffering the full value.
func drainJSON(r io.Reader) error {
	dec := json.NewDecoder(r)
	depth := 0
	seen := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if depth != 0 {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
		if seen && depth == 0 {
			return errors.New("unexpected trailing data")
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			seen = true
		}
	}
}

// Read decodes a request body. Unknown fields are fine: the other side may be
// newer.
func Read(r *http.Request, v any) error {
	if err := decodeStrict(&limitedReader{r: r.Body, n: MaxBody}, v); err != nil {
		return Errorf(api.CodeBadRequest, "the request body is not valid: %v", err)
	}
	return nil
}

// Client calls one server.
type Client struct {
	HTTP  *http.Client
	Base  string // https://host:port
	Token api.Secret
}

// Do sends in, unless it is nil, and decodes the answer into out, unless that is
// nil. It returns false when there was no content.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Base, "/")+path, body)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", version.UserAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token.Reveal())
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultClient
	}
	if !isSafeMethod(method) && hc.CheckRedirect == nil {
		cp := *hc
		cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &cp
	} else if hc.CheckRedirect == nil || c.Token != "" {
		cp := *hc
		prev := cp.CheckRedirect
		hasToken := c.Token != ""
		cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) > 0 {
				requireSameOrigin := hasToken || via[0].Header.Get("Authorization") != ""
				if req.URL.User != nil || (!strings.EqualFold(req.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "http")) {
					stripAuth(req.Header)
					return fmt.Errorf("refusing redirect to %s://%s", req.URL.Scheme, req.URL.Host)
				}
				if hasHTTPSDowngrade(via, req.URL) {
					stripAuth(req.Header)
					return fmt.Errorf("refusing redirect to %s://%s", req.URL.Scheme, req.URL.Host)
				}
				if requireSameOrigin && !allSameOrigin(via, req.URL) {
					stripAuth(req.Header)
					return fmt.Errorf("refusing redirect to a different origin: %s://%s", req.URL.Scheme, req.URL.Host)
				}
			}
			if prev != nil {
				return prev(req, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
		hc = &cp
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	limited := &limitedReader{r: resp.Body, n: MaxBody}
	if resp.StatusCode/100 != 2 {
		e := &api.Error{}
		if decodeStrict(limited, e) != nil || e.Code == "" {
			e = &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: " + resp.Status}
		}
		return false, e
	}
	if resp.StatusCode == http.StatusNoContent {
		return false, nil
	}
	if out == nil {
		if err := drainJSON(limited); err != nil {
			return true, fmt.Errorf("the server gave an unexpected answer: %s: %w", resp.Status, err)
		}
		return true, nil
	}
	if rv := reflect.ValueOf(out); rv.Kind() == reflect.Pointer && !rv.IsNil() {
		tmp := reflect.New(rv.Elem().Type())
		if err := decodeStrict(limited, tmp.Interface()); err != nil {
			return true, fmt.Errorf("the server gave an unexpected answer: %s: %w", resp.Status, err)
		}
		rv.Elem().Set(tmp.Elem())
		return true, nil
	}
	if err := decodeStrict(limited, out); err != nil {
		return true, fmt.Errorf("the server gave an unexpected answer: %s: %w", resp.Status, err)
	}
	return true, nil
}

// Decided reports whether err is a server's own answer, so that asking another
// address would not help.
func Decided(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Code != api.CodeNotLeader && e.Code != api.CodeUnavailable
}

// Replayable reports whether err proves the request was never executed by the
// server, so trying another address is safe even for a call with side effects.
func Replayable(err error) bool {
	if IsCode(err, api.CodeNotLeader) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

func isSafeMethod(method string) bool {
	switch method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

func sameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil &&
		strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(normalizedHost(a), normalizedHost(b))
}

func normalizedHost(u *url.URL) string {
	host, port := u.Hostname(), u.Port()
	if (strings.EqualFold(u.Scheme, "https") && port == "443") || (strings.EqualFold(u.Scheme, "http") && port == "80") {
		port = ""
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func allSameOrigin(via []*http.Request, dest *url.URL) bool {
	for _, prev := range via {
		if !sameOrigin(prev.URL, dest) {
			return false
		}
	}
	return true
}

func hasHTTPSDowngrade(via []*http.Request, dest *url.URL) bool {
	if strings.EqualFold(dest.Scheme, "https") {
		return false
	}
	for _, prev := range via {
		if strings.EqualFold(prev.URL.Scheme, "https") {
			return true
		}
	}
	return false
}

func stripAuth(h http.Header) {
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("Cookie")
}

// CanRetry reports whether trying another server after err is safe for method.
// Decided errors are never retried. Safe methods may retry any undecided error;
// other methods may only retry when Replayable(err) is true.
func CanRetry(method string, err error) bool {
	if err == nil || Decided(err) {
		return false
	}
	if isSafeMethod(method) {
		return true
	}
	return Replayable(err)
}

// IsCode reports whether err is an api.Error with the code.
func IsCode(err error, code string) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Code == code
}
