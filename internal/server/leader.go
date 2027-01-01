package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

const leaderCheckTimeout = 2 * time.Second

func uiPublicURL(cfg config.UI) string {
	address := cfg.URL
	if cfg.Cert != "" && address != "" {
		// The default for ui.url does not know that there is a certificate.
		address = "https://" + strings.TrimPrefix(strings.TrimPrefix(address, "http://"), "https://")
	}
	return strings.TrimRight(address, "/")
}

// selfLeaderInfo builds the non-secret advisory metadata written alongside
// lead.token in PostgreSQL when this server claims leadership.
func (s *Server) selfLeaderInfo() api.LeaderInfo {
	host, _ := os.Hostname()
	host = recoveryClean(host, recoveryMaxTextLen)
	mode := "normal"
	uiURL := ""
	if s.recoveryMode {
		mode = "recovery"
	} else if s.cfg.UI.Listen != "off" {
		uiURL = uiPublicURL(s.cfg.UI)
	}
	return api.LeaderInfo{
		Hostname: host,
		APIURL:   matchSelfAPIURL(s.cfg.URLs, host, localInterfaceIPs()),
		UIURL:    uiURL,
		Mode:     mode,
		Since:    time.Now().UTC(),
	}
}

func matchSelfAPIURL(urls []string, hostname string, localIPs map[string]bool) string {
	if len(urls) == 0 {
		return ""
	}
	if len(urls) == 1 {
		u, err := url.Parse(urls[0])
		if err == nil && u.Hostname() != "" && !isLoopbackHostname(u.Hostname()) {
			return strings.TrimRight(urls[0], "/")
		}
		return ""
	}
	shortHost, _, _ := strings.Cut(strings.ToLower(hostname), ".")
	fullHost := strings.ToLower(hostname)
	var matches []string
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		h := strings.ToLower(u.Hostname())
		if isLoopbackHostname(h) {
			continue
		}
		shortU, _, _ := strings.Cut(h, ".")
		if (fullHost != "" && (h == fullHost || (shortHost != "" && shortU == shortHost))) || localIPs[h] {
			matches = append(matches, strings.TrimRight(raw, "/"))
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

func localInterfaceIPs() map[string]bool {
	out := map[string]bool{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && !ip.IsLoopback() {
			out[strings.ToLower(ip.String())] = true
		}
	}
	return out
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func uiHostAllowed(uiURL, hostHeader string) bool {
	u, err := url.Parse(uiURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := hostHeader
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return strings.EqualFold(host, u.Hostname()) || strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

func (a adminAPI) leader(r *http.Request, _ auth.Identity) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), leaderCheckTimeout)
	defer cancel()
	if err := a.db.CheckLead(ctx); err != nil {
		return nil, err
	}
	info := a.leadInfo
	if info.Since.IsZero() {
		info = a.selfLeaderInfo()
	}
	return api.LeaderStatus{Role: "leader", Leader: &info}, nil
}

func (s *Server) standbyLeaderStatus(ctx context.Context) api.LeaderStatus {
	st := api.LeaderStatus{Role: "standby"}
	checkCtx, cancel := context.WithTimeout(ctx, leaderCheckTimeout)
	defer cancel()
	info, ok, err := s.db.LeadInfo(checkCtx)
	switch {
	case err != nil:
		st.ProbeFallback = "Could not read the active leader from the database. Check the configured urls or sign in with `runherd login`."
	case !ok:
		st.ProbeFallback = "No leader hint is recorded in the database (another server may be starting, or an older release without leader reporting leads). Check the configured urls or sign in with `runherd login`."
	default:
		st.Leader = &info
		switch {
		case info.Stale:
			st.ProbeFallback = "The recorded leader hint does not match the current database fencing token (an older server may have taken over or the previous leader exited unexpectedly). Verify against the configured urls or sign in with `runherd login`."
		case info.Mode == "recovery":
			st.ProbeFallback = "The active server is in recovery mode after a database restore. Normal admin operations and the web interface are unavailable until recovery exits."
		}
	}
	return st
}

// standbyAdminHandler serves only read-only GET/HEAD /api/v1/leader on the
// verified local admin socket. All other requests return 503 not_leader.
func (s *Server) standbyAdminHandler() http.Handler {
	return httpjson.Handle(s.log, func(r *http.Request) (any, error) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && path.Clean(r.URL.Path) == "/api/v1/leader" {
			return s.standbyLeaderStatus(r.Context()), nil
		}
		return nil, httpjson.Errorf(api.CodeNotLeader, "another server leads, this one stands by")
	})
}

func isHealthPath(r *http.Request) bool {
	return r.URL.Path == "/healthz"
}

func writeUISecurityHeaders(w http.ResponseWriter, secure bool, csp string) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	if secure {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}

func (s *Server) serveUIHealth(w http.ResponseWriter, r *http.Request) {
	secure := s.cfg.UI.Cert != "" || strings.HasPrefix(strings.ToLower(s.cfg.UI.URL), "https://")
	writeUISecurityHeaders(w, secure, "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	ctx, cancel := context.WithTimeout(r.Context(), leaderCheckTimeout)
	defer cancel()
	if err := s.db.CheckLead(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method == http.MethodGet {
			if errors.Is(err, store.ErrNotLeader) || errors.Is(err, api.ErrNotLeader) {
				fmt.Fprintln(w, api.CodeNotLeader)
			} else {
				fmt.Fprintln(w, api.CodeUnavailable)
			}
		}
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		fmt.Fprintln(w, "ok")
	}
}

func (s *Server) standbyUI(ctx context.Context) {
	var cert *uiCertificate
	if s.cfg.UI.Cert != "" {
		cert = &uiCertificate{certFile: s.cfg.UI.Cert, keyFile: s.cfg.UI.Key, log: s.log}
		if u, err := url.Parse(uiPublicURL(s.cfg.UI)); err == nil {
			cert.host = u.Hostname()
		}
		cert.problems()
	}
	srv := &http.Server{
		Handler:           s.standbyUIHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    64 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	var lastErr string
	for {
		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.UI.Listen)
		if err == nil && cert != nil {
			l = tls.NewListener(l, &tls.Config{
				GetCertificate: cert.get,
				NextProtos:     []string{"h2", "http/1.1"},
				MinVersion:     tls.VersionTLS12,
			})
		}
		if err == nil {
			lastErr = ""
			err = adminServe(ctx, l, srv)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil && err.Error() != lastErr {
			lastErr = err.Error()
			s.log.Error("could not serve the standby web interface, trying again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

var standbyPage = template.Must(template.New("standby").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Runherd standby</title>
</head>
<body>
<h1>This Runherd server stands by</h1>
<p>Another server leads this installation. Writes, sign-in, and API requests are refused here.</p>
{{- if .Leader}}
<p>
{{- if .Leader.Hostname}}Recorded leader: <strong>{{.Leader.Hostname}}</strong>{{else}}Recorded leader{{end -}}
{{- if .Leader.Mode}} ({{.Leader.Mode}} mode){{end -}}
{{- if not .Leader.Since.IsZero}} since {{.Leader.Since.UTC.Format "2006-01-02T15:04:05Z"}}{{end}}.
</p>
{{- if .LeaderURL}}
<p><a href="{{.LeaderURL}}">Open the active leader</a></p>
{{- end}}
{{- end}}
{{- if .Fallback}}
<p>{{.Fallback}}</p>
{{- end}}
<p>For seamless failover, place a load balancer checking <code>GET /healthz</code> in front of all servers.</p>
</body>
</html>
`))

func (s *Server) standbyUIHandler() http.Handler {
	publicURL := uiPublicURL(s.cfg.UI)
	secure := s.cfg.UI.Cert != "" || strings.HasPrefix(strings.ToLower(publicURL), "https://")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHealthPath(r) {
			writeUISecurityHeaders(w, secure, "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method == http.MethodGet {
				fmt.Fprintln(w, api.CodeNotLeader)
			}
			return
		}
		writeUISecurityHeaders(w, secure, "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/" {
			if !uiHostAllowed(publicURL, r.Host) {
				http.Error(w, "This server does not go by that name. If it should, set ui.url in its configuration to the address you want to use.", http.StatusMisdirectedRequest)
				return
			}
			st := s.standbyLeaderStatus(r.Context())
			leaderURL := allowedLeaderUIURL(s.cfg, st.Leader)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method == http.MethodGet {
				_ = standbyPage.Execute(w, struct {
					Leader    *api.LeaderInfo
					LeaderURL string
					Fallback  string
				}{
					Leader:    st.Leader,
					LeaderURL: leaderURL,
					Fallback:  st.ProbeFallback,
				})
			}
			return
		}
		httpjson.WriteError(s.log, w, r, httpjson.Errorf(api.CodeNotLeader, "another server leads, this one stands by"))
	})
}

func normalizeHTTPSOrigin(raw string) (origin, hostname string, ok bool) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return "", "", false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" || port == "443" {
		if strings.Contains(host, ":") {
			return "https://[" + host + "]", host, true
		}
		return "https://" + host, host, true
	}
	return "https://" + net.JoinHostPort(host, port), host, true
}

func allowedLeaderUIURL(cfg config.Server, info *api.LeaderInfo) string {
	if info == nil || info.Stale || info.Mode == "recovery" || info.UIURL == "" {
		return ""
	}
	candidate, candHost, ok := normalizeHTTPSOrigin(info.UIURL)
	if !ok {
		return ""
	}
	// Never render a self-link when all servers share one ui.url behind a LB.
	if self, _, selfOK := normalizeHTTPSOrigin(uiPublicURL(cfg.UI)); selfOK && candidate == self {
		return ""
	}
	for _, allowed := range cfg.UI.URLs {
		if norm, _, aOK := normalizeHTTPSOrigin(allowed); aOK && norm == candidate {
			return candidate
		}
	}
	candURL, err := url.Parse(candidate)
	if err != nil {
		return ""
	}
	if candURL.Port() != "" && candURL.Port() != "443" {
		// Non-443 UI origins must be listed explicitly in ui.urls.
		return ""
	}
	for _, apiURL := range cfg.URLs {
		u, err := url.Parse(apiURL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		if strings.EqualFold(u.Hostname(), candHost) {
			return candidate
		}
	}
	return ""
}

// standBy serves read-only leader discovery on admin.sock and, when enabled,
// readiness/landing responses on ui.listen until ctx ends.
func (s *Server) standBy(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() {
		l, err := s.listenAdmin(ctx)
		if err == nil {
			err = adminServe(ctx, l, &http.Server{
				Handler: adminSocketHandler(s.standbyAdminHandler()),
				ConnContext: func(ctx context.Context, c net.Conn) context.Context {
					ac, ok := c.(*adminConn)
					if !ok || ac.peer == "" {
						return ctx
					}
					return auth.With(ctx, auth.Identity{Name: "local:" + ac.peer, Role: api.RoleAdmin})
				},
			})
		}
		if err != nil {
			s.log.Warn("commands on this machine do not work", "error", err)
		}
	})
	if s.cfg.UI.Listen != "off" && !s.recoveryMode {
		wg.Go(func() { s.standbyUI(ctx) })
	}
	wg.Wait()
}
