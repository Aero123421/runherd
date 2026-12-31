package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
)

func TestSees(t *testing.T) {
	for _, tt := range []struct {
		targets []string
		target  string
		want    bool
	}{
		{nil, "acme", true},
		{[]string{"acme"}, "acme", true},
		{[]string{"acme"}, "ACME/app", true},
		{[]string{"acme"}, "acmes/app", false},
		{[]string{"acme/app"}, "acme/app", true},
		{[]string{"acme/app"}, "acme/lib", false},
		{[]string{"acme/app"}, "acme", false},
		{[]string{""}, "acme", false},
	} {
		i := Identity{Role: api.RoleViewer, Targets: tt.targets}
		if got := i.Sees(tt.target); got != tt.want || i.CanFor(api.RoleViewer, tt.target) != tt.want || i.CanFor(api.RoleOperator, tt.target) {
			t.Errorf("%q sees %q: %v", tt.targets, tt.target, got)
		}
	}
}

func TestAssign(t *testing.T) {
	rules := []config.RoleRule{
		{Role: api.RoleOperator, Groups: []string{"ci"}, Targets: []string{"acme"}},
		{Role: api.RoleViewer, Users: []string{"Jane@Example.com"}},
		{Role: api.RoleOperator, Groups: []string{"more"}, Targets: []string{"me"}},
		{Role: api.RoleOperator, Groups: []string{"leads"}},
		{Role: api.RoleAdmin, Groups: []string{"lab"}, Targets: []string{"lab"}},
	}
	for _, tt := range []struct {
		email   string
		groups  []string
		role    api.Role
		targets []string
	}{
		{"", nil, "", nil},
		{"eve@example.com", []string{"CI", "ci "}, "", nil},
		{"jane@example.com", nil, api.RoleViewer, nil},
		{"jane@example.com", []string{"ci"}, api.RoleOperator, []string{"acme"}}, // the higher role, with its limits
		{"", []string{"more", "ci"}, api.RoleOperator, []string{"acme", "me"}},
		{"", []string{"ci", "leads"}, api.RoleOperator, nil},
		{"", []string{"leads", "lab"}, api.RoleAdmin, []string{"lab"}},
	} {
		role, targets, ok := assign(rules, tt.email, tt.groups)
		if role != tt.role || !slices.Equal(targets, tt.targets) || ok != (tt.role != "") {
			t.Errorf("%s %q = %s %q %v, want %s %q", tt.email, tt.groups, role, targets, ok, tt.role, tt.targets)
		}
	}
	// The long s folds to an s, but it is another mailbox.
	if _, _, ok := assign([]config.RoleRule{{Role: api.RoleAdmin, Users: []string{"boss@example.com"}}}, "bo\u017fs@example.com", nil); ok {
		t.Error("an address that only looks alike has a role")
	}
}

func TestLimiter(t *testing.T) {
	var l limiter
	tries := func(address string) (n int) {
		for l.allow(netip.MustParseAddr(address)) {
			n++
		}
		return n
	}
	if n := tries("192.0.2.1"); n < triesAtOnce || n > triesAtOnce+2 {
		t.Errorf("%d attempts at once", n)
	}
	if tries("192.0.2.2") == 0 {
		t.Error("another address has to wait too")
	}
	tries("2001:db8:1:2::1")
	if n := tries("2001:db8:1:2:ffff::1"); n > 2 {
		t.Errorf("%d more attempts from the same network", n)
	}
	if tries("2001:db8:1:3::1") == 0 {
		t.Error("another network has to wait too")
	}
	for i := range 2 * maxAddresses {
		l.allow(netip.MustParseAddr(fmt.Sprintf("10.%d.%d.%d", i>>16, i>>8&255, i&255)))
	}
	if len(l.addresses) > maxAddresses {
		t.Errorf("remembers %d addresses", len(l.addresses))
	}
}

