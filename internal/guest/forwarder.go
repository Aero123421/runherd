package guest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	vmpkg "github.com/Aero123421/runherd/internal/vm"
)

const (
	cacheV1 = "/_apis/artifactcache/"
	cacheV2 = "/twirp/github.actions.results.api.v1.CacheService/"
	nowhere = "/_runherd/cache/nowhere" // takes any upload and throws it away

	maxCacheAnswer        = 1 << 20 // they only hold keys and addresses
	maxForwarderConns     = 128
	maxForwarderHeader    = 1 << 20
	maxThrowAwayBytes     = 1 << 30
	upstreamIOTimeout     = 10 * time.Second
	throwAwayIOTimeout    = 2 * time.Minute
	defaultAgentBodyLimit = 30 * time.Second
)

var (
	// Strict single-label prefix for GitHub Actions results hosts (e.g. results-receiver).
	resultsHostPrefixRe = regexp.MustCompile(`^results(?:-[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)?$`)

	alwaysBlockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.100.100.200/32"), // Alibaba Cloud metadata
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("168.63.129.16/32"), // Azure platform / metadata
		netip.MustParsePrefix("169.254.0.0/16"),   // link-local and cloud metadata
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("fd00:ec2::254/128"), // AWS IPv6 metadata
	}

	publicOnlyBlockedIPv6 = []netip.Prefix{
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

// Upstream is the body of POST /_runherd/upstream, with which a launcher says
// what it has taken out of the environment. The Authorization header carries the
// key from the launcher's file as a bearer token.
type Upstream struct {
	ResultsURL string     `json:"results_url,omitempty"` // ACTIONS_RESULTS_URL as the runner set it
	Proxy      api.Secret `json:"proxy,omitempty"`       // how the job would reach it
}

// github is where requests go that the agent does not serve.
type github struct {
	origin       *url.URL
	allowPrivate bool // true only for an explicitly configured non-public GHES ServerURL host
}

// assignmentTrust is populated from the trusted GuestAssignment received from
// the agent, never from untrusted job environment variables.
type assignmentTrust struct {
	server       *url.URL
	proxy        *url.URL
	proxyFunc    func(*url.URL) (*url.URL, error)
	allowPrivate bool // true only when server is a configured non-public GHES host
}

type agentBodyStateKey struct{}

type agentBodyState struct {
	cancel context.CancelFunc
	body   *detachBody
}

// detachBody prevents http.Transport from closing the server's r.Body before a
// fallback handler (throwAway) can drain it, while remaining race-free if the
// transport has already begun reading on another goroutine.
type detachBody struct {
	r      io.ReadCloser
	mu     sync.Mutex
	closed bool
	active int
}

func (b *detachBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	b.active++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.active--
		b.mu.Unlock()
	}()
	return b.r.Read(p)
}

func (b *detachBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

// detach stops further reads by the transport and reports whether the caller may
// safely read the underlying body without racing a transport goroutine.
func (b *detachBody) detach() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return b.active == 0
}

type agentRoundTripper struct {
	base http.RoundTripper
}

func (rt agentRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	if req.Body != nil {
		db := &detachBody{r: req.Body}
		out.Body = db
		if state, ok := req.Context().Value(agentBodyStateKey{}).(*agentBodyState); ok {
			state.body = db
		}
	}
	return rt.base.RoundTrip(out)
}

// forwarder is the server that the job's cache clients talk to.
type forwarder struct {
	forwarding
	lost             string // the file that says that something was thrown away
	lostOnce         sync.Once
	log              *slog.Logger
	trust            atomic.Pointer[assignmentTrust]
	github           atomic.Pointer[github]
	blockedIPs       []netip.Addr
	agentBodyTimeout time.Duration
	volumes          *volumes

	own               http.Handler
	toAgent, toGitHub *httputil.ReverseProxy
}

