package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
)

func TestGitLabSees(t *testing.T) {
	tests := []struct {
		name  string
		who   auth.Identity
		group string
		want  bool
	}{
		{name: "unscoped gitlab allows simple group", who: auth.Identity{Role: api.RoleGitLab}, group: "team", want: true},
		{name: "unscoped gitlab allows nested group", who: auth.Identity{Role: api.RoleGitLab}, group: "team/prod", want: true},
		{name: "unscoped admin allows any group", who: auth.Identity{Role: api.RoleAdmin}, group: "team/prod", want: true},
		{name: "exact match allowed", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"team"}}, group: "team", want: true},
		{name: "parent scope denies child group", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"team"}}, group: "team/prod", want: false},
		{name: "case mismatch denied", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"g"}}, group: "G", want: false},
		{name: "mixed case mismatch denied", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"team"}}, group: "Team", want: false},
		{name: "nested exact match allowed", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"team/prod"}}, group: "team/prod", want: true},
		{name: "nested scope denies parent group", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"team/prod"}}, group: "team", want: false},
		{name: "nested scope denies grandchild group", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"team/prod"}}, group: "team/prod/sub", want: false},
		{name: "multi scope exact matches only", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"g", "h"}}, group: "h", want: true},
		{name: "multi scope denies case mismatch", who: auth.Identity{Role: api.RoleGitLab, Targets: []string{"g", "h"}}, group: "G", want: false},
		{name: "scoped admin also exact match only", who: auth.Identity{Role: api.RoleAdmin, Targets: []string{"team"}}, group: "team/prod", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := gitlabSees(tc.who, tc.group); got != tc.want {
				t.Fatalf("gitlabSees(%+v, %q) = %v, want %v", tc.who, tc.group, got, tc.want)
			}
		})
	}

	// GitHub account/repository and case-insensitive matching remains intact on Identity.Sees.
	gh := auth.Identity{Role: api.RoleViewer, Targets: []string{"Org"}}
	if !gh.Sees("org/repo") {
		t.Fatal("expected Identity.Sees to keep GitHub account/case-insensitive semantics")
	}
}

