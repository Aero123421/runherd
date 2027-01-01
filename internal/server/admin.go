package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// adminPart is how people reach the server: the admin API, its local socket, the
// web interface with its sign-in, the audit log and the metrics.
type adminPart struct {
	started time.Time
	mux     *http.ServeMux // of the main listener; the others show parts of it
	web     *auth.Web      // nil without the web interface
	cert    *uiCertificate // nil without https
	audit   adminAudit
	outside adminOutside
	metrics metricsPart
	usage   usageCache
	tokens  sync.Mutex // held while the name of a new token is checked

	mu     sync.Mutex
	faults map[string]adminFault // listeners that do not work
}

func (p *adminPart) open(_ context.Context, s *Server) error {
	p.started = time.Now().UTC()
	p.faults = map[string]adminFault{}
	if err := p.openUI(s); err != nil {
		return err
	}
	p.outside.count = func(code string) { p.metrics.github.WithLabelValues(code).Inc() }
	s.github.Watch = p.outside.watch
	s.github.JobStarted = p.metrics.observeJobWait
	return nil
}

func (p *adminPart) run(ctx context.Context, s *Server) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { p.audit.run(ctx, s); return nil })
	g.Go(func() error { p.socket(ctx, s); return nil })
	g.Go(func() error { p.ui(ctx, s); return nil })
	g.Go(func() error { p.metrics.run(ctx, s); return nil })
	return g.Wait()
}

func (p *adminPart) routes(s *Server, mux *http.ServeMux) {
	p.mux = mux
	a := adminAPI{s}
	handle := func(pattern string, h http.Handler) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.Handle(method+" /api/v1/"+path, h)
	}
	limited := func(pattern string, role api.Role, fn handler) { handle(pattern, s.allowLimited(role, fn)) }
	everywhere := func(pattern string, role api.Role, fn handler) { handle(pattern, s.allow(role, fn)) }

	mux.Handle("GET /api/v1/whoami", httpjson.Handle(s.log, a.whoami))
	everywhere("GET leader", api.RoleViewer, a.leader)
	limited("GET overview", api.RoleViewer, a.overview)
	everywhere("GET machines", api.RoleViewer, a.listMachines)
	everywhere("GET machines/{machine}", api.RoleViewer, a.showMachine)
	everywhere("PATCH machines/{machine}", api.RoleOperator, a.updateMachine)
	everywhere("DELETE machines/{machine}", api.RoleAdmin, a.removeMachine)
	everywhere("POST join", api.RoleAdmin, a.join)
	limited("GET targets", api.RoleViewer, a.listTargets)
	limited("PATCH targets/{target...}", api.RoleOperator, a.updateTarget)
	limited("GET jobs", api.RoleViewer, a.listJobs)
	limited("GET jobs/{job}", api.RoleViewer, a.showJob)
	limited("POST jobs/{job}/stop", api.RoleOperator, a.stopJob)
	limited("GET vms", api.RoleViewer, a.listVMs)
	limited("POST vms/{vm}/stop", api.RoleOperator, a.stopVM)
	everywhere("POST pause", api.RoleOperator, a.pause)
	everywhere("POST resume", api.RoleOperator, a.resume)
	limited("GET sizes", api.RoleViewer, a.listSizes)
	limited("GET usage", api.RoleViewer, a.showUsage)
	limited("GET cache", api.RoleViewer, a.showCache)
	limited("GET cache/entries", api.RoleViewer, a.listCacheEntries)
	limited("DELETE cache/entries", api.RoleOperator, a.purgeCache)
	everywhere("GET tokens", api.RoleAdmin, a.listTokens)
	everywhere("POST tokens", api.RoleAdmin, a.createToken)
	everywhere("DELETE tokens/{token}", api.RoleAdmin, a.deleteToken)
	everywhere("GET audit", api.RoleAdmin, a.listAudit)
	everywhere("GET audit/verify", api.RoleAdmin, a.verifyAudit)
	everywhere("POST login-link", api.RoleAdmin, a.loginLink)
}

