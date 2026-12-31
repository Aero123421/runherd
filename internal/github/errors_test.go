package github

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/store"
)

// TestExplain lets GitHub's client fail in the ways it can, because its errors
// are only text.
func TestExplain(t *testing.T) {
	t.Parallel()
	g := githubtest.New(t)
	g.Install("acme", "Organization")
	g.Install("me", "User", "me/site")
	signer, err := KeySigner(githubtest.ClientID, g.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	s := &source{app: App{URL: g.URL, ClientID: githubtest.ClientID, Signer: signer}}
	installations, err := newREST(s.app, g.HTTP()).installations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const token, connection, service = "/registration-token", "/actions/runner-registration", "/_apis/runtime/runnerscalesets"
	message := func(s string) string {
		return `{"message": "` + s + `", "documentation_url": "https://docs.github.com"}`
	}
	exception := func(s string) string {
		return `{"$id": "1", "typeName": "GitHub.Actions.Some.Exception, GitHub.Actions", "message": "` + s + `"}`
	}
	for _, c := range []struct {
		target, path string
		status       int
		body         string
		want         []string
	}{
		{
			"acme", token, 403, message("Although you appear to have the correct authorization credentials, the `acme` organization has an IP allow list enabled, and your IP address is not permitted to access this resource."),
			[]string{"allow list of acme keeps this server out", g.URL + "/organizations/acme/settings/security ", "(GitHub says: Although you"},
		},
		{
			"acme", token, 403, message("Resource not accessible by integration"),
			[]string{`the organization permission "Self-hosted runners"`, g.URL + "/organizations/acme/settings/installations "},
		},
		{"me/site", token, 404, message("Not Found"), []string{`runners for me/site`, `the repository permission "Administration"`, g.URL + "/settings/installations (GitHub says: Not Found)"}},
		{"acme", token, 403, message("This installation has been suspended"), []string{"suspended for acme", g.URL + "/organizations/acme/settings/installations"}},
		{"acme", token, 401, message("A JSON web token could not be decoded"), []string{"does not accept the App's key", "clock"}},
		{"acme", connection, 403, message("Forbidden"), []string{`"Self-hosted runners"`, "(GitHub says: Forbidden)"}},
		{"me/site", service, 403, exception("Actions is disabled for this repository."), []string{"Check that Actions and self-hosted runners are enabled", g.URL + "/me/site/settings/actions (GitHub says: Actions is"}},
		{"acme", service, 400, exception("It is too long."), []string{"It is too long."}},
		{"acme", service, 409, exception(strings.Repeat("Too long. ", 100)), []string{"Too long. Too long.", " …"}},
		{"acme", service, 502, "<html>Bad Gateway</html>", []string{"has trouble at the moment and answers with status 502. This server"}},
		{"acme", service, 429, "", []string{"This ends by itself"}},
	} {
		target := &store.Target{Name: c.target, URL: g.URL + "/" + c.target}
		for _, i := range installations {
			if account, _, _ := strings.Cut(c.target, "/"); i.Account.Login == account {
				target.InstallationID = i.ID
			}
		}
		g.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, c.path) {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
			return true
		})
		s.clients = nil // the last one has its token already
		client, err := s.client(target, g.HTTP())
		if err != nil {
			t.Fatal(err)
		}
		ctx := scaleset.WithRequestRetry(t.Context(), func(c *scaleset.RetryConfig) { c.Max = 0 })
		_, err = client.GetRunnerScaleSet(ctx, 1, "linux")
		if err == nil {
			t.Errorf("%s %d: no error", c.path, c.status)
			continue
		}
		got := explain(err, target)
		for _, want := range c.want {
			if !strings.Contains(got, want) || len(got) > 700 || strings.Contains(got, "status code") {
				t.Errorf("%s %d: got %q\nwithout %q\nfrom %v", c.path, c.status, got, want, err)
			}
		}
	}

	g.Intercept(nil)
	target := &store.Target{Name: "acme", URL: "https://127.0.0.1:1/acme"}
	s = &source{app: App{URL: "https://127.0.0.1:1", ClientID: githubtest.ClientID, Signer: signer}}
	if _, err := newREST(s.app, g.HTTP()).installations(t.Context()); !strings.Contains(explain(err, target), "cannot be reached") {
		t.Errorf("no network: %q", explain(err, target))
	}
	foreign := httptest.NewUnstartedServer(http.NotFoundHandler())
	foreign.Config.ErrorLog = log.New(io.Discard, "", 0)
	foreign.StartTLS()
	defer foreign.Close()
	strict := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
	if _, err := newREST(App{URL: foreign.URL, ClientID: githubtest.ClientID, Signer: signer}, strict).installations(t.Context()); !strings.Contains(explain(err, target), "ca_file") {
		t.Errorf("a company's own certificate: %q", explain(err, target))
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	if _, err := newREST(s.app, g.HTTP()).installations(ctx); !strings.Contains(explain(err, target), "network, proxy and firewall") {
		t.Errorf("no answer: %q", explain(err, target))
	}
	one := func(message string) error {
		return errors.New(`request POST https://example.com/x failed(status="403 Forbidden"): unexpected status code: 403: Some.Exception: ` + message)
	}
	if got := explain(errors.Join(one("Actions is disabled."), one("And so on.")), target); !strings.HasSuffix(got, "(GitHub says: Actions is disabled.)") {
		t.Errorf("two at once: %q", got)
	}
	enterprise := &store.Target{Name: "enterprises/big", URL: g.URL + "/enterprises/big"}
	if got := explain(&Error{Status: 404, Message: "Not Found"}, enterprise); !strings.Contains(got, "Install it on the organizations") {
		t.Errorf("enterprise: %q", got)
	}
}