func TestAddress(t *testing.T) {
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	corpProxy := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct {
		name      string
		trusted   []netip.Prefix
		remote    string
		forwarded string
		want      string
	}{
		{"direct", nil, "192.0.2.1:1234", "", "192.0.2.1"},
		{"untrusted remote xff", nil, "192.0.2.1:1234", "198.51.100.1", "192.0.2.1"},
		{"untrusted loopback ignores xff", nil, "127.0.0.1:1234", "198.51.100.1", "127.0.0.1"},
		{"untrusted ipv6 loopback ignores xff", nil, "[::1]:1234", "2001:db8::1", "::1"},
		{"trusted loopback empty xff", loopback, "127.0.0.1:1234", "", "127.0.0.1"},
		{"trusted loopback xff", loopback, "127.0.0.1:1234", "10.0.0.1, 198.51.100.1", "198.51.100.1"},
		{"trusted ipv6 loopback xff", loopback, "[::1]:1234", "2001:db8::1", "2001:db8::1"},
		{"trusted multi-hop peels trusted", corpProxy, "10.1.2.3:1234", "203.0.113.9, 198.51.100.1, 10.9.8.7", "198.51.100.1"},
		{"trusted bad xff", loopback, "127.0.0.1:1234", "unknown", "127.0.0.1"},
		{"mapped ipv4", nil, "[::ffff:192.0.2.1]:1234", "", "192.0.2.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &http.Request{RemoteAddr: tt.remote, Header: http.Header{}}
			if tt.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tt.forwarded)
			}
			if got := address(r, tt.trusted...).String(); got != tt.want {
				t.Errorf("%s for %q = %s, want %s", tt.remote, tt.forwarded, got, tt.want)
			}
		})
	}
}

func TestNewWeb(t *testing.T) {
	for address, want := range map[string]string{
		"https://ci.example.com": "https://ci.example.com", "https://ci.example.com/": "https://ci.example.com", "http://localhost:7480": "http://localhost:7480",
		"https://example.com/ci": "", "ci.example.com": "", "": "",
	} {
		w, err := NewWeb(Config{URL: address})
		if (err != nil) != (want == "") || err == nil && w.URL != want {
			t.Errorf("%q = %v", address, err)
		}
	}
}

