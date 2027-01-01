package auth

import (
	"cmp"
	"container/list"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// flowFor is how long somebody may take at the identity provider.
	flowFor = 10 * time.Minute
	// providerFor is how long to rely on what the provider says about itself.
	providerFor = time.Hour
	callTimeout = 15 * time.Second
	maxAnswer   = 1 << 20
	maxGroups   = 1000
	maxFlows    = 10000
	maxBindings = 10000
	maxJTIs     = 10000
	maxHops     = 3

	backchannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"
	maxLogoutTokenBody     = 16 << 10
)

// provider is the company's sign-in service. It may be unreachable when the
// server starts, so it is only asked when somebody signs in.
type provider struct {
	mu       sync.Mutex
	at       time.Time // of the last successful discovery
	failedAt time.Time // of the last failed discovery
	failed   error     // error from the last failed discovery
	remote   *oidc.Provider
	flight   singleflight.Group
}

// flowStore tracks outstanding OIDC flows server-side so each flow cookie can
// only be consumed once.
type flowStore struct {
	mu    sync.Mutex
	open  map[string]*list.Element
	order list.List
}

type flowRecord struct {
	hash  string
	until time.Time
}

func (fs *flowStore) add(state string, until time.Time) bool {
	key := secrets.Hash(state)
	now := time.Now()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.open == nil {
		fs.open = map[string]*list.Element{}
		fs.order.Init()
	}
	// Always sweep expired entries from the front (oldest-issued first) so
	// consumed or expired list elements never accumulate below maxFlows.
	for fs.order.Len() > 0 {
		front := fs.order.Front()
		rec := front.Value.(flowRecord)
		if now.Before(rec.until) {
			break
		}
		delete(fs.open, rec.hash)
		fs.order.Remove(front)
	}
	if len(fs.open) >= maxFlows {
		// Handle any non-monotonic expiry timestamps while keeping open and order in sync.
		for elem := fs.order.Front(); elem != nil; {
			next := elem.Next()
			rec := elem.Value.(flowRecord)
			if !now.Before(rec.until) {
				delete(fs.open, rec.hash)
				fs.order.Remove(elem)
			}
			elem = next
		}
	}
	if len(fs.open) >= maxFlows {
		return false
	}
	if old, ok := fs.open[key]; ok {
		fs.order.Remove(old)
	}
	fs.open[key] = fs.order.PushBack(flowRecord{hash: key, until: until})
	return true
}

func (fs *flowStore) consume(state string) bool {
	if state == "" {
		return false
	}
	key := secrets.Hash(state)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	elem, ok := fs.open[key]
	if !ok {
		return false
	}
	rec := elem.Value.(flowRecord)
	delete(fs.open, key)
	fs.order.Remove(elem)
	return time.Now().Before(rec.until)
}

// jtiStore tracks seen back-channel logout token IDs to reject replays.
type jtiStore struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (js *jtiStore) mark(jti string, until time.Time) bool {
	if jti == "" {
		return false
	}
	now := time.Now()
	key := secrets.Hash(jti)
	js.mu.Lock()
	defer js.mu.Unlock()
	if js.seen == nil {
		js.seen = map[string]time.Time{}
	}
	if len(js.seen) >= maxJTIs {
		maps.DeleteFunc(js.seen, func(_ string, u time.Time) bool { return !now.Before(u) })
	}
	if exp, exists := js.seen[key]; exists && now.Before(exp) {
		return false
	}
	if len(js.seen) >= maxJTIs {
		return false
	}
	js.seen[key] = until
	return true
}

func (js *jtiStore) unmark(jti string) {
	if jti == "" {
		return
	}
	key := secrets.Hash(jti)
	js.mu.Lock()
	defer js.mu.Unlock()
	delete(js.seen, key)
}

func hashOIDCParts(parts ...string) string {
	b, _ := json.Marshal(parts)
	return secrets.Hash(string(b))
}

func oidcProviderKey(issuer, clientID string) string {
	return hashOIDCParts("provider", issuer, clientID)
}

func oidcSubjectKey(providerKey, subject string) string {
	return hashOIDCParts("sub", providerKey, subject)
}

func oidcSIDKey(providerKey, sid string) string {
	return hashOIDCParts("sid", providerKey, sid)
}

func (w *Web) oidcProviderKey() string {
	if w.Auth.OIDC == nil {
		return ""
	}
	return oidcProviderKey(w.Auth.OIDC.Issuer, w.Auth.OIDC.ClientID)
}

func matchPersistedSession(s *store.Session, providerKey, subKey, sidKey string) bool {
	if s == nil || s.Link || providerKey == "" || s.OIDCProvider != providerKey {
		return false
	}
	if sidKey != "" {
		return s.OIDCSID == sidKey && (subKey == "" || s.OIDCSubject == subKey)
	}
	if subKey != "" {
		return s.OIDCSubject == subKey
	}
	return false
}

func revalidationDue(s *store.Session, every time.Duration, now time.Time) bool {
	if !s.RevalidateAt.IsZero() {
		return !now.Before(s.RevalidateAt)
	}
	if !s.CreatedAt.IsZero() {
		return !now.Before(s.CreatedAt.Add(every))
	}
	return true
}

