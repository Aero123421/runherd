package server

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// uiProvider is an OpenID provider at which jane is always signed in. Tests
// change what it says.
type uiProvider struct {
	*httptest.Server
	t   *testing.T
	key *rsa.PrivateKey

	mu     sync.Mutex
	claims map[string]any // of the ID token, on top of the usual ones
	info   map[string]any // of the UserInfo answer
	signer *rsa.PrivateKey
	down   bool
	refuse string
	post   bool                  // wants the client's secret in the form
	codes  map[string]url.Values // the request that led to each code
}

var uiKeys = sync.OnceValue(func() (keys [2]*rsa.PrivateKey) {
	for i := range keys {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		keys[i] = k
	}
	return keys
})

func uiNewProvider(t *testing.T) *uiProvider {
	p := &uiProvider{t: t, key: uiKeys()[0], codes: map[string]url.Values{}}
	p.signer = p.key
	mux := http.NewServeMux()
	p.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.down {
			http.Error(w, "closed", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(p.Close)
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		says := map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
			"jwks_uri": p.URL + "/keys", "userinfo_endpoint": p.URL + "/userinfo", "id_token_signing_alg_values_supported": []string{"RS256"},
		}
		if p.post {
			says["token_endpoint_auth_methods_supported"] = []string{"private_key_jwt", "client_secret_post"}
		}
		answer(w, says)
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		enc := base64.RawURLEncoding.EncodeToString
		answer(w, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig", "n": enc(p.key.N.Bytes()), "e": enc(big.NewInt(int64(p.key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "runherd" || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
			!strings.Contains(q.Get("scope"), "openid") || q.Get("nonce") == "" || q.Get("state") == "" {
			t.Errorf("authorize: %v", q)
		}
		back := url.Values{"state": {q.Get("state")}}
		if p.refuse != "" {
			back.Set("error", p.refuse)
		} else {
			code := rand.Text()
			p.codes[code] = q
			back.Set("code", code)
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		q := p.codes[r.PostFormValue("code")]
		delete(p.codes, r.PostFormValue("code"))
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		id, secret, _ := r.BasicAuth()
		if p.post {
			id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
		}
		if q == nil || id != "runherd" || secret != "s3cret" || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || q.Get("redirect_uri") != r.PostFormValue("redirect_uri") {
			w.WriteHeader(http.StatusBadRequest)
			answer(w, map[string]any{"error": "invalid_grant"})
			return
		}
		claims := map[string]any{"iss": p.URL, "aud": "runherd", "sub": "u-1", "nonce": q.Get("nonce"), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
		for k, v := range p.claims {
			claims[k] = v
		}
		answer(w, map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": p.sign(claims)})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at" {
			t.Errorf("userinfo with %q", r.Header.Get("Authorization"))
		}
		answer(w, p.info)
	})
	return p
}

func (p *uiProvider) sign(claims map[string]any) string {
	b, err := json.Marshal(claims)
	if err != nil {
		p.t.Error(err)
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.signer, crypto.SHA256, sum[:])
	if err != nil {
		p.t.Error(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// setup makes a server use the provider.
func (p *uiProvider) setup(c *config.Server) {
	dir := p.t.TempDir()
	ca, secret := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "secret")
	adminCheck(p.t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.Certificate().Raw}), 0o600))
	adminCheck(p.t, os.WriteFile(secret, []byte("s3cret\n"), 0o600))
	c.CAFile = ca
	c.Auth.OIDC = &config.OIDC{Issuer: p.URL, ClientID: "runherd", ClientSecretFile: secret}
	c.Auth.Roles = []config.RoleRule{
		{Role: api.RoleViewer, Users: []string{"Jane@Example.com"}},
		{Role: api.RoleOperator, Groups: []string{"ci"}, Targets: []string{"acme"}},
		{Role: api.RoleOperator, Groups: []string{"more-ci"}, Targets: []string{"me/site"}},
		{Role: api.RoleAdmin, Groups: []string{"admins"}},
	}
}

func (p *uiProvider) say(claims, info map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.claims, p.info, p.signer, p.refuse, p.down = claims, info, p.key, "", false
}

// adminAddress finds an address that nobody listens on. No system gives ports as low
// as these to other programs that just want any.
func adminAddress(t *testing.T) string {
	t.Helper()
	for range 100 {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 20000+mrand.IntN(12000)))
		if err == nil {
			defer l.Close()
			return l.Addr().String()
		}
	}
	t.Fatal("no address is free")
	return ""
}

