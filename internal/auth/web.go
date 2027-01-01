package auth

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// Config is what Web needs.
type Config struct {
	URL  string // how browsers reach the interface: scheme, host and maybe a port
	Auth config.Auth
	DB   *store.Store
	Box  *secrets.Box
	HTTP *http.Client // to the identity provider
	// Audit writes to the audit log. What it cannot record does not happen.
	Audit func(ctx context.Context, who Identity, action, object string, detail map[string]any) error
	Log   *slog.Logger
}

// Web is the way in for browsers. It signs people in, keeps their sessions, and
// makes sure that no other web page can act for them.
type Web struct {
	Config
	url            *url.URL
	secure         bool // browsers use https
	origin         *http.CrossOriginProtection
	trustedProxies []netip.Prefix
	trustedJWKS    []*url.URL
	tries          limiter
	entries        limiter
	logouts        limiter
	refusalAudit   limiter
	failures       *rate.Limiter // global cap for signin.refused audit events
	logLimit       *rate.Limiter // throttles repetitive unauthenticated error logs
	links          links
	flows          flowStore
	sessions       sessionRegistry
	logoutJTIs     jtiStore
	idp            provider
}

const (
	sessionCookie = "runherd"
	// idleFor ends a session that nobody uses.
	idleFor = time.Hour
	// seenEvery limits how often the last use of a session is written down.
	seenEvery = time.Minute
	// Background is a header for requests that a page sends by itself, such as to
	// refresh what it shows. They do not keep a session alive.
	Background = "X-Runherd-Background"

	policy            = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	permissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=(), usb=()"
)

// NewWeb prepares the way in. It asks nobody yet.
func NewWeb(c Config) (*Web, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("ui.url: %q must look like https://runherd.example.com", c.URL)
	}
	c.URL = u.Scheme + "://" + u.Host
	w := &Web{
		Config:       c,
		url:          u,
		secure:       u.Scheme == "https",
		origin:       http.NewCrossOriginProtection(),
		tries:        limiter{burst: triesAtOnce, every: triesEvery},
		entries:      limiter{burst: entryAtOnce, every: entryEvery},
		logouts:      limiter{burst: 120, every: 500 * time.Millisecond},
		refusalAudit: limiter{burst: refusalAuditAtOnce, every: refusalAuditEvery},
		failures:     rate.NewLimiter(rate.Every(time.Minute), 100),
		logLimit:     rate.NewLimiter(rate.Every(5*time.Second), 5),
	}
	for i, p := range c.Auth.TrustedProxies {
		if !p.IsValid() {
			return nil, fmt.Errorf("auth.trusted_proxies[%d]: is not an address or network", i)
		}
		w.trustedProxies = append(w.trustedProxies, p.Prefix)
	}
	if c.Auth.OIDC != nil {
		for i, raw := range c.Auth.OIDC.TrustedJWKSOrigins {
			ju, err := url.Parse(raw)
			if err != nil || !strings.EqualFold(ju.Scheme, "https") || ju.Opaque != "" || ju.Host == "" || ju.Hostname() == "" || ju.User != nil {
				return nil, fmt.Errorf("auth.oidc.trusted_jwks_origins[%d]: %q must be an https origin", i, raw)
			}
			w.trustedJWKS = append(w.trustedJWKS, ju)
		}
	}
	w.links.open = map[string]link{}
	// A proxy in front may change the Host header, but this address is ours.
	if err := w.origin.AddTrustedOrigin(c.URL); err != nil {
		return nil, fmt.Errorf("ui.url: %w", err)
	}
	w.origin.SetDenyHandler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeForbidden, "this request comes from another web site"))
	}))
	return w, nil
}

func isSafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// requireOriginMetadata closes CrossOriginProtection's fail-open behavior on
// state-changing requests when both Sec-Fetch-Site and Origin are missing, and
// enforces scheme matching on Origin headers (CrossOriginProtection compares
// only host against Host when Sec-Fetch-Site is absent).
func (w *Web) requireOriginMetadata(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !isSafeMethod(r.Method) {
			secFetch := r.Header.Get("Sec-Fetch-Site")
			origins := r.Header.Values("Origin")
			if secFetch == "" && len(origins) == 0 {
				httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeForbidden, "this request is missing origin information"))
				return
			}
			if len(origins) > 1 {
				httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeForbidden, "this request comes from another web site"))
				return
			}
			if len(origins) == 1 {
				origin := origins[0]
				ou, err := url.Parse(origin)
				expectedScheme := w.url.Scheme
				if r.TLS != nil {
					expectedScheme = "https"
				}
				if err != nil || ou.Opaque != "" || ou.Hostname() == "" || ou.User != nil ||
					ou.Path != "" || ou.ForceQuery || ou.RawQuery != "" || ou.Fragment != "" ||
					strings.ContainsAny(origin, "?#") || !strings.EqualFold(ou.Scheme, expectedScheme) {
					httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeForbidden, "this request comes from another web site"))
					return
				}
			}
		}
		next.ServeHTTP(rw, r)
	})
}

// Handler serves everything that a browser may ask for: files to everybody, the
// admin API to those who are signed in, and the sign-in itself.
func (w *Web) Handler(admin, files http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-cache") // they change with the server
		files.ServeHTTP(rw, r)
	})
	mux.Handle("/api/v1/", w.signedIn(admin))
	mux.HandleFunc("GET /auth/login", func(rw http.ResponseWriter, r *http.Request) { w.show(rw, r, http.StatusOK, page{}) })
	mux.HandleFunc("GET /auth/start", w.start)
	mux.HandleFunc("GET /auth/callback", w.callback)
	mux.HandleFunc("GET /auth/link", w.showLink)
	mux.HandleFunc("POST /auth/link", w.useLink)
	mux.HandleFunc("POST /auth/logout", w.logout)
	mux.HandleFunc("GET /auth/style.css", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = rw.Write(style)
	})
	guarded := w.requireOriginMetadata(w.origin.Handler(mux))

	// Server-to-server OIDC Back-Channel Logout carries a signed logout_token
	// instead of browser Origin/Sec-Fetch-Site headers.
	outer := http.NewServeMux()
	outer.HandleFunc("POST /auth/backchannel-logout", w.backchannelLogout)
	outer.Handle("/", guarded)

	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		h := rw.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", permissionsPolicy)
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if w.secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if !w.ours(r.Host) {
			// Another web site can point its own name at this address and would
			// then count as the same site.
			http.Error(rw, "This server does not go by that name. If it should, set ui.url in its configuration to the address you want to use.", http.StatusMisdirectedRequest)
			return
		}
		outer.ServeHTTP(rw, r)
	})
}

