package auth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

func openTestSQLite(t *testing.T) (*store.Store, *sql.DB, *secrets.Box) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(t.Context(), "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	return db, raw, box
}

// Failed DeleteSession during logout must keep the session revoked (fail-closed)
// for both in-memory OIDC bindings, persisted-only OIDC sessions, and link sessions.
func TestLogoutDeleteSessionFailureFailsClosed(t *testing.T) {
	t.Run("in-memory OIDC session", func(t *testing.T) {
		f := newLocalOIDCFixture(t)
		db, raw, box := openTestSQLite(t)
		roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
		w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
		ck, sid := loginViaOIDC(t, f, h)

		// Positive control: session works before logout.
		if code, _ := callWhoami(t, h, ck); code != http.StatusOK {
			t.Fatalf("before logout = %d, want 200", code)
		}

		// Block DELETE on sessions.
		if _, err := raw.ExecContext(t.Context(), `CREATE TRIGGER block_del BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'delete failed'); END`); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("POST", "http://localhost/auth/logout", nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(ck)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("logout with failed DELETE = %d, want 500", rec.Code)
		}

		// Must NOT fall through to persisted-path 200 OK while DELETE is failing.
		if code, _ := callWhoami(t, h, ck); code == http.StatusOK {
			t.Fatalf("session resurrected after failed logout DELETE (got 200)")
		}
		if w.sessions.get(sid) == nil {
			t.Fatal("binding was removed despite failed DeleteSession")
		}

		// Once DB recovers, session is deleted and returns 401.
		if _, err := raw.ExecContext(t.Context(), `DROP TRIGGER block_del`); err != nil {
			t.Fatal(err)
		}
		if code, _ := callWhoami(t, h, ck); code != http.StatusUnauthorized {
			t.Fatalf("after DB recovery = %d, want 401", code)
		}
		if _, err := db.Session(t.Context(), sid); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("session remained in DB after recovery: %v", err)
		}
	})

	t.Run("persisted-only OIDC session after restart", func(t *testing.T) {
		f := newLocalOIDCFixture(t)
		db, raw, box := openTestSQLite(t)
		roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
		_, hA := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
		ck, sid := loginViaOIDC(t, f, hA)

		// Restart: new Web has no in-memory binding for sid.
		_, hB := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
		if code, _ := callWhoami(t, hB, ck); code != http.StatusOK {
			t.Fatalf("before logout after restart = %d, want 200", code)
		}

		if _, err := raw.ExecContext(t.Context(), `CREATE TRIGGER block_del BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'delete failed'); END`); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "http://localhost/auth/logout", nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(ck)
		rec := httptest.NewRecorder()
		hB.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("logout with failed DELETE = %d, want 500", rec.Code)
		}
		if code, _ := callWhoami(t, hB, ck); code == http.StatusOK {
			t.Fatalf("persisted-only session stayed usable after failed logout DELETE (got 200)")
		}

		if _, err := raw.ExecContext(t.Context(), `DROP TRIGGER block_del`); err != nil {
			t.Fatal(err)
		}
		if code, _ := callWhoami(t, hB, ck); code != http.StatusUnauthorized {
			t.Fatalf("after DB recovery = %d, want 401", code)
		}
		if _, err := db.Session(t.Context(), sid); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("session remained in DB after recovery: %v", err)
		}
	})

	t.Run("one-time link session", func(t *testing.T) {
		f := newLocalOIDCFixture(t)
		db, raw, box := openTestSQLite(t)
		w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, nil)
		now := time.Now().UTC()
		secret := "link-logout-secret"
		sid := secrets.Hash(secret)
		if err := db.PutSession(t.Context(), &store.Session{
			ID: sid, Name: "local:root", Link: true, CreatedAt: now, SeenAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		ck := w.cookie(sessionCookie, secret, http.SameSiteStrictMode, 0)
		if code, _ := callWhoami(t, h, ck); code != http.StatusOK {
			t.Fatalf("before logout = %d, want 200", code)
		}

		if _, err := raw.ExecContext(t.Context(), `CREATE TRIGGER block_del BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'delete failed'); END`); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "http://localhost/auth/logout", nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(ck)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("logout with failed DELETE = %d, want 500", rec.Code)
		}
		if code, _ := callWhoami(t, h, ck); code == http.StatusOK {
			t.Fatalf("link session stayed usable after failed logout DELETE (got 200)")
		}

		if _, err := raw.ExecContext(t.Context(), `DROP TRIGGER block_del`); err != nil {
			t.Fatal(err)
		}
		if code, _ := callWhoami(t, h, ck); code != http.StatusUnauthorized {
			t.Fatalf("after DB recovery = %d, want 401", code)
		}
	})
}

