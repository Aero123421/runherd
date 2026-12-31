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
	"github.com/Aero123421/runherd/internal/store"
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

func TestResolvePendingScaleSetAPI(t *testing.T) {
	s, g := appsStart(t)
	ctx := t.Context()
	admin := s.person(api.RoleAdmin)
	operator := s.person(api.RoleOperator)

	org := &store.Target{ID: "tgt_org", Kind: "github", App: "ours", Name: "acme", URL: g.URL + "/acme", InstallationID: 1}
	repo := &store.Target{ID: "tgt_repo", Kind: "github", App: "ours", Name: "me/site", URL: g.URL + "/me/site", InstallationID: 2}
	for _, tgt := range []*store.Target{org, repo} {
		if err := s.db.PutTarget(ctx, tgt); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_org", TargetID: org.ID, Label: "linux", RemoteID: -1, Group: ""}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_ok", TargetID: org.ID, Label: "healthy", RemoteID: 99, Group: "Default"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_repo", TargetID: repo.ID, Label: "linux", RemoteID: -1, Group: ""}); err != nil {
		t.Fatal(err)
	}

	// Non-admin rejected.
	if _, err := operator.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: org.Name, Label: "linux", Group: "group-a", Confirmed: true,
	}, nil); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Fatalf("operator resolve = %v, want forbidden", err)
	}
	// Missing confirmation rejected.
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: org.Name, Label: "linux", Group: "group-a", Confirmed: false,
	}, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("unconfirmed resolve = %v, want bad_request", err)
	}
	// Healthy/non-pending scale set rejected.
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: org.Name, Label: "healthy", Group: "Default", Confirmed: true,
	}, nil); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("healthy resolve = %v, want conflict", err)
	}
	// Blank group for org rejected.
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: org.Name, Label: "linux", Group: "", Confirmed: true,
	}, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("blank org group resolve = %v, want bad_request", err)
	}
	// Non-default group for repo rejected.
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: repo.Name, Label: "linux", Group: "custom", Confirmed: true,
	}, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("custom repo group resolve = %v, want bad_request", err)
	}

	// Valid org resolution keeps RemoteID == -1 and sets Group.
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: org.Name, Label: "linux", Group: "group-a", Confirmed: true,
	}, nil); err != nil {
		t.Fatalf("org resolve failed: %v", err)
	}
	gotOrg, err := s.db.ScaleSet(ctx, org.ID, "linux")
	if err != nil || gotOrg.RemoteID != -1 || gotOrg.Group != "group-a" {
		t.Fatalf("org scale set = %+v (err=%v), want RemoteID=-1 Group=group-a", gotOrg, err)
	}
	// Changing already recorded group rejected.
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: org.Name, Label: "linux", Group: "group-b", Confirmed: true,
	}, nil); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("group replace resolve = %v, want conflict", err)
	}
	// Valid repo resolution defaults blank group to DefaultRunnerGroup ("default").
	if _, err := admin.Do(ctx, http.MethodPost, "/api/v1/github/pending/resolve", api.ResolvePendingScaleSetRequest{
		Target: repo.Name, Label: "linux", Group: "", Confirmed: true,
	}, nil); err != nil {
		t.Fatalf("repo resolve failed: %v", err)
	}
	gotRepo, err := s.db.ScaleSet(ctx, repo.ID, "linux")
	if err != nil || gotRepo.RemoteID != -1 || gotRepo.Group != "default" {
		t.Fatalf("repo scale set = %+v (err=%v), want RemoteID=-1 Group=default", gotRepo, err)
	}

	// Audit log contains the recovery events.
	events, err := s.db.Audit(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var resolved []string
	for _, e := range events {
		if e.Action == "github.resolve_pending" {
			resolved = append(resolved, e.Object)
		}
	}
	if !slices.Equal(resolved, []string{"acme/linux", "me/site/linux"}) {
		t.Fatalf("audit resolved = %v, want [acme/linux me/site/linux]", resolved)
	}
}
