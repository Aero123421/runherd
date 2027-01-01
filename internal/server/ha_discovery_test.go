package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/private"
)

// adminLocal is a client of the socket in the server's data directory.
func adminLocal(t *testing.T, dir string) *httpjson.Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "admin.sock"))
	}}
	t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second}, Base: "http://localhost"}
}

func TestMatchSelfAPIURLAndAllowedLeaderUIURL(t *testing.T) {
	ips := map[string]bool{"10.0.0.11": true}
	for _, tc := range []struct {
		name string
		urls []string
		host string
		want string
	}{
		{"single non-loopback", []string{"https://rh1.example.com:7443/"}, "other", "https://rh1.example.com:7443"},
		{"single loopback ignored", []string{"https://127.0.0.1:7443"}, "rh1", ""},
		{"multi exact hostname", []string{"https://rh1.example.com:7443", "https://rh2.example.com:7443"}, "rh2.example.com", "https://rh2.example.com:7443"},
		{"multi short hostname", []string{"https://rh1.example.com:7443", "https://rh2.example.com:7443"}, "rh1", "https://rh1.example.com:7443"},
		{"multi local ip", []string{"https://10.0.0.11:7443", "https://10.0.0.12:7443"}, "node-a", "https://10.0.0.11:7443"},
		{"multi ambiguous", []string{"https://a.example.com:7443", "https://b.example.com:7443"}, "rh3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchSelfAPIURL(tc.urls, tc.host, ips); got != tc.want {
				t.Fatalf("matchSelfAPIURL() = %q, want %q", got, tc.want)
			}
		})
	}

	cfg := config.Server{
		URLs: []string{"https://rh1.example.com:7443", "https://rh2.example.com:7443", "https://[2001:db8::2]:7443"},
		UI: config.UI{
			URL:  "https://rh1.example.com",
			URLs: []string{"https://ui2.example.com:8443"},
		},
	}
	for _, tc := range []struct {
		name string
		info *api.LeaderInfo
		want string
	}{
		{"nil info", nil, ""},
		{"allowed by urls host", &api.LeaderInfo{UIURL: "https://rh2.example.com/", Mode: "normal"}, "https://rh2.example.com"},
		{"allowed by urls host default 443", &api.LeaderInfo{UIURL: "https://rh2.example.com:443", Mode: "normal"}, "https://rh2.example.com"},
		{"allowed by ipv6 urls host", &api.LeaderInfo{UIURL: "https://[2001:db8::2]", Mode: "normal"}, "https://[2001:db8::2]"},
		{"non-443 port requires ui.urls", &api.LeaderInfo{UIURL: "https://rh2.example.com:9443", Mode: "normal"}, ""},
		{"allowed by ui.urls", &api.LeaderInfo{UIURL: "https://ui2.example.com:8443", Mode: "normal"}, "https://ui2.example.com:8443"},
		{"self url suppressed", &api.LeaderInfo{UIURL: "https://rh1.example.com", Mode: "normal"}, ""},
		{"stale suppressed", &api.LeaderInfo{UIURL: "https://rh2.example.com", Mode: "normal", Stale: true}, ""},
		{"recovery suppressed", &api.LeaderInfo{UIURL: "https://rh2.example.com", Mode: "recovery"}, ""},
		{"http rejected", &api.LeaderInfo{UIURL: "http://rh2.example.com", Mode: "normal"}, ""},
		{"path rejected", &api.LeaderInfo{UIURL: "https://rh2.example.com/evil", Mode: "normal"}, ""},
		{"userinfo rejected", &api.LeaderInfo{UIURL: "https://user@rh2.example.com", Mode: "normal"}, ""},
		{"untrusted origin rejected", &api.LeaderInfo{UIURL: "https://evil.example.net", Mode: "normal"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := allowedLeaderUIURL(cfg, tc.info); got != tc.want {
				t.Fatalf("allowedLeaderUIURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLeaderEndpointPermissionsAndStandby(t *testing.T) {
	dir := clienttest.SocketDir(t)
	adminCheck(t, private.Own(dir))
	s := startServer(t, uiOn(t), func(cfg *config.Server) { cfg.DataDir = dir })
	admin := s.person(api.RoleAdmin)
	operator := s.person(api.RoleOperator)
	viewer := s.person(api.RoleViewer)
	gitlab := s.person(api.RoleGitLab, "g")
	local := adminLocal(t, s.cfg.DataDir)

	// Unauthenticated TLS request is rejected.
	unauth := &httpjson.Client{HTTP: viewer.HTTP, Base: s.base}
	if _, err := unauth.Do(t.Context(), http.MethodGet, "/api/v1/leader", nil, &api.LeaderStatus{}); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("unauthenticated /api/v1/leader = %v, want unauthorized", err)
	}
	// GitLab plugin role is forbidden.
	if _, err := gitlab.Do(t.Context(), http.MethodGet, "/api/v1/leader", nil, &api.LeaderStatus{}); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Fatalf("gitlab /api/v1/leader = %v, want forbidden", err)
	}
	// Viewer, operator, admin, and local admin socket all succeed.
	for name, c := range map[string]*httpjson.Client{"viewer": viewer, "operator": operator, "admin": admin, "local": local} {
		var st api.LeaderStatus
		if _, err := c.Do(t.Context(), http.MethodGet, "/api/v1/leader", nil, &st); err != nil {
			t.Fatalf("%s /api/v1/leader: %v", name, err)
		}
		if st.Role != "leader" || st.Leader == nil || st.Leader.Mode != "normal" || st.Leader.Since.IsZero() {
			t.Fatalf("%s unexpected leader status: %+v", name, st)
		}
	}

	// Leader UI /healthz accepts both ui.url host and raw IP Host (for LBs).
	for _, host := range []string{"localhost", "10.0.0.5:7480"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.cfg.UI.URL+"/healthz", nil)
		adminCheck(t, err)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		adminCheck(t, err)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
			t.Fatalf("leader /healthz (Host=%s) = %d %q", host, resp.StatusCode, body)
		}
	}
	reqPost, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.cfg.UI.URL+"/healthz", nil)
	adminCheck(t, err)
	respPost, err := http.DefaultClient.Do(reqPost)
	adminCheck(t, err)
	respPost.Body.Close()
	if respPost.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", respPost.StatusCode)
	}
}

