package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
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

// Client disconnect must not cancel OIDC revalidation or extend nextCheck.
func TestRevalidationSurvivesClientDisconnect(t *testing.T) {
	f := newLocalOIDCFixture(t)
	db, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
	w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	ck, sid := loginViaOIDC(t, f, h)

	// Revoke user's group and cancel the client request while UserInfo is in flight.
	entered := make(chan struct{})
	release := make(chan struct{})
	f.mu.Lock()
	f.groups = []string{}
	f.userInfoHook = func() {
		close(entered)
		<-release
	}
	f.mu.Unlock()

	b := w.sessions.get(sid)
	due := time.Now().Add(-time.Second)
	b.checkMu.Lock()
	b.nextCheck = due
	b.checkMu.Unlock()

	reqCtx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		r := httptest.NewRequest("GET", "http://localhost/api/v1/whoami", nil).WithContext(reqCtx)
		r.AddCookie(ck)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		done <- rec.Code
	}()

	<-entered
	cancel()
	close(release)
	<-done

	// Revalidation must have completed and revoked the session rather than extending nextCheck.
	if code, _ := callWhoami(t, h, ck); code != http.StatusUnauthorized {
		t.Fatalf("after canceled revalidation of revoked user, next call = %d, want 401", code)
	}
	if _, err := db.Session(t.Context(), sid); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked session remained in DB: %v", err)
	}
}

func TestRevalidationAlreadyCanceledDoesNotExtendDeadline(t *testing.T) {
	f := newLocalOIDCFixture(t)
	db, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
	w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	_, sid := loginViaOIDC(t, f, h)

	row, err := db.Session(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}
	b := w.sessions.get(sid)
	due := time.Now().Add(-time.Second)
	b.checkMu.Lock()
	b.nextCheck = due
	b.checkMu.Unlock()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, ok, err := w.revalidateSession(canceledCtx, row, b)
	if err == nil || ok {
		t.Fatalf("expected error/false on already-canceled ctx, got ok=%v err=%v", ok, err)
	}
	b.checkMu.Lock()
	gotNext := b.nextCheck
	b.checkMu.Unlock()
	if !gotNext.Equal(due) {
		t.Fatalf("nextCheck advanced on canceled ctx: got %v, want %v", gotNext, due)
	}
}

// flowStore.consume must remove order elements and add must sweep expired entries below maxFlows.
func TestFlowStoreOrderNoLeak(t *testing.T) {
	var fs flowStore
	until := time.Now().Add(time.Minute)
	for i := range 200 {
		state := fmt.Sprintf("state-%d", i)
		if !fs.add(state, until) {
			t.Fatalf("add(%d) failed", i)
		}
		if !fs.consume(state) {
			t.Fatalf("consume(%d) failed", i)
		}
	}
	if len(fs.open) != 0 || fs.order.Len() != 0 {
		t.Fatalf("after consume cycles: open=%d order=%d, want 0/0", len(fs.open), fs.order.Len())
	}

	// Expired entries are swept on add even when len(open) < maxFlows.
	past := time.Now().Add(-time.Second)
	for i := range 50 {
		fs.add(fmt.Sprintf("expired-%d", i), past)
	}
	fs.add("fresh", until)
	if len(fs.open) != 1 || fs.order.Len() != 1 {
		t.Fatalf("after expired sweep on add: open=%d order=%d, want 1/1", len(fs.open), fs.order.Len())
	}
}