func (w *Web) checkOIDCSession(ctx context.Context, s *store.Session) (email string, groups []string, valid bool, err error) {
	if s.OIDCProvider != "" && (w.Auth.OIDC == nil || s.OIDCProvider != w.oidcProviderKey()) {
		return "", nil, false, nil
	}
	if b := w.sessions.get(s.ID); b != nil {
		if b.revoked.Load() {
			return "", nil, false, nil
		}
		return w.revalidateSession(ctx, s, b)
	}
	if w.Auth.OIDC != nil {
		if every := w.Auth.OIDC.RevalidateEvery.D(); every > 0 && revalidationDue(s, every, time.Now().UTC()) {
			return "", nil, false, nil
		}
	}
	return s.Email, s.Groups, true, nil
}

// sessionBinding holds in-memory IdP metadata for an active OIDC session so
// group revocations, disabled accounts, and back-channel logouts take effect
// before session expiry.
type sessionBinding struct {
	sessionID    string
	subject      string
	sid          string
	email        string
	groups       []string
	hasGroups    bool
	uiHasGroups  bool // whether UserInfo has emitted the groups claim for this session
	uiHasEmail   bool // whether UserInfo has emitted the email claim for this session
	accessToken  string
	refreshToken string
	tokenExpiry  time.Time
	nextCheck    time.Time
	expiresAt    time.Time
	saveErr      error // last failed DB persistence of revalidated claims; fail closed until saved
	revoked      atomic.Bool
	checkMu      sync.Mutex
}

type sessionRegistry struct {
	mu        sync.Mutex
	byID      map[string]*sessionBinding
	bySubject map[string]map[string]struct{}
	bySID     map[string]map[string]struct{}
	lastSweep time.Time
}

func (sr *sessionRegistry) expire(now time.Time) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.expireLocked(now)
}

func (sr *sessionRegistry) expireLocked(now time.Time) {
	for id, cur := range sr.byID {
		if !now.Before(cur.expiresAt) {
			sr.removeLocked(id)
		}
	}
	sr.lastSweep = now
}

func (sr *sessionRegistry) put(b *sessionBinding) {
	if b == nil || b.sessionID == "" {
		return
	}
	now := time.Now()
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if sr.byID == nil {
		sr.byID = map[string]*sessionBinding{}
		sr.bySubject = map[string]map[string]struct{}{}
		sr.bySID = map[string]map[string]struct{}{}
	}
	if len(sr.byID) >= maxBindings || now.Sub(sr.lastSweep) >= time.Minute {
		sr.expireLocked(now)
	}
	if existing := sr.byID[b.sessionID]; existing != nil {
		sr.removeLocked(b.sessionID)
	}
	if len(sr.byID) >= maxBindings {
		sr.evictOneLocked()
	}
	sr.byID[b.sessionID] = b
	if b.subject != "" {
		if sr.bySubject[b.subject] == nil {
			sr.bySubject[b.subject] = map[string]struct{}{}
		}
		sr.bySubject[b.subject][b.sessionID] = struct{}{}
	}
	if b.sid != "" {
		if sr.bySID[b.sid] == nil {
			sr.bySID[b.sid] = map[string]struct{}{}
		}
		sr.bySID[b.sid][b.sessionID] = struct{}{}
	}
}

func (sr *sessionRegistry) evictOneLocked() {
	// Prefer evicting the soonest-expiring active binding so churn cannot drop
	// revoked tombstones kept after a failed database delete.
	var oldestID string
	var oldestExp time.Time
	oldestRevoked := true
	for id, cur := range sr.byID {
		rev := cur.revoked.Load()
		if oldestID == "" ||
			(oldestRevoked && !rev) ||
			(rev == oldestRevoked && cur.expiresAt.Before(oldestExp)) {
			oldestID, oldestExp, oldestRevoked = id, cur.expiresAt, rev
		}
	}
	if oldestID != "" {
		sr.removeLocked(oldestID)
	}
}

func (sr *sessionRegistry) markRevoked(sessionID string, expiresAt time.Time) {
	if sessionID == "" {
		return
	}
	now := time.Now()
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if b := sr.byID[sessionID]; b != nil {
		b.revoked.Store(true)
		if expiresAt.After(b.expiresAt) {
			b.expiresAt = expiresAt
		}
		return
	}
	if expiresAt.IsZero() || !now.Before(expiresAt) {
		return
	}
	if sr.byID == nil {
		sr.byID = map[string]*sessionBinding{}
		sr.bySubject = map[string]map[string]struct{}{}
		sr.bySID = map[string]map[string]struct{}{}
	}
	if len(sr.byID) >= maxBindings || now.Sub(sr.lastSweep) >= time.Minute {
		sr.expireLocked(now)
	}
	if len(sr.byID) >= maxBindings {
		sr.evictOneLocked()
	}
	b := &sessionBinding{sessionID: sessionID, expiresAt: expiresAt}
	b.revoked.Store(true)
	sr.byID[sessionID] = b
}

func (sr *sessionRegistry) isRevoked(sessionID string) bool {
	b := sr.get(sessionID)
	return b != nil && b.revoked.Load()
}

func (sr *sessionRegistry) get(sessionID string) *sessionBinding {
	now := time.Now()
	sr.mu.Lock()
	defer sr.mu.Unlock()
	b := sr.byID[sessionID]
	if b == nil {
		return nil
	}
	if !now.Before(b.expiresAt) {
		sr.removeLocked(sessionID)
		return nil
	}
	return b
}

func (sr *sessionRegistry) remove(sessionID string) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.removeLocked(sessionID)
}

