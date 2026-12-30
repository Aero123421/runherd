package server

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/github/githubtest"
	"runherd/internal/httpjson"
)

// appsStart starts a server that trusts the fake GitHub.
func appsStart(t *testing.T, edit ...func(*config.Server)) (*testServer, *githubtest.Server) {
	t.Helper()
	g := githubtest.New(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, g.CAPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	return startServer(t, append(edit, func(c *config.Server) { c.CAFile = ca })...), g
}

func TestApps(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key.pem")
	s, g := appsStart(t, func(c *config.Server) {
		c.GitHub = []config.GitHub{
			{Name: "in-file", URL: "https://github.example", ClientID: "Iv1.file", PrivateKeyFile: key},
			{Name: "ours", Policy: config.Policy{Labels: []string{"runherd-linux"}}},
		}
	})
	g.Install("acme", "Organization")
	admin := s.person(api.RoleAdmin)
	ask := func(method, path string, in, out any) error {
		t.Helper()
		_, err := admin.Do(t.Context(), method, path, in, out)
		return err
	}
	list := func() (names []string) {
		t.Helper()
		var apps []api.App
		if err := ask("GET", "/api/v1/apps", nil, &apps); err != nil {
			t.Fatal(err)
		}
		for _, a := range apps {
			names = append(names, a.Name)
			if (a.ID == "") != (a.Name == "in-file") || a.ClientID == "" || a.URL == "" {
				t.Errorf("%+v", a)
			}
		}
		return names
	}
	if got := list(); !slices.Equal(got, []string{"in-file"}) {
		t.Error(got)
	}

	good := api.ConnectGitHubRequest{Name: "ours", URL: g.URL + "/", ClientID: githubtest.ClientID, PrivateKey: api.Secret(g.KeyPEM)}
	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator, api.RoleGitLab} {
		p := s.person(role)
		for method, path := range map[string]string{"GET": "/api/v1/apps", "POST": "/api/v1/apps", "DELETE": "/api/v1/apps/x"} {
			if _, err := p.Do(t.Context(), method, path, good, nil); !httpjson.IsCode(err, api.CodeForbidden) {
				t.Errorf("%s %s as %s: %v", method, path, role, err)
			}
		}
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(other)})
	for name, c := range map[string]struct {
		edit       func(*api.ConnectGitHubRequest)
		code, want string
	}{
		"no name":      {func(r *api.ConnectGitHubRequest) { r.Name = " " }, api.CodeBadRequest, "needs a name"},
		"no client ID": {func(r *api.ConnectGitHubRequest) { r.ClientID = "" }, api.CodeBadRequest, "client ID"},
		"bad address":  {func(r *api.ConnectGitHubRequest) { r.URL = g.URL + "/acme" }, api.CodeBadRequest, "must be https://github.com or"},
		"no key":       {func(r *api.ConnectGitHubRequest) { r.PrivateKey = "x" }, api.CodeBadRequest, "not a PEM file"},
		"wrong key":    {func(r *api.ConnectGitHubRequest) { r.PrivateKey = api.Secret(wrongKey) }, api.CodeBadRequest, "GitHub does not accept these credentials"},
		"name in file": {func(r *api.ConnectGitHubRequest) { r.Name = "in-file" }, api.CodeConflict, "choose another name"},
		"unreachable":  {func(r *api.ConnectGitHubRequest) { r.URL = "https://127.0.0.1:1" }, api.CodeUnavailable, "nothing was saved"},
	} {
		in := good
		c.edit(&in)
		if err := ask("POST", "/api/v1/apps", in, nil); !httpjson.IsCode(err, c.code) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	g.Permissions = map[string]string{"metadata": "read"}
	if err := ask("POST", "/api/v1/apps", good, nil); !httpjson.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "Self-hosted runners") {
		t.Error(err)
	}
	g.Permissions = nil
	if got := list(); !slices.Equal(got, []string{"in-file"}) {
		t.Error("something was saved:", got)
	}

	var app api.App
	if err := ask("POST", "/api/v1/apps", good, &app); err != nil {
		t.Fatal(err)
	}
	if app.Name != "ours" || app.URL != g.URL || app.Slug != "runherd-test" || app.CreatedAt.IsZero() {
		t.Errorf("%+v", app)
	}
	stored, err := s.db.Apps(t.Context())
	if err != nil || len(stored) != 1 || bytes.Contains(stored[0].KeySealed, g.KeyPEM[:40]) || stored[0].CreatedBy != "token:admin" || stored[0].AppID != 4711 {
		t.Errorf("%+v %v", stored, err)
	}
	// It works at once, with the policy that the file has under its name.
	eventually(t, "a scale set", func() bool { return slices.Equal(g.ScaleSets(), []string{"acme runherd-linux"}) })
	var apps []api.App
	if err := ask("GET", "/api/v1/apps", nil, &apps); err != nil || len(apps) != 2 || apps[1].Targets != 1 {
		t.Errorf("%+v %v", apps, err)
	}
	if err := ask("POST", "/api/v1/apps", good, nil); !httpjson.IsCode(err, api.CodeConflict) {
		t.Error(err)
	}
	again := good
	again.Name = "ours again"
	if err := ask("POST", "/api/v1/apps", again, nil); !httpjson.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "under the name ours") {
		t.Error(err)
	}

	if err := ask("DELETE", "/api/v1/apps/in-file", nil, nil); !httpjson.IsCode(err, api.CodeNotFound) {
		t.Error(err)
	}
	// While GitHub is away the App stays around to clean up with later.
	g.Fail(func(r *http.Request) int {
		if r.Method == http.MethodDelete {
			return http.StatusBadGateway
		}
		return 0
	})
	for range 2 {
		if err := ask("DELETE", "/api/v1/apps/"+app.ID, nil, nil); err != nil {
			t.Fatal(err)
		}
		var apps []api.App
		if err := ask("GET", "/api/v1/apps", nil, &apps); err != nil || len(apps) != 2 || apps[0].Disconnecting || !apps[1].Disconnecting {
			t.Errorf("%+v, %v", apps, err)
		}
	}
	if err := ask("POST", "/api/v1/apps", good, nil); !httpjson.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "still being disconnected") {
		t.Error(err)
	}
	g.Fail(nil)
	eventually(t, "the App to go", func() bool {
		stored, err := s.db.Apps(t.Context())
		return err == nil && len(stored) == 0 && len(g.ScaleSets()) == 0
	})
	if err := ask("POST", "/api/v1/apps", good, nil); err != nil {
		t.Error(err)
	}

	events, err := s.db.Audit(t.Context(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var did []string
	for _, e := range events {
		if time.Since(e.At) < time.Minute && e.Actor == "token:admin" && e.Object == "ours" {
			did = append(did, e.Action)
		}
	}
	if !slices.Equal(did, []string{"app.connect", "app.disconnect", "app.connect"}) {
		t.Error(did)
	}
}