// Expired session bindings must not linger in memory across get, match, or signInWithBinding.
func TestSessionRegistryExpiresBindings(t *testing.T) {
	now := time.Now().UTC()
	var sr sessionRegistry
	sr.put(&sessionBinding{sessionID: "exp-1", subject: "u-1", sid: "sid-1", accessToken: "tok-old", expiresAt: now.Add(-time.Second)})
	sr.put(&sessionBinding{sessionID: "live-1", subject: "u-1", sid: "sid-2", accessToken: "tok-live", expiresAt: now.Add(time.Hour)})

	if got := sr.get("exp-1"); got != nil {
		t.Fatalf("get returned expired binding: %+v", got)
	}
	if sr.get("live-1") == nil {
		t.Fatal("get dropped live binding")
	}

	sr.put(&sessionBinding{sessionID: "exp-2", subject: "u-1", sid: "sid-3", accessToken: "tok-old-2", expiresAt: now.Add(-time.Second)})
	if ids := sr.match("u-1", ""); !slices.Equal(ids, []string{"live-1"}) {
		t.Fatalf("match returned %v, want [live-1]", ids)
	}
	sr.mu.Lock()
	_, exists := sr.byID["exp-2"]
	sr.mu.Unlock()
	if exists {
		t.Fatal("match did not drop expired binding exp-2")
	}

	// signInWithBinding sweeps expired in-memory bindings alongside DB ExpireSessions.
	f := newLocalOIDCFixture(t)
	db, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}})
	w.sessions.put(&sessionBinding{sessionID: "abandoned-expired", subject: "u-old", sid: "sid-old", accessToken: "secret-old", expiresAt: now.Add(-time.Second)})
	_, _ = loginViaOIDC(t, f, h)
	w.sessions.mu.Lock()
	_, stillThere := w.sessions.byID["abandoned-expired"]
	w.sessions.mu.Unlock()
	if stillThere {
		t.Fatal("signInWithBinding did not sweep expired in-memory binding")
	}
}

// ID token and logout token verification share cached JWKS and still handle key rotation.
func TestJWKSCachingAndRotation(t *testing.T) {
	key1, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key2, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := newLocalOIDCFixture(t)

	var activeKeyMu sync.Mutex
	activeKID := "1"
	activeKey := key1
	signWithActive := func(claims map[string]any) string {
		activeKeyMu.Lock()
		kid, k := activeKID, activeKey
		activeKeyMu.Unlock()
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": kid})
		b, _ := json.Marshal(claims)
		text := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(b)
		sum := sha256.Sum256([]byte(text))
		sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return text + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	enc := base64.RawURLEncoding.EncodeToString
	var jwksHits atomic.Int32
	var mu sync.Mutex
	keys := []map[string]any{{
		"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig",
		"n": enc(key1.N.Bytes()), "e": enc(big.NewInt(int64(key1.E)).Bytes()),
	}}
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	f2 := &localOIDCFixture{Server: srv, key: key1, secretFile: f.secretFile, codes: map[string]url.Values{}}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/keys",
			"userinfo_endpoint":      srv.URL + "/userinfo",
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		jwksHits.Add(1)
		mu.Lock()
		cp := slices.Clone(keys)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": cp})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := fmt.Sprintf("code-%d", time.Now().UnixNano())
		f2.mu.Lock()
		f2.codes[code] = q
		f2.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"state": {q.Get("state")}, "code": {code}}.Encode(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		code := r.PostFormValue("code")
		f2.mu.Lock()
		q := f2.codes[code]
		delete(f2.codes, code)
		f2.mu.Unlock()
		now := time.Now()
		idTok := signWithActive(map[string]any{
			"iss": srv.URL, "aud": q.Get("client_id"), "sub": "u-1", "nonce": q.Get("nonce"),
			"email": "jane@example.com", "email_verified": true, "groups": []string{"ci"},
			"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": idTok})
	})

	db, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	_, h := newTestWebWithDB(t, f2, db, box, "runherd", 15*time.Minute, []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}})

	// Two logins + one logout with kid=1 must fetch JWKS only once.
	loginViaOIDC(t, f2, h)
	loginViaOIDC(t, f2, h)
	now := time.Now()
	logoutTok := signWithActive(map[string]any{
		"iss": srv.URL, "aud": "runherd", "sub": "u-1", "jti": "jti-cache-1",
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
	})
	if code := postBackchannelLogout(h, logoutTok); code != http.StatusOK {
		t.Fatalf("backchannel logout = %d, want 200", code)
	}
	if got := jwksHits.Load(); got != 1 {
		t.Fatalf("expected 1 cached JWKS fetch for kid=1 across logins and logout, got %d", got)
	}

	// Rotating to kid=2 triggers a single JWKS refresh and succeeds.
	activeKeyMu.Lock()
	activeKID, activeKey = "2", key2
	activeKeyMu.Unlock()
	mu.Lock()
	keys = append(keys, map[string]any{
		"kty": "RSA", "kid": "2", "alg": "RS256", "use": "sig",
		"n": enc(key2.N.Bytes()), "e": enc(big.NewInt(int64(key2.E)).Bytes()),
	})
	mu.Unlock()
	loginViaOIDC(t, f2, h)
	if got := jwksHits.Load(); got != 2 {
		t.Fatalf("expected 2 JWKS fetches after key rotation, got %d", got)
	}
}