func (sr *sessionRegistry) removeLocked(sessionID string) {
	b := sr.byID[sessionID]
	if b == nil {
		return
	}
	delete(sr.byID, sessionID)
	if b.subject != "" {
		if m := sr.bySubject[b.subject]; m != nil {
			delete(m, sessionID)
			if len(m) == 0 {
				delete(sr.bySubject, b.subject)
			}
		}
	}
	if b.sid != "" {
		if m := sr.bySID[b.sid]; m != nil {
			delete(m, sessionID)
			if len(m) == 0 {
				delete(sr.bySID, b.sid)
			}
		}
	}
}

// match returns session IDs matching a back-channel logout event (sub and/or sid).
func (sr *sessionRegistry) match(subject, sid string) []string {
	now := time.Now()
	sr.mu.Lock()
	defer sr.mu.Unlock()
	var out []string
	if sid != "" {
		for id := range sr.bySID[sid] {
			b := sr.byID[id]
			if b == nil {
				continue
			}
			if !now.Before(b.expiresAt) {
				sr.removeLocked(id)
				continue
			}
			if subject == "" || b.subject == subject {
				out = append(out, id)
			}
		}
		return out
	}
	if subject != "" {
		for id := range sr.bySubject[subject] {
			b := sr.byID[id]
			if b == nil {
				continue
			}
			if !now.Before(b.expiresAt) {
				sr.removeLocked(id)
				continue
			}
			out = append(out, id)
		}
	}
	return out
}

// effectivePort returns the explicit port or the default port for http/https.
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func checkOIDCRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxHops {
		return errors.New("stopped after too many redirects")
	}
	if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") || req.URL.Hostname() == "" {
		return errors.New("refusing redirect to non-https endpoint")
	}
	if req.URL.User != nil {
		return errors.New("refusing redirect containing credentials")
	}
	if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
		req.Header.Del("Authorization")
		return fmt.Errorf("refusing cross-origin redirect to %s", printable(req.URL.Host, 255))
	}
	return nil
}

func validateOIDCEndpoint(name, raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("provider metadata is missing %s", name)
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("provider %s must be an https URL without credentials or fragment", name)
	}
	return u, nil
}

func (w *Web) jwksOriginAllowed(jwksURL, issuerURL *url.URL) bool {
	if sameOrigin(jwksURL, issuerURL) {
		return true
	}
	for _, trusted := range w.trustedJWKS {
		if sameOrigin(jwksURL, trusted) {
			return true
		}
	}
	return false
}

func (w *Web) validateProvider(remote *oidc.Provider) error {
	issuerURL, err := url.Parse(w.Auth.OIDC.Issuer)
	if err != nil || issuerURL.Hostname() == "" || !strings.EqualFold(issuerURL.Scheme, "https") {
		return errors.New("auth.oidc.issuer must be an https URL")
	}
	var meta oidc.ProviderConfig
	if err := remote.Claims(&meta); err != nil {
		return fmt.Errorf("read provider metadata: %w", err)
	}
	if _, err := validateOIDCEndpoint("authorization_endpoint", meta.AuthURL); err != nil {
		return err
	}
	if _, err := validateOIDCEndpoint("token_endpoint", meta.TokenURL); err != nil {
		return err
	}
	jwksURL, err := validateOIDCEndpoint("jwks_uri", meta.JWKSURL)
	if err != nil {
		return err
	}
	if !w.jwksOriginAllowed(jwksURL, issuerURL) {
		return fmt.Errorf("provider jwks_uri origin %s does not match issuer or auth.oidc.trusted_jwks_origins", printable(jwksURL.Host, 255))
	}
	if meta.UserInfoURL != "" {
		if _, err := validateOIDCEndpoint("userinfo_endpoint", meta.UserInfoURL); err != nil {
			return err
		}
	}
	return nil
}

// client bounds what the provider can make us wait for and read, and rejects
// cross-origin or HTTPS-downgrade redirects.
func (w *Web) client() *http.Client {
	var tr http.RoundTripper
	if w.HTTP != nil {
		tr = w.HTTP.Transport
	}
	return &http.Client{
		Transport:     bounded{tr},
		Timeout:       callTimeout,
		CheckRedirect: checkOIDCRedirect,
	}
}

type bounded struct{ next http.RoundTripper }

func (b bounded) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL == nil || !strings.EqualFold(r.URL.Scheme, "https") {
		return nil, errors.New("refusing non-https OIDC request")
	}
	resp, err := cmp.Or(b.next, http.DefaultTransport).RoundTrip(r)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, maxAnswer), resp.Body}
	}
	return resp, err
}

