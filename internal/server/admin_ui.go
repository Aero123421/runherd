package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/ui"
)

// openUI prepares the web interface.
func (p *adminPart) openUI(s *Server) (err error) {
	if s.cfg.UI.Listen == "off" {
		return nil
	}
	address := uiPublicURL(s.cfg.UI)
	if s.cfg.UI.Cert != "" {
		p.cert = &uiCertificate{certFile: s.cfg.UI.Cert, keyFile: s.cfg.UI.Key, log: s.log}
		if u, err := url.Parse(address); err == nil {
			p.cert.host = u.Hostname()
		}
		p.cert.problems() // the log should not wait for the first visitor
	}
	p.web, err = auth.NewWeb(auth.Config{
		URL: address, Auth: s.cfg.Auth, DB: s.db, Box: s.box, HTTP: s.http, Audit: s.audit, Log: s.log,
	})
	return err
}

func (p *adminPart) uiHandler(s *Server) http.Handler {
	// Whoever takes over a browser must not get anything that outlives its
	// session, nor a way into a VM.
	admin := p.api()
	for _, pattern := range []string{"POST /api/v1/tokens", "POST /api/v1/join", "POST /api/v1/login-link", "/api/v1/gitlab/"} {
		admin.Handle(pattern, httpjson.Handle(s.log, func(*http.Request) (any, error) {
			return nil, httpjson.Errorf(api.CodeForbidden, "the web interface does not hand out secrets; use the command line")
		}))
	}
	web := p.web.Handler(admin, ui.Handler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Load balancers commonly probe /healthz using the node IP in Host.
		if isHealthPath(r) {
			s.serveUIHealth(w, r)
			return
		}
		web.ServeHTTP(w, r)
	})
}

// ui serves the web interface on an address of its own. Nothing that machines
// use can be reached there.
func (p *adminPart) ui(ctx context.Context, s *Server) {
	if p.web == nil {
		return
	}
	handler := p.uiHandler(s)
	p.keep(ctx, s, "web interface", func() (net.Listener, error) {
		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.UI.Listen)
		if err != nil || p.cert == nil {
			return l, err
		}
		return tls.NewListener(l, &tls.Config{GetCertificate: p.cert.get, NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12}), nil
	}, &http.Server{Handler: handler, ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10})
}

// adminFault is why something does not work at the moment.
type adminFault struct {
	err   error
	since time.Time
}

// keep has srv answer until ctx ends. Jobs run without it, so what goes wrong is
// told and tried again, but stops nothing.
func (p *adminPart) keep(ctx context.Context, s *Server, what string, listen func() (net.Listener, error), srv *http.Server) {
	srv.ErrorLog = slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)
	srv.ReadHeaderTimeout, srv.IdleTimeout = 10*time.Second, 2*time.Minute
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	note := func(err error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if err == nil {
			delete(p.faults, what)
			return
		}
		was, ok := p.faults[what]
		if !ok {
			was.since = time.Now().UTC()
		}
		if !ok || was.err.Error() != err.Error() {
			s.log.Error("could not serve the "+what+", trying again", "error", err)
		}
		p.faults[what] = adminFault{err, was.since}
	}
	for {
		l, err := listen()
		if err == nil {
			note(nil)
			err = adminServe(ctx, l, srv)
		}
		if ctx.Err() != nil {
			return
		}
		note(err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// adminServe answers on l until ctx ends.
func adminServe(ctx context.Context, l net.Listener, srv *http.Server) error {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if srv.Shutdown(wait) != nil {
			_ = srv.Close()
		}
	})
	err := srv.Serve(l)
	if stop() {
		return err // it did not end because of ctx
	}
	<-done
	return nil
}

// listenerProblems lists what does not listen, and what is wrong with the
// certificate.
func (p *adminPart) listenerProblems() (out []api.Problem) {
	p.mu.Lock()
	for _, what := range slices.Sorted(maps.Keys(p.faults)) {
		f := p.faults[what]
		out = append(out, api.Problem{
			Subject: what, Message: "It does not work: " + f.err.Error(), Since: f.since,
			Fix: "Jobs are not affected. Correct the configuration or free the address. It is tried again by itself.",
		})
	}
	p.mu.Unlock()
	if p.cert != nil {
		out = append(out, p.cert.problems()...)
	}
	return out
}

// uiCertificate reads the certificate again when its files change, so that
// renewing it needs no restart.
type uiCertificate struct {
	certFile, keyFile string
	host              string // browsers expect this name in it
	log               *slog.Logger

	mu    sync.Mutex
	cert  *tls.Certificate
	stamp string    // of the files that cert is from
	err   error     // why the files cannot be used as they are now
	since time.Time // since when
}

func (c *uiCertificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.look()
	if c.cert == nil {
		return nil, c.err
	}
	return c.cert, nil
}

// look reads the files again if they have changed. The old certificate stays in
// use while they do not fit together, such as in the middle of a renewal.
func (c *uiCertificate) look() {
	err := c.load()
	if err != nil && c.err == nil {
		c.since = time.Now().UTC()
		c.log.Error("could not read the certificate of the web interface", "error", err)
	}
	c.err = err
}

func (c *uiCertificate) load() error {
	stamp := ""
	for _, file := range []string{c.certFile, c.keyFile} {
		info, err := os.Stat(file)
		if err != nil {
			return err
		}
		stamp += fmt.Sprintln(info.ModTime().UnixNano(), info.Size())
	}
	if stamp == c.stamp {
		return nil
	}
	cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return err
	}
	c.cert, c.stamp = &cert, stamp
	return nil
}

func (c *uiCertificate) problems() (out []api.Problem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.look()
	add := func(since time.Time, format string, args ...any) {
		out = append(out, api.Problem{
			Subject: "web interface", Message: "The certificate " + fmt.Sprintf(format, args...), Since: since,
			Fix: "Put a new certificate and its key into ui.cert and ui.key. No restart is needed.",
		})
	}
	if c.err != nil {
		add(c.since, "cannot be used: %v", c.err)
	}
	if c.cert == nil || c.cert.Leaf == nil {
		return out
	}
	const soon = 14 * 24 * time.Hour
	leaf := c.cert.Leaf
	switch left := time.Until(leaf.NotAfter); {
	case left <= 0:
		add(leaf.NotAfter, "has ended on %s", leaf.NotAfter.Format(time.DateOnly))
	case left < soon:
		add(leaf.NotAfter.Add(-soon), "ends on %s", leaf.NotAfter.Format(time.DateOnly))
	case time.Now().Before(leaf.NotBefore):
		add(leaf.NotBefore, "is not valid before %s; is the clock of this server right?", leaf.NotBefore.Format(time.RFC3339))
	}
	if err := leaf.VerifyHostname(c.host); err != nil {
		add(leaf.NotBefore, "is not made for the name in ui.url: %v", err)
	}
	return out
}

func (a adminAPI) loginLink(r *http.Request, who auth.Identity) (any, error) {
	if a.admin.web == nil {
		return nil, httpjson.Errorf(api.CodeConflict, "the web interface is off; set ui.listen in the server's configuration")
	}
	if err := a.audit(r.Context(), who, "link.create", "", nil); err != nil {
		return nil, err
	}
	address, until, err := a.admin.web.Link(who.Name)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeConflict, "%v", err)
	}
	return api.LoginLinkResponse{URL: api.Secret(address), ExpiresAt: until}, nil
}