// ours reports whether a Host header names this server.
func (w *Web) ours(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return strings.EqualFold(host, w.url.Hostname()) || strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

func (w *Web) cookieName(name string) string {
	if w.secure {
		return "__Host-" + name
	}
	// Without https, cookies are shared between all servers on a host.
	return name + "-" + w.url.Port()
}

func (w *Web) cookie(name, value string, site http.SameSite, age time.Duration) *http.Cookie {
	return &http.Cookie{Name: w.cookieName(name), Value: value, Path: "/", MaxAge: int(age / time.Second), HttpOnly: true, Secure: w.secure, SameSite: site}
}

func (w *Web) address(r *http.Request) netip.Addr {
	return address(r, w.trustedProxies...)
}

func (w *Web) errorThrottled(msg string, args ...any) {
	if w.Log != nil && (w.logLimit == nil || w.logLimit.Allow()) {
		w.Log.Error(msg, args...)
	}
}

func (w *Web) warnThrottled(msg string, args ...any) {
	if w.Log != nil && (w.logLimit == nil || w.logLimit.Allow()) {
		w.Log.Warn(msg, args...)
	}
}

// mayTry slows down whoever tries to sign in again and again.
func (w *Web) mayTry(rw http.ResponseWriter, r *http.Request) bool {
	if w.tries.allow(w.address(r)) {
		return true
	}
	rw.Header().Set("Retry-After", "60")
	w.show(rw, r, http.StatusTooManyRequests, page{Text: text{"There were too many attempts to sign in from your address. Wait a minute.",
		"このアドレスからのサインインの試行が多すぎます。1 分ほど待ってください。"}})
	return false
}

// mayEnter rate-limits GET entry routes (/auth/start, /auth/callback, /auth/link).
func (w *Web) mayEnter(rw http.ResponseWriter, r *http.Request) bool {
	if w.entries.allow(w.address(r)) {
		return true
	}
	rw.Header().Set("Retry-After", "60")
	w.show(rw, r, http.StatusTooManyRequests, page{Text: text{"There were too many attempts to sign in from your address. Wait a minute.",
		"このアドレスからのサインインの試行が多すぎます。1 分ほど待ってください。"}})
	return false
}

// mayLogout rate-limits back-channel logout notifications.
func (w *Web) mayLogout(rw http.ResponseWriter, r *http.Request) bool {
	if w.logouts.allow(w.address(r)) {
		return true
	}
	rw.Header().Set("Retry-After", "60")
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(http.StatusTooManyRequests)
	_, _ = rw.Write([]byte(`{"code":"rate_limited","message":"too many back-channel logout requests"}` + "\n"))
	return false
}

// signIn starts a session.
func (w *Web) signIn(rw http.ResponseWriter, r *http.Request, s store.Session, detail map[string]any) {
	w.signInWithBinding(rw, r, s, detail, nil)
}

func (w *Web) signInWithBinding(rw http.ResponseWriter, r *http.Request, s store.Session, detail map[string]any, binding *sessionBinding) {
	detail["address"] = w.address(r).String()
	if err := w.Audit(r.Context(), Identity{Name: s.Name}, "signin", "", detail); err != nil {
		w.fail(rw, r, err)
		return
	}
	secret, now := id.Secret(), time.Now().UTC()
	created := now
	if s.Link && !s.CreatedAt.IsZero() {
		created = s.CreatedAt
	}
	s.ID, s.CreatedAt, s.SeenAt, s.ExpiresAt = secrets.Hash(secret), created, now, now.Add(w.Auth.Session.D())
	if binding != nil && w.Auth.OIDC != nil {
		if every := w.Auth.OIDC.RevalidateEvery.D(); every > 0 {
			binding.nextCheck = now.Add(every)
			s.RevalidateAt = binding.nextCheck
		}
	}
	// Every new session sweeps out the ones that have ended.
	w.sessions.expire(now)
	err := w.DB.ExpireSessions(r.Context())
	if err == nil {
		err = w.DB.PutSession(r.Context(), &s)
	}
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	if binding != nil {
		binding.sessionID, binding.expiresAt = s.ID, s.ExpiresAt
		w.sessions.put(binding)
	}
	http.SetCookie(rw, w.cookie(sessionCookie, secret, http.SameSiteStrictMode, 0))
	http.Redirect(rw, r, "/", http.StatusSeeOther)
}

// refuse turns somebody away who tried to sign in.
func (w *Web) refuse(rw http.ResponseWriter, r *http.Request, who Identity, status int, why string, say text) {
	addr := w.address(r)
	from := addr.String()
	if !w.refusalAudit.allow(addr) || !w.failures.Allow() {
		// Strangers must not be able to fill the database or starve other addresses.
		w.warnThrottled("sign-in refused, and too many others to put it into the audit log", "who", printable(who.Name, 255), "why", printable(why, 300), "address", from)
	} else if err := w.Audit(r.Context(), who, "signin.refused", "", map[string]any{"why": printable(why, 300), "address": from}); err != nil {
		w.fail(rw, r, err)
		return
	}
	w.show(rw, r, status, page{Text: say})
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request) {
	s, err := w.session(r)
	if err == nil {
		if err = w.Audit(r.Context(), Identity{Name: s.Name}, "signout", "", nil); err == nil {
			err = w.revokeSession(r.Context(), s.ID, s.ExpiresAt)
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		w.fail(rw, r, err)
		return
	}
	http.SetCookie(rw, w.cookie(sessionCookie, "", http.SameSiteStrictMode, -time.Second))
	http.Redirect(rw, r, "/auth/login", http.StatusSeeOther)
}

// session returns the session of a browser, or store.ErrNotFound.
func (w *Web) session(r *http.Request) (*store.Session, error) {
	c, err := r.Cookie(w.cookieName(sessionCookie))
	if err != nil {
		return nil, store.ErrNotFound
	}
	sessionID := secrets.Hash(c.Value)
	s, err := w.DB.Session(r.Context(), sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			w.sessions.remove(sessionID)
		}
		return nil, err
	}
	idle := time.Since(s.SeenAt)
	if idle >= idleFor {
		return nil, errors.Join(store.ErrNotFound, w.revokeSession(r.Context(), s.ID, s.ExpiresAt))
	}
	if idle >= seenEvery && r.Header.Get(Background) == "" {
		if err := w.DB.TouchSession(r.Context(), s.ID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				w.sessions.remove(s.ID)
			}
			return s, err
		}
	}
	return s, nil
}