// discover returns what the provider says about itself using singleflight so
// concurrent sign-ins never hold p.mu across network I/O.
func (w *Web) discover(ctx context.Context) (*oidc.Provider, error) {
	p := &w.idp
	p.mu.Lock()
	if p.remote != nil && time.Since(p.at) < providerFor {
		remote := p.remote
		p.mu.Unlock()
		return remote, nil
	}
	if p.failed != nil && time.Since(p.failedAt) < time.Second {
		if p.remote != nil {
			remote := p.remote
			p.mu.Unlock()
			return remote, nil
		}
		err := p.failed
		p.mu.Unlock()
		return nil, err
	}
	p.mu.Unlock()

	ch := p.flight.DoChan("discover", func() (any, error) {
		p.mu.Lock()
		if p.remote != nil && time.Since(p.at) < providerFor {
			remote := p.remote
			p.mu.Unlock()
			return remote, nil
		}
		if p.failed != nil && time.Since(p.failedAt) < time.Second {
			if p.remote != nil {
				remote := p.remote
				p.mu.Unlock()
				return remote, nil
			}
			err := p.failed
			p.mu.Unlock()
			return nil, err
		}
		p.mu.Unlock()

		// Use a detached context bounded by callTimeout so one caller canceling
		// does not abort discovery for other concurrent sign-ins.
		discoverCtx, cancel := context.WithTimeout(oidc.ClientContext(context.Background(), w.client()), callTimeout)
		defer cancel()
		remote, err := oidc.NewProvider(discoverCtx, w.Auth.OIDC.Issuer)
		if err == nil {
			err = w.validateProvider(remote)
		}

		now := time.Now()
		p.mu.Lock()
		p.failed = err
		if err == nil {
			p.at, p.failedAt, p.remote = now, time.Time{}, remote
		} else {
			p.failedAt = now
			if p.remote != nil {
				errMsg := err.Error()
				remote = p.remote
				p.mu.Unlock()
				w.warnThrottled("could not ask the identity provider about itself, going on with what it said before", "issuer", printable(w.Auth.OIDC.Issuer, 255), "error", printable(errMsg, 500))
				return remote, nil
			}
		}
		p.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return remote, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*oidc.Provider), nil
	}
}

// oauth says how to talk to the provider. It reads the secret each time, so that
// replacing it needs no restart.
func (w *Web) oauth(ctx context.Context) (*oidc.Provider, *oauth2.Config, error) {
	o := w.Auth.OIDC
	remote, err := w.discover(ctx)
	if err != nil {
		return nil, nil, err
	}
	c := &oauth2.Config{ClientID: o.ClientID, Endpoint: remote.Endpoint(), RedirectURL: w.URL + "/auth/callback", Scopes: o.Scopes}
	if o.ClientSecretFile != "" {
		b, err := os.ReadFile(o.ClientSecretFile)
		if err != nil {
			return nil, nil, err
		}
		c.ClientSecret = strings.TrimSpace(string(b))
	}
	// Left to itself, the library would try out how to send the secret, and some
	// providers do not accept a code a second time.
	var says struct {
		Methods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := remote.Claims(&says); err != nil {
		return nil, nil, err
	}
	c.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
	if c.ClientSecret == "" || len(says.Methods) > 0 && !slices.Contains(says.Methods, "client_secret_basic") {
		c.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	return remote, c, nil
}

// flow is what a browser keeps while its user is at the identity provider. It is
// sealed, and only this browser has it, so nobody can finish a sign-in that
// somebody else has started.
type flow struct {
	State    string    `json:"state"`
	Nonce    string    `json:"nonce"`
	Verifier string    `json:"verifier"`
	Until    time.Time `json:"until"`
}

const flowCookie = "runherd-signin"

func (w *Web) start(rw http.ResponseWriter, r *http.Request) {
	if !w.mayEnter(rw, r) {
		return
	}
	if w.Auth.OIDC == nil {
		w.show(rw, r, http.StatusNotFound, page{Text: text{"There is no identity provider. An administrator can set one as auth.oidc in the server's configuration.",
			"ID プロバイダーが設定されていません。管理者がサーバーの設定の auth.oidc で指定できます。"}})
		return
	}
	if r.Host != w.url.Host && !r.URL.Query().Has("here") {
		// The provider sends the browser back to ui.url, and the cookie has to be
		// there too.
		http.Redirect(rw, r, w.URL+"/auth/start?here", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), w.client()), callTimeout)
	defer cancel()
	_, oauth, err := w.oauth(ctx)
	if err != nil {
		w.errorThrottled("could not start a sign-in", "issuer", printable(w.Auth.OIDC.Issuer, 255), "error", printable(err.Error(), 500))
		w.show(rw, r, http.StatusBadGateway, page{Text: text{w.issuer() + " cannot be asked right now. The server's log says why.",
			w.issuer() + " に接続できません。理由はサーバーのログにあります。"}})
		return
	}
	f := flow{State: id.Secret(), Nonce: id.Secret(), Verifier: oauth2.GenerateVerifier(), Until: time.Now().Add(flowFor)}
	plain, err := json.Marshal(f)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	sealed, err := w.Box.Seal(flowCookie, plain)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	if !w.flows.add(f.State, f.Until) {
		rw.Header().Set("Retry-After", "60")
		w.show(rw, r, http.StatusServiceUnavailable, page{Text: text{"Too many sign-ins are in progress right now. Try again in a moment.",
			"現在サインインの試行が多すぎます。少し待ってからやり直してください。"}})
		return
	}
	// The way back is a link from another site, which "strict" cookies do not
	// survive.
	http.SetCookie(rw, w.cookie(flowCookie, base64.RawURLEncoding.EncodeToString(sealed), http.SameSiteLaxMode, flowFor))
	http.Redirect(rw, r, oauth.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), http.StatusSeeOther)
}

// flow reads the cookie that start has set.
func (w *Web) flow(r *http.Request) (f flow, ok bool) {
	c, err := r.Cookie(w.cookieName(flowCookie))
	if err != nil {
		return f, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return f, false
	}
	plain, err := w.Box.Open(flowCookie, sealed)
	if err != nil || json.Unmarshal(plain, &f) != nil {
		return f, false
	}
	return f, time.Now().Before(f.Until)
}

