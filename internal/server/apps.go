package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

// appsRetryTTL bounds how long a traded manifest response stays cached for retries,
// matching GitHub's manifest code lifetime.
const appsRetryTTL = time.Hour

// appsPart connects GitHub Apps at run time. It only keeps the list: the
// controller works with every App on it, and takes one that was disconnected off
// the list once nothing at GitHub needs its key any more.
type appsPart struct {
	mu sync.Mutex // held while an App is connected
	// codeHash identifies the last manifest code that was traded. While a save
	// has not yet succeeded, made holds GitHub's answer so people can retry;
	// once PutApp succeeds, made (including its PEM) is zeroed and only the
	// saved identity fields remain for lost-response retries until TTL or disconnect.
	codeHash      [32]byte
	made          github.CreatedApp
	madeURL       string
	putUncertain  bool
	saved         bool
	savedID       string
	savedURL      string
	savedClientID string
	at            time.Time
}

func appsCodeKey(address, code string) [32]byte {
	return sha256.Sum256([]byte(address + "\x00" + code))
}

func (p *appsPart) clear() {
	p.codeHash = [32]byte{}
	p.made = github.CreatedApp{}
	p.madeURL = ""
	p.putUncertain = false
	p.saved = false
	p.savedID = ""
	p.savedURL = ""
	p.savedClientID = ""
	p.at = time.Time{}
}

func (p *appsPart) open(ctx context.Context, s *Server) error { return nil }

func (p *appsPart) run(ctx context.Context, s *Server) error { return nil }

func (p *appsPart) routes(s *Server, mux *http.ServeMux) {
	mux.Handle("GET /api/v1/apps", s.allow(api.RoleAdmin, s.appsList))
	mux.Handle("POST /api/v1/apps", s.allow(api.RoleAdmin, s.appsConnect))
	mux.Handle("DELETE /api/v1/apps/{id}", s.allow(api.RoleAdmin, s.appsDisconnect))
	mux.Handle("POST /api/v1/github/pending/resolve", s.allow(api.RoleAdmin, s.appsResolvePending))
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
		ID: a.ID, Name: a.Name, URL: a.URL, ClientID: a.ClientID, Slug: a.Slug, InstallURL: a.InstallURL, Targets: targets,
		CreatedAt: a.CreatedAt, Disconnecting: !a.Removed.IsZero(),
	}
}

// appsConnect saves an App that a person has just made at GitHub.
func (s *Server) appsConnect(r *http.Request, who auth.Identity) (any, error) {
	var in api.ConnectGitHubRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if in.Code == "" || len(name) > 100 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "a GitHub App needs the code that GitHub gave for it, and a name of up to 100 characters")
	}
	address, err := github.Address(in.URL)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "url: %v", err)
	}
	p := &s.apps
	p.mu.Lock()
	defer p.mu.Unlock()
	reqCtx := r.Context()
	if err := s.db.CheckLead(reqCtx); err != nil {
		return nil, err
	}
	if err := reqCtx.Err(); err != nil {
		return nil, err
	}
	stored, err := s.db.Apps(reqCtx)
	if err != nil {
		return nil, err
	}
	if !p.at.IsZero() && time.Since(p.at) > appsRetryTTL {
		p.clear()
	}
	codeKey := appsCodeKey(address, in.Code.Reveal())
	again := (p.saved || p.made.ClientID != "") && p.codeHash == codeKey
	if again {
		matchURL, matchClientID := p.savedURL, p.savedClientID
		if !p.saved {
			matchURL, matchClientID = address, p.made.ClientID
		}
		for _, a := range stored {
			if a.URL == matchURL && a.ClientID == matchClientID {
				wasUnsaved := !p.saved
				if wasUnsaved {
					p.made = github.CreatedApp{}
					p.madeURL = ""
					p.putUncertain = false
					p.saved, p.savedID, p.savedURL, p.savedClientID = true, a.ID, a.URL, a.ClientID
				}
				if !a.Removed.IsZero() {
					p.clear()
					return nil, httpjson.Errorf(api.CodeConflict, "this GitHub App was already connected and removed; create a new App to connect it again")
				}
				if wasUnsaved {
					s.github.Refresh()
				}
				return appsView(a, 0), nil // the answer to the first request got lost
			}
		}
		if p.saved {
			p.clear()
			return nil, httpjson.Errorf(api.CodeConflict, "this GitHub App was already connected and removed; create a new App to connect it again")
		}
		if p.putUncertain {
			p.clear()
			return nil, httpjson.Errorf(api.CodeConflict, "this GitHub App's previous save had an unknown outcome and it is not present; check the list of Apps or create a new App to connect it again")
		}
	}
	if err := s.appsVacant(stored, name); err != nil {
		return nil, err
	}
	if !again {
		if err := s.db.CheckLead(reqCtx); err != nil {
			return nil, err
		}
		if err := reqCtx.Err(); err != nil {
			return nil, err
		}
		made, err := github.Trade(reqCtx, address, in.Code.Reveal(), s.http)
		if err != nil {
			return nil, appsTradeError(err)
		}
		p.clear()
		p.codeHash, p.made, p.madeURL, p.at = codeKey, made, address, time.Now()
	}
	// Once GitHub has answered, the key must not get lost because nobody waits.
	ctx := context.WithoutCancel(reqCtx)
	httpjson.Applied(ctx) // The one-time manifest code has been exchanged.
	a := &store.App{
		ID: id.New("app"), Name: name, URL: address, ClientID: p.made.ClientID, AppID: p.made.ID, Slug: p.made.Slug,
		InstallURL: p.made.HTMLURL + "/installations/new", CreatedBy: who.Name, CreatedAt: time.Now().UTC(),
	}
	if a.Name == "" {
		// This name is unique at one GitHub, but another one may have it as well.
		if a.Name = a.Slug; s.appsVacant(stored, a.Name) != nil {
			a.Name += "-" + strconv.FormatInt(a.AppID, 10)
		}
	}
	pemBytes := []byte(p.made.PEM.Reveal())
	a.KeySealed, err = s.box.Seal("app/"+a.ID, pemBytes)
	clear(pemBytes)
	if err != nil {
		return nil, err
	}
	if err := s.audit(ctx, who, "app.connect", a.Name, map[string]any{"id": a.ID, "url": a.URL, "client_id": a.ClientID}); err != nil {
		return nil, err
	}
	if err := s.db.PutApp(ctx, a); err != nil {
		if errors.Is(err, store.ErrCommitUncertain) {
			p.putUncertain = true
		}
		return nil, err
	}
	p.made = github.CreatedApp{}
	p.madeURL = ""
	p.putUncertain = false
	p.saved, p.savedID, p.savedURL, p.savedClientID = true, a.ID, a.URL, a.ClientID
	s.github.Refresh()
	return appsView(a, 0), nil
}