// limitListener bounds concurrent accepted connections and tracks all live
// connections (including hijacked/upgraded ones) so shutdown closes them.
type limitListener struct {
	net.Listener
	max    int
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func newLimitListener(l net.Listener, max int) *limitListener {
	return &limitListener{Listener: l, max: max, conns: make(map[net.Conn]struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		if l.closed || len(l.conns) >= l.max {
			l.mu.Unlock()
			_ = c.Close()
			continue
		}
		tc := &trackedConn{Conn: c, l: l}
		l.conns[tc] = struct{}{}
		l.mu.Unlock()
		return tc, nil
	}
}

func (l *limitListener) remove(c net.Conn) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

func (l *limitListener) closeAll() {
	l.mu.Lock()
	l.closed = true
	toClose := make([]net.Conn, 0, len(l.conns))
	for c := range l.conns {
		toClose = append(toClose, c)
	}
	clear(l.conns)
	l.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

type trackedConn struct {
	net.Conn
	l    *limitListener
	once sync.Once
}

func (c *trackedConn) Close() error {
	var err error
	c.once.Do(func() {
		c.l.remove(c)
		err = c.Conn.Close()
	})
	return err
}

// startForwarder serves until ctx ends.
func (h *Helper) startForwarder(ctx context.Context) (*forwarder, error) {
	agent, err := url.Parse(h.Boot.AgentURL)
	if err != nil {
		return nil, err
	}
	// Job containers have a loopback address of their own, so they need another
	// one of this VM. Only Linux runs such containers. Elsewhere, listening on
	// more than the loopback address would only bring the firewall into play.
	host, bind := "127.0.0.1", "127.0.0.1"
	var vmIP string
	if !isLoopback(agent.Hostname()) {
		if addr, err := h.ownAddress(agentAddr(agent)); err == nil {
			vmIP = addr
			if runtime.GOOS == "linux" {
				host, bind = vmIP, vmIP
			}
		} else if runtime.GOOS == "linux" {
			return nil, err
		}
	}
	raw, err := listenForwarder(ctx, net.JoinHostPort(bind, strconv.Itoa(api.ForwarderPort)))
	if err != nil {
		// Whoever needs the address reads it from a file, so any other port will do.
		h.Log.Warn("the usual port of the cache forwarder is taken, using another one", "error", err)
		if raw, err = listenForwarder(ctx, net.JoinHostPort(bind, "0")); err != nil {
			return nil, err
		}
	}
	l := newLimitListener(raw, maxForwarderConns)
	port := strconv.Itoa(raw.Addr().(*net.TCPAddr).Port)
	direct := []string{host, agent.Hostname(), api.CacheHost}
	if vmIP != "" && vmIP != host {
		direct = append(direct, vmIP)
	}
	f := newForwarder(agent, h.Boot.Token, forwarding{
		URL:    "http://" + net.JoinHostPort(host, port),
		Key:    api.Secret(rand.Text()),
		Direct: direct,
	}, filepath.Join(h.StateDir, lostFile), h.Log)
	f.volumes.setAccount(h.account)
	if h.RunnerDir != "" {
		workDir := filepath.Join(h.RunnerDir, "_work")
		if abs, err := filepath.Abs(workDir); err == nil {
			workDir = abs
		}
		f.volumes.setWorkDir(workDir)
	}
	f.addBlockedIP(vmIP)
	f.addBlockedIP(host)
	f.addBlockedIP(agent.Hostname())
	srv := &http.Server{
		Handler:           f,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    maxForwarderHeader,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ErrorLog:          slog.NewLogLogger(h.Log.Handler(), slog.LevelDebug),
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
		l.closeAll()
		if tr, ok := f.toAgent.Transport.(agentRoundTripper); ok {
			if base, ok := tr.base.(*http.Transport); ok {
				base.CloseIdleConnections()
			}
		}
		if tr, ok := f.toGitHub.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}()
	go func() {
		if err := srv.Serve(l); ctx.Err() == nil {
			h.Log.Error("the cache forwarder has stopped", "error", err)
		}
	}()
	return f, nil
}

func (f *forwarder) addBlockedIP(host string) {
	if addr, err := netip.ParseAddr(host); err == nil {
		f.blockedIPs = append(f.blockedIPs, addr.Unmap())
	}
}

// setAssignment configures the trusted GitHub server URL and optional proxy
// from the agent's GuestAssignment. Call this before the runner starts.
func (f *forwarder) setAssignment(serverURL string, proxy *api.Proxy) error {
	if serverURL == "" {
		return errors.New("server_url is empty")
	}
	u, err := validateServerURL(serverURL)
	if err != nil {
		return err
	}
	t := assignmentTrust{
		server:       u,
		allowPrivate: !isPublicGitHubHost(canonicalHost(u.Hostname())),
	}
	if proxy != nil && proxy.URL != "" {
		pu, err := validateProxyURL(proxy.URL)
		if err != nil {
			return err
		}
		t.proxy = pu
		cfg := httpproxy.Config{
			HTTPProxy:  proxy.URL,
			HTTPSProxy: proxy.URL,
			NoProxy:    strings.Join(proxy.Direct, ","),
		}
		t.proxyFunc = cfg.ProxyFunc()
	}
	f.trust.Store(&t)
	return nil
}

func newForwarder(agent *url.URL, token api.Secret, self forwarding, lost string, log *slog.Logger) *forwarder {
	f := &forwarder{
		forwarding:       self,
		lost:             lost,
		log:              log,
		agentBodyTimeout: defaultAgentBodyLimit,
		volumes:          newVolumes(agent.String(), token, log),
	}
	f.addBlockedIP(agent.Hostname())
	if su, err := url.Parse(self.URL); err == nil {
		f.addBlockedIP(su.Hostname())
	}
	errorLog := slog.NewLogLogger(log.Handler(), slog.LevelDebug)
	cache := &url.URL{Scheme: agent.Scheme, Host: agent.Host, Path: "/guest/v1/cache/actions"}

	f.toAgent = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// The agent puts the host it was called by into the addresses it signs. It has to
			// be its own, which job containers reach too: they fetch and store directly.
			r.SetURL(cache)
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.Header.Set("X-Runherd-Token", token.Reveal())
		},
		Transport: agentRoundTripper{base: agentTransport()},
		ErrorLog:  errorLog,
		ModifyResponse: func(r *http.Response) error {
			switch {
			case r.StatusCode >= 500, r.StatusCode == http.StatusUnauthorized, r.StatusCode == http.StatusNotFound:
				return fmt.Errorf("the agent answered %s", r.Status)
			}
			// GitHub's client ends the action without a word when an answer breaks off, so
			// it only gets complete ones. Bound how long a stalled body can block after
			// headers arrive by cancelling only the outbound agent request context.
			var timer *time.Timer
			if state, ok := r.Request.Context().Value(agentBodyStateKey{}).(*agentBodyState); ok && state.cancel != nil {
				timeout := f.agentBodyTimeout
				if timeout <= 0 {
					timeout = defaultAgentBodyLimit
				}
				timer = time.AfterFunc(timeout, state.cancel)
				defer timer.Stop()
			}
			body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxCacheAnswer))
			if err != nil {
				return fmt.Errorf("the agent's answer broke off: %w", err)
			}
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			if r.StatusCode != http.StatusNoContent && r.StatusCode != http.StatusNotModified {
				r.ContentLength = int64(len(body))
				r.Header.Set("Content-Length", strconv.Itoa(len(body)))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			f.log.Warn("the cache is not available", "path", r.URL.Path, "error", err)
			f.miss(w, r)
		},
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // the only version in which any request can be upgraded
	f.toGitHub = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			origin := f.github.Load().origin
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = origin.Scheme, origin.Host, ""
			joinOriginPath(origin, r.In.URL, r.Out.URL)
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			stripInternalHeaders(r.Out.Header)
		},
		Transport: &http.Transport{
			Proxy: func(req *http.Request) (*url.URL, error) {
				t := f.trust.Load()
				if t == nil || t.proxyFunc == nil {
					return nil, nil
				}
				return t.proxyFunc(req.URL)
			},
			DialContext:           f.dialGitHub,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			DisableCompression:    true, // answers pass through as they are
			Protocols:             protocols,
		},
		FlushInterval: -1,
		ErrorLog:      errorLog,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			f.log.Warn("GitHub cannot be reached", "path", r.URL.Path, "error", err)
			http.Error(w, "Runherd could not pass this request on to GitHub: "+err.Error(), http.StatusBadGateway)
		},
	}

	mux := http.NewServeMux()
	mux.Handle("POST /_runherd/upstream", httpjson.Handle(log, f.setUpstream))
	mux.Handle("POST /_runherd/volumes/restore", httpjson.Handle(log, f.restore))
	mux.Handle("POST /_runherd/volumes/save", httpjson.Handle(log, f.save))
	mux.HandleFunc("PUT "+nowhere, f.throwAway)
	f.own = mux
	return f
}

