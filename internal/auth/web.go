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
	"net/url"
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
	url      *url.URL
	secure   bool // browsers use https
	origin   *http.CrossOriginProtection
	tries    limiter
	failures *rate.Limiter // that go to the audit log
	links    links
	idp      provider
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

	policy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; " +
		"form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

// NewWeb prepares the way in. It asks nobody yet.
func NewWeb(c Config) (*Web, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("ui.url: %q must look like https://runherd.example.com", c.URL)
	}
	c.URL = u.Scheme + "://" + u.Host
	w := &Web{Config: c, url: u, secure: u.Scheme == "https", origin: http.NewCrossOriginProtection(), failures: rate.NewLimiter(rate.Every(time.Minute), 100)}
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
	guarded := w.origin.Handler(mux)
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		h := rw.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("X-Content-Type-Options", "nosniff")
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
		guarded.ServeHTTP(rw, r)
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

// mayTry slows down whoever tries to sign in again and again.
func (w *Web) mayTry(rw http.ResponseWriter, r *http.Request) bool {
	if w.tries.allow(address(r)) {
		return true
	}
	rw.Header().Set("Retry-After", "60")
	w.show(rw, r, http.StatusTooManyRequests, page{Text: text{"There were too many attempts to sign in from your address. Wait a minute.",
		"このアドレスからのサインインの試行が多すぎます。1 分ほど待ってください。"}})
	return false
}

// signIn starts a session.
func (w *Web) signIn(rw http.ResponseWriter, r *http.Request, s store.Session, detail map[string]any) {
	detail["address"] = address(r).String()
	if err := w.Audit(r.Context(), Identity{Name: s.Name}, "signin", "", detail); err != nil {
		w.fail(rw, r, err)
		return
	}
	secret, now := id.Secret(), time.Now().UTC()
	s.ID, s.CreatedAt, s.SeenAt, s.ExpiresAt = secrets.Hash(secret), now, now, now.Add(w.Auth.Session.D())
	// Every new session sweeps out the ones that have ended.
	err := w.DB.ExpireSessions(r.Context())
	if err == nil {
		err = w.DB.PutSession(r.Context(), &s)
	}
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	http.SetCookie(rw, w.cookie(sessionCookie, secret, http.SameSiteStrictMode, 0))
	http.Redirect(rw, r, "/", http.StatusSeeOther)
}

// refuse turns somebody away who tried to sign in.
func (w *Web) refuse(rw http.ResponseWriter, r *http.Request, who Identity, status int, why string, say text) {
	from := address(r).String()
	if !w.failures.Allow() {
		// Strangers must not be able to fill the database.
		w.Log.Warn("sign-in refused, and too many others to put it into the audit log", "who", who.Name, "why", why, "address", from)
	} else if err := w.Audit(r.Context(), who, "signin.refused", "", map[string]any{"why": why, "address": from}); err != nil {
		w.fail(rw, r, err)
		return
	}
	w.show(rw, r, status, page{Text: say})
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request) {
	s, err := w.session(r)
	if err == nil {
		if err = w.Audit(r.Context(), Identity{Name: s.Name}, "signout", "", nil); err == nil {
			err = w.DB.DeleteSession(r.Context(), s.ID)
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
	s, err := w.DB.Session(r.Context(), secrets.Hash(c.Value))
	if err != nil {
		return nil, err
	}
	idle := time.Since(s.SeenAt)
	if idle >= idleFor {
		return nil, errors.Join(store.ErrNotFound, w.DB.DeleteSession(r.Context(), s.ID))
	}
	if idle >= seenEvery && r.Header.Get(Background) == "" {
		return s, w.DB.TouchSession(r.Context(), s.ID)
	}
	return s, nil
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
			ok, err = w.stands(r.Context(), s)
		} else {
			who.Role, who.Targets, ok = assign(w.Auth.Roles, s.Email, s.Groups)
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
	return strings.HasPrefix(strings.ToLower(r.Header.Get("Accept-Language")), "ja")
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
