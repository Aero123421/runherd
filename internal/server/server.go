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
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// Server is one server process. Only the one that leads does anything.
type Server struct {
	cfg          config.Server
	log          *slog.Logger
	db           *store.Store
	box          *secrets.Box
	ca           *pki.CA
	fleet        *fleet.Fleet
	github       *github.Controller
	http         *http.Client // for everything outside
	recoveryMode bool
	recovery     *recoveryState
	leadInfo     api.LeaderInfo

	// Parts with a file of their own.
	admin  adminPart
	apps   appsPart
	cache  cachePart
	images imagesPart
	gitlab gitlabPart

	// Addr is the address of the listener once Run has opened it.
	Addr     chan string
	listener net.Listener  // for tests, instead of a new one
	ready    chan struct{} // closed once this server leads
}

// New prepares a server. It does not lead yet.
func New(ctx context.Context, cfg config.Server, log *slog.Logger) (*Server, error) {
	if err := private.Own(cfg.DataDir); err != nil {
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
	db, err := store.Open(ctx, dsn, filepath.Join(cfg.DataDir, store.File))
	if err != nil {
		return nil, err
	}
	// Now, because a server that stands by would otherwise find out when it is needed.
	if _, err := pki.Exists(ctx, db, box); err != nil {
		db.Close()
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
	client := scaleset.NewHTTPClient(c)
	normalizedHost := func(u *url.URL) string {
		host, port := u.Hostname(), u.Port()
		if (strings.EqualFold(u.Scheme, "https") && port == "443") || (strings.EqualFold(u.Scheme, "http") && port == "80") {
			port = ""
		}
		if port == "" {
			return host
		}
		return net.JoinHostPort(host, port)
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.User != nil {
			return errors.New("refusing redirect with userinfo")
		}
		if !strings.EqualFold(req.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "http") {
			return fmt.Errorf("refusing redirect to scheme %q", req.URL.Scheme)
		}
		same := true
		for _, prev := range via {
			if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				return fmt.Errorf("refusing redirect from https to %s", req.URL.Scheme)
			}
			if !strings.EqualFold(prev.URL.Scheme, req.URL.Scheme) ||
				!strings.EqualFold(normalizedHost(prev.URL), normalizedHost(req.URL)) {
				same = false
			}
		}
		if !same {
			// Strip credentials across origins while still allowing safe GET/HEAD
			// redirects such as GitHub archive downloads to signed storage.
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
			if req.Method != http.MethodGet && req.Method != http.MethodHead {
				return fmt.Errorf("refusing cross-origin redirect for %s", req.Method)
			}
		}
		return nil
	}
	return client, nil
}

// Run serves until ctx ends or another server takes over. It returns nil only
// when ctx ended.
func (s *Server) Run(ctx context.Context) error {
	defer s.db.Close()
	s.log.Info("waiting to lead")
	waits, leads := context.WithCancel(ctx)
	var standby sync.WaitGroup
	var info api.LeaderInfo
	lost, release, err := s.db.LeadWithInfo(ctx, func() api.LeaderInfo {
		info = s.selfLeaderInfo()
		return info
	}, func() {
		if s.recoveryMode {
			s.log.Warn("another server leads this database; stop all other Runherd servers before continuing recovery")
		} else {
			s.log.Info("another server leads, this one stands by")
		}
		standby.Go(func() { s.standBy(waits) })
	})
	leads()
	standby.Wait() // the leader needs the same sockets
	if err != nil {
		return err
	}
	s.leadInfo = info
	defer release()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-lost:
			cancel(fmt.Errorf("the database lock was lost, another server may lead now: %w", api.ErrNotLeader))
		case <-ctx.Done():
		}
	}()
	if s.recoveryMode {
		err = s.openRecovery(ctx)
	} else {
		err = s.open(ctx)
	}
	if err != nil {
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
	if err := s.db.EnsureJobIndexes(ctx); err != nil {
		return err
	}
	if err := s.db.EnsureCacheIndexes(ctx); err != nil {
		return err
	}
	if err := s.db.EnsureSessionIndexes(ctx); err != nil {
		return err
	}
	if err := s.db.EnsureUsageIndexes(ctx); err != nil {
		return err
	}
	initial, err := s.admin.audit.prepare(s)
	if err != nil {
		return err
	}
	if s.ca, err = pki.OpenWith(ctx, s.db, s.box, initial); err != nil {
		return err
	}
	var minJobs map[string]int
	for _, g := range s.cfg.GitHub {
		if g.MinJobs > 0 {
			if minJobs == nil {
				minJobs = map[string]int{}
			}
			minJobs[g.Name] = g.MinJobs
		}
	}
	s.admin.metrics.open()
	if err := s.images.seedDiskGiB(ctx, s); err != nil {
		return err
	}
	if s.fleet, err = fleet.Open(ctx, s.db, s.box, fleet.Config{
		Sizes: s.cfg.Sizes, Warm: s.cfg.Warm, Jobs: s.cfg.Jobs,
		MinJobs: minJobs, MinVMs: s.cfg.GitLab.MinVMs,
		ImageDiskGiB: s.images.diskGiB, Settings: s.settings,
		Saved: s.admin.metrics.observeInstance,
	}, s.log); err != nil {
		return err
	}
	if err := s.applyRevokedAgents(ctx); err != nil {
		return err
	}
	if s.http, err = outbound(s.cfg); err != nil {
		return err
	}
	s.github = &github.Controller{
		DB: s.db, Box: s.box, Fleet: s.fleet, Apps: s.cfg.GitHub, Sizes: s.cfg.Sizes, Jobs: s.cfg.Jobs, HTTP: s.http, Log: s.log,
	}
	for _, p := range s.parts() {
		if err := p.open(ctx, s); err != nil {
			return err
		}
	}
	close(s.ready)
	return nil
}

