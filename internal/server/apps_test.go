package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/httpjson"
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

	good := api.ConnectGitHubRequest{Name: "ours", URL: g.URL + "/", Code: api.Secret(g.Code())}
	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator, api.RoleGitLab} {
		p := s.person(role)
		for method, path := range map[string]string{"GET": "/api/v1/apps", "POST": "/api/v1/apps", "DELETE": "/api/v1/apps/x"} {
			if _, err := p.Do(t.Context(), method, path, good, nil); !httpjson.IsCode(err, api.CodeForbidden) {
				t.Errorf("%s %s as %s: %v", method, path, role, err)
			}
		}
	}

	for name, c := range map[string]struct {
		edit       func(*api.ConnectGitHubRequest)
		code, want string
	}{
		"no code":      {func(r *api.ConnectGitHubRequest) { r.Code = "" }, api.CodeBadRequest, "needs the code"},
		"wrong code":   {func(r *api.ConnectGitHubRequest) { r.Code = "c0de" }, api.CodeBadRequest, "GitHub answered 404"},
		"long name":    {func(r *api.ConnectGitHubRequest) { r.Name = strings.Repeat("n", 101) }, api.CodeBadRequest, "up to 100"},
		"bad address":  {func(r *api.ConnectGitHubRequest) { r.URL = g.URL + "/acme" }, api.CodeBadRequest, "must be https://github.com or"},
		"name in file": {func(r *api.ConnectGitHubRequest) { r.Name = "in-file" }, api.CodeConflict, "choose another name"},
		"unreachable":  {func(r *api.ConnectGitHubRequest) { r.URL = "https://127.0.0.1:1" }, api.CodeUnavailable, "refused"},
	} {
		in := good
		c.edit(&in)
		err := ask("POST", "/api/v1/apps", in, nil)
		if !httpjson.IsCode(err, c.code) || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), good.Code.Reveal()) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := list(); !slices.Equal(got, []string{"in-file"}) {
		t.Error("something was saved:", got)
	}

	var app api.App
	if err := ask("POST", "/api/v1/apps", good, &app); err != nil {
		t.Fatal(err)
	}
	if app.Name != "ours" || app.URL != g.URL || app.Slug != "runherd-test" || app.CreatedAt.IsZero() ||
		app.InstallURL != g.URL+"/github-apps/runherd-test/installations/new" {
		t.Errorf("%+v", app)
	}
	stored, err := s.db.Apps(t.Context())
	if err != nil || len(stored) != 1 || bytes.Contains(stored[0].KeySealed, g.KeyPEM[:40]) || stored[0].CreatedBy != "token:admin" || stored[0].AppID != 4711 {
		t.Errorf("%+v %v", stored, err)
	}
	// The answer to the first request may have got lost.
	var twice api.App
	if err := ask("POST", "/api/v1/apps", good, &twice); err != nil || twice.ID != app.ID {
		t.Errorf("%+v %v", twice, err)
	}
	// It works at once, with the policy that the file has under its name.
	eventually(t, "a scale set", func() bool { return slices.Equal(g.ScaleSets(), []string{"acme runherd-linux"}) })
	var apps []api.App
	if err := ask("GET", "/api/v1/apps", nil, &apps); err != nil || len(apps) != 2 || apps[1].Targets != 1 {
		t.Errorf("%+v %v", apps, err)
	}
	// GitHub is not asked about a name that is taken, so the code stays good.
	good.Code = api.Secret(g.Code())
	if err := ask("POST", "/api/v1/apps", good, nil); !httpjson.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "already a GitHub App named ours") {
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

// Without a name an App gets the one that it has at GitHub, which two of them can
// have only at different GitHubs.
func TestAppsName(t *testing.T) {
	s, g := appsStart(t)
	admin := s.person(api.RoleAdmin)
	connect := func(code string) (app api.App) {
		t.Helper()
		if _, err := admin.Do(t.Context(), "POST", "/api/v1/apps", api.ConnectGitHubRequest{URL: g.URL, Code: api.Secret(code)}, &app); err != nil {
			t.Fatal(err)
		}
		return app
	}
	if app := connect(g.Code()); app.Name != "runherd-test" {
		t.Errorf("%+v", app)
	}
	if app := connect(g.Code()); app.Name != "runherd-test-4711" {
		t.Errorf("%+v", app)
	}
	// GitHub has answered this code, but the App could not be saved then.
	s.apps.mu.Lock()
	s.apps.code, s.apps.made = g.URL+" c0de", github.CreatedApp{Slug: "late", ClientID: "Iv1.late", PEM: api.Secret(g.KeyPEM)}
	s.apps.mu.Unlock()
	if app := connect("c0de"); app.Name != "late" || app.ClientID != "Iv1.late" {
		t.Errorf("%+v", app)
	}
}