// uiOn turns the web interface on.
func uiOn(t *testing.T) func(*config.Server) {
	listen := adminAddress(t)
	return func(c *config.Server) { c.UI = config.UI{Listen: listen} }
}

// uiBrowser is a browser with cookies that has nothing open yet.
type uiBrowser struct {
	t    *testing.T
	http *http.Client
	base string
}

// uiOpen returns a new browser once the web interface answers.
func uiOpen(s *testServer, trust ...*x509.Certificate) *uiBrowser {
	s.t.Helper()
	jar, _ := cookiejar.New(nil)
	pool := x509.NewCertPool()
	for _, c := range trust {
		pool.AddCert(c)
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, ForceAttemptHTTP2: true}
	s.t.Cleanup(tr.CloseIdleConnections)
	b := &uiBrowser{t: s.t, http: &http.Client{Transport: tr, Jar: jar, Timeout: 30 * time.Second}, base: s.cfg.UI.URL}
	eventually(s.t, "the web interface", func() bool {
		resp, err := b.http.Get(b.base + "/auth/login")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil
	})
	return b
}

// send makes a request as a page of the interface would, unless edit changes it.
func (b *uiBrowser) send(method, path, body string, edit ...func(*http.Request)) (*http.Response, string) {
	b.t.Helper()
	r, err := http.NewRequestWithContext(b.t.Context(), method, b.base+path, strings.NewReader(body))
	adminCheck(b.t, err)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if strings.HasPrefix(path, "/auth/") {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, e := range edit {
		e(r)
	}
	resp, err := b.http.Do(r)
	adminCheck(b.t, err)
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	adminCheck(b.t, err)
	return resp, string(text)
}

// who asks the API who is signed in; the code when nobody is.
func (b *uiBrowser) who() (api.WhoAmI, int) {
	b.t.Helper()
	resp, text := b.send("GET", "/api/v1/whoami", "")
	var who api.WhoAmI
	if resp.StatusCode == http.StatusOK {
		adminCheck(b.t, json.Unmarshal([]byte(text), &who))
	}
	return who, resp.StatusCode
}

func (b *uiBrowser) cookies() []*http.Cookie {
	u, err := url.Parse(b.base)
	adminCheck(b.t, err)
	return b.http.Jar.Cookies(u)
}

func TestAdminSignIn(t *testing.T) {
	p := uiNewProvider(t)
	s := startServer(t, uiOn(t), p.setup)
	jane := map[string]any{"email": "jane@example.com", "email_verified": true, "groups": []string{"staff"}}
	with := func(more map[string]any) map[string]any {
		out := map[string]any{}
		for _, m := range []map[string]any{jane, more} {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	for name, tt := range map[string]struct {
		claims, info map[string]any
		before       func()
		want         api.WhoAmI // empty: turned away
		text         string     // that somebody sees who is turned away
		audit        string
	}{
		"by address": {claims: jane, want: api.WhoAmI{Name: "jane@example.com", Role: api.RoleViewer}, audit: `"role":"viewer"`},
		"verified as text": {claims: with(map[string]any{"email_verified": "true"}),
			want: api.WhoAmI{Name: "jane@example.com", Role: api.RoleViewer}},
		"the highest role wins": {claims: with(map[string]any{"groups": []string{"ci", "admins"}}),
			want: api.WhoAmI{Name: "jane@example.com", Role: api.RoleAdmin}},
		"targets add up": {claims: with(map[string]any{"groups": []string{"ci", "more-ci"}}),
			want: api.WhoAmI{Name: "jane@example.com", Role: api.RoleOperator, Targets: []string{"acme", "me/site"}}},
		"one group": {claims: map[string]any{"groups": "ci", "preferred_username": "jane"},
			want: api.WhoAmI{Name: "jane (u-1)", Role: api.RoleOperator, Targets: []string{"acme"}}},
		"userinfo": {claims: map[string]any{}, info: map[string]any{"sub": "u-1", "email": "jane@example.com", "email_verified": true, "groups": []string{"admins"}},
			want: api.WhoAmI{Name: "jane@example.com", Role: api.RoleAdmin}},
		"userinfo does not verify the token's address": {claims: map[string]any{"email": "jane@example.com"},
			info: map[string]any{"sub": "u-1", "email": "eve@example.com", "email_verified": true}, text: "does not say that it is verified"},
		"userinfo about somebody else": {claims: map[string]any{}, info: map[string]any{"sub": "u-2", "email": "jane@example.com", "email_verified": true},
			text: "nobody has given you a role"},
		"not verified": {claims: with(map[string]any{"email_verified": false, "preferred_username": "boss\u202e\n"}),
			text: "You are boss   (u-1) at", audit: "boss   (u-1) signin.refused"},
		"nobody we know": {claims: with(map[string]any{"email": "eve@example.com"}),
			text: "nobody has given you a role", audit: `eve@example.com signin.refused  {"address":"127.0.0.1","why":"no role"}`},
		"looks alike": {claims: with(map[string]any{"email": "jane@example.com", "groups": []string{"Admins", "admins "}}),
			want: api.WhoAmI{Name: "jane@example.com", Role: api.RoleViewer}},
		"another nonce":    {claims: with(map[string]any{"nonce": "x"}), text: "did not confirm who you are", audit: "unknown signin.refused"},
		"another audience": {claims: with(map[string]any{"aud": "wiki"}), text: "did not confirm who you are"},
		"another issuer":   {claims: with(map[string]any{"iss": "https://example.com"}), text: "did not confirm who you are"},
		"too old":          {claims: with(map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}), text: "did not confirm who you are"},
		"forged signature": {claims: jane, before: func() { p.signer = uiKeys()[1] }, text: "did not confirm who you are"},
		"turned away there": {claims: jane, before: func() { p.refuse = "access_denied" }, text: "did not let you in: access_denied",
			audit: `"why":"access_denied"`},
	} {
		t.Run(name, func(t *testing.T) {
			p.say(tt.claims, tt.info)
			if tt.before != nil {
				tt.before()
			}
			b := uiOpen(s, p.Certificate())
			resp, text := b.send("GET", "/auth/start", "")
			who, _ := b.who()
			if who.Name != tt.want.Name || who.Role != tt.want.Role || !slices.Equal(who.Targets, tt.want.Targets) {
				t.Errorf("signed in as %+v, want %+v; saw %d %s", who, tt.want, resp.StatusCode, text)
			}
			if tt.text != "" && (resp.StatusCode != http.StatusForbidden || !strings.Contains(text, tt.text)) {
				t.Errorf("saw %d %s, want %q", resp.StatusCode, text, tt.text)
			}
			if trail := adminTrail(t, s); !strings.Contains(trail[len(trail)-1], tt.audit) || strings.Contains(strings.Join(trail, ""), "s3cret") {
				t.Errorf("audit = %q", trail[len(trail)-1])
			}
		})
	}
}

// TestAdminSignInFlow tries to come back from the provider in wrong ways.
func TestAdminSignInFlow(t *testing.T) {
	p := uiNewProvider(t)
	p.say(map[string]any{"email": "jane@example.com", "email_verified": true}, nil)
	p.down = true
	s := startServer(t, uiOn(t), p.setup)
	b := uiOpen(s, p.Certificate())
	if resp, text := b.send("GET", "/auth/start", ""); resp.StatusCode != http.StatusBadGateway || !strings.Contains(text, "cannot be asked right now") {
		t.Errorf("while the provider is down: %d %s", resp.StatusCode, text)
	}
	p.mu.Lock()
	p.down = false
	p.mu.Unlock()

	// Follow the redirects by hand to see each step.
	b.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var resp *http.Response
	eventually(t, "the provider", func() bool {
		resp, _ = b.send("GET", "/auth/start", "")
		// Discovery briefly caches provider failures. Avoid exhausting the
		// sign-in burst while the failed response is still cached.
		if resp.StatusCode == http.StatusBadGateway {
			time.Sleep(100 * time.Millisecond)
		}
		return resp.StatusCode == http.StatusSeeOther
	})
	c := resp.Cookies()[0]
	if !strings.HasPrefix(c.Name, "runherd-signin-") || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
		t.Errorf("cookie = %v", c)
	}
	atProvider, err := b.http.Get(resp.Header.Get("Location"))
	adminCheck(t, err)
	atProvider.Body.Close()
	back := strings.TrimPrefix(atProvider.Header.Get("Location"), b.base)

	// Somebody else's browser cannot finish it, nor can this one with other values.
	if resp, _ := uiOpen(s).send("GET", back, ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("in another browser: %d", resp.StatusCode)
	}
	if resp, _ := b.send("GET", strings.Replace(back, "state=", "state=x", 1), "", func(r *http.Request) {}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("with another state: %d", resp.StatusCode)
	}
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("whoami = %d", code)
	}
	// That has used up the cookie, so it starts again, and then works once.
	resp, _ = b.send("GET", "/auth/start", "")
	atProvider, err = b.http.Get(resp.Header.Get("Location"))
	adminCheck(t, err)
	atProvider.Body.Close()
	back = strings.TrimPrefix(atProvider.Header.Get("Location"), b.base)
	resp, _ = b.send("GET", back, "", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	i := slices.IndexFunc(resp.Cookies(), func(c *http.Cookie) bool { return !strings.Contains(c.Name, "signin") })
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" || i < 0 {
		t.Fatalf("back again: %d %v", resp.StatusCode, resp.Header)
	}
	if c := resp.Cookies()[i]; !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Secure || c.MaxAge != 0 || c.Path != "/" || c.Domain != "" {
		t.Errorf("session cookie = %v", c)
	}
	if who, _ := b.who(); who.Name != "jane@example.com" {
		t.Errorf("whoami = %+v", who)
	}
	if resp, _ := b.send("GET", back, ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("the same answer again: %d", resp.StatusCode)
	}
	// The cookie belongs to ui.url, so that is where it starts.
	if resp, _ := b.send("GET", "/auth/start", "", func(r *http.Request) { r.Host = "127.0.0.1" }); resp.Header.Get("Location") != b.base+"/auth/start?here" {
		t.Errorf("under another name: %v", resp.Header)
	}
}