// adminAPI answers requests of people.
type adminAPI struct{ *Server }

func (a adminAPI) whoami(r *http.Request) (any, error) {
	who, err := a.identify(r)
	if err != nil {
		return nil, err
	}
	return api.WhoAmI{Name: who.Name, Role: who.Role, Targets: who.Targets}, nil
}

// adminFind looks something up by its ID or, failing that, by its name.
func adminFind[T any](what, ref string, list []T, key func(T) (id, name string)) (T, error) {
	var found []T
	for _, v := range list {
		id, name := key(v)
		if id == ref {
			return v, nil
		}
		if name == ref {
			found = append(found, v)
		}
	}
	var none T
	switch len(found) {
	case 0:
		return none, httpjson.Errorf(api.CodeNotFound, "there is no %s %q", what, ref)
	case 1:
		return found[0], nil
	}
	return none, httpjson.Errorf(api.CodeConflict, "there is more than one %s %q; use its ID", what, ref)
}

// adminText checks something a person wrote. Control characters, and those that
// turn text around, could play tricks on whoever reads it later.
func adminText(field, value string, most int) (string, error) {
	odd := func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }
	if !utf8.ValidString(value) || strings.ContainsFunc(value, odd) {
		return "", httpjson.Errorf(api.CodeBadRequest, "%s: one line of plain text, please", field)
	}
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) > most {
		return "", httpjson.Errorf(api.CodeBadRequest, "%s: up to %d characters", field, most)
	}
	return value, nil
}

// adminReason reads the explanation that may come with an operation.
func adminReason(r *http.Request) (string, error) {
	var in api.ReasonRequest
	if r.ContentLength != 0 {
		if err := httpjson.Read(r, &in); err != nil {
			return "", err
		}
	}
	return adminText("reason", in.Reason, 500)
}

func adminLabels(labels map[string]string) (map[string]string, error) {
	if len(labels) > 50 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "labels: up to 50, please")
	}
	if labels == nil {
		return nil, nil
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if !adminName.MatchString(k) {
			return nil, httpjson.Errorf(api.CodeBadRequest, "labels: %q is not a good name; use letters, digits and . _ -", k)
		}
		clean, err := adminText("label "+k, v, 100)
		if err != nil {
			return nil, err
		}
		out[k] = clean
	}
	return out, nil
}

func adminLabelChanges(changes map[string]*string) (map[string]*string, error) {
	if len(changes) > 50 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "labels: up to 50, please")
	}
	if changes == nil {
		return nil, nil
	}
	out := make(map[string]*string, len(changes))
	for k, v := range changes {
		if !adminName.MatchString(k) {
			return nil, httpjson.Errorf(api.CodeBadRequest, "labels: %q is not a good name; use letters, digits and . _ -", k)
		}
		if v == nil {
			out[k] = nil
			continue
		}
		clean, err := adminText("label "+k, *v, 100)
		if err != nil {
			return nil, err
		}
		out[k] = &clean
	}
	return out, nil
}

var adminName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// adminNumber reads a whole number from the query.
func adminNumber(q url.Values, name string, otherwise, least, most int64) (int64, error) {
	if q.Get(name) == "" {
		return otherwise, nil
	}
	n, err := strconv.ParseInt(q.Get(name), 10, 64)
	if err != nil || n < least || n > most {
		return 0, httpjson.Errorf(api.CodeBadRequest, "%s: a number from %d to %d, please", name, least, most)
	}
	return n, nil
}

// adminLimit is how many rows to answer with.
func adminLimit(q url.Values) (int, error) {
	n, err := adminNumber(q, "limit", 100, 1, 1000)
	return int(n), err
}

// Machines.

func (a adminAPI) machine(ref string) (api.Machine, error) {
	return adminFind("machine", ref, a.fleet.Machines(), func(m api.Machine) (string, string) { return m.ID, m.Name })
}

func (a adminAPI) listMachines(r *http.Request, who auth.Identity) (any, error) {
	return a.fleet.Machines(), nil
}

