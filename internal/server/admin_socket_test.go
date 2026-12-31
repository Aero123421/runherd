//go:build !windows

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

func TestAdminSocketPeerVerification(t *testing.T) {
	t.Run("same uid allowed", func(t *testing.T) {
		self := uint32(os.Geteuid())
		peer, err := adminVerifyPeerWith(nil, self, func(net.Conn) (uint32, error) { return self, nil })
		if err != nil || peer == "" || peer == "unknown" {
			t.Fatalf("peer=%q, err=%v; want verified peer name", peer, err)
		}
	})

	t.Run("root allowed for non-root service", func(t *testing.T) {
		peer, err := adminVerifyPeerWith(nil, 1000, func(net.Conn) (uint32, error) { return 0, nil })
		if err != nil || peer == "" || peer == "unknown" {
			t.Fatalf("peer=%q, err=%v; want verified root peer", peer, err)
		}
	})

	t.Run("different non-root uid rejected", func(t *testing.T) {
		peer, err := adminVerifyPeerWith(nil, 1000, func(net.Conn) (uint32, error) { return 1001, nil })
		if err == nil || peer != "" {
			t.Fatalf("peer=%q, err=%v; want rejection", peer, err)
		}
	})

	t.Run("peer lookup error fails closed", func(t *testing.T) {
		peer, err := adminVerifyPeerWith(nil, 1000, func(net.Conn) (uint32, error) { return 0, errors.New("boom") })
		if err == nil || peer != "" {
			t.Fatalf("peer=%q, err=%v; want rejection on error", peer, err)
		}
	})

	t.Run("non-unix conn fails closed", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		if _, err := adminPeerUID(a); err == nil {
			t.Fatal("expected error for non-unix connection")
		}
	})

	t.Run("listener closes rejected peers and keeps serving", func(t *testing.T) {
		base := &stubListener{conns: make(chan net.Conn, 4)}
		bad1, bad1Srv := net.Pipe()
		bad2, bad2Srv := net.Pipe()
		good, goodSrv := net.Pipe()
		defer bad1.Close()
		defer bad2.Close()
		defer good.Close()
		adminCheck(t, bad1.SetReadDeadline(time.Now().Add(time.Second)))
		adminCheck(t, bad2.SetReadDeadline(time.Now().Add(time.Second)))

		calls := 0
		l := &adminListener{
			Listener: base,
			verify: func(net.Conn) (string, error) {
				calls++
				switch calls {
				case 1:
					return "", errors.New("peer cred error")
				case 2:
					return "", errors.New("unauthorized uid")
				default:
					return "operator", nil
				}
			},
		}
		base.conns <- bad1Srv
		base.conns <- bad2Srv
		base.conns <- goodSrv

		got, err := l.Accept()
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer got.Close()
		ac, ok := got.(*adminConn)
		if !ok || ac.peer != "operator" {
			t.Fatalf("got %T (%+v), want *adminConn{peer:operator}", got, got)
		}
		var buf [1]byte
		if _, err := bad1.Read(buf[:]); !errors.Is(err, io.EOF) {
			t.Errorf("rejected peer 1 read err = %v, want io.EOF", err)
		}
		if _, err := bad2.Read(buf[:]); !errors.Is(err, io.EOF) {
			t.Errorf("rejected peer 2 read err = %v, want io.EOF", err)
		}
	})

	t.Run("handler fails closed without verified peer context", func(t *testing.T) {
		called := false
		h := adminSocketHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || called {
			t.Fatalf("code=%d called=%v; want 401 and handler not called", rec.Code, called)
		}
	})
}

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if len(dir) <= 60 {
		return dir
	}
	short, err := os.MkdirTemp("/tmp", "rh-")
	adminCheck(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	return short
}