var uiToken = regexp.MustCompile(`name="token" value="([^"]+)"`)

// uiLink gets a one-time link from the API and returns its path.
func uiLink(s *testServer, c *httpjson.Client) string {
	s.t.Helper()
	var out api.LoginLinkResponse
	_, err := c.Do(s.t.Context(), "POST", "/api/v1/login-link", nil, &out)
	adminCheck(s.t, err)
	if left := time.Until(out.ExpiresAt); left < 4*time.Minute || left > 5*time.Minute {
		s.t.Errorf("the link is good for %v", left)
	}
	path, ok := strings.CutPrefix(out.URL.Reveal(), s.cfg.UI.URL)
	if !ok {
		s.t.Errorf("link = %s", out.URL.Reveal())
	}
	return path
}

// use opens a link and presses the button.
func (b *uiBrowser) use(link string) (*http.Response, string) {
	b.t.Helper()
	resp, text := b.send("GET", link, "")
	found := uiToken.FindStringSubmatch(text)
	if found == nil {
		return resp, text
	}
	return b.send("POST", "/auth/link", url.Values{"token": {found[1]}}.Encode())
}

func TestAdminLoginLink(t *testing.T) {
	s := startServer(t, uiOn(t))
	admin := s.person(api.RoleAdmin)
	link := uiLink(s, admin)
	b := uiOpen(s)
	for range 3 { // a preview does not use it up
		if resp, text := b.send("GET", link, ""); resp.StatusCode != http.StatusOK || !strings.Contains(text, "signs you in as token:admin") {
			t.Fatalf("the page: %d %s", resp.StatusCode, text)
		}
	}
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("signed in without a click: %d", code)
	}
	b.use(link)
	if who, _ := b.who(); who.Name != "token:admin" || who.Role != api.RoleAdmin {
		t.Errorf("whoami = %+v", who)
	}
	other := uiOpen(s)
	if resp, _ := other.use(link); resp.StatusCode != http.StatusNotFound {
		t.Errorf("the second use: %d", resp.StatusCode)
	}
	if resp, text := other.send("POST", "/auth/link", "token=wrong"); resp.StatusCode != http.StatusForbidden || !strings.Contains(text, "does not work any more") {
		t.Errorf("a wrong token: %d %s", resp.StatusCode, text)
	}
	if err := adminDo(t, s.person(api.RoleOperator), "POST", "login-link", nil); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Errorf("an operator makes a link: %v", err)
	}

	// The session does work, and signing out ends it for good.
	if resp, text := b.send("POST", "/api/v1/pause", `{"reason":"from the browser"}`); resp.StatusCode != http.StatusNoContent {
		t.Errorf("pause: %d %s", resp.StatusCode, text)
	}
	stolen := b.cookies()
	if resp, _ := b.send("POST", "/auth/logout", ""); resp.Request.URL.Path != "/auth/login" {
		t.Errorf("after signing out: %v", resp.Request.URL)
	}
	u, _ := url.Parse(b.base)
	b.http.Jar.SetCookies(u, stolen)
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("the old cookie still works: %d", code)
	}
	want := []string{
		`token:admin link.create  {}`,
		`token:admin signin  {"address":"127.0.0.1","with":"link"}`,
		`unknown signin.refused  {"address":"127.0.0.1","why":"a sign-in link that is not valid"}`,
		`token:admin pause  {"reason":"from the browser"}`,
		`token:admin signout  {}`,
	}
	if got := adminTrail(t, s); !slices.Equal(got, want) {
		t.Errorf("audit = %q", got)
	}

	// Without the token, nothing that was made with it counts: neither a session
	// nor a link that is still open. A new token of that name changes nothing.
	b.use(uiLink(s, admin))
	if _, code := b.who(); code != http.StatusOK {
		t.Fatalf("whoami = %d", code)
	}
	open := uiLink(s, admin)
	adminCheck(t, adminDo(t, admin, "DELETE", "tokens/admin", nil))
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("the token is gone, but its session works: %d", code)
	}
	other.use(open)
	if _, code := other.who(); code != http.StatusUnauthorized {
		t.Errorf("the token is gone, but its link works: %d", code)
	}
	adminCheck(t, s.db.PutToken(t.Context(), &store.Token{Token: api.Token{ID: "tok_new", Name: "admin", Role: api.RoleAdmin, CreatedAt: time.Now()}, Hash: "x"}))
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("another token brought the session back: %d", code)
	}
}