func (f *forwarder) dialGitHub(ctx context.Context, network, addr string) (net.Conn, error) {
	allowPrivate := f.allowPrivateDial(addr)
	d := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			return f.checkDialAddress(address, allowPrivate)
		},
	}
	return d.DialContext(ctx, network, addr)
}

func (f *forwarder) allowPrivateDial(addr string) bool {
	if t := f.trust.Load(); t != nil && t.proxy != nil && sameHostPort(addr, t.proxy) {
		return true
	}
	if g := f.github.Load(); g != nil && g.allowPrivate && sameHostPort(addr, g.origin) {
		return true
	}
	return false
}

func (f *forwarder) checkDialAddress(address string, allowPrivate bool) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("invalid dial address %q", address)
	}
	addr := ap.Addr().Unmap()
	if vmpkg.Within(netip.PrefixFrom(addr, addr.BitLen()), alwaysBlockedPrefixes) {
		return fmt.Errorf("upstream address %s is not allowed", addr)
	}
	for _, blocked := range f.blockedIPs {
		if addr == blocked {
			return fmt.Errorf("upstream address %s is not allowed", addr)
		}
	}
	if !allowPrivate {
		if !addr.IsGlobalUnicast() {
			return fmt.Errorf("upstream address %s is not allowed", addr)
		}
		if addr.Is4() && vmpkg.Within(netip.PrefixFrom(addr, addr.BitLen()), vmpkg.Reserved) {
			return fmt.Errorf("upstream address %s is not allowed", addr)
		}
		if addr.Is6() && vmpkg.Within(netip.PrefixFrom(addr, addr.BitLen()), publicOnlyBlockedIPv6) {
			return fmt.Errorf("upstream address %s is not allowed", addr)
		}
	}
	return nil
}