// Partial DELETE failure during back-channel logout must immediately mark
// ALL matched sessions (including untouched and persisted-only ones) revoked.
func TestBackchannelLogoutPartialDeleteFailsClosed(t *testing.T) {
	f := newLocalOIDCFixture(t)
	db, raw, box := openTestSQLite(t)
	roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
	w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)

	login := func(sub, sid string) (*http.Cookie, string) {
		f.mu.Lock()
		f.sub, f.sid, f.groups = sub, sid, []string{"ci"}
		f.mu.Unlock()
		return loginViaOIDC(t, f, h)
	}
	ck1, id1 := login("u-1", "sid-a")
	ck2, id2 := login("u-1", "sid-b")
	ck3, id3 := login("u-1", "sid-c")
	ckOther, _ := login("u-2", "sid-other")

	// Simulate id3 being persisted-only (no in-memory binding).
	w.sessions.remove(id3)

	// Block deleting only the middle session ID (sorted order) so partial delete fails.
	ids := []string{id1, id2, id3}
	slices.Sort(ids)
	blockedID := ids[1]
	if _, err := raw.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER block_one BEFORE DELETE ON sessions WHEN OLD.id = '%s' BEGIN SELECT RAISE(ABORT, 'one delete failed'); END`, blockedID)); err != nil {
		t.Fatal(err)
	}

	tok := f.logoutToken("runherd", "u-1", "", "jti-partial-1")
	if code := postBackchannelLogout(h, tok); code != http.StatusInternalServerError {
		t.Fatalf("partial backchannel logout = %d, want 500", code)
	}

	// All three sessions for u-1 must be denied immediately (never 200 OK).
	for name, ck := range map[string]*http.Cookie{"ck1": ck1, "ck2": ck2, "ck3": ck3} {
		if code, _ := callWhoami(t, h, ck); code == http.StatusOK {
			t.Errorf("%s stayed usable (200 OK) after partial backchannel logout failure", name)
		}
	}
	// Positive control: unrelated user u-2 must remain unaffected.
	if code, _ := callWhoami(t, h, ckOther); code != http.StatusOK {
		t.Fatalf("unrelated user u-2 = %d, want 200", code)
	}

	// Once DB recovers, retry succeeds and all three are gone.
	if _, err := raw.ExecContext(t.Context(), `DROP TRIGGER block_one`); err != nil {
		t.Fatal(err)
	}
	if code := postBackchannelLogout(h, tok); code != http.StatusOK {
		t.Fatalf("backchannel logout retry = %d, want 200", code)
	}
	for name, id := range map[string]string{"id1": id1, "id2": id2, "id3": id3} {
		if _, err := db.Session(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s remained in DB after retry: %v", name, err)
		}
	}
}

// Failed UpdateSession during revalidation backs off in memory to prevent
// per-request UserInfo amplification while remaining strictly fail-closed.
func TestRevalidationSaveFailureBacksOffFailClosed(t *testing.T) {
	f := newLocalOIDCFixture(t)
	db, raw, box := openTestSQLite(t)
	roles := []config.RoleRule{{Role: api.RoleOperator, Groups: []string{"ci"}}}
	w, h := newTestWebWithDB(t, f, db, box, "runherd", 15*time.Minute, roles)
	ck, sid := loginViaOIDC(t, f, h)

	var uiHits atomic.Int32
	f.mu.Lock()
	f.userInfoHook = func() { uiHits.Add(1) }
	f.mu.Unlock()

	if _, err := raw.ExecContext(t.Context(), `CREATE TRIGGER block_upd BEFORE UPDATE ON sessions BEGIN SELECT RAISE(ABORT, 'update failed'); END`); err != nil {
		t.Fatal(err)
	}

	b := w.sessions.get(sid)
	b.checkMu.Lock()
	b.nextCheck = time.Now().Add(-time.Second)
	b.checkMu.Unlock()

	// Record DB RevalidateAt before failure.
	rowBefore, err := db.Session(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}

	// First request hits UserInfo, fails DB UPDATE, returns 500.
	if code, _ := callWhoami(t, h, ck); code != http.StatusInternalServerError {
		t.Fatalf("first call with UpdateSession error = %d, want 500", code)
	}
	// DB RevalidateAt must NOT have advanced.
	rowAfter, err := db.Session(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if !rowAfter.RevalidateAt.Equal(rowBefore.RevalidateAt) {
		t.Fatalf("DB RevalidateAt advanced on failed UPDATE: got %v, want %v", rowAfter.RevalidateAt, rowBefore.RevalidateAt)
	}

	// Subsequent requests during backoff must stay fail-closed (500) without hitting UserInfo again.
	for i := range 3 {
		if code, _ := callWhoami(t, h, ck); code != http.StatusInternalServerError {
			t.Fatalf("backoff call %d = %d, want 500 (must stay fail-closed)", i+1, code)
		}
	}
	if got := uiHits.Load(); got != 1 {
		t.Fatalf("UserInfo hits during DB failure backoff = %d, want 1", got)
	}

	// Once DB recovers and backoff expires, revalidation succeeds and returns 200.
	if _, err := raw.ExecContext(t.Context(), `DROP TRIGGER block_upd`); err != nil {
		t.Fatal(err)
	}
	b.checkMu.Lock()
	b.nextCheck = time.Now().Add(-time.Second)
	b.checkMu.Unlock()
	if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleOperator {
		t.Fatalf("after DB recovery = %d %+v, want 200 operator", code, who)
	}
	if got := uiHits.Load(); got != 2 {
		t.Fatalf("UserInfo hits after recovery = %d, want 2", got)
	}
}

// Omitting groups/email from a UserInfo endpoint that previously emitted
// them clears stale claims (fail-closed), while valid ID-token-only providers
// (like Entra ID) whose UserInfo never emits those claims keep working.
func TestRevalidationOmittedClaimsBehavior(t *testing.T) {
	newCustomProvider := func(t *testing.T, idClaims map[string]any, uiClaimsFn func() map[string]any) (*Web, http.Handler, *localOIDCFixture) {
		t.Helper()
		base := newLocalOIDCFixture(t)
		mux := http.NewServeMux()
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		base.Server = srv
		codes := map[string]url.Values{}
		var mu sync.Mutex
		writeJSON := func(rw http.ResponseWriter, v any) {
			rw.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rw).Encode(v)
		}
		mux.HandleFunc("GET /.well-known/openid-configuration", func(rw http.ResponseWriter, r *http.Request) {
			writeJSON(rw, map[string]any{
				"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/keys",
				"userinfo_endpoint": srv.URL + "/userinfo",
			})
		})
		mux.HandleFunc("GET /keys", func(rw http.ResponseWriter, r *http.Request) {
			writeJSON(rw, map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(base.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}),
			}}})
		})
		mux.HandleFunc("GET /authorize", func(rw http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			code := fmt.Sprintf("code-%d", time.Now().UnixNano())
			mu.Lock()
			codes[code] = q
			mu.Unlock()
			http.Redirect(rw, r, q.Get("redirect_uri")+"?"+url.Values{"state": {q.Get("state")}, "code": {code}}.Encode(), http.StatusFound)
		})
		mux.HandleFunc("POST /token", func(rw http.ResponseWriter, r *http.Request) {
			code := r.PostFormValue("code")
			mu.Lock()
			q := codes[code]
			delete(codes, code)
			mu.Unlock()
			now := time.Now()
			claims := map[string]any{
				"iss": srv.URL, "aud": q.Get("client_id"), "sub": "u-1", "nonce": q.Get("nonce"),
				"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
			}
			for k, v := range idClaims {
				claims[k] = v
			}
			writeJSON(rw, map[string]any{
				"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": base.sign(claims),
			})
		})
		mux.HandleFunc("GET /userinfo", func(rw http.ResponseWriter, r *http.Request) {
			resp := map[string]any{"sub": "u-1"}
			for k, v := range uiClaimsFn() {
				resp[k] = v
			}
			writeJSON(rw, resp)
		})
		db, _, box := openTestSQLite(t)
		roles := []config.RoleRule{
			{Role: api.RoleViewer, Users: []string{"jane@example.com"}},
			{Role: api.RoleOperator, Groups: []string{"ci"}},
		}
		w, h := newTestWebWithDB(t, base, db, box, "runherd", 15*time.Minute, roles)
		return w, h, base
	}

	t.Run("omitting previously emitted groups clears groups", func(t *testing.T) {
		var mu sync.Mutex
		uiClaims := map[string]any{"email": "jane@example.com", "email_verified": true, "groups": []string{"ci"}}
		w, h, f := newCustomProvider(t,
			map[string]any{"email": "jane@example.com", "email_verified": true}, // groups missing in ID token -> fetched from UserInfo
			func() map[string]any { mu.Lock(); defer mu.Unlock(); return uiClaims },
		)
		ck, sid := loginViaOIDC(t, f, h)
		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleOperator {
			t.Fatalf("initial = %d %+v, want 200 operator", code, who)
		}
		// UserInfo now omits groups claim completely (e.g. user removed from all groups).
		mu.Lock()
		uiClaims = map[string]any{"email": "jane@example.com", "email_verified": true}
		mu.Unlock()
		b := w.sessions.get(sid)
		b.checkMu.Lock()
		b.nextCheck = time.Now().Add(-time.Second)
		b.checkMu.Unlock()

		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleViewer {
			t.Fatalf("after UserInfo omitted groups = %d %+v, want 200 viewer", code, who)
		}
	})

	t.Run("omitting previously emitted email clears email", func(t *testing.T) {
		var mu sync.Mutex
		uiClaims := map[string]any{"email": "jane@example.com", "email_verified": true, "groups": []string{"ci"}}
		w, h, f := newCustomProvider(t,
			map[string]any{"email": "jane@example.com", "email_verified": true, "groups": []string{"ci"}},
			func() map[string]any { mu.Lock(); defer mu.Unlock(); return uiClaims },
		)
		ck, sid := loginViaOIDC(t, f, h)
		b := w.sessions.get(sid)
		// First revalidation observes email and groups in UserInfo.
		b.checkMu.Lock()
		b.nextCheck = time.Now().Add(-time.Second)
		b.checkMu.Unlock()
		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleOperator {
			t.Fatalf("revalidation 1 = %d %+v, want 200 operator", code, who)
		}
		// Second revalidation omits both email and groups -> no role -> 401.
		mu.Lock()
		uiClaims = map[string]any{}
		mu.Unlock()
		b.checkMu.Lock()
		b.nextCheck = time.Now().Add(-time.Second)
		b.checkMu.Unlock()
		if code, _ := callWhoami(t, h, ck); code != http.StatusUnauthorized {
			t.Fatalf("after UserInfo omitted email and groups = %d, want 401", code)
		}
	})

	t.Run("positive control: ID-token-only groups provider (Entra ID style) stays valid", func(t *testing.T) {
		w, h, f := newCustomProvider(t,
			map[string]any{"groups": []string{"ci"}},
			func() map[string]any { return map[string]any{"name": "Jane"} },
		)
		ck, sid := loginViaOIDC(t, f, h)
		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleOperator {
			t.Fatalf("initial = %d %+v, want 200 operator", code, who)
		}
		b := w.sessions.get(sid)
		b.checkMu.Lock()
		b.nextCheck = time.Now().Add(-time.Second)
		b.checkMu.Unlock()
		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleOperator {
			t.Fatalf("after revalidation with ID-token-only groups = %d %+v, want 200 operator", code, who)
		}
	})

	t.Run("positive control: ID-token-only email provider stays valid", func(t *testing.T) {
		w, h, f := newCustomProvider(t,
			map[string]any{"email": "jane@example.com", "email_verified": true},
			func() map[string]any { return map[string]any{"name": "Jane"} },
		)
		ck, sid := loginViaOIDC(t, f, h)
		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleViewer {
			t.Fatalf("initial = %d %+v, want 200 viewer", code, who)
		}
		b := w.sessions.get(sid)
		b.checkMu.Lock()
		b.nextCheck = time.Now().Add(-time.Second)
		b.checkMu.Unlock()
		if code, who := callWhoami(t, h, ck); code != http.StatusOK || who.Role != api.RoleViewer {
			t.Fatalf("after revalidation with ID-token-only email = %d %+v, want 200 viewer", code, who)
		}
	})
}

// A one-time link issued by an API token must NOT stay valid if that token
// is deleted and recreated with the same name before the link is consumed.
func TestOneTimeLinkInvalidatedByTokenRotationBeforeUse(t *testing.T) {
	db, _, box := openTestSQLite(t)
	w, err := NewWeb(Config{
		URL:   "http://localhost",
		DB:    db,
		Box:   box,
		HTTP:  http.DefaultClient,
		Auth:  config.Auth{Session: config.Duration(time.Hour)},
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
	}), http.NotFoundHandler())

	useLinkCookie := func(address string) (*http.Cookie, int) {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		form := url.Values{"token": {u.Query().Get("token")}}.Encode()
		r := httptest.NewRequest("POST", "http://localhost/auth/link", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		for _, c := range rec.Result().Cookies() {
			if strings.HasPrefix(c.Name, sessionCookie) && c.Value != "" {
				return c, rec.Code
			}
		}
		return nil, rec.Code
	}

	// Create original admin token.
	t0 := time.Now().UTC().Add(-2 * time.Minute)
	if err := db.PutToken(t.Context(), &store.Token{
		Token: api.Token{ID: "tok_orig", Name: "admin", Role: api.RoleAdmin, CreatedAt: t0},
		Hash:  "hash-orig",
	}); err != nil {
		t.Fatal(err)
	}

	// Positive control: link issued by existing token works when token is unchanged.
	goodAddr, _, err := w.Link("token:admin")
	if err != nil {
		t.Fatal(err)
	}
	goodCK, goodCode := useLinkCookie(goodAddr)
	if goodCode != http.StatusSeeOther || goodCK == nil {
		t.Fatalf("positive control link use = %d, cookie=%v", goodCode, goodCK)
	}
	if code, who := callWhoami(t, h, goodCK); code != http.StatusOK || who.Role != api.RoleAdmin {
		t.Fatalf("positive control whoami = %d %+v, want 200 admin", code, who)
	}

	// Issue a link, then rotate (delete + recreate with same name) BEFORE the link is used.
	leakedAddr, _, err := w.Link("token:admin")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := db.DeleteToken(t.Context(), "tok_orig"); err != nil {
		t.Fatal(err)
	}
	if err := db.PutToken(t.Context(), &store.Token{
		Token: api.Token{ID: "tok_new", Name: "admin", Role: api.RoleAdmin, CreatedAt: time.Now().UTC()},
		Hash:  "hash-new",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)

	// Using the leaked link after rotation must NOT grant an active session.
	leakedCK, _ := useLinkCookie(leakedAddr)
	if leakedCK != nil {
		if code, who := callWhoami(t, h, leakedCK); code != http.StatusUnauthorized {
			t.Fatalf("leaked link after token rotation granted session: %d %+v, want 401", code, who)
		}
	}
}