// UserInfo HTTP 400 (including HTTP/2 reasonless status) is treated as auth rejection.
func TestUserInfo400AuthRejected(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.New("400 Bad Request: invalid_token"), true},
		{errors.New("400: invalid_token"), true},
		{errors.New("401 Unauthorized: expired"), true},
		{errors.New("401: expired"), true},
		{errors.New("403 Forbidden: insufficient_scope"), true},
		{errors.New("403: insufficient_scope"), true},
		{errors.New("429 Too Many Requests: slow down"), false},
		{errors.New("500 Internal Server Error: boom"), false},
		{errors.New("connection reset by peer"), false},
		{nil, false},
	} {
		if got := isAuthRejected(tc.err); got != tc.want {
			t.Errorf("isAuthRejected(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}

	// End-to-end: UserInfo 400 with no refresh token revokes the session.
	var status atomic.Int32
	status.Store(http.StatusBadRequest)
	idp := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"https://%s/a","token_endpoint":"https://%s/t","jwks_uri":"https://%s/k","userinfo_endpoint":"https://%s/userinfo"}`, r.Host, r.Host, r.Host, r.Host, r.Host)
		case "/userinfo":
			if r.Header.Get("Authorization") == "Bearer renewed" {
				fmt.Fprint(rw, `{"sub":"u-1","email":"jane@example.com","email_verified":true,"groups":["ci"]}`)
				return
			}
			http.Error(rw, "invalid_token", int(status.Load()))
		case "/t":
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "refresh" {
				http.Error(rw, "invalid_grant", http.StatusBadRequest)
				return
			}
			fmt.Fprint(rw, `{"access_token":"renewed","token_type":"Bearer","expires_in":3600}`)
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
	sid := secrets.Hash("tok-400")
	if err := db.PutSession(t.Context(), &store.Session{ID: sid, Name: "jane@example.com", Email: "jane@example.com", Groups: []string{"ci"}, CreatedAt: now, SeenAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	w.sessions.put(&sessionBinding{sessionID: sid, subject: "u-1", email: "jane@example.com", groups: []string{"ci"}, hasGroups: true, accessToken: "at", nextCheck: now.Add(-time.Second), expiresAt: now.Add(time.Hour)})
	h := w.Handler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(http.StatusOK) }), http.NotFoundHandler())
	r := httptest.NewRequest("GET", "http://localhost/api/v1/whoami", nil)
	r.AddCookie(w.cookie(sessionCookie, "tok-400", http.SameSiteStrictMode, 0))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("UserInfo 400 = %d, want 401", rec.Code)
	}

	// A provider can reject a token before its advertised expiry.
	s := &store.Session{ID: sid, Name: "jane@example.com", Email: "jane@example.com", Groups: []string{"ci"}, CreatedAt: now, SeenAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := db.PutSession(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	b := &sessionBinding{sessionID: sid, subject: "u-1", email: s.Email, groups: s.Groups, hasGroups: true,
		accessToken: "at", refreshToken: "refresh", tokenExpiry: now.Add(time.Minute), nextCheck: now.Add(-time.Second), expiresAt: s.ExpiresAt}
	w.sessions.put(b)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || b.accessToken != "renewed" {
		t.Fatalf("UserInfo with refresh = %d, want 200 and a renewed access token", rec.Code)
	}
}

// Unverified ID token email must not block adopting verified UserInfo email.
func TestExchangeAdoptsVerifiedUserInfoEmail(t *testing.T) {
	run := func(idEmail string, idVerified bool, uiEmail string, uiVerified bool, idGroups []string) (person, int) {
		f := newLocalOIDCFixture(t)
		var uiHits atomic.Int32
		mux := http.NewServeMux()
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		enc := base64.RawURLEncoding.EncodeToString
		codes := map[string]url.Values{}
		var mu sync.Mutex
		mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": srv.URL, "authorization_endpoint": srv.URL + "/a", "token_endpoint": srv.URL + "/token",
				"jwks_uri": srv.URL + "/keys", "userinfo_endpoint": srv.URL + "/userinfo",
			})
		})
		mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig",
				"n": enc(f.key.N.Bytes()), "e": enc(big.NewInt(int64(f.key.E)).Bytes()),
			}}})
		})
		mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
			now := time.Now()
			claims := map[string]any{
				"iss": srv.URL, "aud": "runherd", "sub": "u-1", "nonce": "n-1",
				"email": idEmail, "email_verified": idVerified,
				"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
			}
			if idGroups != nil {
				claims["groups"] = idGroups
			}
			f.Server = srv
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": f.sign(claims)})
		})
		mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
			uiHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "u-1", "email": uiEmail, "email_verified": uiVerified, "groups": []string{"ci"}})
		})
		mu.Lock()
		_ = codes
		mu.Unlock()
		w, err := NewWeb(Config{
			URL: "http://localhost", HTTP: srv.Client(), Log: slog.New(slog.DiscardHandler),
			Auth: config.Auth{OIDC: &config.OIDC{Issuer: srv.URL, ClientID: "runherd", GroupsClaim: "groups"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		p, _, err := w.exchange(oidc.ClientContext(t.Context(), w.client()), flow{State: "s", Nonce: "n-1", Verifier: "v", Until: time.Now().Add(time.Minute)}, "c")
		if err != nil {
			t.Fatalf("exchange: %v", err)
		}
		return p, int(uiHits.Load())
	}

	// ID token unverified email + groups present -> checks UserInfo and adopts matching verified email.
	p, hits := run("jane@example.com", false, "jane@example.com", true, []string{"ci"})
	if hits != 1 || p.email != "jane@example.com" || p.unverified {
		t.Fatalf("unverified->verified same email: hits=%d email=%q unverified=%v", hits, p.email, p.unverified)
	}
	// Case-folded match (ASCII) also adopts UserInfo's verified email.
	p, hits = run("Jane@Example.com", false, "jane@example.com", true, []string{"ci"})
	if hits != 1 || p.email != "jane@example.com" || p.unverified {
		t.Fatalf("unverified->verified ASCII case match: hits=%d email=%q unverified=%v", hits, p.email, p.unverified)
	}
	// Different verified email in UserInfo must NOT replace an unverified ID token email.
	p, _ = run("jane@example.com", false, "eve@example.com", true, nil)
	if p.email != "" || !p.unverified {
		t.Fatalf("unverified->different verified: email=%q unverified=%v", p.email, p.unverified)
	}
	// Both unverified -> stays unverified.
	p, _ = run("jane@example.com", false, "jane@example.com", false, []string{"ci"})
	if p.email != "" || !p.unverified {
		t.Fatalf("both unverified: email=%q unverified=%v", p.email, p.unverified)
	}
	// Verified ID token email + groups present -> UserInfo not called and email not overwritten.
	p, hits = run("id@example.com", true, "ui@example.com", true, []string{"ci"})
	if hits != 0 || p.email != "id@example.com" || p.unverified {
		t.Fatalf("verified ID token: hits=%d email=%q unverified=%v", hits, p.email, p.unverified)
	}
}

// Discovery failure with cached metadata falls back but retries after 1s rather than 1h.
func TestDiscoverFallbackRetriesAfterBackoff(t *testing.T) {
	var down atomic.Bool
	var asked atomic.Int32
	p := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if down.Load() {
			http.Error(rw, "closed", http.StatusServiceUnavailable)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"https://%s/a","token_endpoint":"https://%s/t","jwks_uri":"https://%s/k"}`, r.Host, r.Host, r.Host, r.Host)
	}))
	defer p.Close()

	w, _ := testWeb(t)
	w.HTTP = p.Client()
	w.Auth.OIDC = &config.OIDC{Issuer: p.URL}

	// Initial success caches metadata.
	if _, err := w.discover(t.Context()); err != nil {
		t.Fatalf("initial discover: %v", err)
	}
	// Expire cache while provider is down -> fails refresh, returns cached fallback.
	down.Store(true)
	w.idp.mu.Lock()
	w.idp.at = time.Now().Add(-providerFor - time.Second)
	w.idp.mu.Unlock()
	if rem, err := w.discover(t.Context()); err != nil || rem == nil {
		t.Fatalf("fallback discover failed: %v %v", rem, err)
	}
	if got := asked.Load(); got != 2 {
		t.Fatalf("asked=%d after failed refresh, want 2", got)
	}
	// Within 1s throttle, cached fallback is returned without hitting provider again.
	if rem, err := w.discover(t.Context()); err != nil || rem == nil {
		t.Fatalf("throttled discover failed: %v %v", rem, err)
	}
	if got := asked.Load(); got != 2 {
		t.Fatalf("asked=%d inside 1s throttle, want 2", got)
	}
	// After 1s, discovery retries and picks up recovery instead of waiting 1h.
	down.Store(false)
	time.Sleep(1050 * time.Millisecond)
	if rem, err := w.discover(t.Context()); err != nil || rem == nil {
		t.Fatalf("recovery discover failed: %v %v", rem, err)
	}
	if got := asked.Load(); got != 3 {
		t.Fatalf("asked=%d after 1s recovery, want 3 (old code waited 1h)", got)
	}
}

