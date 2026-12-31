package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

func TestLimiterLRUDoesNotResetActiveBuckets(t *testing.T) {
	now := time.Now()
	l := limiter{
		burst: 2,
		every: time.Minute,
		ttl:   2 * time.Minute,
		max:   3,
		now:   func() time.Time { return now },
	}
	a := netip.MustParseAddr("198.51.100.1")
	b := netip.MustParseAddr("198.51.100.2")
	c := netip.MustParseAddr("198.51.100.3")
	d := netip.MustParseAddr("198.51.100.4")

	// Exhaust address a.
	for i := range 3 {
		if got, want := l.allow(a), i < 2; got != want {
			t.Fatalf("allow(a) on call %d = %v, want %v", i+1, got, want)
		}
	}
	// Fill remaining active slots.
	l.allow(b)
	l.allow(c)
	// Flooding d while all 3 slots are active must not evict or reset a.
	l.allow(d)
	if len(l.addresses) != 3 {
		t.Fatalf("len=%d, want 3", len(l.addresses))
	}
	if l.allow(a) {
		t.Fatal("flooding new addresses reset active bucket a")
	}
	// After TTL expires, only the single stale LRU entry is evicted.
	now = now.Add(3 * time.Minute)
	if !l.allow(d) {
		t.Fatal("expected expired LRU entry to be evicted for d")
	}
	if len(l.addresses) != 3 {
		t.Fatalf("len=%d after TTL eviction, want 3", len(l.addresses))
	}
}

func TestDiscoverSingleflightNoLockHold(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	p := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"https://%s/a","token_endpoint":"https://%s/t","jwks_uri":"https://%s/k"}`, r.Host, r.Host, r.Host, r.Host)
	}))
	defer p.Close()

	w, _ := testWeb(t)
	w.HTTP = p.Client()
	w.Auth.OIDC = &config.OIDC{Issuer: p.URL}

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.discover(t.Context())
			errs <- err
		}()
	}
	<-entered
	// Mutex must not be held during network I/O.
	if !w.idp.mu.TryLock() {
		t.Fatal("w.idp.mu is held during discovery network I/O")
	}
	w.idp.mu.Unlock()

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("discover error: %v", err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 discovery fetch via singleflight, got %d", got)
	}
}

func TestOIDCEndpointAndJWKSOriginValidation(t *testing.T) {
	var jwksURL string
	var authURL string
	p := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"%s","token_endpoint":"https://%s/t","jwks_uri":"%s"}`, r.Host, authURL, r.Host, jwksURL)
	}))
	defer p.Close()

	externalJWKS := "https://cdn.example.com/keys"

	for _, tt := range []struct {
		name        string
		authURL     string
		jwksURL     string
		trustedJWKS []string
		wantOK      bool
	}{
		{"same origin https", p.URL + "/a", p.URL + "/k", nil, true},
		{"http auth endpoint rejected", "http://example.com/a", p.URL + "/k", nil, false},
		{"http jwks rejected", p.URL + "/a", "http://example.com/k", nil, false},
		{"untrusted external jwks rejected", p.URL + "/a", externalJWKS, nil, false},
		{"trusted external jwks allowed", p.URL + "/a", externalJWKS, []string{"https://cdn.example.com"}, true},
		{"userinfo in endpoint rejected", "https://user:pass@example.com/a", p.URL + "/k", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			authURL, jwksURL = tt.authURL, tt.jwksURL
			w, err := NewWeb(Config{
				URL:  "http://localhost",
				HTTP: p.Client(),
				Auth: config.Auth{OIDC: &config.OIDC{Issuer: p.URL, TrustedJWKSOrigins: tt.trustedJWKS}},
				Log:  slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = w.discover(t.Context())
			if (err == nil) != tt.wantOK {
				t.Errorf("got err=%v, wantOK=%v", err, tt.wantOK)
			}
		})
	}
}

func TestOIDCCheckRedirect(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(rw, r, "/ok", http.StatusFound)
		case "/ok":
			rw.WriteHeader(http.StatusOK)
		case "/cross":
			http.Redirect(rw, r, "https://other.example.com/steal", http.StatusFound)
		case "/downgrade":
			http.Redirect(rw, r, "http://127.0.0.1/plain", http.StatusFound)
		}
	}))
	defer origin.Close()

	w, _ := testWeb(t)
	w.HTTP = origin.Client()
	c := w.client()

	resp, err := c.Get(origin.URL + "/same")
	if err != nil {
		t.Fatalf("same-origin HTTPS redirect failed: %v", err)
	}
	resp.Body.Close()

	for _, path := range []string{"/cross", "/downgrade"} {
		req, _ := http.NewRequest("GET", origin.URL+path, nil)
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := c.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil {
			t.Errorf("%s: expected redirect to be rejected", path)
		}
	}
}

