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
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

type localOIDCFixture struct {
	*httptest.Server
	key        *rsa.PrivateKey
	secretFile string

	mu            sync.Mutex
	sub           string
	sid           string
	email         string
	emailVerified bool
	groups        []string
	hasGroups     bool
	accessToken   string
	refreshToken  string
	codes         map[string]url.Values
	userInfoHook  func()
}

func newLocalOIDCFixture(t *testing.T) *localOIDCFixture {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(secretFile, []byte("test-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &localOIDCFixture{
		key:           key,
		secretFile:    secretFile,
		sub:           "u-1",
		sid:           "sid-1",
		email:         "jane@example.com",
		emailVerified: true,
		groups:        []string{"ci"},
		hasGroups:     true,
		accessToken:   "secret-access-token-value",
		refreshToken:  "secret-refresh-token-value",
		codes:         map[string]url.Values{},
	}
	mux := http.NewServeMux()
	f.Server = httptest.NewTLSServer(mux)
	t.Cleanup(f.Close)

	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                 f.URL,
			"authorization_endpoint": f.URL + "/authorize",
			"token_endpoint":         f.URL + "/token",
			"jwks_uri":               f.URL + "/keys",
			"userinfo_endpoint":      f.URL + "/userinfo",
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		enc := base64.RawURLEncoding.EncodeToString
		writeJSON(w, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig",
			"n": enc(f.key.N.Bytes()), "e": enc(big.NewInt(int64(f.key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := fmt.Sprintf("code-%d", time.Now().UnixNano())
		f.mu.Lock()
		f.codes[code] = q
		f.mu.Unlock()
		back := url.Values{"state": {q.Get("state")}, "code": {code}}
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		code := r.PostFormValue("code")
		f.mu.Lock()
		q := f.codes[code]
		delete(f.codes, code)
		sub, sid, email, verified := f.sub, f.sid, f.email, f.emailVerified
		groups, hasGroups := slices.Clone(f.groups), f.hasGroups
		at, rt := f.accessToken, f.refreshToken
		f.mu.Unlock()
		if q == nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		clientID := q.Get("client_id")
		now := time.Now()
		claims := map[string]any{
			"iss":            f.URL,
			"aud":            clientID,
			"sub":            sub,
			"nonce":          q.Get("nonce"),
			"email":          email,
			"email_verified": verified,
			"iat":            now.Unix(),
			"exp":            now.Add(time.Minute).Unix(),
		}
		if sid != "" {
			claims["sid"] = sid
		}
		if hasGroups {
			claims["groups"] = groups
		}
		writeJSON(w, map[string]any{
			"access_token":  at,
			"refresh_token": rt,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"id_token":      f.sign(claims),
		})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		hook := f.userInfoHook
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		f.mu.Lock()
		sub, email, verified := f.sub, f.email, f.emailVerified
		groups, hasGroups := slices.Clone(f.groups), f.hasGroups
		f.mu.Unlock()
		resp := map[string]any{
			"sub":            sub,
			"email":          email,
			"email_verified": verified,
		}
		if hasGroups {
			resp["groups"] = groups
		}
		writeJSON(w, resp)
	})
	return f
}

func (f *localOIDCFixture) sign(claims map[string]any) string {
	b, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (f *localOIDCFixture) logoutToken(clientID, sub, sid, jti string) string {
	now := time.Now()
	claims := map[string]any{
		"iss":    f.URL,
		"aud":    clientID,
		"jti":    jti,
		"iat":    now.Unix(),
		"exp":    now.Add(time.Minute).Unix(),
		"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
	}
	if sub != "" {
		claims["sub"] = sub
	}
	if sid != "" {
		claims["sid"] = sid
	}
	return f.sign(claims)
}

func newTestWebWithDB(t *testing.T, f *localOIDCFixture, db *store.Store, box *secrets.Box, clientID string, recheck time.Duration, roles []config.RoleRule) (*Web, http.Handler) {
	t.Helper()
	w, err := NewWeb(Config{
		URL:  "http://localhost",
		DB:   db,
		Box:  box,
		HTTP: f.Client(),
		Auth: config.Auth{
			OIDC: &config.OIDC{
				Issuer:           f.URL,
				ClientID:         clientID,
				ClientSecretFile: f.secretFile,
				GroupsClaim:      "groups",
				Scopes:           []string{"openid", "email", "profile"},
				RevalidateEvery:  config.Duration(recheck),
			},
			Roles:   roles,
			Session: config.Duration(12 * time.Hour),
		},
		Audit: func(context.Context, Identity, string, string, map[string]any) error { return nil },
		Log:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := w.Handler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		who, _ := From(r.Context())
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(who)
	}), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))
	return w, h
}

func loginViaOIDC(t *testing.T, f *localOIDCFixture, h http.Handler) (cookie *http.Cookie, sessionID string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	startReq := httptest.NewRequest("GET", "http://localhost/auth/start", nil)
	startRec := httptest.NewRecorder()
	h.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusSeeOther {
		t.Fatalf("GET /auth/start = %d, want 303: %s", startRec.Code, startRec.Body.String())
	}
	u, _ := url.Parse("http://localhost/")
	jar.SetCookies(u, startRec.Result().Cookies())

	// Follow authorize redirect directly against the local fixture.
	authURL := startRec.Header().Get("Location")
	client := &http.Client{
		Transport:     f.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	authResp, err := client.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	authResp.Body.Close()
	if authResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize = %d, want 302", authResp.StatusCode)
	}
	cbURL, err := url.Parse(authResp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	cbReq := httptest.NewRequest("GET", "http://localhost"+cbURL.RequestURI(), nil)
	for _, c := range jar.Cookies(u) {
		cbReq.AddCookie(c)
	}
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusSeeOther {
		t.Fatalf("GET /auth/callback = %d, want 303: %s", cbRec.Code, cbRec.Body.String())
	}
	for _, c := range cbRec.Result().Cookies() {
		if strings.HasPrefix(c.Name, sessionCookie) && c.Value != "" {
			return c, secrets.Hash(c.Value)
		}
	}
	t.Fatalf("no session cookie returned: %v", cbRec.Result().Cookies())
	return nil, ""
}

func callWhoami(t *testing.T, h http.Handler, ck *http.Cookie) (int, Identity) {
	t.Helper()
	r := httptest.NewRequest("GET", "http://localhost/api/v1/whoami", nil)
	r.AddCookie(ck)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var who Identity
	if rec.Code == http.StatusOK {
		if err := json.NewDecoder(rec.Body).Decode(&who); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, who
}

func postBackchannelLogout(h http.Handler, logoutToken string) int {
	form := url.Values{"logout_token": {logoutToken}}.Encode()
	r := httptest.NewRequest("POST", "http://localhost/auth/backchannel-logout", strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code
}

func TestSessionPersistenceRestartAndRoleReevaluation(t *testing.T) {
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
	baseRoles := []config.RoleRule{
		{Role: api.RoleOperator, Groups: []string{"ci"}},
		{Role: api.RoleAdmin, Groups: []string{"admins"}},
	}

	f.mu.Lock()
	f.sub, f.sid, f.groups = "u-1", "sid-alpha", []string{"ci", "admins"}
	f.mu.Unlock()

	webA, hA := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, baseRoles)
	ck, sid := loginViaOIDC(t, f, hA)

	// 1. Minimal opaque metadata is persisted, and tokens are strictly in memory.
	row, err := db.Session(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, forbidden := range []string{f.accessToken, f.refreshToken, "u-1", "sid-alpha", f.URL, "runherd"} {
		if strings.Contains(doc, forbidden) {
			t.Fatalf("persisted session JSON leaked %q: %s", forbidden, doc)
		}
	}
	if row.OIDCProvider == "" || row.OIDCSubject == "" || row.OIDCSID == "" || row.RevalidateAt.IsZero() {
		t.Fatalf("missing persisted OIDC metadata: %+v", row)
	}

	// 2. Immediate restart before revalidation is due reevaluates roles against current config.
	_, hRestartAdmin := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, []config.RoleRule{
		{Role: api.RoleAdmin, Users: []string{"jane@example.com"}},
	})
	if code, who := callWhoami(t, hRestartAdmin, ck); code != http.StatusOK || who.Role != api.RoleAdmin {
		t.Fatalf("restart role reevaluation = %d %+v, want 200 admin", code, who)
	}

	// 3. Revalidation updates persisted groups; after restart old group membership is not restored.
	if code, who := callWhoami(t, hA, ck); code != http.StatusOK || who.Role != api.RoleAdmin {
		t.Fatalf("before revalidation = %d %+v, want 200 admin", code, who)
	}
	f.mu.Lock()
	f.groups = []string{"ci"}
	f.mu.Unlock()
	b := webA.sessions.get(sid)
	b.checkMu.Lock()
	b.nextCheck = time.Now().Add(-time.Second)
	b.checkMu.Unlock()
	if code, who := callWhoami(t, hA, ck); code != http.StatusOK || who.Role != api.RoleOperator {
		t.Fatalf("after revalidation = %d %+v, want 200 operator", code, who)
	}
	row, err = db.Session(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(row.Groups, []string{"ci"}) {
		t.Fatalf("persisted groups after revalidation = %v, want [ci]", row.Groups)
	}
	// Fresh Web with empty in-memory binding sees the updated groups, not ["ci", "admins"].
	_, hB := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, baseRoles)
	if code, who := callWhoami(t, hB, ck); code != http.StatusOK || who.Role != api.RoleOperator {
		t.Fatalf("after restart post-revalidation = %d %+v, want 200 operator", code, who)
	}

	// 4. Losing the in-memory binding when revalidation is due forces fresh sign-in.
	row.RevalidateAt = time.Now().UTC().Add(-time.Second)
	if err := db.PutSession(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if code, _ := callWhoami(t, hB, ck); code != http.StatusUnauthorized {
		t.Fatalf("due session without binding = %d, want 401", code)
	}
	if _, err := db.Session(t.Context(), sid); err != store.ErrNotFound {
		t.Fatalf("due session was not deleted: %v", err)
	}
}

func TestSessionRevalidationEmptyGroupsAndNoResurrection(t *testing.T) {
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
	roles := []config.RoleRule{
		{Role: api.RoleViewer, Users: []string{"jane@example.com"}},
		{Role: api.RoleOperator, Groups: []string{"ci"}},
	}
	webA, hA := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	ck, sid := loginViaOIDC(t, f, hA)

	// Revalidation returning empty groups clears persisted groups so restart stays viewer.
	f.mu.Lock()
	f.groups = []string{}
	f.mu.Unlock()
	b := webA.sessions.get(sid)
	b.checkMu.Lock()
	b.nextCheck = time.Now().Add(-time.Second)
	b.checkMu.Unlock()
	if code, who := callWhoami(t, hA, ck); code != http.StatusOK || who.Role != api.RoleViewer {
		t.Fatalf("after empty groups revalidation = %d %+v, want 200 viewer", code, who)
	}
	_, hB := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	if code, who := callWhoami(t, hB, ck); code != http.StatusOK || who.Role != api.RoleViewer {
		t.Fatalf("after restart with empty groups = %d %+v, want 200 viewer", code, who)
	}

	// Concurrent delete during UserInfo call must not be resurrected by update-only write.
	entered := make(chan struct{})
	release := make(chan struct{})
	f.mu.Lock()
	f.groups = []string{"ci"}
	f.userInfoHook = func() {
		close(entered)
		<-release
	}
	f.mu.Unlock()
	b.checkMu.Lock()
	b.nextCheck = time.Now().Add(-time.Second)
	b.checkMu.Unlock()

	done := make(chan int, 1)
	go func() {
		code, _ := callWhoami(t, hA, ck)
		done <- code
	}()
	<-entered
	if err := db.DeleteSession(t.Context(), sid); err != nil {
		t.Fatal(err)
	}
	close(release)
	if code := <-done; code != http.StatusUnauthorized {
		t.Fatalf("revalidation after concurrent delete = %d, want 401", code)
	}
	if _, err := db.Session(t.Context(), sid); err != store.ErrNotFound {
		t.Fatalf("deleted session was resurrected: %v", err)
	}
	if webA.sessions.get(sid) != nil {
		t.Fatal("in-memory binding was not cleared after concurrent delete")
	}
}

func TestCrossWebBackchannelLogoutAndScoping(t *testing.T) {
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
	roles := []config.RoleRule{
		{Role: api.RoleOperator, Groups: []string{"ci"}},
	}
	webA, hA := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	_, hB := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	_, hOtherClient := newTestWebWithDB(t, f, db, box, "other-client", 15*time.Minute, roles)

	login := func(h http.Handler, sub, sid string) (*http.Cookie, string) {
		f.mu.Lock()
		f.sub, f.sid, f.groups = sub, sid, []string{"ci"}
		f.mu.Unlock()
		return loginViaOIDC(t, f, h)
	}
	ck1, id1 := login(hA, "u-1", "sid-1")
	ck2, _ := login(hA, "u-1", "sid-2")
	ck3, _ := login(hA, "u-2", "sid-3")
	ckOther, _ := login(hOtherClient, "u-1", "sid-1")

	// Add a one-time link session that must never be affected by OIDC logout or revalidation.
	now := time.Now().UTC()
	linkSecret := "link-session-token"
	if err := db.PutSession(t.Context(), &store.Session{
		ID:        secrets.Hash(linkSecret),
		Name:      "local:root",
		Link:      true,
		CreatedAt: now.Add(-20 * time.Minute),
		SeenAt:    now,
		ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	ckLink := webA.cookie(sessionCookie, linkSecret, http.SameSiteStrictMode, 0)

	// 1. sid-only logout on webB revokes u-1/sid-1 only, leaving other sessions and link intact.
	if code := postBackchannelLogout(hB, f.logoutToken("runherd", "", "sid-1", "jti-1")); code != http.StatusOK {
		t.Fatalf("sid-only logout = %d, want 200", code)
	}
	if code, _ := callWhoami(t, hA, ck1); code != http.StatusUnauthorized {
		t.Fatalf("ck1 after cross-Web logout = %d, want 401", code)
	}
	if webA.sessions.get(id1) != nil {
		t.Fatal("webA kept orphaned in-memory binding after cross-Web logout")
	}
	if code, _ := callWhoami(t, hA, ck2); code != http.StatusOK {
		t.Fatalf("ck2 unexpectedly revoked: %d", code)
	}
	if code, _ := callWhoami(t, hA, ck3); code != http.StatusOK {
		t.Fatalf("ck3 unexpectedly revoked: %d", code)
	}
	if code, _ := callWhoami(t, hOtherClient, ckOther); code != http.StatusOK {
		t.Fatalf("other-client session unexpectedly revoked: %d", code)
	}
	if code, who := callWhoami(t, hB, ckLink); code != http.StatusOK || who.Role != api.RoleAdmin {
		t.Fatalf("link session = %d %+v, want 200 admin", code, who)
	}

	// 2. sub+sid logout with wrong subject must NOT revoke u-1/sid-2.
	if code := postBackchannelLogout(hB, f.logoutToken("runherd", "u-2", "sid-2", "jti-2")); code != http.StatusOK {
		t.Fatalf("mismatched sub+sid logout = %d, want 200", code)
	}
	if code, _ := callWhoami(t, hA, ck2); code != http.StatusOK {
		t.Fatalf("ck2 revoked by mismatched sub: %d", code)
	}

	// 3. Matching sub+sid logout revokes u-1/sid-2.
	if code := postBackchannelLogout(hB, f.logoutToken("runherd", "u-1", "sid-2", "jti-3")); code != http.StatusOK {
		t.Fatalf("matching sub+sid logout = %d, want 200", code)
	}
	if code, _ := callWhoami(t, hA, ck2); code != http.StatusUnauthorized {
		t.Fatalf("ck2 after matching sub+sid logout = %d, want 401", code)
	}

	// 4. sub-only logout on webB revokes u-2 regardless of sid.
	if code := postBackchannelLogout(hB, f.logoutToken("runherd", "u-2", "", "jti-4")); code != http.StatusOK {
		t.Fatalf("sub-only logout = %d, want 200", code)
	}
	if code, _ := callWhoami(t, hA, ck3); code != http.StatusUnauthorized {
		t.Fatalf("ck3 after sub-only logout = %d, want 401", code)
	}
	if code, _ := callWhoami(t, hOtherClient, ckOther); code != http.StatusOK {
		t.Fatalf("other-client session unexpectedly revoked at end: %d", code)
	}

	// 5. Provider mismatch rejects session from another client_id.
	if code, _ := callWhoami(t, hB, ckOther); code != http.StatusUnauthorized {
		t.Fatalf("other-client session accepted by runherd = %d, want 401", code)
	}
}

func TestOldSessionMigrationDeadline(t *testing.T) {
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

	now := time.Now().UTC()
	recentTok := "old-recent-tok"
	staleTok := "old-stale-tok"
	for _, tc := range []struct {
		tok       string
		createdAt time.Time
	}{
		{recentTok, now.Add(-2 * time.Minute)},
		{staleTok, now.Add(-20 * time.Minute)},
	} {
		if err := db.PutSession(t.Context(), &store.Session{
			ID:        secrets.Hash(tc.tok),
			Name:      "jane@example.com",
			Email:     "jane@example.com",
			Groups:    []string{"ci"},
			CreatedAt: tc.createdAt,
			SeenAt:    now,
			ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}

	if code, who := callWhoami(t, h, w.cookie(sessionCookie, recentTok, http.SameSiteStrictMode, 0)); code != http.StatusOK || who.Role != api.RoleOperator {
		t.Fatalf("recent legacy session = %d %+v, want 200 operator", code, who)
	}
	if code, _ := callWhoami(t, h, w.cookie(sessionCookie, staleTok, http.SameSiteStrictMode, 0)); code != http.StatusUnauthorized {
		t.Fatalf("stale legacy session = %d, want 401", code)
	}
	if _, err := db.Session(t.Context(), secrets.Hash(staleTok)); err != store.ErrNotFound {
		t.Fatalf("stale legacy session was not deleted: %v", err)
	}
}