// appsTradeError classifies a failed one-time code exchange. Only errors that
// prove GitHub did not consume the code remain retryable.
func appsTradeError(err error) error {
	code := api.CodeInternal
	var dnsErr *net.DNSError
	var opErr *net.OpError
	if e, ok := errors.AsType[*github.Error](err); ok {
		if e.Status/100 == 4 && e.RetryAfter == 0 {
			code = api.CodeBadRequest
		} else if e.RetryAfter > 0 {
			code = api.CodeUnavailable
		}
	} else if errors.As(err, &dnsErr) || (errors.As(err, &opErr) && opErr.Op == "dial") {
		code = api.CodeUnavailable
	}
	return httpjson.Errorf(code, "GitHub did not hand over the key of the App: %v", err)
}

// appsVacant makes sure that no App has the name already.
func (s *Server) appsVacant(stored []*store.App, name string) error {
	for _, g := range s.cfg.GitHub {
		if g.ClientID != "" && g.Name == name {
			return httpjson.Errorf(api.CodeConflict, "the configuration file already has a GitHub App named %s, choose another name", name)
		}
	}
	for _, a := range stored {
		if a.Name == name && !a.Removed.IsZero() {
			return httpjson.Errorf(api.CodeConflict, "the GitHub App %s is still being disconnected, which takes until its last job has ended. Try again then", name)
		}
		if a.Name == name {
			return httpjson.Errorf(api.CodeConflict, "there is already a GitHub App named %s, choose another name", name)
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
	a := stored[at]
	if a.Removed.IsZero() {
		if err := s.audit(r.Context(), who, "app.disconnect", a.Name, map[string]any{"id": a.ID}); err != nil {
			return nil, err
		}
		a.Removed = time.Now().UTC()
		if err := s.db.PutApp(r.Context(), a); err != nil {
			return nil, err
		}
	}
	s.apps.mu.Lock()
	if s.apps.savedID == a.ID || (s.apps.savedURL == a.URL && s.apps.savedClientID == a.ClientID) || (s.apps.made.ClientID != "" && s.apps.made.ClientID == a.ClientID && (s.apps.madeURL == "" || s.apps.madeURL == a.URL)) {
		s.apps.clear()
	}
	s.apps.mu.Unlock()
	s.github.Refresh()
	return nil, nil
}

func (s *Server) appsResolvePending(r *http.Request, who auth.Identity) (any, error) {
	var in api.ResolvePendingScaleSetRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	in.Target = strings.TrimSpace(in.Target)
	in.Label = strings.TrimSpace(in.Label)
	in.Group = strings.TrimSpace(in.Group)
	if !in.Confirmed {
		return nil, httpjson.Errorf(api.CodeBadRequest, "pending scale set recovery requires explicit confirmation (confirmed: true)")
	}
	if in.Target == "" || in.Label == "" {
		return nil, httpjson.Errorf(api.CodeBadRequest, "target and label are required")
	}
	ctx := r.Context()
	if err := s.db.CheckLead(ctx); err != nil {
		return nil, err
	}
	targets, err := s.db.Targets(ctx)
	if err != nil {
		return nil, err
	}
	targets = slices.DeleteFunc(targets, func(t *store.Target) bool { return t.Kind != "github" })
	target, err := adminFind("target", in.Target, targets, func(t *store.Target) (string, string) { return t.ID, t.Name })
	if err != nil {
		return nil, err
	}
	opts := github.PendingScaleSetOptions{
		TargetID: target.ID, Label: in.Label, Group: in.Group, Confirmed: true,
	}
	_, group, err := github.CheckPendingScaleSet(ctx, s.db, opts)
	if err != nil {
		return nil, pendingResolveError(err)
	}
	if err := s.audit(ctx, who, "github.resolve_pending", target.Name+"/"+in.Label, map[string]any{
		"target_id": target.ID, "label": in.Label, "group": group,
	}); err != nil {
		return nil, err
	}
	if err := s.github.ResolvePendingScaleSet(ctx, opts); err != nil {
		return nil, pendingResolveError(err)
	}
	return nil, nil
}

func pendingResolveError(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return httpjson.Errorf(api.CodeNotFound, "%v", err)
	case errors.Is(err, github.ErrScaleSetNotPending), errors.Is(err, github.ErrScaleSetGroupConflict):
		return httpjson.Errorf(api.CodeConflict, "%v", err)
	case errors.Is(err, github.ErrScaleSetInvalid):
		return httpjson.Errorf(api.CodeBadRequest, "%v", err)
	default:
		return err
	}
}