func TestAdminSession(t *testing.T) {
	data := t.TempDir()
	p := uiNewProvider(t)
	p.post = true
	p.say(map[string]any{"email": "jane@example.com", "email_verified": true, "groups": []string{"ci"}}, nil)
	listen := uiOn(t)
	here := func(c *config.Server) { c.DataDir = data; listen(c); p.setup(c) }
	var cookies []*http.Cookie
	t.Run("before", func(t *testing.T) {
		s := startServer(t, here)
		b := uiOpen(s, p.Certificate())
		b.send("GET", "/auth/start", "")
		if who, _ := b.who(); who.Role != api.RoleOperator {
			t.Fatalf("whoami = %+v", who)
		}
		cookies = b.cookies()
	})
	// Each restart uses the same session. Losing the last role revokes it,
	// even if the user is subsequently granted a role again.
	for _, step := range []struct {
		name, user string
		role       api.Role
		code       int
	}{
		{"now admin", "jane@example.com", api.RoleAdmin, http.StatusOK},
		{"access revoked", "eve@example.com", "", http.StatusUnauthorized},
		{"access restored requires sign-in", "jane@example.com", "", http.StatusUnauthorized},
	} {
		t.Run(step.name, func(t *testing.T) {
			s := startServer(t, here, func(c *config.Server) {
				c.Auth.Roles = []config.RoleRule{{Role: api.RoleAdmin, Users: []string{step.user}}}
			})
			b := uiOpen(s)
			u, _ := url.Parse(b.base)
			b.http.Jar.SetCookies(u, cookies)
			if who, code := b.who(); who.Role != step.role || code != step.code {
				t.Errorf("whoami = %+v, %d", who, code)
			}
		})
	}

	s := startServer(t, here)
	key := func(b *uiBrowser) string {
		i := slices.IndexFunc(b.cookies(), func(c *http.Cookie) bool { return !strings.Contains(c.Name, "signin") })
		return secrets.Hash(b.cookies()[i].Value)
	}
	change := func(b *uiBrowser, fn func(*store.Session)) {
		t.Helper()
		row, err := s.db.Session(t.Context(), key(b))
		adminCheck(t, err)
		fn(row)
		adminCheck(t, s.db.PutSession(t.Context(), row))
	}
	seen := func(b *uiBrowser) time.Duration {
		row, err := s.db.Session(t.Context(), key(b))
		adminCheck(t, err)
		return time.Since(row.SeenAt)
	}
	signedIn := func() *uiBrowser {
		b := uiOpen(s, p.Certificate())
		if resp, text := b.send("GET", "/auth/start", ""); resp.StatusCode != http.StatusOK {
			t.Fatalf("nobody can sign in: %d %s", resp.StatusCode, text)
		}
		return b
	}
	b := signedIn()
	change(b, func(row *store.Session) {
		if left := time.Until(row.ExpiresAt); left < 11*time.Hour || left > 12*time.Hour {
			t.Errorf("the session ends in %v", left)
		}
		row.SeenAt = time.Now().Add(-59 * time.Minute)
	})
	// What the page does by itself does not keep it alive, what people do does.
	b.send("GET", "/api/v1/whoami", "", func(r *http.Request) { r.Header.Set("X-Runherd-Background", "1") })
	if d := seen(b); d < 58*time.Minute {
		t.Errorf("a request of the page itself counts: %v", d)
	}
	b.who()
	if d := seen(b); d > time.Minute {
		t.Errorf("a request does not count: %v", d)
	}
	change(b, func(row *store.Session) { row.SeenAt = time.Now().Add(-61 * time.Minute) })
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("after an idle hour: %d", code)
	}
	b = signedIn()
	change(b, func(row *store.Session) { row.ExpiresAt = time.Now().Add(-time.Second) })
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("after the end: %d", code)
	}
}

