//go:build !windows

package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// adminLocal is a client of the socket in the server's data directory.
func adminLocal(t *testing.T, dir string) *httpjson.Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "admin.sock"))
	}}
	t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second}, Base: "http://localhost"}
}

func TestAdminSocket(t *testing.T) {
	dir := t.TempDir()
	adminCheck(t, os.Chmod(dir, 0o755))
	path := filepath.Join(dir, "admin.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path})
	adminCheck(t, err)
	l.SetUnlinkOnClose(false)
	// Another server answers there.
	other := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"name":"the other"}`)
	})}
	go other.Serve(l)
	defer other.Close()
	s := startServer(t, func(c *config.Server) { c.DataDir = dir })
	c, viewer := adminLocal(t, dir), s.person(api.RoleViewer)
	eventually(t, "the problem", func() bool {
		return slices.ContainsFunc(adminGet[api.Overview](t, viewer, "overview").Problems, func(p api.Problem) bool {
			return p.Subject == "admin.sock" && strings.Contains(p.Message, "another server answers")
		})
	})
	if who := adminGet[api.WhoAmI](t, c, "whoami"); who.Name != "the other" {
		t.Errorf("%s has taken the place of a living server", who.Name)
	}
	// It dies and leaves its socket behind.
	other.Close()
	var who api.WhoAmI
	eventually(t, "the socket", func() bool {
		who = api.WhoAmI{}
		_, err := c.Do(t.Context(), "GET", "/api/v1/whoami", nil, &who)
		return err == nil && who.Name != "the other"
	})
	me, err := user.Current()
	adminCheck(t, err)
	if who.Name != "local:"+me.Username || who.Role != api.RoleAdmin || len(who.Targets) != 0 {
		t.Errorf("whoami = %+v", who)
	}
	for file, want := range map[string]os.FileMode{dir: os.ModeDir | 0o700, path: os.ModeSocket | 0o600} {
		if info, err := os.Stat(file); err != nil || info.Mode() != want {
			t.Errorf("%s: %v, %v, want %v", file, info.Mode(), err, want)
		}
	}
	adminCheck(t, adminDo(t, c, "POST", "pause", nil))
	if got := adminTrail(t, s); len(got) != 1 || got[0] != "local:"+me.Username+" pause  {}" && got[0] != "local:"+me.Username+" pause  null" {
		t.Errorf("audit = %q", got)
	}
	// Machines have nothing to look for here.
	for _, path := range []string{"/agent/v1/enroll", "/api/v1/../../agent/v1/enroll", "/healthz", "/"} {
		if _, err := c.Do(t.Context(), "POST", path, api.EnrollRequest{}, nil); err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// TestAdminFirstLogin signs in on a new installation, where nothing is set up yet.
func TestAdminFirstLogin(t *testing.T) {
	s := startServer(t, uiOn(t))
	c := adminLocal(t, s.cfg.DataDir)
	eventually(t, "the socket", func() bool { return adminDo(t, c, "GET", "whoami", nil) == nil })
	b := uiOpen(s)
	b.use(uiLink(s, c))
	me, err := user.Current()
	adminCheck(t, err)
	if who, _ := b.who(); who.Name != "local:"+me.Username || who.Role != api.RoleAdmin {
		t.Errorf("whoami = %+v", who)
	}
}

func TestAdminSocketPath(t *testing.T) {
	_, err := adminListen(t.Context(), filepath.Join(t.TempDir(), strings.Repeat("long", 30)))
	if err == nil || !strings.Contains(err.Error(), "data_dir with up to 92 characters") {
		t.Errorf("a long path: %v", err)
	}
}
