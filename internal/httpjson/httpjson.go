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
	"net/http"
	"strings"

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

// Handle turns fn into an http.Handler. Errors that are not api.Errors are
// logged and hidden from the caller.
func Handle(log *slog.Logger, fn Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
		v, err := fn(r)
		if err != nil {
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

// WriteError answers with an error.
func WriteError(log *slog.Logger, w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // the caller has left
	}
	var e *api.Error
	if !errors.As(err, &e) {
		log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		e = &api.Error{Code: api.CodeInternal, Message: "something went wrong, see the server's log"}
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

// Read decodes a request body. Unknown fields are fine: the other side may be
// newer.
func Read(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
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
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, MaxBody)
	if resp.StatusCode/100 != 2 {
		e := &api.Error{}
		if json.NewDecoder(limited).Decode(e) != nil || e.Code == "" {
			e = &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: " + resp.Status}
		}
		return false, e
	}
	if resp.StatusCode == http.StatusNoContent {
		return false, nil
	}
	if out == nil {
		return true, nil
	}
	return true, json.NewDecoder(limited).Decode(out)
}

// Decided reports whether err is a server's own answer, so that asking another
// address would not help.
func Decided(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Code != api.CodeNotLeader && e.Code != api.CodeUnavailable
}

// IsCode reports whether err is an api.Error with the code.
func IsCode(err error, code string) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Code == code
}