// TestAdminBrowser is about what other web sites can make a browser do.
func TestAdminBrowser(t *testing.T) {
	proxy, err := config.ParseNetwork("127.0.0.1")
	adminCheck(t, err)
	s := startServer(t, uiOn(t), func(c *config.Server) {
		c.Auth.TrustedProxies = []config.Network{proxy}
	})
	admin := s.person(api.RoleAdmin)
	b := uiOpen(s)
	b.use(uiLink(s, admin))
	header := func(k, v string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Del("Sec-Fetch-Site")
			if k != "" {
				r.Header.Set(k, v)
			}
		}
	}
	host := func(name string) func(*http.Request) { return func(r *http.Request) { r.Host = name } }
	port := s.cfg.UI.Listen[strings.LastIndex(s.cfg.UI.Listen, ":"):]
	for _, tt := range []struct {
		name, method, path string
		edit               func(*http.Request)
		want               int
	}{
		{"own page", "POST", "/api/v1/resume", header("Sec-Fetch-Site", "same-origin"), 204},
		{"own page without the new header", "POST", "/api/v1/resume", header("Origin", b.base), 204},
		{"another site", "POST", "/api/v1/resume", header("Sec-Fetch-Site", "cross-site"), 403},
		{"another port", "POST", "/api/v1/resume", header("Sec-Fetch-Site", "same-site"), 403},
		{"another port, old browser", "POST", "/api/v1/resume", header("Origin", "http://localhost:1"), 403},
		{"a sandboxed frame", "POST", "/api/v1/resume", header("Origin", "null"), 403},
		{"another site deletes", "DELETE", "/api/v1/tokens/admin", header("Origin", "https://example.com"), 403},
		{"another site signs out", "POST", "/auth/logout", header("Origin", "https://example.com"), 403},
		{"another site signs in", "POST", "/auth/link", header("Origin", "https://example.com"), 403},
		{"another name", "GET", "/api/v1/whoami", host("example.com"), 421},
		{"another name for this port", "GET", "/", host("rebind.example.com" + port), 421},
		{"a name that starts alike", "GET", "/", host("localhost.example.com"), 421},
		{"no name", "GET", "/", host("192.0.2.1"), 421},
		// These are fine, but the cookie belongs to localhost.
		{"loopback", "GET", "/api/v1/whoami", host("127.0.0.1" + port), 401},
		{"loopback v6", "GET", "/api/v1/whoami", host("[::1]" + port), 401},
		{"machines", "POST", "/agent/v1/enroll", nil, 404},
		{"machines, with dots", "POST", "/api/v1/%2e%2e/%2e%2e/agent/v1/enroll", nil, 404},
		{"health", "GET", "/healthz", nil, 200},
		{"nothing", "GET", "/api/v1/none", nil, 404},
		// What would outlast the session is only for the command line.
		{"a token", "POST", "/api/v1/tokens", nil, 403},
		{"a token, spelled oddly", "POST", "/api//v1/%74okens", nil, 403},
		{"a way in for a machine", "POST", "/api/v1/join", nil, 403},
		{"a link", "POST", "/api/v1/login-link", nil, 403},
		{"keys for the cache", "GET", "/api/v1/gitlab/cache", nil, 403},
		{"a shell", "GET", "/api/v1/gitlab/instances/ins-1/ssh", nil, 403},
		{"the tokens there are", "GET", "/api/v1/tokens", nil, 200},
	} {
		var edit []func(*http.Request)
		if tt.edit != nil {
			edit = append(edit, tt.edit)
		}
		resp, text := b.send(tt.method, tt.path, "", edit...)
		if resp.StatusCode != tt.want {
			t.Errorf("%s: %d, want %d: %s", tt.name, resp.StatusCode, tt.want, text)
		}
		h := resp.Header
		if !strings.HasPrefix(h.Get("Content-Security-Policy"), "default-src 'none'; script-src 'self'; ") || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Referrer-Policy") != "no-referrer" || h.Get("Strict-Transport-Security") != "" || len(h.Values("Access-Control-Allow-Origin")) != 0 {
			t.Errorf("%s: headers %v", tt.name, h)
		}
		if strings.HasPrefix(resp.Request.URL.Path, "/api/") && h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: an answer that may be kept: %v", tt.name, h)
		}
	}

	// A token belongs to a program. Here it opens nothing.
	fresh := uiOpen(s)
	resp, _ := fresh.send("GET", "/api/v1/whoami", "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+admin.Token.Reveal()) })
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a token at the web interface: %d", resp.StatusCode)
	}
	// Signed in, it changes nothing.
	resp, text := b.send("GET", "/api/v1/whoami", "", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+s.person(api.RoleViewer).Token.Reveal())
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(text, `"role":"admin"`) {
		t.Errorf("with a token: %d %s", resp.StatusCode, text)
	}
	if resp, text := fresh.send("GET", "/", ""); resp.StatusCode != http.StatusOK || !strings.Contains(text, "<") {
		t.Errorf("the files: %d %s", resp.StatusCode, text)
	}

	// Whoever tries again and again has to wait, but not everybody else.
	try := func(from string) int {
		resp, _ := fresh.send("POST", "/auth/link", "token=x", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "192.0.2.9, "+from) })
		return resp.StatusCode
	}
	codes := map[int]int{}
	for range 40 {
		codes[try("198.51.100.7")]++
	}
	if codes[http.StatusForbidden] < 30 || codes[http.StatusTooManyRequests] < 5 {
		t.Errorf("40 attempts: %v", codes)
	}
	if code := try("198.51.100.8"); code != http.StatusForbidden {
		t.Errorf("another address: %d", code)
	}
}