func TestStandbySocketUIAndPortHandoff(t *testing.T) {
	dir := clienttest.SocketDir(t)
	adminCheck(t, private.Own(dir))
	uiAddr := adminAddress(t)
	cfg := config.Server{
		DataDir: dir,
		URLs:    []string{"https://rh1.example.com:7443", "https://rh2.example.com:7443"},
		UI:      config.UI{Listen: uiAddr, URL: "http://localhost:7480"},
	}
	adminCheck(t, cfg.Finish())
	s, err := New(t.Context(), cfg, slog.New(slog.DiscardHandler))
	adminCheck(t, err)
	defer s.db.Close()

	// Start standby serving both admin.sock and ui.listen.
	standbyCtx, stopStandby := context.WithCancel(t.Context())
	defer stopStandby()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.standBy(standbyCtx)
	}()

	local := adminLocal(t, dir)
	var st api.LeaderStatus
	eventually(t, "standby admin.sock", func() bool {
		_, err := local.Do(t.Context(), http.MethodGet, "/api/v1/leader", nil, &st)
		return err == nil
	})
	if st.Role != "standby" || st.ProbeFallback == "" {
		t.Fatalf("unexpected standby leader status: %+v", st)
	}
	// All non-leader endpoints on standby admin.sock still return 503 not_leader.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/whoami"},
		{http.MethodGet, "/api/v1/overview"},
		{http.MethodPost, "/api/v1/pause"},
		{http.MethodPost, "/api/v1/leader"},
	} {
		if _, err := local.Do(t.Context(), tc.method, tc.path, nil, nil); !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("standby %s %s = %v, want not_leader", tc.method, tc.path, err)
		}
	}

	// Standby UI /healthz returns 503 not_leader even with node IP Host.
	uiBase := "http://" + uiAddr
	eventually(t, "standby ui.listen", func() bool {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, uiBase+"/healthz", nil)
		req.Host = "10.0.0.2:7480"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode == http.StatusServiceUnavailable && strings.TrimSpace(string(body)) == api.CodeNotLeader
	})
	// HEAD /healthz also returns 503.
	reqHead, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, uiBase+"/healthz", nil)
	respHead, err := http.DefaultClient.Do(reqHead)
	adminCheck(t, err)
	respHead.Body.Close()
	if respHead.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("standby HEAD /healthz = %d, want 503", respHead.StatusCode)
	}
	// GET / returns 503 HTML with strict CSP.
	reqHome, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, uiBase+"/", nil)
	reqHome.Host = "localhost:7480"
	respHome, err := http.DefaultClient.Do(reqHome)
	adminCheck(t, err)
	homeBody, _ := io.ReadAll(respHome.Body)
	respHome.Body.Close()
	if respHome.StatusCode != http.StatusServiceUnavailable ||
		!strings.Contains(string(homeBody), "stands by") ||
		respHome.Header.Get("Content-Security-Policy") != "default-src 'none'; base-uri 'none'; frame-ancestors 'none'" {
		t.Fatalf("standby GET / = %d csp=%q body=%q", respHome.StatusCode, respHome.Header.Get("Content-Security-Policy"), homeBody)
	}
	// GET / with wrong Host returns 421.
	reqEvil, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, uiBase+"/", nil)
	reqEvil.Host = "evil.example.com"
	respEvil, err := http.DefaultClient.Do(reqEvil)
	adminCheck(t, err)
	respEvil.Body.Close()
	if respEvil.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("standby GET / wrong host = %d, want 421", respEvil.StatusCode)
	}
	// API, auth, and write methods are refused on standby UI.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/whoami"},
		{http.MethodPost, "/api/v1/pause"},
		{http.MethodGet, "/auth/login"},
		{http.MethodPost, "/auth/link"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, uiBase+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		adminCheck(t, err)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), api.CodeNotLeader) {
			t.Fatalf("standby UI %s %s = %d %q, want 503 not_leader", tc.method, tc.path, resp.StatusCode, body)
		}
	}

	// Stopping standby releases both admin.sock and ui.listen so takeover can bind immediately.
	stopStandby()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("standby did not shut down")
	}
	if _, err := os.Lstat(filepath.Join(dir, "admin.sock")); !os.IsNotExist(err) {
		t.Fatalf("admin.sock remained after standby stop: %v", err)
	}
	l, err := net.Listen("tcp", uiAddr)
	if err != nil {
		t.Fatalf("ui.listen was still held after standby stop: %v", err)
	}
	_ = l.Close()

	// Verify standbyAdminHandler fails closed without verified peer context.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/leader", nil)
	adminSocketHandler(s.standbyAdminHandler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("standbyAdminHandler without peer = %d, want 401", rec.Code)
	}

	// Verify standby template escapes hostnames and renders only validated URLs.
	var rendered strings.Builder
	adminCheck(t, standbyPage.Execute(&rendered, struct {
		Leader    *api.LeaderInfo
		LeaderURL string
		Fallback  string
	}{
		Leader:    &api.LeaderInfo{Hostname: `<script>alert(1)</script>`, Mode: "normal"},
		LeaderURL: "https://rh2.example.com",
	}))
	out := rendered.String()
	if strings.Contains(out, "<script>") || !strings.Contains(out, "&lt;script&gt;") || !strings.Contains(out, `href="https://rh2.example.com"`) {
		t.Fatalf("unexpected standby HTML: %s", out)
	}
}