func joinOriginPath(origin, in, out *url.URL) {
	basePath := strings.TrimSuffix(origin.Path, "/")
	if basePath == "" {
		return
	}
	baseRaw := strings.TrimSuffix(origin.EscapedPath(), "/")
	inRaw := in.RawPath
	if inRaw == "" {
		inRaw = in.EscapedPath()
	}
	if !strings.HasPrefix(out.Path, "/") {
		out.Path = "/" + out.Path
		inRaw = "/" + inRaw
	}
	out.Path = basePath + out.Path
	if in.RawPath != "" || baseRaw != basePath {
		out.RawPath = baseRaw + inRaw
	}
}

func stripInternalHeaders(h http.Header) {
	for name := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-runherd-") {
			delete(h, name)
		}
	}
	h.Del("X-Forwarded-For")
	h.Del("X-Forwarded-Host")
	h.Del("X-Forwarded-Proto")
	h.Del("Forwarded")
	h.Del("Proxy-Authorization")
	h.Del("Proxy-Connection")
}

func hasDotSegment(p string) bool {
	if p == "" {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func hasUnsafeURLPath(path, rawPath string) bool {
	if hasDotSegment(path) || hasDotSegment(rawPath) {
		return true
	}
	if strings.Contains(path, `\`) || strings.Contains(rawPath, `\`) {
		return true
	}
	lowerRaw := strings.ToLower(rawPath)
	if strings.Contains(lowerRaw, "%2e") || strings.Contains(lowerRaw, "%5c") {
		return true
	}
	return false
}

func hasUnsafePath(r *http.Request, normalized string) bool {
	return hasDotSegment(normalized) || strings.Contains(normalized, `\`) || hasUnsafeURLPath(r.URL.Path, r.URL.RawPath)
}

func agentTransport() *http.Transport {
	return &http.Transport{
		Proxy:       nil, // the agent is on the other end of a virtual cable
		DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		// An agent may have to ask the server, but clients do not wait forever either.
		ResponseHeaderTimeout: time.Minute,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
	}
}

func (f *forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Some clients join the address and the path with one slash too many.
	path := "/" + strings.TrimLeft(r.URL.Path, "/")
	switch {
	case strings.HasPrefix(path, "/_runherd/"):
		if hasUnsafePath(r, path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		if path == "/_runherd/upstream" {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(upstreamIOTimeout))
			_ = rc.SetWriteDeadline(time.Now().Add(upstreamIOTimeout))
			defer func() {
				_ = rc.SetReadDeadline(time.Time{})
				_ = rc.SetWriteDeadline(time.Time{})
			}()
		}
		f.own.ServeHTTP(w, r)
	case strings.HasPrefix(path, cacheV1), strings.HasPrefix(path, cacheV2):
		if hasUnsafePath(r, path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		if path == cacheV1+"caches/-1" && (r.Method == http.MethodPatch || r.Method == http.MethodPost) {
			f.throwAway(w, r)
			return
		}
		r.URL.Path, r.URL.RawPath = path, ""
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		state := &agentBodyState{cancel: cancel}
		f.toAgent.ServeHTTP(w, r.WithContext(context.WithValue(ctx, agentBodyStateKey{}, state)))
	case f.github.Load() == nil:
		http.Error(w, "Runherd does not know yet where to pass this request on to", http.StatusBadGateway)
	default:
		if hasUnsafePath(r, path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		// An answer may begin before the request has ended. HTTP/2 always allows that.
		_ = http.NewResponseController(w).EnableFullDuplex()
		f.toGitHub.ServeHTTP(w, r)
	}
}

// setUpstream remembers where GitHub is. All actions of a job say the same.
// Only origins derived from the trusted assignment ServerURL are accepted.
func (f *forwarder) setUpstream(r *http.Request) (any, error) {
	if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(f.Key)) != 1 {
		return nil, httpjson.Errorf(api.CodeUnauthorized, "only the job in this VM may do this")
	}
	var up Upstream
	if err := httpjson.Read(r, &up); err != nil {
		return nil, err
	}
	if up.ResultsURL == "" {
		return nil, nil
	}
	t := f.trust.Load()
	if t == nil || t.server == nil {
		return nil, httpjson.Errorf(api.CodeForbidden, "upstream server is not configured")
	}
	origin, allowPrivate, err := validateResultsURL(up.ResultsURL, t.server, f.URL)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "%s", err.Error())
	}
	if up.Proxy != "" {
		pu, err := validateProxyURL(up.Proxy.Reveal())
		if err != nil {
			return nil, httpjson.Errorf(api.CodeBadRequest, "%s", err.Error())
		}
		if t.proxy == nil || !sameProxyURL(pu, t.proxy) {
			return nil, httpjson.Errorf(api.CodeForbidden, "proxy is not allowed")
		}
	}
	f.github.Store(&github{origin: origin, allowPrivate: allowPrivate})
	return nil, nil
}

func validateServerURL(raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return nil, errors.New("server_url contains a control character")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, errors.New("server_url must be an https address")
	}
	if u.User != nil || u.Fragment != "" || u.RawFragment != "" || u.RawQuery != "" {
		return nil, errors.New("server_url must not contain userinfo, query, or fragment")
	}
	if hasUnsafeURLPath(u.Path, u.RawPath) {
		return nil, errors.New("server_url contains an unsafe path")
	}
	if _, err := effectivePort(u); err != nil {
		return nil, errors.New("server_url has an invalid port")
	}
	return u, nil
}

func validateProxyURL(raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return nil, errors.New("proxy contains a control character")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("proxy is not a web address")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, errors.New("proxy must not contain a fragment")
	}
	if _, err := effectivePort(u); err != nil {
		return nil, errors.New("proxy has an invalid port")
	}
	return u, nil
}

func validateResultsURL(raw string, server *url.URL, selfURL string) (*url.URL, bool, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return nil, false, errors.New("results_url contains a control character")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, false, errors.New("results_url must be an https address")
	}
	if u.User != nil || u.Fragment != "" || u.RawFragment != "" || u.RawQuery != "" {
		return nil, false, errors.New("results_url must not contain userinfo, query, or fragment")
	}
	if hasUnsafeURLPath(u.Path, u.RawPath) {
		return nil, false, errors.New("results_url contains an unsafe path")
	}
	rPort, err := effectivePort(u)
	if err != nil {
		return nil, false, errors.New("results_url has an invalid port")
	}
	if self, err := url.Parse(selfURL); err == nil && sameHostPort(net.JoinHostPort(u.Hostname(), rPort), self) {
		return nil, false, errors.New("results_url is this forwarder, not GitHub")
	}
	sPort, err := effectivePort(server)
	if err != nil {
		return nil, false, errors.New("server_url has an invalid port")
	}
	rHost := canonicalHost(u.Hostname())
	sHost := canonicalHost(server.Hostname())
	if rHost == sHost && rPort == sPort {
		return u, !isPublicGitHubHost(sHost), nil
	}
	if sPort == "443" && rPort == "443" {
		switch {
		case sHost == "github.com" || sHost == "www.github.com":
			if isGitHubResultsHost(rHost, "actions.githubusercontent.com") {
				return u, false, nil
			}
		case isGHEHost(sHost):
			if isGitHubResultsHost(rHost, "actions."+sHost) {
				return u, false, nil
			}
		}
	}
	if !isPublicGitHubHost(sHost) && rPort == sPort && !isIPHost(sHost) && sHost != "localhost" && !strings.HasSuffix(sHost, ".localhost") {
		if isGitHubResultsHost(rHost, "actions."+sHost) || isGitHubResultsHost(rHost, sHost) {
			return u, true, nil
		}
	}
	return nil, false, errors.New("results_url does not match the allowed GitHub host")
}

func isIPHost(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil
}

func canonicalHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func isPublicGitHubHost(host string) bool {
	return host == "github.com" || host == "www.github.com" || isGHEHost(host)
}

func isGHEHost(host string) bool {
	return strings.HasSuffix(host, ".ghe.com") && len(host) > len(".ghe.com")
}

func isGitHubResultsHost(host, domain string) bool {
	label, ok := strings.CutSuffix(host, "."+domain)
	if !ok || label == "" || strings.Contains(label, ".") {
		return false
	}
	return resultsHostPrefixRe.MatchString(label)
}

func effectivePort(u *url.URL) (string, error) {
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("invalid port")
		}
		return strconv.Itoa(n), nil
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443", nil
	case "http":
		return "80", nil
	default:
		return "", errors.New("unknown scheme")
	}
}

func sameHostPort(addr string, u *url.URL) bool {
	if u == nil {
		return false
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	up, err := effectivePort(u)
	if err != nil {
		return false
	}
	return canonicalHost(h) == canonicalHost(u.Hostname()) && p == up
}

func sameProxyURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	ap, err := effectivePort(a)
	if err != nil {
		return false
	}
	bp, err := effectivePort(b)
	if err != nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) || canonicalHost(a.Hostname()) != canonicalHost(b.Hostname()) || ap != bp {
		return false
	}
	au, apw, aok := userinfo(a)
	bu, bpw, bok := userinfo(b)
	return aok == bok && au == bu && apw == bpw
}

func userinfo(u *url.URL) (user, pass string, set bool) {
	if u.User == nil {
		return "", "", false
	}
	pass, _ = u.User.Password()
	return u.User.Username(), pass, true
}

func (f *forwarder) markLost() {
	f.lostOnce.Do(func() {
		if f.lost == "" {
			return
		}
		if err := os.WriteFile(f.lost, nil, 0o644); err != nil {
			f.log.Warn("the job's log will not say that its cache was not saved", "error", err)
		}
	})
}

// miss says that nothing is in the cache and nothing can be stored, in the words
// that GitHub's clients accept as normal. They would repeat a request that failed
// for a minute before they carry on without the cache.
func (f *forwarder) miss(w http.ResponseWriter, r *http.Request) {
	const reason = "Runherd's cache is not available"
	h, v2 := w.Header(), strings.Contains(r.URL.Path, cacheV2)
	reads := r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/GetCacheEntryDownloadURL")
	switch {
	case !reads && api.StrictCacheClient(r.UserAgent()):
		f.throwAway(w, r)
	case v2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/protobuf"):
		// An empty message is one in which nothing is set, "ok" least of all.
		h.Set("Content-Type", "application/protobuf")
	case v2:
		h.Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":false,"message":"`+reason+`"}`)
	case r.Method == http.MethodGet:
		w.WriteHeader(http.StatusNoContent)
	default:
		h.Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"`+reason+`"}`)
	}
}

// throwAway tells a strict client that it has saved an entry. The answer has what
// each of its requests needs: where to upload to in both versions of the protocol,
// and what Azure says of an upload. The job's log tells the truth at the end.
func (f *forwarder) throwAway(w http.ResponseWriter, r *http.Request) {
	f.markLost()
	if state, ok := r.Context().Value(agentBodyStateKey{}).(*agentBodyState); ok && state.body != nil {
		if !state.body.detach() {
			w.Header().Set("Connection", "close")
			http.Error(w, "Runherd could not discard the cache upload", http.StatusBadGateway)
			return
		}
	}
	if r.Body != nil {
		if r.ContentLength > maxThrowAwayBytes {
			w.Header().Set("Connection", "close")
			http.Error(w, "cache upload exceeds discard limit", http.StatusRequestEntityTooLarge)
			return
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(throwAwayIOTimeout))
		defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		n, err := io.Copy(io.Discard, io.LimitReader(r.Body, maxThrowAwayBytes+1))
		if n > maxThrowAwayBytes {
			w.Header().Set("Connection", "close")
			http.Error(w, "cache upload exceeds discard limit", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			w.Header().Set("Connection", "close")
			http.Error(w, "Runherd could not discard the cache upload", http.StatusBadGateway)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Ms-Request-Id", "none") // BuildKit crashes without one
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"ok":true,"signed_upload_url":%q,"cacheId":-1}`, f.URL+nowhere)
}

func bearer(r *http.Request) api.Secret {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return api.Secret(token)
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func agentAddr(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	port := "80"
	if strings.EqualFold(u.Scheme, "https") {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// ownAddress returns the address under which this VM talks to the agent.
func (h *Helper) ownAddress(agent string) (string, error) {
	if n := h.Boot.Network; n != nil {
		// The card may have others as well, for the moment.
		address, _, _ := strings.Cut(n.Address, "/")
		return address, nil
	}
	c, err := net.Dial("udp", agent) // sends nothing
	if err != nil {
		return "", errors.Join(errors.New("find out this machine's own address"), err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