func (w *Web) callback(rw http.ResponseWriter, r *http.Request) {
	if !w.mayEnter(rw, r) {
		return
	}
	q := r.URL.Query()
	f, ok := w.flow(r)
	if !ok || w.Auth.OIDC == nil || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
		// Do not clear the flow cookie on mismatch so an unsolicited request
		// cannot abort a legitimate sign-in that is still in progress.
		w.show(rw, r, http.StatusBadRequest, page{Text: text{"This sign-in was started in another window or too long ago.",
			"このサインインは別のウィンドウで始まったか、時間がたちすぎています。"}})
		return
	}
	// Clear the cookie and atomically consume the server-side flow entry once
	// the state has matched.
	http.SetCookie(rw, w.cookie(flowCookie, "", http.SameSiteLaxMode, -time.Second))
	if !w.flows.consume(f.State) {
		w.show(rw, r, http.StatusBadRequest, page{Text: text{"This sign-in was started in another window or too long ago.",
			"このサインインは別のウィンドウで始まったか、時間がたちすぎています。"}})
		return
	}
	if !w.mayTry(rw, r) {
		return
	}
	if q.Has("error") {
		why := printable(strings.TrimSpace(q.Get("error")+" "+q.Get("error_description")), 300)
		w.refuse(rw, r, Identity{Name: "unknown"}, http.StatusForbidden, why, text{w.issuer() + " did not let you in: " + why, w.issuer() + " がサインインを許可しませんでした: " + why})
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), w.client()), callTimeout)
	defer cancel()
	who, tokens, err := w.exchange(ctx, f, q.Get("code"))
	if err != nil {
		w.errorThrottled("could not finish a sign-in", "issuer", printable(w.Auth.OIDC.Issuer, 255), "error", printable(err.Error(), 1000))
		w.refuse(rw, r, Identity{Name: "unknown"}, http.StatusForbidden, "not confirmed by "+w.issuer(), text{
			w.issuer() + " did not confirm who you are. The server's log says more.", w.issuer() + " で本人確認ができませんでした。詳細はサーバーのログにあります。"})
		return
	}
	providerKey := w.oidcProviderKey()
	s := store.Session{Name: who.name(), Email: who.email, Groups: who.groups}
	if who.subject != "" && providerKey != "" {
		s.OIDCProvider = providerKey
		s.OIDCSubject = oidcSubjectKey(providerKey, who.subject)
		if who.sid != "" {
			s.OIDCSID = oidcSIDKey(providerKey, who.sid)
		}
	}
	role, targets, ok := assign(w.Auth.Roles, s.Email, s.Groups)
	if !ok {
		say := text{"You are " + s.Name + " at " + w.issuer() + ", but nobody has given you a role here. Ask an administrator to add you to auth.roles.",
			w.issuer() + " では " + s.Name + " ですが、ここでのロールがありません。管理者に auth.roles への追加を依頼してください。"}
		if who.unverified {
			say.en += " Your e-mail address does not count, because " + w.issuer() + " does not say that it is verified. Your groups do."
			say.ja += w.issuer() + " がメールアドレスを確認済みとしていないため、アドレスではなくグループだけで判定します。"
		}
		w.refuse(rw, r, Identity{Name: s.Name}, http.StatusForbidden, "no role", say)
		return
	}
	detail := map[string]any{"with": printable(w.issuer(), 255), "subject": printable(who.subject, 255), "role": role}
	if len(targets) > 0 {
		detail["targets"] = targets
	}
	var binding *sessionBinding
	if who.subject != "" {
		binding = &sessionBinding{
			subject:      who.subject,
			sid:          who.sid,
			email:        who.email,
			groups:       slices.Clone(who.groups),
			hasGroups:    who.hasGroups,
			uiHasGroups:  who.uiHasGroups,
			uiHasEmail:   who.uiHasEmail,
			accessToken:  tokens.AccessToken,
			refreshToken: tokens.RefreshToken,
			tokenExpiry:  tokens.Expiry,
		}
	}
	w.signInWithBinding(rw, r, s, detail, binding)
}

// person is what the identity provider says about somebody.
type person struct {
	subject         string // the only thing that never changes
	sid             string // optional session ID from the provider
	email           string // empty unless verified
	unverified      bool   // there is an address, but nobody vouches for it
	unverifiedEmail string // unverified address used only to confirm a matching UserInfo claim
	nickname        string // chosen by the person
	groups          []string
	hasGroups       bool // whether the groups claim key was present
	hasEmail        bool // whether the email claim key was present
	uiHasGroups     bool // whether UserInfo emitted the groups claim key
	uiHasEmail      bool // whether UserInfo emitted the email claim key
}

// name is what the audit log calls a person. Something they chose themselves is
// not enough.
func (p person) name() string {
	if p.email != "" {
		return p.email
	}
	return printable(cmp.Or(p.nickname, "somebody"), 100) + " (" + printable(p.subject, 255) + ")"
}

// verifyAZP enforces OIDC Core 1.0 Section 3.1.3.7 rules for azp on ID tokens
// (and logout tokens): when multiple audiences are present, azp MUST exist and
// match clientID; when azp is present for a single audience, it MUST match.
func verifyAZP(t *oidc.IDToken, clientID string) error {
	var raw map[string]json.RawMessage
	if err := t.Claims(&raw); err != nil {
		return err
	}
	rawAZP, hasAZP := raw["azp"]
	if len(t.Audience) > 1 && !hasAZP {
		return errors.New("token with multiple audiences is missing azp")
	}
	if !hasAZP {
		return nil
	}
	var azp string
	if err := json.Unmarshal(rawAZP, &azp); err != nil || azp == "" {
		return errors.New("token has invalid azp claim")
	}
	if subtle.ConstantTimeCompare([]byte(azp), []byte(clientID)) != 1 {
		return errors.New("token azp does not match client_id")
	}
	return nil
}

