package cacheindex

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/cacheindex/cachetest"
)

func TestVerifyToken(t *testing.T) {
	t.Parallel()
	g, other := cachetest.NewGitHub(t), cachetest.NewKey(t)
	der, err := x509.MarshalPKIXPublicKey(&g.Key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	good := g.Token(t, nil)
	parts := strings.Split(good, ".")
	changed := strings.Split(g.Token(t, map[string]any{"repository_id": "1002"}), ".")
	in := func(d time.Duration) int64 { return time.Now().Add(d).Unix() }

	for name, tt := range map[string]struct {
		token string
		ok    bool
	}{
		"good":                         {good, true},
		"expired a moment ago":         {g.Token(t, map[string]any{"exp": in(-30 * time.Second)}), true},
		"expired":                      {g.Token(t, map[string]any{"exp": in(-2 * time.Minute)}), false},
		"never expires":                {g.Token(t, map[string]any{"exp": nil}), false},
		"not valid yet":                {g.Token(t, map[string]any{"nbf": in(time.Hour)}), false},
		"another issuer":               {g.Token(t, map[string]any{"iss": "https://token.actions.githubusercontent.com"}), false},
		"no issuer":                    {g.Token(t, map[string]any{"iss": nil}), false},
		"issuer with an enterprise":    {g.Token(t, map[string]any{"iss": g.Issuer() + "/octo-inc"}), true},
		"issuer with an empty name":    {g.Token(t, map[string]any{"iss": g.Issuer() + "/"}), false},
		"issuer with a path":           {g.Token(t, map[string]any{"iss": g.Issuer() + "/a/b"}), false},
		"issuer with a longer name":    {g.Token(t, map[string]any{"iss": g.Issuer() + "s"}), false},
		"empty":                        {"", false},
		"not a token":                  {"a.b.c", false},
		"another key with a known ID":  {cachetest.Sign(t, jose.RS256, jose.JSONWebKey{Key: other, KeyID: "one"}, g.Claims(nil), nil), false},
		"an unknown key":               {cachetest.Sign(t, jose.RS256, jose.JSONWebKey{Key: other, KeyID: "two"}, g.Claims(nil), nil), false},
		"brings its own key":           {cachetest.Sign(t, jose.RS256, other, g.Claims(nil), &jose.SignerOptions{EmbedJWK: true}), false},
		"content of another token":     {parts[0] + "." + changed[1] + "." + parts[2], false},
		"signature cut off":            {parts[0] + "." + parts[1] + ".", false},
		"another algorithm":            {cachetest.Sign(t, jose.RS512, jose.JSONWebKey{Key: g.Key, KeyID: "one"}, g.Claims(nil), nil), false},
		"alg none":                     {cachetest.Forge(t, map[string]any{"alg": "none", "kid": "one"}, g.Claims(nil), func(string) []byte { return nil }), false},
		"HS256 with the public key":    {cachetest.Forge(t, map[string]any{"alg": "HS256", "kid": "one"}, g.Claims(nil), cachetest.HS256(der)), false},
		"RS256, but made with an HMAC": {cachetest.Forge(t, map[string]any{"alg": "RS256", "kid": "one"}, g.Claims(nil), cachetest.HS256(der)), false},
		"no repository":                {g.Token(t, map[string]any{"repository_id": nil}), false},
		"empty repository":             {g.Token(t, map[string]any{"repository_id": ""}), false},
		"repository with a path":       {g.Token(t, map[string]any{"repository_id": "1001/../7"}), false},
		"no caches":                    {g.Token(t, map[string]any{"ac": nil}), false},
		"empty list of caches":         {g.Token(t, map[string]any{"ac": "[]"}), false},
		"broken list of caches":        {g.Token(t, map[string]any{"ac": "[{"}), false},
		"caches outside of a string":   {g.Token(t, map[string]any{"ac": []any{map[string]any{"Scope": "refs/heads/main", "Permission": 3}}}), false},
		"a cache without a name":       {g.Token(t, map[string]any{"ac": `[{"Permission":3}]`}), false},
	} {
		tokens := &Tokens{HTTP: g.Client()}
		got, err := tokens.Verify(t.Context(), g.Host, tt.token)
		if (err == nil) != tt.ok {
			t.Errorf("%s: %v", name, err)
		}
		if err == nil && got.RepositoryID != "1001" {
			t.Errorf("%s: %+v", name, got)
		}
		if err != nil && len(tt.token) > 20 && strings.Contains(err.Error(), tt.token[:20]) {
			t.Errorf("%s: the error quotes the token: %v", name, err)
		}
	}
}

func TestScopes(t *testing.T) {
	t.Parallel()
	g := cachetest.NewGitHub(t)
	tokens := &Tokens{HTTP: g.Client()}
	for ac, want := range map[string]struct {
		read  []string
		write string
	}{
		`[{"Scope":"refs/heads/main","Permission":3}]`: {[]string{"refs/heads/main"}, "refs/heads/main"},
		// A pull request reads its own cache first, then its base's, then the default branch's.
		`[{"Scope":"refs/heads/dev","Permission":1},{"Scope":"refs/pull/7/merge","Permission":3},{"Scope":"refs/heads/main","Permission":1}]`: {
			[]string{"refs/pull/7/merge", "refs/heads/dev", "refs/heads/main"}, "refs/pull/7/merge"},
		`[{"Scope":"refs/heads/main","Permission":1}]`:                                             {[]string{"refs/heads/main"}, ""},
		`[{"Scope":"refs/heads/main","Permission":2}]`:                                             {nil, "refs/heads/main"},
		`[{"Scope":"refs/heads/main","Permission":0}]`:                                             {nil, ""},
		`[{"Scope":"refs/heads/main","Permission":3},{"Scope":"refs/heads/other","Permission":3}]`: {[]string{"refs/heads/main", "refs/heads/other"}, ""},
	} {
		tok, err := tokens.Verify(t.Context(), g.Host, g.Token(t, map[string]any{"ac": ac}))
		if err != nil {
			t.Fatal(err)
		}
		if d := cmp.Diff(want.read, tok.Readable()); d != "" || tok.Writable() != want.write {
			t.Errorf("%s: writes %q, reads %s", ac, tok.Writable(), d)
		}
	}
}

func TestIssuers(t *testing.T) {
	for host, want := range map[string]string{
		"github.com":         "https://token.actions.githubusercontent.com",
		"octocorp.ghe.com":   "https://token.actions.octocorp.ghe.com",
		"ghe.com":            "https://ghe.com/_services/token",
		"github.example.com": "https://github.example.com/_services/token",
		"evilghe.com":        "https://evilghe.com/_services/token",
	} {
		if got := issuerOf(host); got != want {
			t.Errorf("%s: %s", host, got)
		}
	}
}

// TestKeys follows the keys through what can happen to them.
func TestKeys(t *testing.T) {
	t.Parallel()
	g, second := cachetest.NewGitHub(t), cachetest.NewKey(t)
	tokens := &Tokens{HTTP: g.Client()}
	first := g.Token(t, nil)
	next := cachetest.Sign(t, jose.RS256, jose.JSONWebKey{Key: second, KeyID: "two"}, g.Claims(nil), nil)
	misused := cachetest.Sign(t, jose.RS256, jose.JSONWebKey{Key: second, KeyID: "three"}, g.Claims(nil), nil)
	verify := func(token string) error {
		_, err := tokens.Verify(t.Context(), g.Host, token)
		return err
	}
	iss := tokens.issuer(g.Issuer())
	later := func(d time.Duration) { iss.tried = iss.tried.Add(-d) }
	older := func(d time.Duration) {
		set := *iss.keys.Load()
		set.at = set.at.Add(-d)
		iss.keys.Store(&set)
	}
	expect := func(what string, fetches int32, err error, want bool) {
		t.Helper()
		if (err == nil) != want || g.Fetched.Load() != fetches {
			t.Fatalf("%s: %v after %d fetches, want %d", what, err, g.Fetched.Load(), fetches)
		}
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := verify(first); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	expect("many at once", 1, nil, true)

	// Unknown keys, invented or new, are looked for every 30 seconds at most.
	for range 5 {
		expect("unknown key", 1, verify(next), false)
	}
	g.SetKeys(t, jose.JSONWebKey{Key: &g.Key.PublicKey, KeyID: "one"}, "nonsense", map[string]any{"kty": "new", "kid": "x"},
		jose.JSONWebKey{Key: &second.PublicKey, KeyID: "two"}, jose.JSONWebKey{Key: &second.PublicKey, KeyID: "three", Use: "enc"})
	expect("new key, too early", 1, verify(next), false)
	later(fetchEvery)
	expect("new key", 2, verify(next), true)
	expect("old key beside it", 2, verify(first), true)
	expect("a key for encryption", 2, verify(misused), false)

	// A key that GitHub gave up stops working within the hour.
	g.SetKeys(t, jose.JSONWebKey{Key: &second.PublicKey, KeyID: "two"})
	expect("given up, not noticed yet", 2, verify(first), true)
	older(keysFresh + time.Second) // the clock of Windows only moves every few milliseconds
	later(keysFresh)
	expect("given up", 3, verify(first), false)
	expect("the remaining key", 3, verify(next), true)

	// While GitHub cannot be reached, known keys are good for a day.
	g.Close()
	older(2 * keysFresh)
	later(2 * keysFresh)
	expect("out of reach", 3, verify(next), true)
	if err := verify(first); !errors.Is(err, ErrKeys) {
		t.Errorf("an unknown key while GitHub is out of reach: %v", err)
	}
	older(keysUsable)
	if err := verify(next); !errors.Is(err, ErrKeys) {
		t.Errorf("a key that nobody has confirmed for a day: %v", err)
	}
}

func TestKeysWithoutConfiguration(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]http.HandlerFunc{
		"missing": http.NotFound,
		"broken":  func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"unsafe": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"jwks_uri":"http://example.com/keys"}`))
		},
		"slow": func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := cachetest.NewGitHub(t)
			g.Answer.Store(&answer)
			tokens := &Tokens{HTTP: g.Client()}
			// Whoever asked first may leave: the keys are for everybody.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := tokens.Verify(ctx, g.Host, g.Token(t, nil)); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestKeysRejectsForeignJWKSAndRedirects(t *testing.T) {
	t.Parallel()

	t.Run("foreign_jwks_uri_falls_back_to_issuer", func(t *testing.T) {
		t.Parallel()
		g := cachetest.NewGitHub(t)
		var foreignHits atomic.Int32
		foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			foreignHits.Add(1)
			http.NotFound(w, r)
		}))
		defer foreign.Close()
		var answer http.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"jwks_uri":"` + foreign.URL + `/keys"}`))
		}
		g.Answer.Store(&answer)
		tokens := &Tokens{HTTP: g.Client()}
		if _, err := tokens.Verify(t.Context(), g.Host, g.Token(t, nil)); err != nil {
			t.Fatalf("expected fallback to issuer jwks, got %v", err)
		}
		if foreignHits.Load() != 0 {
			t.Fatalf("foreign jwks_uri was fetched %d times", foreignHits.Load())
		}
	})

	t.Run("userinfo_jwks_uri_falls_back_to_issuer", func(t *testing.T) {
		t.Parallel()
		g := cachetest.NewGitHub(t)
		var answer http.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"jwks_uri":"https://user:pass@` + g.Host + `/keys"}`))
		}
		g.Answer.Store(&answer)
		tokens := &Tokens{HTTP: g.Client()}
		if _, err := tokens.Verify(t.Context(), g.Host, g.Token(t, nil)); err != nil {
			t.Fatalf("expected fallback to issuer jwks, got %v", err)
		}
	})

	t.Run("cross_origin_redirect_refused", func(t *testing.T) {
		t.Parallel()
		var foreignHits atomic.Int32
		foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			foreignHits.Add(1)
			_, _ = w.Write([]byte(`{"keys":[]}`))
		}))
		defer foreign.Close()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, foreign.URL+"/keys", http.StatusFound)
		}))
		defer srv.Close()

		var out map[string]any
		err := getJSON(t.Context(), srv.Client(), srv.URL+"/.well-known/jwks", &out)
		if err == nil || foreignHits.Load() != 0 {
			t.Fatalf("cross-origin redirect allowed: hits=%d err=%v", foreignHits.Load(), err)
		}
	})

	t.Run("same_origin_https_redirect_allowed", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/jwks" {
				http.Redirect(w, r, "/real-jwks", http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`{"keys":[]}`))
		}))
		defer srv.Close()

		var out struct{ Keys []any }
		if err := getJSON(t.Context(), srv.Client(), srv.URL+"/.well-known/jwks", &out); err != nil {
			t.Fatalf("same-origin HTTPS redirect failed: %v", err)
		}
	})

	t.Run("non_https_and_userinfo_rejected", func(t *testing.T) {
		t.Parallel()
		var out map[string]any
		for _, raw := range []string{
			"http://example.com/.well-known/jwks",
			"https://user:pass@example.com/.well-known/jwks",
		} {
			if err := getJSON(t.Context(), http.DefaultClient, raw, &out); err == nil {
				t.Errorf("expected %q to be rejected", raw)
			}
		}
		if !validJWKSURL("https://TOKEN.EXAMPLE.COM:443/_services/token/.well-known/jwks", "https://token.example.com/_services/token") {
			t.Error("expected case-insensitive default-port same-origin URL to be valid")
		}
		if validJWKSURL("https://other.example.com/_services/token/.well-known/jwks", "https://token.example.com/_services/token") {
			t.Error("expected different host to be invalid")
		}
	})
}