// Failed DeleteSession on revocation returns 500, stays revoked even on role re-grant, and retries.
func TestRevocationDeleteSessionFailureFailsClosed(t *testing.T) {
	f := newLocalOIDCFixture(t)
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(t.Context(), "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
	w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	ck, sid := loginViaOIDC(t, f, h)

	// Install a SQLite trigger to make DELETE on sessions fail cleanly.
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(t.Context(), `CREATE TRIGGER block_del BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'delete failed'); END`); err != nil {
		t.Fatal(err)
	}

	// Trigger revocation via empty groups -> DeleteSession fails -> 500 (not 200/401).
	f.mu.Lock()
	f.groups = []string{}
	f.mu.Unlock()
	b := w.sessions.get(sid)
	b.checkMu.Lock()
	b.nextCheck = time.Now().Add(-time.Second)
	b.checkMu.Unlock()

	if code, _ := callWhoami(t, h, ck); code != http.StatusInternalServerError {
		t.Fatalf("revocation with DeleteSession error = %d, want 500", code)
	}
	// Re-granting the group must NOT resurrect the revoked session while DeleteSession is still failing.
	f.mu.Lock()
	f.groups = []string{"ci"}
	f.mu.Unlock()
	if code, _ := callWhoami(t, h, ck); code != http.StatusInternalServerError {
		t.Fatalf("role re-grant after failed delete = %d, want 500", code)
	}
	// Once DB deletes work again, the session is deleted and returns 401.
	if _, err := raw.ExecContext(t.Context(), `DROP TRIGGER block_del`); err != nil {
		t.Fatal(err)
	}
	if code, _ := callWhoami(t, h, ck); code != http.StatusUnauthorized {
		t.Fatalf("after DB recovery = %d, want 401", code)
	}
	if _, err := db.Session(t.Context(), sid); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session was not deleted after recovery: %v", err)
	}
	if w.sessions.get(sid) != nil {
		t.Fatal("binding was not removed after delete succeeded")
	}
}