// revokeSession removes a session from the database and in-memory registry.
// If deletion fails, a revoked marker is kept in memory until expiresAt so the
// session stays denied even for persisted-only or link sessions.
func (w *Web) revokeSession(ctx context.Context, sessionID string, expiresAt time.Time) error {
	if w.DB != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		if err := w.DB.DeleteSession(delCtx, sessionID); err != nil {
			w.sessions.markRevoked(sessionID, expiresAt)
			return err
		}
	}
	w.sessions.remove(sessionID)
	return nil
}

// signedIn passes requests on with the identity of the session. What somebody may
// do is decided now, not when they signed in, so a change counts at once. API
// tokens do not work here: they belong to programs, which have another address.
func (w *Web) signedIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		s, err := w.session(r)
		if errors.Is(err, store.ErrNotFound) {
			err = httpjson.Errorf(api.CodeUnauthorized, "sign in first")
		}
		if err != nil {
			httpjson.WriteError(w.Log, rw, r, err)
			return
		}
		who, ok := Identity{Name: s.Name, Role: api.RoleAdmin}, false
		if s.Link {
			if w.sessions.isRevoked(s.ID) {
				if derr := w.revokeSession(r.Context(), s.ID, s.ExpiresAt); derr != nil {
					httpjson.WriteError(w.Log, rw, r, derr)
					return
				}
				httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeUnauthorized, "sign in first"))
				return
			}
			ok, err = w.stands(r.Context(), s)
			if err == nil && !ok {
				if derr := w.revokeSession(r.Context(), s.ID, s.ExpiresAt); derr != nil {
					httpjson.WriteError(w.Log, rw, r, derr)
					return
				}
			}
		} else {
			email, groups, valid, rerr := w.checkOIDCSession(r.Context(), s)
			err = rerr
			if err == nil && !valid {
				if derr := w.revokeSession(r.Context(), s.ID, s.ExpiresAt); derr != nil {
					httpjson.WriteError(w.Log, rw, r, derr)
					return
				}
				httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeUnauthorized, "sign in first"))
				return
			}
			if err == nil {
				who.Role, who.Targets, ok = assign(w.Auth.Roles, email, groups)
				if !ok {
					if derr := w.revokeSession(r.Context(), s.ID, s.ExpiresAt); derr != nil {
						httpjson.WriteError(w.Log, rw, r, derr)
						return
					}
				}
			}
		}
		if err == nil && !ok {
			err = httpjson.Errorf(api.CodeUnauthorized, "you do not have a role any more")
		}
		if err != nil {
			httpjson.WriteError(w.Log, rw, r, err)
			return
		}
		r = r.WithContext(With(r.Context(), who))
		r.Header.Del("Authorization")
		next.ServeHTTP(rw, r)
	})
}

