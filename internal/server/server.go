// Package server is the center of an installation: it talks to GitHub, decides
// where VMs run, keeps the cache index and answers people.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"golang.org/x/sync/errgroup"

	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/fleet"
	"runherd/internal/github"
	"runherd/internal/pki"
	"runherd/internal/secrets"
	"runherd/internal/store"
)

// Server is one server process. Only the one that leads does anything.
type Server struct {
	cfg    config.Server
	log    *slog.Logger
	db     *store.Store
	box    *secrets.Box
	ca     *pki.CA
	fleet  *fleet.Fleet
	github *github.Controller

	// Addr is the address of the listener once Run has opened it.
	Addr  chan string
	ready chan struct{} // closed once this server leads
}

// New prepares a server. It does not lead yet.
func New(ctx context.Context, cfg config.Server, log *slog.Logger) (*Server, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	dsn, err := databaseURL(cfg)
	if err != nil {
		return nil, err
	}
	box, err := secrets.Open(ctx, cfg.MasterKey, true)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, dsn, filepath.Join(cfg.DataDir, "runherd.db"))
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, log: log, db: db, box: box, Addr: make(chan string, 1), ready: make(chan struct{})}, nil
}

func databaseURL(cfg config.Server) (string, error) {
	if cfg.DatabasePasswordFile == "" {
		return cfg.Database, nil
	}
	pw, err := os.ReadFile(cfg.DatabasePasswordFile)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(cfg.Database)
	if err != nil {
		return "", errors.New("database: not a valid address")
	}
	u.User = url.UserPassword(u.User.Username(), strings.TrimSpace(string(pw)))
	return u.String(), nil
}

// outbound is the HTTP client for everything outside, with the configured proxy
// and certificates.
func outbound(cfg config.Server) (*http.Client, error) {
	c := scaleset.HTTPClientConfig{}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s contains no certificate", cfg.CAFile)
		}
		c.RootCAs = pool
	}
	if cfg.Proxy != "" {
		u, err := url.Parse(cfg.Proxy)
		if err != nil {
			return nil, errors.New("proxy: not a valid address")
		}
		c.Proxy = func(*http.Request) (*url.URL, error) { return u, nil }
	}
	return scaleset.NewHTTPClient(c), nil
}

// Run serves until ctx ends or another server takes over. It returns nil only
// when ctx ended.
func (s *Server) Run(ctx context.Context) error {
	defer s.db.Close()
	s.log.Info("waiting to lead")
	lost, release, err := s.db.Lead(ctx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-lost:
			cancel(errors.New("the database lock was lost, another server may lead now"))
		case <-ctx.Done():
		}
	}()
	if err := s.open(ctx); err != nil {
		return err
	}
	err = s.serve(ctx)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// open loads everything a leader needs.
func (s *Server) open(ctx context.Context) (err error) {
	if s.ca, err = pki.Open(ctx, s.db, s.box); err != nil {
		return err
	}
	if s.fleet, err = fleet.Open(ctx, s.db, s.box, fleet.Config{
		Sizes: s.cfg.Sizes, Warm: s.cfg.Warm, Jobs: s.cfg.Jobs, Settings: s.settings,
	}, s.log); err != nil {
		return err
	}
	client, err := outbound(s.cfg)
	if err != nil {
		return err
	}
	s.github = &github.Controller{
		DB: s.db, Box: s.box, Fleet: s.fleet, Apps: s.cfg.GitHub, Sizes: s.cfg.Sizes, Jobs: s.cfg.Jobs, HTTP: client, Log: s.log,
	}
	close(s.ready)
	return nil
}

func (s *Server) serve(ctx context.Context) error {
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	s.Addr <- l.Addr().String()
	s.log.Info("ready", "address", l.Addr().String())
	g, ctx := errgroup.WithContext(ctx)
	srv := &http.Server{
		Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog:    slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	g.Go(func() error {
		if err := srv.Serve(tls.NewListener(l, s.ca.ServerTLS())); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if srv.Shutdown(stop) != nil {
			_ = srv.Close()
		}
		return nil
	})
	g.Go(func() error { s.fleet.Run(ctx); return nil })
	g.Go(func() error {
		if err := s.github.Run(ctx); ctx.Err() == nil {
			return err
		}
		return nil
	})
	return g.Wait()
}

// settings is what every machine should know.
func (s *Server) settings(a *store.Agent) api.AgentSettings {
	out := api.AgentSettings{AllowPrivate: s.cfg.Network.AllowPrivate}
	for name, img := range s.cfg.Images {
		p := api.Platform{OS: img.OS, Arch: img.Arch}
		if slices.ContainsFunc(a.Facts.Backends, func(b api.BackendFacts) bool { return slices.Contains(b.Guests, p) }) {
			out.Images = append(out.Images, api.ImageSpec{Name: name, Platform: p, Source: img.Source})
		}
	}
	slices.SortFunc(out.Images, func(a, b api.ImageSpec) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	s.agentRoutes(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	return mux
}