// Back-channel logout returns 500 and unmarks jti when Audit fails so IdP retries complete audit.
func TestBackchannelLogoutAuditFailureRetries(t *testing.T) {
	f := newLocalOIDCFixture(t)
	db, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	var failAudit atomic.Bool
	failAudit.Store(true)
	var auditCount atomic.Int32
	w, err := NewWeb(Config{
		URL: "http://localhost", DB: db, Box: box, HTTP: f.Client(),
		Auth: config.Auth{
			OIDC:    &config.OIDC{Issuer: f.URL, ClientID: "runherd", ClientSecretFile: f.secretFile, GroupsClaim: "groups", Scopes: []string{"openid", "email", "profile"}, RevalidateEvery: config.Duration(15 * time.Minute)},
			Roles:   []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}},
			Session: config.Duration(time.Hour),
		},
		Audit: func(_ context.Context, _ Identity, action, _ string, _ map[string]any) error {
			if action == "signout.backchannel" {
				if failAudit.Load() {
					return errors.New("audit unavailable")
				}
				auditCount.Add(1)
			}
			return nil
		},
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := w.Handler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(http.StatusOK) }), http.NotFoundHandler())
	tok := f.logoutToken("runherd", "u-1", "sid-1", "jti-audit-retry")
	if code := postBackchannelLogout(h, tok); code != http.StatusInternalServerError {
		t.Fatalf("backchannel logout on audit failure = %d, want 500", code)
	}
	// Retry succeeds once audit recovers (jti was unmarked).
	failAudit.Store(false)
	if code := postBackchannelLogout(h, tok); code != http.StatusOK {
		t.Fatalf("backchannel logout retry = %d, want 200", code)
	}
	if got := auditCount.Load(); got != 1 {
		t.Fatalf("auditCount = %d, want 1", got)
	}
}