// exchange turns the code of a finished sign-in into a person.
func (w *Web) exchange(ctx context.Context, f flow, code string) (p person, tokens *oauth2.Token, err error) {
	remote, oauth, err := w.oauth(ctx)
	if err != nil {
		return p, nil, err
	}
	tokens, err = oauth.Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return p, nil, fmt.Errorf("exchange the code: %w", err)
	}
	raw, ok := tokens.Extra("id_token").(string)
	if !ok {
		return p, nil, errors.New("the answer has no id_token; does the client have the scope openid?")
	}
	t, err := remote.Verifier(&oidc.Config{ClientID: oauth.ClientID}).Verify(ctx, raw)
	if err != nil {
		return p, nil, err
	}
	if err := verifyAZP(t, oauth.ClientID); err != nil {
		return p, nil, err
	}
	if subtle.ConstantTimeCompare([]byte(t.Nonce), []byte(f.Nonce)) != 1 {
		return p, nil, errors.New("the id_token belongs to another sign-in")
	}
	if t.Subject == "" {
		return p, nil, errors.New("the id_token does not say whom it is about")
	}
	if p, err = w.person(t.Subject, t.Claims); err != nil {
		return p, nil, err
	}
	if (p.groups == nil || p.email == "") && remote.UserInfoEndpoint() != "" {
		// Some providers only put the least into the token, or omit email_verified there.
		info, err := remote.UserInfo(ctx, oauth2.StaticTokenSource(tokens))
		if err != nil || info.Subject != t.Subject {
			w.Log.Info("the identity provider says nothing more about a person", "subject", printable(t.Subject, 255), "error", err)
			return p, tokens, nil
		}
		more, err := w.person(info.Subject, info.Claims)
		if err != nil {
			return p, nil, err
		}
		if more.hasGroups {
			p.uiHasGroups = true
		}
		if more.hasEmail {
			p.uiHasEmail = true
		}
		if p.email == "" {
			if more.email != "" && (!p.unverified || sameEmail(p.unverifiedEmail, more.email)) {
				p.email, p.unverified, p.unverifiedEmail, p.hasEmail = more.email, false, "", true
			} else if !p.unverified {
				p.unverified, p.unverifiedEmail, p.hasEmail = more.unverified, more.unverifiedEmail, more.hasEmail
			}
		}
		if p.groups == nil && more.hasGroups {
			p.groups, p.hasGroups = more.groups, true
		}
		p.nickname = cmp.Or(p.nickname, more.nickname)
	}
	return p, tokens, nil
}