func (a adminAPI) showMachine(r *http.Request, who auth.Identity) (any, error) {
	m, err := a.machine(r.PathValue("machine"))
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (a adminAPI) updateMachine(r *http.Request, who auth.Identity) (any, error) {
	ctx := r.Context()
	var in api.UpdateMachineRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	m, err := a.machine(r.PathValue("machine"))
	if err != nil {
		return nil, err
	}
	reason, err := adminText("reason", in.Reason, 500)
	if err != nil {
		return nil, err
	}
	detail := map[string]any{"id": m.ID}
	if in.Drained != nil {
		detail["drained"] = *in.Drained
	}
	if reason != "" {
		detail["reason"] = reason
	}
	if in.Labels != nil || in.LabelChanges != nil {
		if !who.Can(api.RoleAdmin) {
			return nil, httpjson.Errorf(api.CodeForbidden, "labels decide which jobs a machine gets, so changing them needs the role %s", api.RoleAdmin)
		}
		if in.Labels != nil && in.LabelChanges != nil {
			return nil, httpjson.Errorf(api.CodeBadRequest, "set either labels or label_changes, not both")
		}
	}
	var labels map[string]string
	var labelChanges map[string]*string
	if in.Labels != nil {
		var err error
		if labels, err = adminLabels(in.Labels); err != nil {
			return nil, err
		}
		detail["labels"] = labels
	}
	if len(in.LabelChanges) > 0 {
		var err error
		if labelChanges, err = adminLabelChanges(in.LabelChanges); err != nil {
			return nil, err
		}
		detail["label_changes"] = labelChanges
	}
	if in.Labels == nil && len(in.LabelChanges) == 0 && in.Drained == nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "nothing to change; set drained, labels or label_changes")
	}
	if err := a.audit(ctx, who, "machine.update", m.Name, detail); err != nil {
		return nil, err
	}
	_, err = a.fleet.UpdateAgent(ctx, m.ID, func(row *store.Agent) error {
		if labels != nil {
			row.Labels = labels
		} else if len(labelChanges) > 0 {
			if row.Labels == nil {
				row.Labels = map[string]string{}
			}
			for k, v := range labelChanges {
				if v == nil {
					delete(row.Labels, k)
				} else {
					row.Labels[k] = *v
				}
			}
			if len(row.Labels) > 50 {
				return httpjson.Errorf(api.CodeBadRequest, "labels: up to 50, please")
			}
		}
		if in.Drained != nil {
			row.Drained, row.DrainReason = *in.Drained, ""
			if row.Drained {
				row.DrainReason = reason
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if in.Drained != nil && *in.Drained {
		// VMs that were started ahead of time would still get jobs. Recheck under
		// the fleet lock so a resume or a concurrent claim spares the VM.
		isIdleWarm := func(i *store.Instance) bool {
			return i.AgentID == m.ID && i.Purpose == api.PurposeWarm && !i.HadJob() && i.Runner == "" && i.AssignedAt.IsZero()
		}
		for _, i := range a.fleet.Instances(isIdleWarm) {
			err := a.fleet.EndIfDrained(ctx, i.ID, "the machine is drained", isIdleWarm)
			if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, fleet.ErrState) {
				return nil, err
			}
		}
	}
	return a.machine(m.ID)
}

func (a adminAPI) removeMachine(r *http.Request, who auth.Identity) (any, error) {
	m, err := a.machine(r.PathValue("machine"))
	if err != nil {
		return nil, err
	}
	if err := a.audit(r.Context(), who, "machine.remove", m.Name, map[string]any{"id": m.ID, "vms": m.Instances}); err != nil {
		return nil, err
	}
	if err := a.fleet.RemoveAgent(r.Context(), m.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return nil, nil
}

func (a adminAPI) join(r *http.Request, who auth.Identity) (any, error) {
	var in api.CreateJoinRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	labels, err := adminLabels(in.Labels)
	if err != nil {
		return nil, err
	}
	in.Labels = labels
	return a.JoinToken(r.Context(), who.Name, in)
}

// Pause.

func (a adminAPI) pause(r *http.Request, who auth.Identity) (any, error) {
	reason, err := adminReason(r)
	if err != nil {
		return nil, err
	}
	if err := a.audit(r.Context(), who, "pause", "", adminBecause(reason)); err != nil {
		return nil, err
	}
	return nil, a.fleet.Pause(r.Context(), &api.Pause{By: who.Name, Reason: reason, At: time.Now().UTC()})
}

func (a adminAPI) resume(r *http.Request, who auth.Identity) (any, error) {
	reason, err := adminReason(r)
	if err != nil {
		return nil, err
	}
	if err := a.audit(r.Context(), who, "resume", "", adminBecause(reason)); err != nil {
		return nil, err
	}
	return nil, a.fleet.Pause(r.Context(), nil)
}

func adminBecause(reason string) map[string]any {
	return explainAction(nil, reason)
}

func explainAction(detail map[string]any, reason string) map[string]any {
	if reason != "" {
		if detail == nil {
			detail = make(map[string]any)
		}
		detail["reason"] = reason
	}
	return detail
}

// Cache.

// adminCacheDays is over how many days hits and misses are counted.
const adminCacheDays = 7

// cacheFor adds up the part of the cache that a caller may see. Hits and misses
// are only known for everything together.
func (a adminAPI) cacheFor(ctx context.Context, who auth.Identity) (*api.CacheSummary, error) {
	sum, err := a.db.CacheSummary(ctx, adminCacheDays)
	if err != nil || len(who.Targets) == 0 {
		return sum, err
	}
	out := &api.CacheSummary{}
	for _, repo := range sum.Repos {
		if who.Sees(repo.Repo) {
			out.Repos = append(out.Repos, repo)
			out.Entries += repo.Entries
			out.Bytes += repo.Bytes
		}
	}
	return out, nil
}

func (a adminAPI) showCache(r *http.Request, who auth.Identity) (any, error) {
	return a.cacheFor(r.Context(), who)
}

// adminRepo reads which repository a request is about.
func adminRepo(q url.Values, who auth.Identity) (string, error) {
	repo := q.Get("repo")
	if repo == "" {
		return "", httpjson.Errorf(api.CodeBadRequest, "say which repository: ?repo=owner/name")
	}
	if !who.Sees(repo) {
		return "", httpjson.Errorf(api.CodeForbidden, "you are limited to %s", strings.Join(who.Targets, ", "))
	}
	return repo, nil
}

// A prefix is part of a cache key. Keep spaces literal for both listing and
// purging so a preview and its confirmed operation always select the same keys.
func cachePrefix(prefix string) (string, error) {
	if len(prefix) > 512 {
		return "", httpjson.Errorf(api.CodeBadRequest, "prefix: up to 512 bytes")
	}
	_, err := adminText("prefix", prefix, 512)
	return prefix, err
}

func (a adminAPI) listCacheEntries(r *http.Request, who auth.Identity) (any, error) {
	q := r.URL.Query()
	repo, err := adminRepo(q, who)
	if err != nil {
		return nil, err
	}
	limit, err := adminLimit(q)
	if err != nil {
		return nil, err
	}
	prefix, err := cachePrefix(q.Get("prefix"))
	if err != nil {
		return nil, err
	}
	entries, err := a.db.CacheEntries(r.Context(), repo, prefix, limit)
	return adminList(entries), err
}

func (a adminAPI) purgeCache(r *http.Request, who auth.Identity) (any, error) {
	q := r.URL.Query()
	var repo string
	object := "all repositories"
	if q.Get("all") == "true" && !q.Has("repo") {
		if len(who.Targets) > 0 {
			return nil, errLimited(who)
		}
	} else {
		var err error
		if repo, err = adminRepo(q, who); err != nil {
			return nil, err
		}
		object = repo
	}
	prefix, err := cachePrefix(q.Get("prefix"))
	if err != nil {
		return nil, err
	}
	reason, err := adminReason(r)
	if err != nil {
		return nil, err
	}
	if err := a.audit(r.Context(), who, "cache.purge", object, explainAction(map[string]any{"prefix": prefix}, reason)); err != nil {
		return nil, err
	}
	n, err := a.db.PurgeCache(r.Context(), repo, prefix)
	if err != nil {
		return nil, err
	}
	return api.PurgeResponse{Entries: n}, nil
}

// adminList makes sure that an empty list is written as one.
func adminList[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// Tokens.

func (a adminAPI) listTokens(r *http.Request, who auth.Identity) (any, error) {
	rows, err := a.db.Tokens(r.Context())
	if err != nil {
		return nil, err
	}
	out := make([]api.Token, len(rows))
	for i, t := range rows {
		out[i] = t.Token
	}
	return out, nil
}

func (a adminAPI) createToken(r *http.Request, who auth.Identity) (any, error) {
	const day = 24 * time.Hour
	ctx := r.Context()
	var in api.CreateTokenRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if !adminName.MatchString(in.Name) {
		return nil, httpjson.Errorf(api.CodeBadRequest, "a token needs a name of up to 63 letters, digits and . _ -, which the audit log will show")
	}
	if !in.Role.Valid() {
		return nil, httpjson.Errorf(api.CodeBadRequest, "role: %s, %s, %s or %s", api.RoleViewer, api.RoleOperator, api.RoleAdmin, api.RoleGitLab)
	}
	if in.TTLSeconds < 0 || in.TTLSeconds > int64(365*day/time.Second) {
		return nil, httpjson.Errorf(api.CodeBadRequest, "a token may live for up to 365 days")
	}
	ttl := time.Duration(in.TTLSeconds) * time.Second
	if ttl == 0 {
		ttl = 90 * day
	}
	if len(in.Targets) > 100 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "targets: up to 100, please")
	}
	for i, t := range in.Targets {
		// An empty name must not end up meaning "everything".
		t, err := adminText("targets", t, 200)
		if err != nil {
			return nil, err
		}
		if t == "" {
			return nil, httpjson.Errorf(api.CodeBadRequest, "targets: one of the names is empty")
		}
		in.Targets[i] = t
	}

	// The audit log tells tokens apart by their names.
	a.admin.tokens.Lock()
	defer a.admin.tokens.Unlock()
	rows, err := a.db.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(rows, func(t *store.Token) bool { return t.Name == in.Name }) {
		return nil, httpjson.Errorf(api.CodeConflict, "there is already a token named %s; delete it first or choose another name", in.Name)
	}
	now, secret := time.Now().UTC(), id.Secret()
	t := &store.Token{Hash: secrets.Hash(secret), Token: api.Token{
		ID: id.New("tok"), Name: in.Name, Role: in.Role, Targets: in.Targets,
		CreatedBy: who.Name, CreatedAt: now, ExpiresAt: now.Add(ttl),
	}}
	detail := map[string]any{"id": t.ID, "role": t.Role, "expires_at": t.ExpiresAt}
	if len(t.Targets) > 0 {
		detail["targets"] = t.Targets
	}
	if err := a.audit(ctx, who, "token.create", t.Name, detail); err != nil {
		return nil, err
	}
	if err := a.db.PutToken(ctx, t); err != nil {
		return nil, err
	}
	// One string is all a client needs to find the server, to know that it is the
	// right one, and to be let in.
	access := pki.Access{Servers: a.urls(), Fingerprint: a.ca.Fingerprint(), Token: secret}
	return api.CreateTokenResponse{Token: t.Token, Secret: api.Secret(access.String())}, nil
}

func (a adminAPI) deleteToken(r *http.Request, who auth.Identity) (any, error) {
	rows, err := a.db.Tokens(r.Context())
	if err != nil {
		return nil, err
	}
	t, err := adminFind("token", r.PathValue("token"), rows, func(t *store.Token) (string, string) { return t.ID, t.Name })
	if err != nil {
		return nil, err
	}
	if err := a.audit(r.Context(), who, "token.delete", t.Name, map[string]any{"id": t.ID}); err != nil {
		return nil, err
	}
	if err := a.db.DeleteToken(r.Context(), t.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return nil, nil
}