func TestAdminHTTPS(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	put := func(name string, until time.Time) *x509.Certificate {
		c := uiCert(t, name, until)
		adminCheck(t, os.WriteFile(cert, c.cert, 0o600))
		adminCheck(t, os.WriteFile(key, c.key, 0o600))
		return c.leaf
	}
	first := put("localhost", time.Now().Add(24*time.Hour))
	on := uiOn(t)
	s := startServer(t, func(c *config.Server) {
		on(c)
		c.UI.Cert, c.UI.Key = cert, key
	})
	s.cfg.UI.URL = s.admin.web.URL // the default does not know about the certificate
	b := uiOpen(s, first)
	b.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, _ := b.use(uiLink(s, s.person(api.RoleAdmin)))
	if len(resp.Cookies()) != 1 {
		t.Fatalf("cookies = %v", resp.Cookies())
	}
	if c := resp.Cookies()[0]; c.Name != "__Host-runherd" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
		t.Errorf("cookie = %v", c)
	}
	if resp.Header.Get("Strict-Transport-Security") != "max-age=31536000" || resp.ProtoMajor != 2 {
		t.Errorf("%s with headers %v", resp.Proto, resp.Header)
	}
	if who, _ := b.who(); who.Role != api.RoleAdmin {
		t.Errorf("whoami = %+v", who)
	}
	problem := func() string {
		for _, p := range adminGet[api.Overview](t, s.person(api.RoleViewer), "overview").Problems {
			if p.Subject == "web interface" {
				return p.Message
			}
		}
		return ""
	}
	if got := problem(); !strings.HasPrefix(got, "The certificate ends on ") {
		t.Errorf("a certificate that is about to end: %q", got)
	}

	// A renewal needs no restart, and half of one breaks nothing.
	adminCheck(t, os.WriteFile(cert, []byte("half"), 0o600))
	eventually(t, "the problem", func() bool { return strings.Contains(problem(), "cannot be used") })
	if _, code := uiOpen(s, first).who(); code != http.StatusUnauthorized {
		t.Errorf("in the middle of a renewal: %d", code)
	}
	second := put("localhost", time.Now().Add(90*24*time.Hour))
	uiOpen(s, second) // waits until the new one is in use
	eventually(t, "no problem", func() bool { return problem() == "" })
	put("example.com", time.Now().Add(90*24*time.Hour))
	eventually(t, "the wrong name", func() bool { return strings.Contains(problem(), "is not made for the name in ui.url") })
}