// revalidateSession refreshes IdP claims via UserInfo when the configured
// interval elapses. Returns ok=false if the session has been revoked or the
// subject no longer matches; transient provider errors keep the session alive
// and retry shortly.
func (w *Web) revalidateSession(ctx context.Context, s *store.Session, b *sessionBinding) (email string, groups []string, ok bool, err error) {
	every := time.Duration(0)
	if w.Auth.OIDC != nil {
		every = w.Auth.OIDC.RevalidateEvery.D()
	}
	b.checkMu.Lock()
	defer b.checkMu.Unlock()
	if b.revoked.Load() {
		return "", nil, false, nil
	}
	email, groups = b.email, b.groups
	if every <= 0 || time.Now().Before(b.nextCheck) {
		if b.saveErr != nil {
			return "", nil, false, b.saveErr
		}
		return email, groups, true, nil
	}
	if b.accessToken == "" {
		return "", nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", nil, false, err
	}
	retryLater := func() (string, []string, bool, error) {
		b.nextCheck = time.Now().Add(min(every, time.Minute))
		if b.saveErr != nil {
			return "", nil, false, b.saveErr
		}
		return email, groups, true, nil
	}
	// Detach from caller cancellation so a disconnecting client cannot abort
	// revalidation or push nextCheck forward to evade revocation.
	bgCtx := context.WithoutCancel(ctx)
	reqCtx, cancel := context.WithTimeout(oidc.ClientContext(bgCtx, w.client()), callTimeout)
	defer cancel()
	remote, oauth, err := w.oauth(reqCtx)
	if err != nil {
		w.warnThrottled("could not revalidate session with identity provider", "subject", printable(b.subject, 255), "error", printable(err.Error(), 300))
		return retryLater()
	}
	// The next leader can use these claims until the next check, even though
	// only this process has the provider tokens. Never recreate a signed-out
	// session or advance the persisted deadline before the database update.
	save := func(email string, groups []string, hasGroups, uiHasGroups, uiHasEmail bool) (string, []string, bool, error) {
		next := time.Now().UTC().Add(every)
		if w.DB != nil {
			dbCtx, dbCancel := context.WithTimeout(bgCtx, callTimeout)
			defer dbCancel()
			err := w.DB.UpdateSession(dbCtx, s.ID, func(v *store.Session) error {
				v.Email, v.Groups, v.RevalidateAt = email, slices.Clone(groups), next
				return nil
			})
			if errors.Is(err, store.ErrNotFound) {
				return "", nil, false, nil
			}
			if err != nil {
				// Back off in memory so a DB outage does not amplify UserInfo/refresh
				// requests, while staying fail-closed until persistence succeeds.
				b.saveErr = err
				b.nextCheck = time.Now().Add(min(every, time.Minute))
				return "", nil, false, err
			}
		}
		b.saveErr = nil
		b.email, b.groups, b.hasGroups, b.nextCheck = email, groups, hasGroups, next
		b.uiHasGroups, b.uiHasEmail = uiHasGroups, uiHasEmail
		if b.revoked.Load() {
			return "", nil, false, nil
		}
		return email, groups, true, nil
	}
	if remote.UserInfoEndpoint() == "" {
		// Provider does not advertise UserInfo. Back-channel logout still applies.
		return save(b.email, b.groups, b.hasGroups, b.uiHasGroups, b.uiHasEmail)
	}
	tok := &oauth2.Token{
		AccessToken:  b.accessToken,
		RefreshToken: b.refreshToken,
		Expiry:       b.tokenExpiry,
		TokenType:    "Bearer",
	}
	// Try refreshing an expired access token if a refresh token is available.
	if tok.RefreshToken != "" && !tok.Expiry.IsZero() && time.Now().After(tok.Expiry) {
		fresh, rerr := oauth.TokenSource(reqCtx, tok).Token()
		if rerr != nil {
			if isAuthRejected(rerr) {
				return "", nil, false, nil
			}
			w.warnThrottled("could not refresh token to revalidate session", "subject", printable(b.subject, 255), "error", printable(rerr.Error(), 300))
			return retryLater()
		}
		tok = fresh
		b.accessToken, b.tokenExpiry = fresh.AccessToken, fresh.Expiry
		if fresh.RefreshToken != "" {
			b.refreshToken = fresh.RefreshToken
		}
	}
	info, err := remote.UserInfo(reqCtx, oauth2.StaticTokenSource(tok))
	if err != nil && tok.RefreshToken != "" && isAuthRejected(err) {
		// The provider has rejected the access token. TokenSource would
		// otherwise reuse it until its locally recorded expiry.
		fresh, rerr := oauth.TokenSource(reqCtx, &oauth2.Token{RefreshToken: tok.RefreshToken}).Token()
		if rerr != nil {
			if isAuthRejected(rerr) {
				return "", nil, false, nil
			}
			return retryLater()
		}
		tok = fresh
		b.accessToken, b.tokenExpiry = fresh.AccessToken, fresh.Expiry
		if fresh.RefreshToken != "" {
			b.refreshToken = fresh.RefreshToken
		}
		info, err = remote.UserInfo(reqCtx, oauth2.StaticTokenSource(tok))
	}
	if err != nil {
		if isAuthRejected(err) {
			return "", nil, false, nil
		}
		w.warnThrottled("could not revalidate session with identity provider", "subject", printable(b.subject, 255), "error", printable(err.Error(), 300))
		return retryLater()
	}
	if info.Subject != b.subject {
		return "", nil, false, nil
	}
	more, err := w.person(info.Subject, info.Claims)
	if err != nil {
		return retryLater()
	}
	uiHasGroups, uiHasEmail := b.uiHasGroups, b.uiHasEmail
	if more.hasGroups {
		groups = slices.Clone(more.groups)
		uiHasGroups = true
	} else if b.uiHasGroups {
		// This session's UserInfo previously emitted groups; omission now means none.
		groups = nil
	}
	if more.hasEmail {
		email = more.email
		uiHasEmail = true
	} else if b.uiHasEmail {
		// This session's UserInfo previously emitted email; omission now clears it.
		email = ""
	}
	return save(email, groups, b.hasGroups || more.hasGroups, uiHasGroups, uiHasEmail)
}

func isAuthRejected(err error) bool {
	if err == nil {
		return false
	}
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) && retrieveErr.Response != nil {
		switch retrieveErr.Response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest:
			return true
		}
		return false
	}
	msg := err.Error()
	// go-oidc formats non-200 UserInfo errors as "<resp.Status>: <body>"
	// (e.g. "400 Bad Request: ...", or "400: ..." on HTTP/2 without reason phrase).
	for _, prefix := range []string{"400 ", "400:", "401 ", "401:", "403 ", "403:"} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}