// page is what people see while they sign in.
type page struct {
	Text   text
	Issuer string // offers single sign-on
	Token  string // of a link, to be confirmed

	Japanese bool
}

// text is something to read in every language of the interface.
type text struct{ en, ja string }

// japanese reports whether to show Japanese: as chosen on the pages, which leave
// a cookie, or else as the browser prefers.
func japanese(r *http.Request) bool {
	if c, err := r.Cookie("runherd-lang"); err == nil && (c.Value == "ja" || c.Value == "en") {
		return c.Value == "ja"
	}
	return prefersJapanese(r.Header.Values("Accept-Language"))
}

// prefersJapanese parses RFC 9110 Accept-Language headers honoring q-values.
func prefersJapanese(values []string) bool {
	jaQ, enQ := -1.0, -1.0
	for _, header := range values {
		for part := range strings.SplitSeq(header, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			segments := strings.Split(part, ";")
			tag := strings.ToLower(strings.TrimSpace(segments[0]))
			if tag == "" {
				continue
			}
			q := 1.0
			valid := true
			for _, param := range segments[1:] {
				k, v, ok := strings.Cut(param, "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
					continue
				}
				qv, err := parseQValue(strings.TrimSpace(v))
				if err != nil {
					valid = false
					break
				}
				q = qv
			}
			if !valid {
				continue
			}
			switch {
			case tag == "ja" || strings.HasPrefix(tag, "ja-"):
				if q > jaQ {
					jaQ = q
				}
			case tag == "en" || strings.HasPrefix(tag, "en-"):
				if q > enQ {
					enQ = q
				}
			}
		}
	}
	return jaQ > 0 && jaQ > enQ
}

// parseQValue parses an RFC 9110 qvalue: 0 (with up to 3 decimals) or 1 (with up to 3 zeros).
func parseQValue(s string) (float64, error) {
	if s == "" {
		return 0, errors.New("empty qvalue")
	}
	if intPart, fracPart, hasDot := strings.Cut(s, "."); hasDot {
		if len(fracPart) > 3 || len(intPart) != 1 {
			return 0, errors.New("invalid qvalue")
		}
		if intPart == "1" {
			for i := range len(fracPart) {
				if fracPart[i] != '0' {
					return 0, errors.New("qvalue > 1")
				}
			}
			return 1, nil
		}
		if intPart != "0" {
			return 0, errors.New("invalid qvalue")
		}
		for i := range len(fracPart) {
			if fracPart[i] < '0' || fracPart[i] > '9' {
				return 0, errors.New("invalid qvalue")
			}
		}
	} else if s != "0" && s != "1" {
		return 0, errors.New("invalid qvalue")
	}
	return strconv.ParseFloat(s, 64)
}

// Say is what the template shows as Text.
func (p page) Say() string {
	if p.Japanese {
		return p.Text.ja
	}
	return p.Text.en
}

var (
	//go:embed page.html
	pageText string
	//go:embed style.css
	style []byte

	pages = template.Must(template.New("page").Parse(pageText))
)

func (w *Web) show(rw http.ResponseWriter, r *http.Request, status int, p page) {
	p.Issuer, p.Japanese = w.issuer(), japanese(r)
	var b bytes.Buffer
	if err := pages.Execute(&b, p); err != nil {
		w.Log.Error("could not write a page", "error", err)
		status = http.StatusInternalServerError
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	_, _ = rw.Write(b.Bytes())
}

// fail is for errors that are nobody's business but the administrator's.
func (w *Web) fail(rw http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	w.Log.Error("sign-in failed", "path", r.URL.Path, "error", err)
	w.show(rw, r, http.StatusInternalServerError, page{Text: text{"Something went wrong. The server's log says more.", "問題が発生しました。詳細はサーバーのログにあります。"}})
}