func TestCrossOriginMissingMetadataAndHeaders(t *testing.T) {
	w, _ := testWeb(t)
	h := w.Handler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusNoContent)
	}), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))

	// POST missing both Sec-Fetch-Site and Origin must be rejected.
	r := httptest.NewRequest("POST", "http://localhost/auth/logout", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST without Origin/Sec-Fetch-Site = %d, want 403", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Permissions-Policy") == "" {
		t.Fatalf("missing hardening headers: %v", rec.Header())
	}

	// GET without headers remains allowed.
	rg := httptest.NewRequest("GET", "http://localhost/auth/login", nil)
	recg := httptest.NewRecorder()
	h.ServeHTTP(recg, rg)
	if recg.Code != http.StatusOK {
		t.Fatalf("GET without Origin/Sec-Fetch-Site = %d, want 200", recg.Code)
	}
}

func TestFlowReplayAndNoDeleteOnMismatch(t *testing.T) {
	w, _ := testWeb(t)
	var err error
	if w.Box, err = secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true); err != nil {
		t.Fatal(err)
	}
	w.Auth.OIDC = &config.OIDC{Issuer: "https://idp.example.com", ClientID: "runherd"}
	f := flow{State: "state-123", Nonce: "n", Verifier: "v", Until: time.Now().Add(time.Minute)}
	plain, _ := json.Marshal(f)
	sealed, _ := w.Box.Seal(flowCookie, plain)
	ck := w.cookie(flowCookie, base64.RawURLEncoding.EncodeToString(sealed), http.SameSiteLaxMode, flowFor)
	w.flows.add(f.State, f.Until)

	// Mismatched state must NOT clear the flow cookie or consume the flow.
	rBad := httptest.NewRequest("GET", "/auth/callback?state=wrong&code=abc", nil)
	rBad.AddCookie(ck)
	recBad := httptest.NewRecorder()
	w.callback(recBad, rBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("mismatch status = %d, want 400", recBad.Code)
	}
	if len(recBad.Result().Cookies()) != 0 {
		t.Fatalf("mismatch cleared flow cookie: %v", recBad.Result().Cookies())
	}

	// Valid state consumes the flow once (even if error= is returned).
	rGood := httptest.NewRequest("GET", "/auth/callback?state=state-123&error=access_denied", nil)
	rGood.AddCookie(ck)
	recGood := httptest.NewRecorder()
	w.callback(recGood, rGood)
	if recGood.Code != http.StatusForbidden {
		t.Fatalf("valid state with error= status = %d, want 403", recGood.Code)
	}

	// Replaying the same cookie + state must fail with 400.
	rReplay := httptest.NewRequest("GET", "/auth/callback?state=state-123&error=access_denied", nil)
	rReplay.AddCookie(ck)
	recReplay := httptest.NewRecorder()
	w.callback(recReplay, rReplay)
	if recReplay.Code != http.StatusBadRequest {
		t.Fatalf("replayed flow status = %d, want 400", recReplay.Code)
	}
}

func TestEntryRateLimit(t *testing.T) {
	w, _ := testWeb(t)
	w.entries = limiter{burst: 2, every: time.Minute}
	for range 2 {
		r := httptest.NewRequest("GET", "/auth/start", nil)
		r.RemoteAddr = "198.51.100.5:1234"
		rec := httptest.NewRecorder()
		w.start(rec, r)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 before limit, got %d", rec.Code)
		}
	}
	r := httptest.NewRequest("GET", "/auth/start", nil)
	r.RemoteAddr = "198.51.100.5:1234"
	rec := httptest.NewRecorder()
	w.start(rec, r)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on flood, got %d", rec.Code)
	}
}