func TestAdminSocketCreationSafeguards(t *testing.T) {
	t.Run("rejects symlink data directory", func(t *testing.T) {
		realDir := shortSocketDir(t)
		linkDir := filepath.Join(shortSocketDir(t), "link")
		adminCheck(t, os.Symlink(realDir, linkDir))
		if _, err := adminListen(t.Context(), linkDir); err == nil || !strings.Contains(err.Error(), "open admin socket directory") {
			t.Fatalf("symlink data_dir err = %v; want open admin socket directory error", err)
		}
	})

	t.Run("rejects group or world accessible data directory", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o755, 0o750, 0o705, 0o710, 0o701} {
			dir := shortSocketDir(t)
			adminCheck(t, os.Chmod(dir, mode))
			if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "permissions") {
				t.Errorf("mode %04o: err = %v; want permissions error", mode, err)
			}
		}
	})

	t.Run("rejects regular file at admin.sock without deleting it", func(t *testing.T) {
		dir := shortSocketDir(t)
		p := filepath.Join(dir, adminSocketName)
		adminCheck(t, os.WriteFile(p, []byte("keep"), 0o600))
		if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("regular file err = %v; want not a socket error", err)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != "keep" {
			t.Fatalf("regular file was modified or removed: %q, %v", b, err)
		}
	})

	t.Run("rejects symlink at admin.sock without deleting symlink or target", func(t *testing.T) {
		dir := shortSocketDir(t)
		target := filepath.Join(t.TempDir(), "target")
		adminCheck(t, os.WriteFile(target, []byte("keep"), 0o600))
		p := filepath.Join(dir, adminSocketName)
		adminCheck(t, os.Symlink(target, p))
		if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("symlink err = %v; want not a socket error", err)
		}
		if info, err := os.Lstat(p); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was removed or replaced: %v, %v", info, err)
		}
		if b, err := os.ReadFile(target); err != nil || string(b) != "keep" {
			t.Fatalf("target was modified or removed: %q, %v", b, err)
		}
	})

	t.Run("rejects directory and fifo at admin.sock without deleting them", func(t *testing.T) {
		dir := shortSocketDir(t)
		p := filepath.Join(dir, adminSocketName)
		adminCheck(t, os.Mkdir(p, 0o700))
		if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("directory err = %v; want not a socket error", err)
		}
		if info, err := os.Lstat(p); err != nil || !info.IsDir() {
			t.Fatalf("directory was removed or replaced: %v, %v", info, err)
		}
		adminCheck(t, os.Remove(p))
		adminCheck(t, syscall.Mkfifo(p, 0o600))
		if _, err := adminListen(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("fifo err = %v; want not a socket error", err)
		}
		if info, err := os.Lstat(p); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("fifo was removed or replaced: %v, %v", info, err)
		}
	})

	t.Run("mode is 0600 even under permissive umask and close preserves replacement", func(t *testing.T) {
		defer syscall.Umask(syscall.Umask(0o000))
		dir := shortSocketDir(t)
		adminCheck(t, os.Chmod(dir, 0o700))
		l, err := adminListen(t.Context(), dir)
		adminCheck(t, err)
		p := filepath.Join(dir, adminSocketName)
		info, err := os.Lstat(p)
		adminCheck(t, err)
		if info.Mode() != os.ModeSocket|0o600 {
			t.Fatalf("mode = %v, want %v", info.Mode(), os.ModeSocket|0o600)
		}
		entries, err := os.ReadDir(dir)
		adminCheck(t, err)
		if len(entries) != 1 || entries[0].Name() != adminSocketName {
			t.Fatalf("unexpected entries in dir: %v", entries)
		}
		// Simulate another process replacing admin.sock with a different file.
		adminCheck(t, os.Remove(p))
		adminCheck(t, os.WriteFile(p, []byte("replacement"), 0o600))
		adminCheck(t, l.Close())
		if b, err := os.ReadFile(p); err != nil || string(b) != "replacement" {
			t.Fatalf("Close removed replaced file: %q, %v", b, err)
		}
	})

	t.Run("stale socket is replaced and cleaned up on close", func(t *testing.T) {
		dir := shortSocketDir(t)
		adminCheck(t, os.Chmod(dir, 0o700))
		p := filepath.Join(dir, adminSocketName)
		old, err := net.ListenUnix("unix", &net.UnixAddr{Name: p})
		adminCheck(t, err)
		old.SetUnlinkOnClose(false)
		adminCheck(t, old.Close())

		l, err := adminListen(t.Context(), dir)
		adminCheck(t, err)
		info, err := os.Lstat(p)
		adminCheck(t, err)
		if info.Mode() != os.ModeSocket|0o600 {
			t.Fatalf("mode = %v, want %v", info.Mode(), os.ModeSocket|0o600)
		}
		adminCheck(t, l.Close())
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socket remained after Close: %v", err)
		}
	})
}

func TestAdminSocketMaxPathStaging(t *testing.T) {
	base := shortSocketDir(t)
	maxDir := adminSocketMaxPath - len(adminSocketName) - 1
	if len(base) >= maxDir-1 {
		t.Skipf("temp dir %q already exceeds maxDir-1 %d", base, maxDir-1)
	}
	dir := filepath.Join(base, strings.Repeat("a", maxDir-len(base)-1))
	if len(dir) != maxDir {
		t.Fatalf("could not construct exact length %d path (got %d)", maxDir, len(dir))
	}
	adminCheck(t, os.MkdirAll(dir, 0o700))
	l, err := adminListen(t.Context(), dir)
	adminCheck(t, err)
	adminCheck(t, l.Close())
}

type stubListener struct {
	conns chan net.Conn
}

func (s *stubListener) Accept() (net.Conn, error) {
	c, ok := <-s.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (s *stubListener) Close() error   { close(s.conns); return nil }
func (s *stubListener) Addr() net.Addr { return &net.UnixAddr{Name: "stub", Net: "unix"} }