// X-Forwarded-For accepts IPv4:port, [IPv6], and [IPv6]:port while falling back on malformed values.
func TestAddressForwardedPortsAndBrackets(t *testing.T) {
	proxy := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct {
		name      string
		forwarded string
		want      string
	}{
		{"ipv4 port", "198.51.100.1:1234", "198.51.100.1"},
		{"ipv6 bracket", "[2001:db8::1]", "2001:db8::1"},
		{"ipv6 bracket port", "[2001:db8::1]:4321", "2001:db8::1"},
		{"mapped ipv4 port", "[::ffff:192.0.2.9]:9999", "192.0.2.9"},
		{"multi-hop with ports", "203.0.113.9:5000, 10.1.2.3:8080", "203.0.113.9"},
		{"bracketed ipv4 rejected", "[198.51.100.1]", "10.0.0.1"},
		{"bad port rejected", "198.51.100.1:99999", "10.0.0.1"},
		{"zone id rejected", "[fe80::1%eth0]", "10.0.0.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &http.Request{RemoteAddr: "10.0.0.1:1234", Header: http.Header{}}
			r.Header.Set("X-Forwarded-For", tt.forwarded)
			if got := address(r, proxy...).String(); got != tt.want {
				t.Errorf("%q = %s, want %s", tt.forwarded, got, tt.want)
			}
		})
	}
}

// Legacy browser Origin check without Sec-Fetch-Site must enforce scheme match.
func TestOriginSchemeMismatchRejected(t *testing.T) {
	w, err := NewWeb(Config{
		URL:   "https://ci.example.com",
		Log:   slog.New(slog.DiscardHandler),
		Audit: func(context.Context, Identity, string, string, map[string]any) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	h := w.Handler(http.NotFoundHandler(), http.NotFoundHandler())
	for _, tt := range []struct {
		name    string
		origins []string
		want    int
	}{
		{"matching https origin", []string{"https://ci.example.com"}, http.StatusSeeOther},
		{"empty origin", []string{""}, http.StatusForbidden},
		{"scheme downgrade http origin", []string{"http://ci.example.com"}, http.StatusForbidden},
		{"multiple origin headers", []string{"https://ci.example.com", "http://ci.example.com"}, http.StatusForbidden},
		{"origin with path", []string{"https://ci.example.com/foo"}, http.StatusForbidden},
		{"origin with bare query", []string{"https://ci.example.com?"}, http.StatusForbidden},
		{"origin with bare fragment", []string{"https://ci.example.com#"}, http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "https://ci.example.com/auth/logout", nil)
			r.TLS = nil // simulate TLS-terminating proxy
			for _, o := range tt.origins {
				r.Header.Add("Origin", o)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != tt.want {
				t.Errorf("origins %v = %d, want %d", tt.origins, rec.Code, tt.want)
			}
		})
	}
}