func TestVerifyAZP(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(claims map[string]any) string {
		b, _ := json.Marshal(claims)
		text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + base64.RawURLEncoding.EncodeToString(b)
		sum := sha256.Sum256([]byte(text))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		return text + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	p := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "keys") {
			enc := base64.RawURLEncoding.EncodeToString
			_ = json.NewEncoder(rw).Encode(map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig", "n": enc(key.N.Bytes()), "e": enc(big.NewInt(int64(key.E)).Bytes()),
			}}})
			return
		}
		fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"https://%s/a","token_endpoint":"https://%s/t","jwks_uri":"https://%s/keys"}`, r.Host, r.Host, r.Host, r.Host)
	}))
	defer p.Close()
	ctx := oidc.ClientContext(t.Context(), p.Client())
	prov, err := oidc.NewProvider(ctx, p.URL)
	if err != nil {
		t.Fatal(err)
	}
	v := prov.VerifierContext(ctx, &oidc.Config{ClientID: "runherd"})
	now := time.Now()
	for _, tt := range []struct {
		name   string
		claims map[string]any
		wantOK bool
	}{
		{"single aud no azp", map[string]any{"iss": p.URL, "aud": "runherd", "sub": "u", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}, true},
		{"multi aud matching azp", map[string]any{"iss": p.URL, "aud": []string{"runherd", "other"}, "azp": "runherd", "sub": "u", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}, true},
		{"multi aud missing azp", map[string]any{"iss": p.URL, "aud": []string{"runherd", "other"}, "sub": "u", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}, false},
		{"multi aud wrong azp", map[string]any{"iss": p.URL, "aud": []string{"runherd", "other"}, "azp": "other", "sub": "u", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}, false},
		{"single aud wrong azp", map[string]any{"iss": p.URL, "aud": "runherd", "azp": "other", "sub": "u", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tok, err := v.Verify(ctx, sign(tt.claims))
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if err := verifyAZP(tok, "runherd"); (err == nil) != tt.wantOK {
				t.Errorf("verifyAZP err=%v, wantOK=%v", err, tt.wantOK)
			}
		})
	}
}

func TestSameEmailASCIIOnly(t *testing.T) {
	if !sameEmail("Jane@Example.COM", "jane@example.com") {
		t.Error("ASCII case folding failed")
	}
	// Non-ASCII same-byte-length characters (e.g. accented uppercase/lowercase) must not fold.
	if sameEmail("\u00c9@example.com", "\u00e9@example.com") {
		t.Error("non-ASCII case folding matched")
	}
	if sameEmail("boss@example.com", "bo\u017fs@example.com") {
		t.Error("long s matched s")
	}
}

func TestSessionRevalidationAndBackchannelLogout(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(claims map[string]any) string {
		b, _ := json.Marshal(claims)
		text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + base64.RawURLEncoding.EncodeToString(b)
		sum := sha256.Sum256([]byte(text))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		return text + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	var mu sync.Mutex
	userInfoStatus := http.StatusOK
	userInfoGroups := []string{"ci"}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"https://%s/a","token_endpoint":"https://%s/t","jwks_uri":"https://%s/keys","userinfo_endpoint":"https://%s/userinfo"}`, r.Host, r.Host, r.Host, r.Host, r.Host)
		case "/keys":
			enc := base64.RawURLEncoding.EncodeToString
			_ = json.NewEncoder(rw).Encode(map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig", "n": enc(key.N.Bytes()), "e": enc(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/userinfo":
			mu.Lock()
			st, gs := userInfoStatus, userInfoGroups
			mu.Unlock()
			if st != http.StatusOK {
				http.Error(rw, "revoked", st)
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"sub": "u-1", "email": "jane@example.com", "email_verified": true, "groups": gs})
		}
	}))
	defer idp.Close()

	db, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	w, err := NewWeb(Config{
		URL:  "http://localhost",
		DB:   db,
		HTTP: idp.Client(),
		Auth: config.Auth{
			OIDC:    &config.OIDC{Issuer: idp.URL, ClientID: "runherd", GroupsClaim: "groups", RevalidateEvery: config.Duration(time.Second)},
			Roles:   []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}},
			Session: config.Duration(time.Hour),
		},
		Audit: func(context.Context, Identity, string, string, map[string]any) error { return nil },
		Log:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	put := func(id, sid, token string) {
		s := &store.Session{ID: secrets.Hash(token), Name: "jane@example.com", Email: "jane@example.com", Groups: []string{"ci"}, CreatedAt: now, SeenAt: now, ExpiresAt: now.Add(time.Hour)}
		if err := db.PutSession(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		w.sessions.put(&sessionBinding{
			sessionID:   s.ID,
			subject:     "u-1",
			sid:         sid,
			email:       s.Email,
			groups:      []string{"ci"},
			hasGroups:   true,
			accessToken: "at",
			nextCheck:   now.Add(-time.Second),
			expiresAt:   s.ExpiresAt,
		})
	}
	h := w.Handler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}), http.NotFoundHandler())

	callAPI := func(token string) int {
		r := httptest.NewRequest("GET", "http://localhost/api/v1/whoami", nil)
		r.AddCookie(w.cookie(sessionCookie, token, http.SameSiteStrictMode, 0))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	// 1. Group revoked via UserInfo -> session immediately terminated.
	put("s1", "sid-1", "tok-1")
	if code := callAPI("tok-1"); code != http.StatusOK {
		t.Fatalf("expected 200 before group revocation, got %d", code)
	}
	mu.Lock()
	userInfoGroups = []string{}
	mu.Unlock()
	b := w.sessions.get(secrets.Hash("tok-1"))
	b.nextCheck = time.Now().Add(-time.Second)
	if code := callAPI("tok-1"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after group revocation, got %d", code)
	}

	// 2. Account revoked (UserInfo 401) -> session immediately terminated.
	mu.Lock()
	userInfoGroups = []string{"ci"}
	userInfoStatus = http.StatusUnauthorized
	mu.Unlock()
	put("s2", "sid-2", "tok-2")
	if code := callAPI("tok-2"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after UserInfo 401, got %d", code)
	}

	// 3. Back-channel logout revokes matching session without browser Origin headers.
	mu.Lock()
	userInfoStatus = http.StatusOK
	mu.Unlock()
	put("s3", "sid-3", "tok-3")
	put("s4", "sid-4", "tok-4")
	logout := func(claims map[string]any) int {
		form := url.Values{"logout_token": {sign(claims)}}.Encode()
		r := httptest.NewRequest("POST", "http://localhost/auth/backchannel-logout", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	base := func(jti string) map[string]any {
		return map[string]any{
			"iss":    idp.URL,
			"aud":    "runherd",
			"sub":    "u-1",
			"sid":    "sid-3",
			"jti":    jti,
			"iat":    time.Now().Unix(),
			"exp":    time.Now().Add(time.Minute).Unix(),
			"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
		}
	}
	// Reject token with nonce.
	withNonce := base("jti-nonce")
	withNonce["nonce"] = "nope"
	if code := logout(withNonce); code != http.StatusBadRequest {
		t.Fatalf("logout_token with nonce = %d, want 400", code)
	}
	// Valid logout_token revokes sid-3 only.
	valid := base("jti-ok")
	if code := logout(valid); code != http.StatusOK {
		t.Fatalf("valid backchannel logout = %d, want 200", code)
	}
	// Replay of same jti is rejected.
	if code := logout(valid); code != http.StatusBadRequest {
		t.Fatalf("replayed logout_token = %d, want 400", code)
	}
	// sid-3 is revoked, sid-4 stays active.
	if code := callAPI("tok-3"); code != http.StatusUnauthorized {
		t.Fatalf("revoked session tok-3 = %d, want 401", code)
	}
	if code := callAPI("tok-4"); code != http.StatusOK {
		t.Fatalf("unrelated session tok-4 = %d, want 200", code)
	}
}

func TestAcceptLanguageQValues(t *testing.T) {
	for _, tt := range []struct {
		headers []string
		want    bool
	}{
		{[]string{"ja;q=0, en;q=1"}, false},
		{[]string{"ja;q=0"}, false},
		{[]string{"ja;q=0.5, en;q=0.9"}, false},
		{[]string{"fr, ja;q=0.7, en;q=0.5"}, true},
		{[]string{"fr, ja;q=0.5, en;q=0.7"}, false},
		{[]string{"ja-JP;q=0.8, en-US;q=0.8"}, false},
		{[]string{"jarg"}, false},
		{[]string{"fr", "ja;q=0.6"}, true},
		{[]string{"en;q=0, ja;q=0.1"}, true},
		{[]string{"ja;q=2.0"}, false},
	} {
		r := httptest.NewRequest("GET", "/auth/login", nil)
		for _, v := range tt.headers {
			r.Header.Add("Accept-Language", v)
		}
		if got := japanese(r); got != tt.want {
			t.Errorf("Accept-Language %q = %v, want %v", tt.headers, got, tt.want)
		}
	}
}
