package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// socket serves the admin API on admin.sock in the data directory. Whoever may
// open it is an administrator, so the command line works on this machine without
// any setup.
func (p *adminPart) socket(ctx context.Context, s *Server) {
	admin := p.api()
	p.keep(ctx, s, "admin.sock", func() (net.Listener, error) { return adminListen(ctx, s.cfg.DataDir) }, &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Don't let ServeMux redirect a local command outside the admin API.
			if !strings.HasPrefix(path.Clean(r.URL.Path), "/api/v1/") {
				http.NotFound(w, r)
				return
			}
			admin.ServeHTTP(w, r)
		}),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return auth.With(ctx, auth.Identity{Name: "local:" + adminPeer(c), Role: api.RoleAdmin})
		},
	})
}

// standBy tells people on this machine until ctx ends that another server leads.
func (s *Server) standBy(ctx context.Context) {
	l, err := adminListen(ctx, s.cfg.DataDir)
	if err == nil {
		err = adminServe(ctx, l, &http.Server{Handler: httpjson.Handle(s.log, func(*http.Request) (any, error) {
			return nil, httpjson.Errorf(api.CodeNotLeader, "another server leads, this one stands by")
		})})
	}
	if err != nil {
		s.log.Warn("commands on this machine do not work", "error", err)
	}
}

// api is the admin API without anything else that the main listener serves.
func (p *adminPart) api() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", p.mux)
	return mux
}

// adminListen opens the socket for the server's own user only. dir is closed to
// others, which is all that counts on Windows.
func adminListen(ctx context.Context, dir string) (net.Listener, error) {
	// macOS has room for 103 characters, the others for a few more.
	const name, longest = "admin.sock", 103
	path := filepath.Join(dir, name)
	if len(path) > longest {
		return nil, fmt.Errorf("%s is too long for the name of a socket; choose a data_dir with up to %d characters", path, longest-len(name)-1)
	}
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "unix", path)
	if err == nil {
		c.Close()
	}
	if err == nil || os.IsTimeout(err) || errors.Is(err, syscall.EAGAIN) {
		return nil, fmt.Errorf("another server answers on %s", path)
	}
	// A server that was killed leaves its socket behind.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}