// backchannelLogout implements OpenID Connect Back-Channel Logout 1.0.
// It is a server-to-server POST from the IdP authenticated by a signed logout_token.
func (w *Web) backchannelLogout(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Cache-Control", "no-store")
	if !w.mayLogout(rw, r) {
		return
	}
	if w.Auth.OIDC == nil {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeNotFound, "OIDC is not configured"))
		return
	}
	r.Body = http.MaxBytesReader(rw, r.Body, maxLogoutTokenBody)
	rawToken := r.PostFormValue("logout_token")
	if rawToken == "" {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "missing logout_token"))
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), w.client()), callTimeout)
	defer cancel()
	remote, err := w.discover(ctx)
	if err != nil {
		w.errorThrottled("could not discover provider for back-channel logout", "issuer", printable(w.Auth.OIDC.Issuer, 255), "error", printable(err.Error(), 300))
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeUnavailable, "identity provider metadata unavailable"))
		return
	}
	t, err := remote.Verifier(&oidc.Config{ClientID: w.Auth.OIDC.ClientID}).Verify(ctx, rawToken)
	if err != nil {
		w.errorThrottled("rejected back-channel logout token", "error", printable(err.Error(), 300))
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "invalid logout_token"))
		return
	}
	if err := verifyAZP(t, w.Auth.OIDC.ClientID); err != nil {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "invalid logout_token"))
		return
	}
	if t.Expiry.IsZero() || t.IssuedAt.IsZero() {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "logout_token must contain iat and exp"))
		return
	}
	var claims map[string]json.RawMessage
	if err := t.Claims(&claims); err != nil {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "invalid logout_token claims"))
		return
	}
	if _, hasNonce := claims["nonce"]; hasNonce {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "logout_token must not contain nonce"))
		return
	}
	var events map[string]json.RawMessage
	if rawEvents, ok := claims["events"]; !ok || json.Unmarshal(rawEvents, &events) != nil {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "logout_token is missing events claim"))
		return
	}
	if _, ok := events[backchannelLogoutEvent]; !ok {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "logout_token is missing backchannel-logout event"))
		return
	}
	sid := first(claimed(claims["sid"]))
	if t.Subject == "" && sid == "" {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "logout_token must contain sub or sid"))
		return
	}
	jti := first(claimed(claims["jti"]))
	keepUntil := t.Expiry
	if minKeep := time.Now().Add(5 * time.Minute); keepUntil.Before(minKeep) {
		keepUntil = minKeep
	}
	if !w.logoutJTIs.mark(jti, keepUntil) {
		httpjson.WriteError(w.Log, rw, r, httpjson.Errorf(api.CodeBadRequest, "logout_token has an invalid or replayed jti"))
		return
	}
	providerKey := w.oidcProviderKey()
	idExpiries := map[string]time.Time{}
	for _, sessionID := range w.sessions.match(t.Subject, sid) {
		idExpiries[sessionID] = time.Time{}
	}
	if w.DB != nil {
		var subKey, sidKey string
		if t.Subject != "" {
			subKey = oidcSubjectKey(providerKey, t.Subject)
		}
		if sid != "" {
			sidKey = oidcSIDKey(providerKey, sid)
		}
		persisted, err := w.DB.SessionsByOIDC(r.Context(), providerKey, subKey, sidKey)
		if err != nil {
			w.logoutJTIs.unmark(jti)
			httpjson.WriteError(w.Log, rw, r, err)
			return
		}
		for _, s := range persisted {
			if matchPersistedSession(s, providerKey, subKey, sidKey) {
				idExpiries[s.ID] = s.ExpiresAt
			}
		}
	}
	ids := make([]string, 0, len(idExpiries))
	for sessionID := range idExpiries {
		ids = append(ids, sessionID)
	}
	slices.Sort(ids)
	// Mark all matched sessions revoked before deleting so partial backend
	// failures cannot leave untouched or persisted-only sessions usable.
	for _, sessionID := range ids {
		w.sessions.markRevoked(sessionID, idExpiries[sessionID])
	}
	for _, sessionID := range ids {
		if err := w.revokeSession(r.Context(), sessionID, idExpiries[sessionID]); err != nil {
			w.logoutJTIs.unmark(jti)
			httpjson.WriteError(w.Log, rw, r, err)
			return
		}
	}
	detail := map[string]any{"with": printable(w.issuer(), 255), "subject": printable(t.Subject, 255), "revoked": len(ids)}
	if sid != "" {
		detail["sid"] = printable(sid, 255)
	}
	if err := w.Audit(r.Context(), Identity{Name: "oidc:backchannel-logout"}, "signout.backchannel", "", detail); err != nil {
		w.logoutJTIs.unmark(jti)
		httpjson.WriteError(w.Log, rw, r, err)
		return
	}
	rw.WriteHeader(http.StatusOK)
}

// person reads one set of claims.
func (w *Web) person(subject string, claims func(any) error) (p person, err error) {
	var all map[string]json.RawMessage
	if err := claims(&all); err != nil {
		return p, err
	}
	rawGroups, hasGroups := all[w.Auth.OIDC.GroupsClaim]
	p = person{subject: subject, sid: first(claimed(all["sid"])), groups: claimed(rawGroups), hasGroups: hasGroups}
	if len(p.groups) > maxGroups {
		w.Log.Warn("a person is in too many groups, only the first ones count", "subject", printable(subject, 255), "groups", len(p.groups))
		p.groups = p.groups[:maxGroups]
	}
	if rawEmail, ok := all["email"]; ok {
		p.hasEmail = true
		if email := first(claimed(rawEmail)); email != "" {
			// Without this, somebody could just call themselves boss@example.com.
			if v := string(all["email_verified"]); v == "true" || v == `"true"` {
				p.email = printable(email, 254)
			} else {
				p.unverified = true
				p.unverifiedEmail = printable(email, 254)
			}
		}
	}
	p.nickname = cmp.Or(first(claimed(all["preferred_username"])), first(claimed(all["name"])))
	return p, nil
}

// claimed reads a claim with one text or a list of them.
func claimed(raw json.RawMessage) []string {
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		return many
	}
	var one string
	if json.Unmarshal(raw, &one) == nil && one != "" {
		return []string{one}
	}
	return nil
}

func first(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// printable cuts text from elsewhere down to something that a log can hold, and
// that reads the way it is written.
func printable(s string, most int) string {
	r := []rune(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?")))
	return string(r[:min(len(r), most)])
}

// issuer names the provider for people.
func (w *Web) issuer() string {
	if w.Auth.OIDC == nil {
		return ""
	}
	if u, err := url.Parse(w.Auth.OIDC.Issuer); err == nil && u.Host != "" {
		return u.Host
	}
	return w.Auth.OIDC.Issuer
}
