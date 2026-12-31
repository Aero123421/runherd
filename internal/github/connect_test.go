package github

import (
	"context"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/github/githubtest"
)

// browser follows GitHub's App manifest flow as a person's browser does, and
// returns the page it ends on.
type browser struct {
	*testing.T
	http   *http.Client
	github *githubtest.Server
}

func newBrowser(t *testing.T, g *githubtest.Server) *browser {
	c := *g.HTTP()
	c.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/installations/new") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return &browser{t, &c, g}
}

func (b *browser) read(resp *http.Response, err error) (int, string) {
	b.Helper()
	if err != nil {
		b.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.Fatal(err)
	}
	if to := resp.Header.Get("Location"); to != "" {
		return resp.StatusCode, to
	}
	return resp.StatusCode, string(body)
}

var (
	action   = regexp.MustCompile(`action="([^"]*)"`)
	manifest = regexp.MustCompile(`name="manifest" value="([^"]*)"`)
)

// connect runs Connect with a person who does what fn says with the page.
func (b *browser) connect(o ConnectOptions, fn func(page string)) (api.App, error) {
	ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
	defer cancel()
	o.Save = func(ctx context.Context, req api.ConnectGitHubRequest) (api.App, error) {
		made, err := Trade(ctx, req.URL, req.Code.Reveal(), b.http)
		if err == nil && (made.ID != 4711 || made.ClientID != githubtest.ClientID || made.PEM.Reveal() != string(b.github.KeyPEM)) {
			b.Errorf("%+v", made)
		}
		return api.App{Name: req.Name, URL: req.URL, Slug: made.Slug, InstallURL: made.HTMLURL + "/installations/new"}, err
	}
	done := make(chan struct{})
	o.Open = func(page string) {
		go func() {
			defer close(done)
			fn(page)
		}()
	}
	got, err := Connect(ctx, o)
	<-done
	return got, err
}

// submit opens the page and sends its form.
func (b *browser) submit(page string) (int, string) {
	b.Helper()
	status, body := b.read(b.http.Get(page))
	a, m := action.FindStringSubmatch(body), manifest.FindStringSubmatch(body)
	if status != http.StatusOK || a == nil || m == nil {
		b.Fatalf("%d %s", status, body)
	}
	return b.read(b.http.PostForm(html.UnescapeString(a[1]), url.Values{"manifest": {html.UnescapeString(m[1])}}))
}

func TestConnect(t *testing.T) {
	for _, c := range []struct {
		organization, name string
		wantName           string
		permissions        map[string]any
	}{
		{"acme", "", "runherd-acme", map[string]any{"organization_self_hosted_runners": "write", "metadata": "read"}},
		{"an-organization-with-quite-a-long-name", "", "runherd-an-organization-with-quite", map[string]any{"organization_self_hosted_runners": "write", "metadata": "read"}},
		{"", "mine <&\"'>", "mine <&\"'>", map[string]any{"administration": "write", "actions": "read", "metadata": "read"}},
	} {
		t.Run(c.wantName, func(t *testing.T) {
			g := githubtest.New(t)
			b := newBrowser(t, g)
			var out strings.Builder
			o := ConnectOptions{URL: g.URL + "/", Organization: c.organization, Name: c.name, Out: &out}
			got, err := b.connect(o, func(page string) {
				if status, to := b.submit(page); status != http.StatusSeeOther || to != g.URL+"/github-apps/runherd-test/installations/new" {
					t.Errorf("the browser ends with %d at %s", status, to)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.URL != g.URL || got.Slug != "runherd-test" || got.Name != c.name {
				t.Errorf("%+v", got)
			}
			if g.Manifest["name"] != c.wantName || g.Manifest["public"] != false || g.Manifest["url"] == "" {
				t.Errorf("%v", g.Manifest)
			}
			if p, _ := g.Manifest["default_permissions"].(map[string]any); !maps.Equal(p, c.permissions) {
				t.Errorf("permissions %v", p)
			}
			for _, unwanted := range []string{"hook_attributes", "default_events"} {
				if v, ok := g.Manifest[unwanted]; ok {
					t.Errorf("%s is %v", unwanted, v)
				}
			}
			if s := out.String(); !strings.Contains(s, "ssh -N -L ") || !strings.Contains(s, got.InstallURL) {
				t.Error(s)
			}
		})
	}
}

// The person comes back with nonsense, GitHub fails, and in the end it works.
func TestConnectSecondAttempt(t *testing.T) {
	g := githubtest.New(t)
	b := newBrowser(t, g)
	var out strings.Builder
	_, err := b.connect(ConnectOptions{URL: g.URL, Out: &out}, func(page string) {
		address, secret := page[:strings.LastIndex(page, "/")], page[strings.LastIndex(page, "/")+1:]
		for path, want := range map[string]int{
			"/": http.StatusNotFound, "/x" + secret: http.StatusNotFound,
			"/created?code=c0de": http.StatusForbidden, "/created?code=c0de&state=x": http.StatusForbidden,
			"/created?code=c0de&state=" + secret: http.StatusBadGateway, "/created?code=..%2F..%2F&state=" + secret: http.StatusBadGateway,
		} {
			if status, body := b.read(b.http.Get(address + path)); status != want || strings.Contains(body, secret) && want != http.StatusBadGateway {
				t.Errorf("%s: %d %s", path, status, body)
			}
		}
		g.Fail(func(r *http.Request) int {
			if strings.HasSuffix(r.URL.Path, "/conversions") {
				return http.StatusBadGateway
			}
			return 0
		})
		var last string // address of the browser
		b.http.CheckRedirect = func(r *http.Request, _ []*http.Request) error { last = r.URL.String(); return nil }
		if status, body := b.submit(page); status != http.StatusBadGateway || !strings.Contains(body, "made to fail") || !strings.Contains(body, "Reload this page") {
			t.Errorf("%d %s", status, body)
		}
		g.Fail(nil)
		b.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if status, to := b.read(b.http.Get(last)); status != http.StatusSeeOther || !strings.HasSuffix(to, "/installations/new") {
			t.Errorf("%d %s", status, to)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "not connected yet: GitHub answered 502: made to fail") {
		t.Error(s)
	}
}

func TestConnectGivesUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Connect(ctx, ConnectOptions{Open: func(string) {}, Out: io.Discard}); err == nil || !strings.Contains(err.Error(), "nobody") {
		t.Error(err)
	}
	for _, address := range []string{"http://github.com", "https://github.com/acme", "github.com", "https://me@github.com", "https://github.com?x=y", "https://"} {
		if _, err := Connect(t.Context(), ConnectOptions{URL: address, Out: io.Discard}); err == nil || !strings.Contains(err.Error(), "must be") {
			t.Errorf("%s: %v", address, err)
		}
	}
}