// testWeb returns a way in without a database, and how many events it has sent to
// the audit log.
func testWeb(t *testing.T) (w *Web, audited *int) {
	t.Helper()
	audited = new(int)
	w, err := NewWeb(Config{
		URL: "http://localhost", HTTP: http.DefaultClient, Log: slog.New(slog.DiscardHandler),
		Audit: func(context.Context, Identity, string, string, map[string]any) error { *audited++; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return w, audited
}

func TestLinks(t *testing.T) {
	w, _ := testWeb(t)
	token := func() string {
		t.Helper()
		address, _, err := w.Link("local:root")
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(address)
		return u.Query().Get("token")
	}
	once := token()
	if l, ok := w.links.find(once, true); !ok || l.by != "local:root" {
		t.Errorf("a new link: %+v %v", l, ok)
	}
	if _, ok := w.links.find(once, true); ok {
		t.Error("a link works twice")
	}
	old := token()
	for key, l := range w.links.open {
		l.until = time.Now().Add(-time.Second)
		w.links.open[key] = l
	}
	if _, ok := w.links.find(old, true); ok {
		t.Error("a link works after its time")
	}
	for range maxLinks {
		token()
	}
	if _, _, err := w.Link("local:root"); err == nil {
		t.Error("there can be any number of links")
	}
}

// TestRefuse ensures one noisy address cannot fill the database or starve other
// addresses from recording refusal audit events.
func TestRefuse(t *testing.T) {
	w, audited := testWeb(t)
	for range 1000 {
		r := httptest.NewRequest("POST", "/auth/link", nil)
		r.RemoteAddr = "198.51.100.1:1234"
		rec := httptest.NewRecorder()
		w.refuse(rec, r, Identity{Name: "unknown"}, http.StatusForbidden, "why", text{en: "Not you."})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Not you.") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	if *audited != refusalAuditAtOnce {
		t.Errorf("single address recorded %d events, want %d", *audited, refusalAuditAtOnce)
	}
	// Another address still gets audited.
	r2 := httptest.NewRequest("POST", "/auth/link", nil)
	r2.RemoteAddr = "198.51.100.2:1234"
	w.refuse(httptest.NewRecorder(), r2, Identity{Name: "unknown"}, http.StatusForbidden, "why", text{en: "Not you."})
	if *audited != refusalAuditAtOnce+1 {
		t.Errorf("second address was starved: got %d events, want %d", *audited, refusalAuditAtOnce+1)
	}
	// Global cap still holds across many distinct addresses.
	for i := range 200 {
		ri := httptest.NewRequest("POST", "/auth/link", nil)
		ri.RemoteAddr = fmt.Sprintf("203.0.113.%d:1234", i%250)
		w.refuse(httptest.NewRecorder(), ri, Identity{Name: "unknown"}, http.StatusForbidden, "why", text{en: "Not you."})
	}
	if *audited < 100 || *audited > 105 {
		t.Errorf("global cap failed: %d events", *audited)
	}
}

// TestFlow comes back from the identity provider in time, too late, and with
// something that this server has not made.
func TestFlow(t *testing.T) {
	w, _ := testWeb(t)
	var err error
	if w.Box, err = secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		purpose string
		left    time.Duration
		want    bool
	}{{flowCookie, time.Minute, true}, {flowCookie, -time.Second, false}, {"something else", time.Minute, false}} {
		plain, err := json.Marshal(flow{State: "s", Until: time.Now().Add(tt.left)})
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := w.Box.Seal(tt.purpose, plain)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/auth/callback", nil)
		r.AddCookie(w.cookie(flowCookie, base64.RawURLEncoding.EncodeToString(sealed), http.SameSiteLaxMode, flowFor))
		if _, ok := w.flow(r); ok != tt.want {
			t.Errorf("%s with %v left: %v", tt.purpose, tt.left, ok)
		}
	}
}

// TestDiscover has a provider that does not always answer.
func TestDiscover(t *testing.T) {
	w, _ := testWeb(t)
	down, asked := true, 0
	p := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		asked++
		if down {
			http.Error(rw, "closed", http.StatusServiceUnavailable)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(rw, `{"issuer":"https://%s","authorization_endpoint":"https://%s/a","token_endpoint":"https://%s/t","jwks_uri":"https://%s/k"}`, r.Host, r.Host, r.Host, r.Host)
	}))
	defer p.Close()
	w.HTTP = p.Client()
	w.Auth.OIDC = &config.OIDC{Issuer: p.URL}
	for _, step := range []struct {
		name  string
		down  bool
		after time.Duration // since the step before
		ok    bool
		asked int // in total
	}{
		{"down from the start", true, 0, false, 1},
		{"at the same moment", true, 0, false, 1},
		{"up", false, time.Minute, true, 2},
		{"soon after", true, time.Minute, true, 2},
		{"down, but known", true, providerFor, true, 3},
		{"still down, throttled", true, 0, true, 3},
		{"still down, retried", true, time.Minute, true, 4},
		{"recovered", false, time.Minute, true, 5},
	} {
		down = step.down
		w.idp.at = w.idp.at.Add(-step.after)
		w.idp.failedAt = w.idp.failedAt.Add(-step.after)
		remote, err := w.discover(oidc.ClientContext(t.Context(), w.client()))
		if (err == nil && remote != nil) != step.ok || asked != step.asked {
			t.Errorf("%s: %v %v, asked %d times", step.name, remote, err, asked)
		}
	}
}

func TestLanguage(t *testing.T) {
	for _, c := range []struct {
		accept, cookie string
		want           bool
	}{
		{"", "", false},
		{"en-US,en;q=0.9,ja;q=0.8", "", false},
		{"ja,en;q=0.9", "", true},
		{"ja-JP", "", true},
		{"ja", "en", false},
		{"en", "ja", true},
		{"ja", "tlh", true},
	} {
		r := httptest.NewRequest("GET", "/auth/login", nil)
		r.Header.Set("Accept-Language", c.accept)
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: "runherd-lang", Value: c.cookie})
		}
		if japanese(r) != c.want {
			t.Errorf("Accept-Language %q with the cookie %q: not %v", c.accept, c.cookie, c.want)
		}
	}
}
