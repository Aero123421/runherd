package gitlab

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/version"
)

// server reaches whichever of an installation's servers leads.
type server struct {
	access pki.Access
	http   *http.Client
	best   atomic.Int32 // the one that answered last
}

const (
	dialTimeout           = 10 * time.Second
	defaultAttemptTimeout = 30 * time.Second
	instancesPath         = "/api/v1/gitlab/instances"
)

func baseURL(base string) string {
	return strings.TrimRight(base, "/")
}

func instancePath(suffix string) string {
	return instancesPath + suffix
}

func newServer(a pki.Access) *server {
	// Without a proxy, as VMs could not be reached through one.
	return &server{access: a, http: &http.Client{
		Timeout: defaultAttemptTimeout,
		Transport: &http.Transport{
			TLSClientConfig: pki.PinnedTLS(a.Fingerprint), IdleConnTimeout: 90 * time.Second,
			DialContext: (&net.Dialer{Timeout: dialTimeout}).DialContext, TLSHandshakeTimeout: dialTimeout,
		},
	}}
}

func (s *server) attemptTimeout() time.Duration {
	if s.http != nil && s.http.Timeout > 0 {
		return s.http.Timeout
	}
	return defaultAttemptTimeout
}

func (s *server) attemptContext(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	timeout := s.attemptTimeout()
	if dl, ok := ctx.Deadline(); ok && remaining > 1 {
		if rem := time.Until(dl); rem > 0 {
			timeout = min(timeout, rem/time.Duration(remaining))
		}
	}
	return context.WithTimeout(ctx, timeout)
}

// find calls fn with one server after the other until one does what it is asked or
// refuses for good. It begins with the one that did so last.
func (s *server) find(ctx context.Context, fn func(ctx context.Context, base string) error) error {
	var errs []error
	start := int(s.best.Load())
	for n := range s.access.Servers {
		at := (start + n) % len(s.access.Servers)
		base := s.access.Servers[at]
		attemptCtx, cancel := s.attemptContext(ctx, len(s.access.Servers)-n)
		err := fn(attemptCtx, base)
		cancel()
		if err == nil {
			s.best.Store(int32(at))
			return nil
		}
		if e, ok := errors.AsType[*api.Error](err); ok && e.Code != api.CodeNotLeader && e.Code != api.CodeUnavailable && e.Code != api.CodeInternal {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		errs = append(errs, fmt.Errorf("%s: %w", base, err))
	}
	return errors.Join(errs...)
}

func (s *server) call(ctx context.Context, base, method, path string, in, out any) error {
	c := httpjson.Client{HTTP: s.http, Base: baseURL(base), Token: api.Secret(s.access.Token)}
	_, err := c.Do(ctx, method, instancePath(path), in, out)
	return err
}

func (s *server) list(ctx context.Context, group string) (out []api.GitLabInstance, err error) {
	err = s.find(ctx, func(ctx context.Context, base string) error {
		return s.call(ctx, base, http.MethodGet, "?group="+url.QueryEscape(group), nil, &out)
	})
	return out, err
}

// takeOver ends the VMs in the group that were made with another key.
func (s *server) takeOver(ctx context.Context, in api.GitLabInstancesRequest) error {
	return s.find(ctx, func(ctx context.Context, base string) error { return s.call(ctx, base, http.MethodPost, "", in, nil) })
}

// launch asks one server only. When its answer gets lost there may be VMs all the
// same, and asking the next one would make more.
func (s *server) launch(ctx context.Context, in api.GitLabInstancesRequest) (out []api.GitLabInstance, err error) {
	base := s.access.Servers[int(s.best.Load())]
	return out, s.call(ctx, base, http.MethodPost, "", in, &out)
}

func (s *server) end(ctx context.Context, id string) error {
	err := s.find(ctx, func(ctx context.Context, base string) error {
		return s.call(ctx, base, http.MethodDelete, "/"+url.PathEscape(id), nil, nil)
	})
	if httpjson.IsCode(err, api.CodeNotFound) {
		return nil
	}
	return err
}

// dial connects to the SSH server of a VM.
func (s *server) dial(ctx context.Context, id string) (c net.Conn, err error) {
	err = s.find(ctx, func(ctx context.Context, base string) error {
		c, err = s.dialAt(ctx, base, id)
		return err
	})
	return c, err
}

// dialAt has a connection of its own with HTTP/1.1, because HTTP/2 cannot hand one
// over.
func (s *server) dialAt(ctx context.Context, base, id string) (net.Conn, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL(base)+instancePath("/"+url.PathEscape(id)+"/ssh"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.access.Token)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", api.TunnelProtocol)
	req.Header.Set("User-Agent", version.UserAgent)
	conf := pki.PinnedTLS(s.access.Fingerprint)
	conf.NextProtos = []string{"http/1.1"}
	host := req.URL.Host
	if req.URL.Port() == "" {
		host = net.JoinHostPort(req.URL.Hostname(), "443")
	}
	c, err := (&tls.Dialer{NetDialer: &net.Dialer{Timeout: dialTimeout}, Config: conf}).DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	r := bufio.NewReader(c)
	resp, err := (*http.Response)(nil), req.Write(c)
	if err == nil {
		resp, err = http.ReadResponse(r, req)
	}
	var decoded bool
	if err == nil && resp.StatusCode != http.StatusSwitchingProtocols {
		e := &api.Error{}
		decoded = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(e) == nil && e.Code != ""
		if decoded {
			err = e
		} else {
			err = &api.Error{Code: api.CodeInternal, Message: "unexpected answer " + resp.Status}
		}
	}
	if err != nil {
		stop()
		c.Close()
		// A TLS close can wake the handler and produce an empty response
		// just as this attempt expires. Keep a real API error authoritative.
		if !decoded && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if !stop() {
		c.Close()
		return nil, ctx.Err()
	}
	_ = c.SetDeadline(time.Time{})
	return &readAhead{Conn: c, r: r}, nil
}

// readAhead is a connection of which some bytes were read already.
type readAhead struct {
	net.Conn
	r *bufio.Reader
}

func (c *readAhead) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *readAhead) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

func copyHalfClose(dst, src io.ReadWriteCloser, hangUp func()) {
	_, err := io.Copy(dst, src)
	if err != nil {
		hangUp()
		return
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err == nil {
			return
		}
	}
	hangUp()
}

// Join copies both ways between two connections, preserving half-close when
// supported, until both sides finish, an error occurs, or ctx does, and closes both.
func Join(ctx context.Context, a, b io.ReadWriteCloser) {
	hangUp := sync.OnceFunc(func() { a.Close(); b.Close() })
	defer context.AfterFunc(ctx, hangUp)()
	other := make(chan struct{})
	go func() {
		defer close(other)
		copyHalfClose(a, b, hangUp)
	}()
	copyHalfClose(b, a, hangUp)
	<-other
	hangUp()
}
