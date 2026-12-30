package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"runherd/internal/api"
	"runherd/internal/auth"
	"runherd/internal/github"
	"runherd/internal/httpjson"
	"runherd/internal/id"
	"runherd/internal/store"
)

// appsPart connects GitHub Apps at run time. It only keeps the list: the
// controller works with every App on it, and takes one that was disconnected off
// the list once nothing at GitHub needs its key any more.
type appsPart struct{}

func (p *appsPart) open(ctx context.Context, s *Server) error { return nil }

func (p *appsPart) run(ctx context.Context, s *Server) error { return nil }

func (p *appsPart) routes(s *Server, mux *http.ServeMux) {
	mux.Handle("GET /api/v1/apps", s.allow(api.RoleAdmin, s.appsList))
	mux.Handle("POST /api/v1/apps", s.allow(api.RoleAdmin, s.appsConnect))
	mux.Handle("DELETE /api/v1/apps/{id}", s.allow(api.RoleAdmin, s.appsDisconnect))
}

func (s *Server) appsList(r *http.Request, _ auth.Identity) (any, error) {
	stored, err := s.db.Apps(r.Context())
	if err != nil {
		return nil, err
	}
	targets, err := s.db.Targets(r.Context())
	if err != nil {
		return nil, err
	}
	serves := map[string]int{}
	for _, t := range targets {
		if t.Kind == "github" && !t.Gone {
			serves[t.App]++
		}
	}
	out := []api.App{}
	for _, g := range s.cfg.GitHub {
		if g.ClientID != "" { // or else it is the policy of a connected App
			out = append(out, api.App{Name: g.Name, URL: g.URL, ClientID: g.ClientID, Targets: serves[g.Name]})
		}
	}
	for _, a := range stored {
		out = append(out, appsView(a, serves[a.Name]))
	}
	for i := range out {
		_, out[i].Error = s.github.Status(out[i].Name)
	}
	return out, nil
}

func appsView(a *store.App, targets int) api.App {
	return api.App{
		ID: a.ID, Name: a.Name, URL: a.URL, ClientID: a.ClientID, Slug: a.Slug, Targets: targets, CreatedAt: a.CreatedAt,
		Disconnecting: !a.Removed.IsZero(),
	}
}

func (s *Server) appsConnect(r *http.Request, who auth.Identity) (any, error) {
	var in api.ConnectGitHubRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	a := &store.App{ID: id.New("app"), Name: strings.TrimSpace(in.Name), ClientID: in.ClientID, CreatedBy: who.Name, CreatedAt: time.Now().UTC()}
	if a.Name == "" || len(a.Name) > 100 || a.ClientID == "" {
		return nil, httpjson.Errorf(api.CodeBadRequest, "a GitHub App needs a name of up to 100 characters and its client ID")
	}
	var err error
	if a.URL, err = github.Address(in.URL); err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "url: %v", err)
	}
	key := []byte(in.PrivateKey.Reveal())
	signer, err := github.KeySigner(a.ClientID, key)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "private_key: %v", err)
	}
	if err := s.appsVacant(r.Context(), a); err != nil {
		return nil, err
	}
	info, err := github.Check(r.Context(), github.App{Name: a.Name, URL: a.URL, ClientID: a.ClientID, Signer: signer}, s.http)
	if e, ok := errors.AsType[*github.Error](err); ok && e.Status/100 == 4 && e.RetryAfter == 0 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "GitHub does not accept these credentials. Check that the key belongs to the App with this client ID, and that this server's clock is right. (%v)", err)
	}
	if err != nil {
		return nil, httpjson.Errorf(api.CodeUnavailable, "GitHub could not be asked about the App, so nothing was saved: %v", err)
	}
	if info.Permissions["organization_self_hosted_runners"] != "write" && info.Permissions["administration"] != "write" {
		return nil, httpjson.Errorf(api.CodeBadRequest, `this App may not manage runners. At GitHub, give it write access to the organization permission "Self-hosted runners" for an organization, or to the repository permission "Administration" for a personal account`)
	}
	a.AppID, a.Slug = info.ID, info.Slug
	if a.KeySealed, err = s.box.Seal("app/"+a.ID, key); err != nil {
		return nil, err
	}
	if err := s.audit(r.Context(), who, "app.connect", a.Name, map[string]any{"id": a.ID, "url": a.URL, "client_id": a.ClientID}); err != nil {
		return nil, err
	}
	if err := s.db.PutApp(r.Context(), a); errors.Is(err, store.ErrExists) {
		return nil, httpjson.Errorf(api.CodeConflict, "there is already a GitHub App named %s, choose another name", a.Name)
	} else if err != nil {
		return nil, err
	}
	s.github.Refresh()
	return appsView(a, 0), nil
}

// appsVacant makes sure that neither the name nor the App itself is on the list
// already.
func (s *Server) appsVacant(ctx context.Context, a *store.App) error {
	for _, g := range s.cfg.GitHub {
		switch {
		case g.ClientID == "":
		case g.Name == a.Name:
			return httpjson.Errorf(api.CodeConflict, "the configuration file already has a GitHub App named %s, choose another name", a.Name)
		case g.ClientID == a.ClientID && g.URL == a.URL:
			return httpjson.Errorf(api.CodeConflict, "the configuration file already has this GitHub App under the name %s", g.Name)
		}
	}
	stored, err := s.db.Apps(ctx)
	if err != nil {
		return err
	}
	for _, old := range stored {
		same := old.ClientID == a.ClientID && old.URL == a.URL
		switch {
		case (same || old.Name == a.Name) && !old.Removed.IsZero():
			return httpjson.Errorf(api.CodeConflict, "the GitHub App %s is still being disconnected, which takes until its last job has ended. Try again then", old.Name)
		case same:
			return httpjson.Errorf(api.CodeConflict, "this GitHub App is already connected under the name %s", old.Name)
		case old.Name == a.Name:
			return httpjson.Errorf(api.CodeConflict, "there is already a GitHub App named %s, choose another name", a.Name)
		}
	}
	return nil
}

func (s *Server) appsDisconnect(r *http.Request, who auth.Identity) (any, error) {
	stored, err := s.db.Apps(r.Context())
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(stored, func(a *store.App) bool { return a.ID == r.PathValue("id") })
	if at < 0 {
		return nil, httpjson.Errorf(api.CodeNotFound, "there is no connected GitHub App with this ID; one from the configuration file has to be removed there")
	}
	if a := stored[at]; a.Removed.IsZero() {
		if err := s.audit(r.Context(), who, "app.disconnect", a.Name, map[string]any{"id": a.ID}); err != nil {
			return nil, err
		}
		a.Removed = time.Now().UTC()
		if err := s.db.PutApp(r.Context(), a); err != nil {
			return nil, err
		}
	}
	s.github.Refresh()
	return nil, nil
}
