package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const (
	adminSocketName    = "admin.sock"
	adminSocketMaxPath = 103 // macOS sun_path limit (others allow a few more)
)

// adminConn carries the verified local peer identity for an accepted admin
// socket connection.
type adminConn struct {
	net.Conn
	peer string
}

// adminListener verifies each peer before returning the connection and fails
// closed on verification errors or unauthorized peers.
type adminListener struct {
	net.Listener
	verify     func(net.Conn) (string, error)
	onReject   func(error)
	closeExtra func()
	closeOnce  sync.Once
}

func (l *adminListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.verify == nil {
			_ = c.Close()
			continue
		}
		peer, err := l.verify(c)
		if err != nil || peer == "" {
			_ = c.Close()
			if l.onReject != nil {
				l.onReject(err)
			}
			continue
		}
		return &adminConn{Conn: c, peer: peer}, nil
	}
}

func (l *adminListener) Close() error {
	err := l.Listener.Close()
	l.closeOnce.Do(func() {
		if l.closeExtra != nil {
			l.closeExtra()
		}
	})
	return err
}

// socket serves the admin API on admin.sock in the data directory. Only the
// verified local service account (or root / Administrators) is granted access.
func (p *adminPart) socket(ctx context.Context, s *Server) {
	admin := p.api()
	p.keep(ctx, s, adminSocketName, func() (net.Listener, error) { return s.listenAdmin(ctx) }, &http.Server{
		Handler: adminSocketHandler(admin),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			ac, ok := c.(*adminConn)
			if !ok || ac.peer == "" {
				return ctx
			}
			return auth.With(ctx, auth.Identity{Name: "local:" + ac.peer, Role: api.RoleAdmin})
		},
	})
}

func adminSocketHandler(admin http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Fail closed if a request ever reaches the socket handler without a
		// verified local peer identity attached by ConnContext.
		if _, ok := auth.From(r.Context()); !ok {
			http.Error(w, "unauthorized local peer", http.StatusUnauthorized)
			return
		}
		// Don't let ServeMux redirect a local command outside the admin API.
		if !strings.HasPrefix(path.Clean(r.URL.Path), "/api/v1/") {
			http.NotFound(w, r)
			return
		}
		admin.ServeHTTP(w, r)
	})
}

// standBy tells people on this machine until ctx ends that another server leads.
func (s *Server) standBy(ctx context.Context) {
	l, err := s.listenAdmin(ctx)
	if err == nil {
		err = adminServe(ctx, l, &http.Server{Handler: httpjson.Handle(s.log, func(*http.Request) (any, error) {
			return nil, httpjson.Errorf(api.CodeNotLeader, "another server leads, this one stands by")
		})})
	}
	if err != nil {
		s.log.Warn("commands on this machine do not work", "error", err)
	}
}

// Log the first refused connection on a listener. Otherwise a service
// configuration error looks like a connection reset on every CLI retry.
func (s *Server) listenAdmin(ctx context.Context) (net.Listener, error) {
	l, err := adminListen(ctx, s.cfg.DataDir)
	if a, ok := l.(*adminListener); ok && s.log != nil {
		var once sync.Once
		a.onReject = func(err error) {
			once.Do(func() { s.log.Warn("rejected local admin connection", "error", err) })
		}
	}
	return l, err
}

// api is the admin API without anything else that the main listener serves.
func (p *adminPart) api() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", p.mux)
	return mux
}

// adminListen opens the local admin channel restricted to the server's own
// account and local system administrators.
func adminListen(ctx context.Context, dir string) (net.Listener, error) {
	p := filepath.Join(dir, adminSocketName)
	if len(p) > adminSocketMaxPath {
		return nil, fmt.Errorf("%s is too long for the name of a socket; choose a data_dir with up to %d characters", p, adminSocketMaxPath-len(adminSocketName)-1)
	}
	return adminListenPlatform(ctx, dir, adminSocketName)
}