type uiPair struct {
	cert, key []byte
	leaf      *x509.Certificate
}

// uiCert makes a certificate that signs itself.
func uiCert(t *testing.T, name string, until time.Time) uiPair {
	t.Helper()
	k := uiKeys()[0]
	c := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: until, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, c, c, k.Public(), k)
	adminCheck(t, err)
	leaf, err := x509.ParseCertificate(der)
	adminCheck(t, err)
	b, err := x509.MarshalPKCS8PrivateKey(k)
	adminCheck(t, err)
	return uiPair{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}), leaf}
}

// TestAdminPortTaken has something else on the address of the web interface.
func TestAdminPortTaken(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	adminCheck(t, err)
	defer l.Close()
	s := startServer(t, func(c *config.Server) { c.UI.Listen = l.Addr().String() })
	c := s.person(api.RoleViewer)
	broken := func() bool {
		return slices.ContainsFunc(adminGet[api.Overview](t, c, "overview").Problems, func(p api.Problem) bool { return p.Subject == "web interface" })
	}
	eventually(t, "the problem", broken)
	l.Close()
	eventually(t, "the web interface", func() bool { return !broken() })
	uiOpen(s)
}

// TestAdminClock talks to a GitHub whose clock differs.
func TestAdminClock(t *testing.T) {
	var ahead time.Duration
	var mu sync.Mutex
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Date", time.Now().Add(ahead).UTC().Format(http.TimeFormat))
	}))
	defer remote.Close()
	s := startServer(t)
	github := &http.Client{Transport: s.admin.outside.watch(http.DefaultTransport)}
	ask := func(n int, by time.Duration) (out []string) {
		mu.Lock()
		ahead = by
		mu.Unlock()
		for range n {
			r, err := http.NewRequestWithContext(context.Background(), "GET", remote.URL, nil)
			adminCheck(t, err)
			resp, err := github.Do(r)
			adminCheck(t, err)
			resp.Body.Close()
		}
		for _, p := range s.admin.outside.problems() {
			out = append(out, p.Message)
		}
		return out
	}
	if got := ask(5, 10*time.Second); len(got) != 0 {
		t.Errorf("a small difference: %q", got)
	}
	if got := ask(2, time.Hour); len(got) != 0 {
		t.Errorf("two odd answers: %q", got)
	}
	if got := ask(1, time.Hour); len(got) != 1 || !strings.Contains(got[0], "h0m0s behind of GitHub's") && !strings.Contains(got[0], "59m59s behind of GitHub's") {
		t.Errorf("an hour behind: %q", got)
	}
	if got := ask(1, 0); len(got) != 0 {
		t.Errorf("all is well again: %q", got)
	}
}