func TestGitLabExactGroupScope(t *testing.T) {
	s, _ := gitlabStart(t)

	teamPlugin, err := gitlabPlugin(s, "team")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = teamPlugin.Shutdown(context.Background()) })
	prodPlugin, err := gitlabPlugin(s, "team/prod")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prodPlugin.Shutdown(context.Background()) })
	upperPlugin, err := gitlabPlugin(s, "TEAM")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upperPlugin.Shutdown(context.Background()) })

	if n, err := teamPlugin.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("team Increase = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := prodPlugin.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("team/prod Increase = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := upperPlugin.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("TEAM Increase = (%d, %v), want (1, nil)", n, err)
	}

	teamID := gitlabUsable(t, teamPlugin, 1)[0]
	prodID := gitlabUsable(t, prodPlugin, 1)[0]
	upperID := gitlabUsable(t, upperPlugin, 1)[0]

	scopedTeam := s.person(api.RoleGitLab, "team")
	scopedProd := s.person(api.RoleGitLab, "team/prod")
	unscoped := s.person(api.RoleGitLab)
	key := gitlabKey(t)

	// Allowed exact scopes.
	if got := gitlabList(t, scopedTeam, "team"); len(got) != 1 || got[0].ID != teamID {
		t.Fatalf("scopedTeam list team = %+v, want [%s]", got, teamID)
	}
	if got := gitlabList(t, scopedProd, "team/prod"); len(got) != 1 || got[0].ID != prodID {
		t.Fatalf("scopedProd list team/prod = %+v, want [%s]", got, prodID)
	}
	for _, group := range []string{"team", "team/prod", "TEAM"} {
		if got := gitlabList(t, unscoped, group); len(got) != 1 {
			t.Fatalf("unscoped list %q = %+v, want 1 VM", group, got)
		}
	}

	// Denied cross-group list, launch, takeover (count=0), delete, and SSH dial.
	for _, denied := range []string{"team/prod", "TEAM", "Team"} {
		var out []api.GitLabInstance
		if _, err := scopedTeam.Do(t.Context(), http.MethodGet, "/api/v1/gitlab/instances?group="+url.QueryEscape(denied), nil, &out); !httpjson.IsCode(err, api.CodeForbidden) {
			t.Errorf("scopedTeam list %q: got err %v, want %s", denied, err, api.CodeForbidden)
		}
		gitlabAsk(t, scopedTeam, api.GitLabInstancesRequest{Group: denied, Count: 0, AuthorizedKey: key}, api.CodeForbidden)
		gitlabAsk(t, scopedTeam, api.GitLabInstancesRequest{Group: denied, Count: 1, AuthorizedKey: key}, api.CodeForbidden)
	}
	for _, denied := range []string{"team", "team/prod/sub", "team/Prod"} {
		var out []api.GitLabInstance
		if _, err := scopedProd.Do(t.Context(), http.MethodGet, "/api/v1/gitlab/instances?group="+url.QueryEscape(denied), nil, &out); !httpjson.IsCode(err, api.CodeForbidden) {
			t.Errorf("scopedProd list %q: got err %v, want %s", denied, err, api.CodeForbidden)
		}
		gitlabAsk(t, scopedProd, api.GitLabInstancesRequest{Group: denied, Count: 0, AuthorizedKey: key}, api.CodeForbidden)
		gitlabAsk(t, scopedProd, api.GitLabInstancesRequest{Group: denied, Count: 1, AuthorizedKey: key}, api.CodeForbidden)
	}

	sshUpgradeStatus := func(token api.Secret, id string) int {
		t.Helper()
		u, err := url.Parse(s.base)
		if err != nil {
			t.Fatal(err)
		}
		conf := pki.PinnedTLS(s.ca.Fingerprint())
		conf.NextProtos = []string{"http/1.1"}
		c, err := (&tls.Dialer{Config: conf}).DialContext(t.Context(), "tcp", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.base+"/api/v1/gitlab/instances/"+id+"/ssh", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token.Reveal())
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", api.TunnelProtocol)
		if err := req.Write(c); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, id := range []string{prodID, upperID} {
		if err := gitlabEnd(t, scopedTeam, id); !httpjson.IsCode(err, api.CodeNotFound) {
			t.Errorf("scopedTeam delete %s: got %v, want %s", id, err, api.CodeNotFound)
		}
		if status := sshUpgradeStatus(scopedTeam.Token, id); status != http.StatusNotFound {
			t.Errorf("scopedTeam ssh %s status = %d, want %d", id, status, http.StatusNotFound)
		}
	}

	// Cross-group VMs remain untouched.
	for _, tc := range []struct{ group, id string }{{"team/prod", prodID}, {"TEAM", upperID}} {
		if got := gitlabList(t, unscoped, tc.group); len(got) != 1 || got[0].ID != tc.id || got[0].State == api.InstanceEnding {
			t.Fatalf("group %q VM was altered: %+v", tc.group, got)
		}
	}

	// Scoped token can connect via SSH to and delete its own exact group VM.
	if status := sshUpgradeStatus(scopedTeam.Token, teamID); status != http.StatusSwitchingProtocols {
		t.Fatalf("scopedTeam ssh own VM %s status = %d, want %d", teamID, status, http.StatusSwitchingProtocols)
	}
	if err := gitlabEnd(t, scopedTeam, teamID); err != nil {
		t.Fatalf("scopedTeam delete own VM %s: %v", teamID, err)
	}

	// RoleAdmin continues to be distinct from RoleGitLab on GitLab plugin routes.
	admin := s.person(api.RoleAdmin)
	if _, err := admin.Do(t.Context(), http.MethodGet, "/api/v1/gitlab/instances?group=team/prod", nil, nil); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Fatalf("admin gitlab list = %v, want %s", err, api.CodeForbidden)
	}
}