// part is a piece of the server that nothing else depends on.
type part interface {
	// open runs once this server leads, before routes and run.
	open(ctx context.Context, s *Server) error
	routes(s *Server, mux *http.ServeMux)
	// run works in the background until ctx ends. An error stops the server.
	run(ctx context.Context, s *Server) error
}

func (s *Server) parts() []part { return []part{&s.admin, &s.apps, &s.cache, &s.images, &s.gitlab} }

func (s *Server) serve(ctx context.Context) error {
	l, err := s.listener, error(nil)
	if l == nil {
		l, err = (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Listen)
	}
	if err != nil {
		return err
	}
	s.Addr <- l.Addr().String()
	s.log.Info("ready", "address", l.Addr().String())
	g, ctx := errgroup.WithContext(ctx)
	handler := s.routes()
	if s.recovery != nil {
		handler = s.recovery.routes(s.ca, s.log)
	}
	srv := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute,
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
	if s.recovery != nil {
		return g.Wait()
	}
	g.Go(func() error { s.fleet.Run(ctx); return nil })
	g.Go(func() error { s.forget(ctx); return nil })
	for _, p := range s.parts() {
		g.Go(func() error {
			if err := p.run(ctx, s); ctx.Err() == nil {
				return err
			}
			return nil
		})
	}
	g.Go(func() error {
		if err := s.github.Run(ctx); ctx.Err() == nil {
			return err
		}
		return nil
	})
	return g.Wait()
}

const (
	// remembered is how long finished jobs and their VMs stay in the database.
	remembered         = 30 * 24 * time.Hour
	cleanupDelayMin    = time.Minute
	cleanupDelayJitter = 4 * time.Minute
)

// cleanupDelay returns a small randomized stagger before first startup cleanup.
func cleanupDelay() time.Duration {
	return cleanupDelayMin + rand.N(cleanupDelayJitter)
}

// forget removes what is long over, and tries every hour.
func (s *Server) forget(ctx context.Context) {
	s.forgetEvery(ctx, time.Hour, cleanupDelay())
}

func (s *Server) forgetEvery(ctx context.Context, every, firstDelay time.Duration) {
	if ctx.Err() != nil {
		return
	}
	first := time.NewTimer(firstDelay)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if err := s.db.Prune(ctx, time.Now().Add(-remembered)); err != nil && ctx.Err() == nil {
			s.log.Error("could not remove old jobs", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// settings is what every machine should know. The fleet calls it with its lock
// held.
func (s *Server) settings(a *store.Agent) api.AgentSettings {
	return api.AgentSettings{
		Reach: s.cfg.Network.Reach(), Proxy: s.cfg.Network.GuestProxy(),
		SigningKey: s.ca.SigningKey(), Images: s.images.specs(s, a),
		Replicate: s.cache.replicasFor(a.ID),
	}
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	s.agentRoutes(mux)
	for _, p := range s.parts() {
		p.routes(s, mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	return mux
}
