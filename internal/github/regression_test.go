package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// S-M28: GitHub REST refuses cross-origin redirects and strips Authorization.
func TestRESTCheckRedirect(t *testing.T) {
	t.Parallel()
	var seenOther atomic.Bool
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenOther.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	var apiSrv *httptest.Server
	var redirectTarget string
	apiSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/app/installations":
			http.Redirect(w, r, redirectTarget, http.StatusTemporaryRedirect)
		case "/api/v3/app/same":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	base := apiSrv.Client()
	r := newREST(App{
		URL:    apiSrv.URL,
		Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "secret-jwt", nil }),
	}, base)

	// Cross-host redirect must be refused without contacting other.
	redirectTarget = other.URL + "/steal"
	if _, err := r.installations(t.Context()); err == nil || !strings.Contains(err.Error(), "different origin") {
		t.Fatalf("cross-host redirect = %v, want different origin error", err)
	}
	if seenOther.Load() {
		t.Fatal("cross-host redirect target was contacted")
	}

	// Scheme downgrade (https -> http) must be refused.
	u, _ := url.Parse(apiSrv.URL)
	redirectTarget = "http://" + u.Host + "/api/v3/app/same"
	if _, err := r.installations(t.Context()); err == nil || !strings.Contains(err.Error(), "different origin") {
		t.Fatalf("scheme downgrade redirect = %v, want different origin error", err)
	}

	// Same-origin redirect must succeed.
	redirectTarget = apiSrv.URL + "/api/v3/app/same"
	if _, err := r.installations(t.Context()); err != nil {
		t.Fatalf("same-origin redirect failed: %v", err)
	}

	// Normalized default port (:443) matches https host without port.
	a, _ := url.Parse("https://api.github.com/a")
	b, _ := url.Parse("https://api.github.com:443/b")
	c, _ := url.Parse("https://api.github.com:8443/b")
	if !sameOrigin(a, b) || sameOrigin(a, c) {
		t.Fatalf("sameOrigin port normalization wrong: %v %v", sameOrigin(a, b), sameOrigin(a, c))
	}

	// Original client CheckRedirect must not be mutated.
	if base.CheckRedirect != nil {
		t.Fatal("newREST mutated caller's http.Client")
	}
}

// M56: pages follows rel="next" across multiple Link headers and rejects foreign hosts.
func TestMultipleLinkHeaders(t *testing.T) {
	t.Parallel()
	const base = "https://api.github.com"
	var calls int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		h := make(http.Header)
		h.Set("Content-Type", "application/json")
		body := `[{"id":2}]`
		if req.URL.Query().Get("page") == "" {
			body = `[{"id":1}]`
			// First Link header only has last/title trap; second has rel="next".
			h.Add("Link", `<https://api.github.com/app/installations?per_page=100&page=2>; rel="last"; title="rel=\"next\""`)
			h.Add("Link", `<https://api.github.com/app/installations?per_page=100&page=2>; rel="next"`)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	r := newREST(App{URL: "https://github.com", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "jwt", nil })}, client)
	list, err := r.installations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(list) != 2 || list[0].ID != 1 || list[1].ID != 2 {
		t.Fatalf("calls=%d list=%+v", calls, list)
	}

	// Foreign host in second Link header must still be rejected.
	if _, err := nextPages([]string{
		`<https://api.github.com/app/installations?page=1>; rel="prev"`,
		`<https://evil.example/app/installations?page=2>; rel=next`,
	}, base); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("foreign next link = %v, want error", err)
	}

	// Multi-token rel attribute supported.
	got, err := nextPages([]string{`<https://api.github.com/app/installations?page=3>; rel="first next"`}, base)
	if err != nil || got != "/app/installations?page=3" {
		t.Fatalf("multi-token rel = (%q, %v)", got, err)
	}
}

// M55: single-flight token refresh + 401 invalidation without clobbering newer token + no 401->hasWorkflows.
func TestInstallationTokenSingleFlightAnd401(t *testing.T) {
	t.Parallel()
	var tokenCalls atomic.Int32
	var tokNum atomic.Int32
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": []string{"application/json"}}
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/access_tokens") {
			n := tokNum.Add(1)
			if tokenCalls.Add(1) == 1 {
				<-release
			}
			exp := time.Now().Add(time.Hour).Format(time.RFC3339)
			body := fmt.Sprintf(`{"token":"ghs_%d","expires_at":"%s"}`, n, exp)
			return &http.Response{StatusCode: http.StatusCreated, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if strings.HasSuffix(req.URL.Path, "/actions/workflows") {
			if req.URL.Path == "/repos/me/unauth/actions/workflows" {
				return &http.Response{StatusCode: http.StatusUnauthorized, Header: h, Body: io.NopCloser(strings.NewReader(`{"message":"Bad credentials"}`))}, nil
			}
			if req.URL.Path == "/repos/me/forbidden/actions/workflows" {
				return &http.Response{StatusCode: http.StatusForbidden, Header: h, Body: io.NopCloser(strings.NewReader(`{"message":"Resource not accessible by integration"}`))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(`{"total_count":1}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Header: h, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	r := newREST(App{URL: "https://github.com", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "jwt", nil })}, client)

	// 8 concurrent callers share 1 token request.
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	errs := make([]error, 8)
	for i := range 8 {
		wg.Go(func() {
			tokens[i], errs[i] = r.installationToken(t.Context(), 7)
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("tokenCalls = %d, want 1", got)
	}
	for i := range 8 {
		if errs[i] != nil || tokens[i] != "ghs_1" {
			t.Fatalf("caller %d = (%q, %v), want (ghs_1, nil)", i, tokens[i], errs[i])
		}
	}

	// Delayed invalidation for an older token must NOT wipe out a newer token.
	r.invalidateToken(7, "ghs_0")
	if tok, err := r.installationToken(t.Context(), 7); err != nil || tok != "ghs_1" {
		t.Fatalf("stale invalidation cleared live token: (%q, %v)", tok, err)
	}

	// hasWorkflows must NOT convert 401 into true, and must invalidate ghs_1.
	s := &source{rest: r, repos: map[string]checked{}}
	var mu sync.Mutex
	yes, err := s.hasWorkflows(t.Context(), 7, repository{ID: 1, FullName: "me/unauth"}, &mu)
	if err == nil || yes {
		t.Fatalf("401 hasWorkflows = (%v, %v), want (false, error)", yes, err)
	}
	if _, ok := r.tokens[7]; ok {
		t.Fatal("401 from workflows did not invalidate cached token")
	}

	// 403 without Retry-After still assumes workflows exist (missing actions: read).
	yes, err = s.hasWorkflows(t.Context(), 7, repository{ID: 2, FullName: "me/forbidden"}, &mu)
	if err != nil || !yes {
		t.Fatalf("403 hasWorkflows = (%v, %v), want (true, nil)", yes, err)
	}
}

// M53: partial repo failure preserves that repo without dropping healthy siblings,
// and grace period does not reset on every ask() where installations() succeeds.
func TestPartialRepoFailureAndGracePeriod(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := githubtest.NewInMemory(t)
		g.Install("me", "User", "me/good", "me/bad", "me/deleted")
		var failBad atomic.Bool
		g.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if failBad.Load() && r.URL.Path == "/api/v3/repos/me/bad/actions/workflows" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"message":"boom"}`)
				return true
			}
			return false
		})
		signer, err := KeySigner(githubtest.ClientID, g.KeyPEM)
		if err != nil {
			t.Fatal(err)
		}
		s := &source{
			app:    App{Name: "app", URL: g.URL, ClientID: githubtest.ClientID, Signer: signer},
			rest:   newREST(App{URL: g.URL, Signer: signer}, g.HTTP()),
			places: map[int64]*place{}, repos: map[string]checked{},
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))

		// Initial healthy discovery.
		s.ask(t.Context(), nil, log)
		if len(s.places) != 1 {
			t.Fatalf("places = %v", s.places)
		}
		var instID int64
		for id := range s.places {
			instID = id
		}
		p := s.places[instID]
		if len(p.wanted) != 3 {
			t.Fatalf("initial wanted = %+v, want 3", p.wanted)
		}

		// Now me/bad fails with 500, me/deleted disappears, me/new appears.
		failBad.Store(true)
		g.Repos("me", "me/good", "me/bad", "me/new")
		s.repos = map[string]checked{} // force re-checking workflows
		s.ask(t.Context(), nil, log)

		var names []string
		for _, f := range p.wanted {
			names = append(names, f.name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"me/bad", "me/good", "me/new"}) {
			t.Fatalf("wanted after partial failure = %v, want [me/bad me/good me/new]", names)
		}
		if p.err != nil {
			t.Fatalf("partial repo failure set installation-wide p.err: %v", p.err)
		}
		if got := s.problem(p, &store.Target{Name: "me/good", URL: g.URL + "/me/good"}); got != "" {
			t.Fatalf("healthy sibling got problem: %q", got)
		}
		// Within failingFor grace period: suppressed.
		if got := s.problem(p, &store.Target{Name: "me/bad", URL: g.URL + "/me/bad"}); got != "" {
			t.Fatalf("me/bad problem before grace period = %q", got)
		}
		// Repeat ask() after failingFor: grace period must NOT have reset.
		time.Sleep(failingFor + time.Second)
		s.ask(t.Context(), nil, log)
		if got := s.problem(p, &store.Target{Name: "me/bad", URL: g.URL + "/me/bad"}); !strings.Contains(got, "500") {
			t.Fatalf("me/bad problem after grace period = %q, want 500 trouble", got)
		}
	})
}

// M54: rate limit in look() stops remaining workflow requests, preserves prior repos,
// and worker.open() rechecks rate limit after acquiring the connect semaphore.
func TestRateLimitStopsLookAndOpenRechecks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var workflowCalls atomic.Int32
		repos := []repository{}
		for i := range 20 {
			repos = append(repos, repository{ID: int64(i + 1), FullName: fmt.Sprintf("me/r%d", i)})
		}
		var sb strings.Builder
		sb.WriteString(`{"repositories":[`)
		for i, r := range repos {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"id":%d,"full_name":%q}`, r.ID, r.FullName)
		}
		sb.WriteString(`]}`)

		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			h := http.Header{"Content-Type": []string{"application/json"}}
			switch {
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/access_tokens"):
				body := fmt.Sprintf(`{"token":"ghs_1","expires_at":"%s"}`, time.Now().Add(time.Hour).Format(time.RFC3339))
				return &http.Response{StatusCode: http.StatusCreated, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			case req.URL.Path == "/installation/repositories":
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(sb.String()))}, nil
			case strings.HasSuffix(req.URL.Path, "/actions/workflows"):
				workflowCalls.Add(1)
				h.Set("Retry-After", "60")
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h, Body: io.NopCloser(strings.NewReader(`{"message":"rate limit"}`))}, nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Header: h, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})}
		s := &source{
			rest:  newREST(App{URL: "https://github.com", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "jwt", nil })}, client),
			repos: map[string]checked{},
		}
		p := &place{wanted: []found{{1, "me/r0"}, {19, "me/r19"}}}
		err := s.look(t.Context(), 1, p, true)
		if patience(err) == 0 {
			t.Fatalf("look err = %v, want rate limit error", err)
		}
		if n := workflowCalls.Load(); n > connecting {
			t.Fatalf("workflowCalls = %d, want <= %d (stopped on rate limit)", n, connecting)
		}
		if len(p.wanted) != 2 {
			t.Fatalf("prior wanted repos lost during rate limit: %+v", p.wanted)
		}

		// worker.open must not call ensure while rate limited after waiting on connect.
		lim := &limit{}
		src := &source{connect: make(chan struct{}, 1)}
		src.connect <- struct{}{} // hold slot
		w := &worker{source: src, limit: lim}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := w.open(ctx)
			done <- err
		}()
		synctest.Wait()
		lim.hit(&Error{Status: http.StatusTooManyRequests, RetryAfter: time.Minute})
		<-src.connect // release slot while rate limit is active
		synctest.Wait()
		// Must still be sleeping (not holding slot, not returning).
		if len(src.connect) != 0 {
			t.Fatal("worker held connect semaphore while sleeping on rate limit")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("worker.open err = %v, want context.Canceled", err)
		}
	})
}

// B-H14 & B-H15: target resolution DB failure preserves live workers and scale sets,
// and stopping a target uses EndIf after stopping its worker.
func TestArrangePreservesUnresolvedAndUsesEndIf(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "scale set ready", w.sets("acme linux"))
		tgt := w.target("acme")
		if tgt.ID == "" {
			w.Fatal("missing target acme")
		}

		// Put a live jobless VM on acme.
		ins, err := w.fleet.Launch(w.Context(), fleet.Launch{
			Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, App: "app",
		})
		if err != nil {
			w.Fatal(err)
		}
		insID := ins.ID

		// Simulate a target resolution error by calling arrange directly with a
		// conflicting non-github target or verifying unresolved worker preservation:
		// easiest direct test is canceling DB context? Use a dedicated controller
		// with a real failing store state: put a non-github target with the same URL
		// after clearing the kv mapping so ResolveGitHubTarget returns ErrExists.
		if err := w.db.Set(w.Context(), fmt.Sprintf("github.target/%s/false/%d", w.github.URL, 1), nil); err != nil {
			w.Fatal(err)
		}
		w.stop()

		// Verify arrange with a real ResolveGitHubTarget failure preserves live work.
		ctx, cancel := context.WithCancel(w.Context())
		defer cancel()
		f, err := fleet.Open(ctx, w.db, w.box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, w.log)
		if err != nil {
			w.Fatal(err)
		}
		c := &Controller{DB: w.db, Box: w.box, Fleet: f, Apps: []config.GitHub{w.config}, Sizes: sizes, HTTP: w.http, Log: w.log}
		c.init()
		s := &source{
			app:   App{Name: "app", URL: w.github.URL, ClientID: githubtest.ClientID},
			known: true,
			places: map[int64]*place{
				tgt.InstallationID: {
					targetType: "Organization",
					known:      true,
					wanted:     []found{{999, "acme"}}, // same URL, will fail against non-github target
				},
			},
		}
		// Insert a non-github target at a different URL for a second entry that fails.
		if err := w.db.PutTarget(ctx, &store.Target{ID: "tgt_gl_block", Kind: "gitlab", Name: "block", URL: w.github.URL + "/block"}); err != nil {
			w.Fatal(err)
		}
		s.places[tgt.InstallationID].wanted = []found{{888, "block"}}
		c.sources = []*source{s}

		// Pretend an existing worker is already running for tgt.
		wCtx, wStop := context.WithCancel(ctx)
		wDone := make(chan struct{})
		go func() { <-wCtx.Done(); close(wDone) }()
		d := duty{source: s, target: tgt.ID, name: tgt.Name, installation: tgt.InstallationID, label: "linux"}
		c.running[d] = &running{stop: wStop, done: wDone}

		targets, err := w.db.Targets(ctx)
		if err != nil {
			w.Fatal(err)
		}
		if err := c.arrange(ctx, targets); err == nil {
			w.Fatal("expected ResolveGitHubTarget error")
		}
		// Target must NOT be marked Gone, worker must still be running, VM must still exist.
		after, err := w.db.Target(ctx, tgt.ID)
		if err != nil || after.Gone {
			w.Fatalf("target after unresolved arrange = (%+v, %v), want Gone=false", after, err)
		}
		if c.running[d] == nil {
			w.Fatal("existing worker was stopped despite unresolved installation error")
		}
		if len(f.Instances(func(i *store.Instance) bool { return i.ID == insID })) != 1 {
			w.Fatal("live VM was ended despite unresolved installation error")
		}
		wStop()
		<-wDone

		// B-H15: when the target genuinely becomes Gone, a VM that started a job must survive.
		if err := f.Started(ctx, insID, "job_1"); err != nil {
			w.Fatal(err)
		}
		s.places = map[int64]*place{}
		targets, err = w.db.Targets(ctx)
		if err != nil {
			w.Fatal(err)
		}
		if err := c.arrange(ctx, targets); err != nil {
			w.Fatal(err)
		}
		if len(f.Instances(func(i *store.Instance) bool { return i.ID == insID })) != 1 {
			w.Fatal("VM with running job was killed when target went away")
		}
	})
}

// M58: org App repo error explains Administration requirement and points to org settings.
func TestExplainOrgRepo(t *testing.T) {
	t.Parallel()
	target := &store.Target{Name: "acme/site", URL: "https://github.com/acme/site"}
	got := explainFor(&Error{Status: http.StatusForbidden, Message: "Resource not accessible by integration"}, target, true)
	for _, want := range []string{
		`the repository permission "Administration"`,
		`only`,
		`Self-hosted runners`,
		`https://github.com/organizations/acme/settings/installations`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("got %q without %q", got, want)
		}
	}
	if len(got) > 700 {
		t.Errorf("org repo explanation too long: %d chars", len(got))
	}
}

// M59: disconnected DB App shadowed by a config-file App is removed cleanly.
func TestShadowedDisconnectedAppRemoved(t *testing.T) {
	t.Parallel()
	g := githubtest.NewInMemory(t)
	key := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(key, g.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	db := storetest.Open(t)
	ctx := t.Context()

	removed := &store.App{ID: "app_removed", Name: "shared", URL: g.URL, ClientID: "Iv1.old", CreatedAt: time.Now(), Removed: time.Now()}
	active := &store.App{ID: "app_active", Name: "other", URL: g.URL, ClientID: "Iv1.other", CreatedAt: time.Now()}
	if err := db.PutApp(ctx, removed); err != nil {
		t.Fatal(err)
	}
	if err := db.PutApp(ctx, active); err != nil {
		t.Fatal(err)
	}

	c := &Controller{
		DB: db,
		Apps: []config.GitHub{
			{Name: "shared", URL: g.URL, ClientID: "Iv1.file", PrivateKeyFile: key},
			{Name: "other", URL: g.URL, ClientID: "Iv1.file2", PrivateKeyFile: key},
		},
		HTTP: g.HTTP(),
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	c.init()
	if err := c.load(ctx); err != nil {
		t.Fatal(err)
	}
	if len(c.shadowed) != 1 || c.shadowed[0].ID != "app_removed" {
		t.Fatalf("shadowed = %+v, want [app_removed]", c.shadowed)
	}
	if err := c.disconnect(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	apps, err := db.Apps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].ID != "app_active" {
		t.Fatalf("remaining apps = %+v, want [app_active]", apps)
	}
}

// M60: Controller.Run backs off on DB errors instead of tight-spinning when s.next is in the past.
func TestControllerRunDBBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, githubtest.NewInMemory(t))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f, err := fleet.Open(ctx, w.db, w.box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, w.log)
		if err != nil {
			t.Fatal(err)
		}
		var errCount atomic.Int32
		log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
			if strings.Contains(string(p), "could not bring the work for GitHub up to date") {
				errCount.Add(1)
			}
			return len(p), nil
		}), nil))
		c := &Controller{DB: w.db, Box: w.box, Fleet: f, Apps: []config.GitHub{w.config}, Sizes: sizes, HTTP: w.http, Log: log}
		c.init()
		// Seed owner key so Run enters its main loop, then close DB after the
		// initial healthy round to force repeated round errors with a past s.next.
		if err := w.db.Set(ctx, keyOwner, []byte("owner-1")); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		synctest.Wait()
		if err := w.db.Close(); err != nil {
			t.Fatal(err)
		}
		c.Refresh()
		time.Sleep(10 * time.Second)
		cancel()
		<-done
		if n := errCount.Load(); n == 0 || n > 10 {
			t.Fatalf("error rounds in 10s = %d, want backoff (1..10)", n)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// On the first ask after a server restart, transient per-repository workflow
// listing failures (HTTP 502/500) must preserve existing active durable targets
// and their exact remote scale set IDs without deleting or recreating them,
// while newly unknown repositories must not spuriously get targets or workers.
func TestRestartPartialWorkflowFailurePreservesDurableTargets(t *testing.T) {
	inWorld(t, func(w *world) {
		w.machine("two", windows)
		w.github.Install("ann", "User", "ann/a", "ann/b")
		w.within(time.Minute, "all four scale sets", w.sets("ann/a linux", "ann/a windows", "ann/b linux", "ann/b windows"))

		tgtA := w.target("ann/a")
		tgtB := w.target("ann/b")
		if tgtA.ID == "" || tgtB.ID == "" {
			w.Fatalf("missing targets: a=%+v b=%+v", tgtA, tgtB)
		}
		origSets := map[string]int{}
		sets, err := w.db.ScaleSets(w.Context())
		if err != nil {
			w.Fatal(err)
		}
		if len(sets) != 4 {
			w.Fatalf("initial scale sets = %d, want 4", len(sets))
		}
		for _, s := range sets {
			if s.RemoteID == 0 {
				w.Fatalf("scale set missing remote ID: %+v", s)
			}
			origSets[s.TargetID+"/"+s.Label] = s.RemoteID
		}

		// Simulate restart with a newly added unknown repo and workflow listing
		// returning 502 for ann/a and ann/brand-new, and 500 for ann/b.
		w.stop()
		w.github.Repos("ann", "ann/a", "ann/b", "ann/brand-new")
		var failWorkflows atomic.Bool
		failWorkflows.Store(true)
		var sawA, sawB, sawNew atomic.Bool
		w.github.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
			if !failWorkflows.Load() {
				return false
			}
			switch r.URL.Path {
			case "/api/v3/repos/ann/a/actions/workflows":
				sawA.Store(true)
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(rw, `{"message":"bad gateway"}`)
				return true
			case "/api/v3/repos/ann/b/actions/workflows":
				sawB.Store(true)
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(rw, `{"message":"server error"}`)
				return true
			case "/api/v3/repos/ann/brand-new/actions/workflows":
				sawNew.Store(true)
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(rw, `{"message":"bad gateway"}`)
				return true
			}
			return false
		})
		w.serve()
		w.within(time.Minute, "post-restart workflow checks", func() bool {
			return sawA.Load() && sawB.Load() && sawNew.Load()
		})
		// Stay in the failing state across multiple rounds and past failingFor.
		time.Sleep(failingFor + 2*time.Minute)

		if got := w.github.ScaleSets(); !slices.Equal(got, []string{"ann/a linux", "ann/a windows", "ann/b linux", "ann/b windows"}) {
			w.Fatalf("scale sets after restart failure = %v, want original 4", got)
		}
		if gotA, gotB := w.target("ann/a"), w.target("ann/b"); gotA.ID != tgtA.ID || gotA.Gone || gotB.ID != tgtB.ID || gotB.Gone {
			w.Fatalf("targets changed: a=%+v b=%+v", gotA, gotB)
		}
		if gotNew := w.target("ann/brand-new"); gotNew.ID != "" {
			w.Fatalf("newly unknown repo spuriously created target: %+v", gotNew)
		}
		afterSets, err := w.db.ScaleSets(w.Context())
		if err != nil {
			w.Fatal(err)
		}
		if len(afterSets) != 4 {
			w.Fatalf("scale sets in DB = %d, want 4", len(afterSets))
		}
		for _, s := range afterSets {
			key := s.TargetID + "/" + s.Label
			if s.RemoteID != origSets[key] {
				w.Fatalf("scale set %s remote ID changed from %d to %d", key, origSets[key], s.RemoteID)
			}
		}
		if !w.says("ann/a", "502")() || !w.says("ann/b", "500")() {
			w.Fatalf("expected transient errors reported after grace period: a=%q b=%q", w.target("ann/a").Error, w.target("ann/b").Error)
		}

		// Jobs on preserved scale sets still succeed during the transient outage.
		w.succeeds(3*time.Minute,
			w.job("ann/a", "linux", time.Second),
			w.job("ann/b", "windows", time.Second),
		)

		// Recovery clears errors and keeps the exact same remote IDs; now the
		// previously unknown repo is discovered cleanly.
		failWorkflows.Store(false)
		w.within(3*time.Minute, "errors cleared and new repo added", func() bool {
			return w.target("ann/a").Error == "" && w.target("ann/b").Error == "" && w.target("ann/brand-new").ID != ""
		})
		recoveredSets, err := w.db.ScaleSets(w.Context())
		if err != nil {
			w.Fatal(err)
		}
		gotByKey := map[string]int{}
		for _, s := range recoveredSets {
			gotByKey[s.TargetID+"/"+s.Label] = s.RemoteID
		}
		for key, wantID := range origSets {
			if gotByKey[key] != wantID {
				w.Fatalf("after recovery scale set %s remote ID changed from %d to %d", key, wantID, gotByKey[key])
			}
		}
	})
}

// Mixed post-restart discovery: transient failure preserves the target and
// remote ID, renamed target with transient failure keeps its identity and
// remote ID, healthy sibling keeps serving, and definitive no-workflow,
// disabled/archived, and policy-excluded targets are handled properly.
func TestRestartPartialWorkflowFailureSiblingAndDefinitiveStates(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("ann", "User",
			"ann/a", "ann/b", "ann/empty", "ann/archived", "ann/disabled", "ann/excluded", "ann/renamed",
		)
		w.within(time.Minute, "initial scale sets", w.sets(
			"ann/a linux", "ann/archived linux", "ann/b linux", "ann/disabled linux",
			"ann/empty linux", "ann/excluded linux", "ann/renamed linux",
		))
		tgtA := w.target("ann/a")
		tgtB := w.target("ann/b")
		tgtRenamed := w.target("ann/renamed")
		origRemote := map[string]int{}
		sets, err := w.db.ScaleSets(w.Context())
		if err != nil {
			w.Fatal(err)
		}
		for _, s := range sets {
			origRemote[s.TargetID] = s.RemoteID
		}

		// Archive ann/archived, rename ann/renamed, and patch disabled=true for
		// ann/disabled in githubtest's real repositories response while keeping
		// every authentic immutable repo ID untouched.
		w.stop()
		w.github.Archive("ann", "ann/archived")
		w.github.Rename("ann/renamed", "ann/renamed-new")
		w.github.Repos("ann",
			"ann/a", "ann/b", "ann/empty", "ann/archived", "ann/disabled", "ann/excluded", "ann/renamed-new", "ann/new",
		)
		w.github.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/api/v3/repos/ann/a/actions/workflows",
				"/api/v3/repos/ann/renamed-new/actions/workflows",
				"/api/v3/repos/ann/new/actions/workflows":
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(rw, `{"message":"bad gateway"}`)
				return true
			case "/api/v3/repos/ann/empty/actions/workflows":
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(rw, `{"total_count":0,"workflows":[]}`)
				return true
			}
			return false
		})
		baseRT := w.http.Transport
		w.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := baseRT.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if req.URL.Path == "/api/v3/installation/repositories" && resp.StatusCode == http.StatusOK {
				body, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr == nil {
					patched := strings.Replace(string(body), `"full_name":"ann/disabled"`, `"full_name":"ann/disabled","disabled":true`, 1)
					resp.Body = io.NopCloser(strings.NewReader(patched))
					resp.ContentLength = int64(len(patched))
				}
			}
			return resp, nil
		})}

		w.config.Except = []string{"ann/excluded"}
		w.serve()

		// Definitive removals must still happen while transient failures keep
		// their targets and healthy sibling ann/b serves normally.
		w.within(2*time.Minute, "definitive removals", func() bool {
			got := w.github.ScaleSets()
			return slices.Equal(got, []string{"ann/a linux", "ann/archived linux", "ann/b linux", "ann/disabled linux", "ann/renamed-new linux"}) &&
				w.target("ann/archived").Gone && w.target("ann/disabled").Gone
		})
		if got := w.target("ann/new"); got.ID != "" {
			w.Fatalf("newly unknown repo got target: %+v", got)
		}
		if got := w.target("ann/b"); got.ID != tgtB.ID || got.Gone || got.Error != "" {
			w.Fatalf("healthy sibling ann/b affected: %+v", got)
		}
		w.succeeds(3*time.Minute, w.job("ann/b", "linux", time.Second))

		if got := w.target("ann/a"); got.ID != tgtA.ID || got.Gone {
			w.Fatalf("ann/a target changed: %+v", got)
		}
		if got := w.target("ann/renamed-new"); got.ID != tgtRenamed.ID || got.Gone {
			w.Fatalf("ann/renamed-new target changed: %+v", got)
		}
		afterSets, err := w.db.ScaleSets(w.Context())
		if err != nil {
			w.Fatal(err)
		}
		gotRemote := map[string]int{}
		for _, s := range afterSets {
			gotRemote[s.TargetID] = s.RemoteID
		}
		for _, id := range []string{tgtA.ID, tgtB.ID, tgtRenamed.ID} {
			if gotRemote[id] != origRemote[id] {
				w.Fatalf("target %s remote ID changed from %d to %d", id, origRemote[id], gotRemote[id])
			}
		}
	})
}

// Per-repository errors in arrange() only preserve targets whose authoritative
// targetID matches, and never trigger leave() against a recreated repository
// sharing the same name. durableRepoTargets also rejects targets owned by
// another App, another installation, or already marked Gone.
func TestRepoErrIdentityAndDurableOwnershipChecks(t *testing.T) {
	t.Parallel()
	db := storetest.Open(t)
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	const appURL = "https://github.example"
	const instID = int64(10)

	// Seed active targets with authoritative bindings: one owned by app/inst10,
	// one by other-app/inst10, one by app/inst20, and one marked Gone.
	targets := []*store.Target{
		{ID: "tgt_mine", Kind: "github", App: "app", Name: "ann/mine", URL: appURL + "/ann/mine", InstallationID: instID},
		{ID: "tgt_other_app", Kind: "github", App: "other", Name: "ann/other-app", URL: appURL + "/ann/other-app", InstallationID: instID},
		{ID: "tgt_other_inst", Kind: "github", App: "app", Name: "ann/other-inst", URL: appURL + "/ann/other-inst", InstallationID: 20},
		{ID: "tgt_gone", Kind: "github", App: "app", Name: "ann/gone", URL: appURL + "/ann/gone", InstallationID: instID, Gone: true},
	}
	active := map[string]*store.Target{}
	for i, tgt := range targets {
		if err := db.PutTarget(ctx, tgt); err != nil {
			t.Fatal(err)
		}
		if err := db.Set(ctx, targetKey(appURL, true, int64(100+i)), []byte(tgt.ID)); err != nil {
			t.Fatal(err)
		}
		if !tgt.Gone {
			active[tgt.ID] = tgt
		}
	}
	// Add scale sets for arrange() checks.
	for _, tgt := range targets {
		if err := db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_" + tgt.ID, TargetID: tgt.ID, Label: "linux", RemoteID: 50}); err != nil {
			t.Fatal(err)
		}
	}

	s := &source{
		app:    App{Name: "app", URL: appURL, ClientID: "Iv1.test"},
		known:  true,
		db:     db,
		active: active,
	}
	repos := []repository{
		{ID: 100, FullName: "ann/mine"},
		{ID: 101, FullName: "ann/other-app"},
		{ID: 102, FullName: "ann/other-inst"},
		{ID: 103, FullName: "ann/gone"},
		{ID: 104, FullName: "ann/unknown"},
	}
	bound, err := s.durableRepoTargets(ctx, instID, repos)
	if err != nil {
		t.Fatal(err)
	}
	if len(bound) != 1 || bound[100] != "tgt_mine" {
		t.Fatalf("durableRepoTargets = %v, want map[100:tgt_mine]", bound)
	}

	// Test arrange() directly:
	// - tgt_old shares name "ann/recreated" with a repoErr for a DIFFERENT repo
	//   (id=999, targetID="") -> must NOT preserve, must NOT leave, must NOT copy
	//   the 502 error, must mark Gone.
	// - tgt_match has a matching repoErr (id=200, targetID="tgt_match") -> must
	//   preserve without leaving or marking Gone.
	tgtOld := &store.Target{ID: "tgt_old", Kind: "github", App: "app", Name: "ann/recreated", URL: appURL + "/ann/recreated", InstallationID: instID}
	tgtMatch := &store.Target{ID: "tgt_match", Kind: "github", App: "app", Name: "ann/match", URL: appURL + "/ann/match", InstallationID: instID}
	for _, tgt := range []*store.Target{tgtOld, tgtMatch} {
		if err := db.PutTarget(ctx, tgt); err != nil {
			t.Fatal(err)
		}
		if err := db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_" + tgt.ID, TargetID: tgt.ID, Label: "linux", RemoteID: 77}); err != nil {
			t.Fatal(err)
		}
	}
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-failingFor - time.Second)
	s.places = map[int64]*place{
		instID: {
			targetType: "User",
			known:      true,
			usable:     map[string]bool{"ann/recreated": true, "ann/match": true},
			repoErrs: map[string]repoErr{
				"ann/recreated": {id: 999, targetID: "", err: &Error{Status: http.StatusBadGateway}, since: past},
				"ann/match":     {id: 200, targetID: "tgt_match", err: &Error{Status: http.StatusBadGateway}, since: past},
			},
		},
	}
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, HTTP: http.DefaultClient, Log: log}
	c.init()
	c.sources = []*source{s}
	if err := c.arrange(ctx, []*store.Target{tgtOld, tgtMatch}); err != nil {
		t.Fatal(err)
	}
	gotOld, err := db.Target(ctx, "tgt_old")
	if err != nil {
		t.Fatal(err)
	}
	if !gotOld.Gone || gotOld.Error != "" {
		t.Fatalf("tgt_old = %+v, want Gone=true and Error=\"\"", gotOld)
	}
	gotMatch, err := db.Target(ctx, "tgt_match")
	if err != nil {
		t.Fatal(err)
	}
	if gotMatch.Gone || !strings.Contains(gotMatch.Error, "502") {
		t.Fatalf("tgt_match = %+v, want Gone=false and 502 error", gotMatch)
	}
	if len(c.running) != 0 {
		t.Fatalf("expected no leave workers started, got %d", len(c.running))
	}
}

// Renaming invalidates the workflow cache without changing the repository ID.
func TestDisconnectDuringWorkflowOutage(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Install("ann", "User", "ann/a")
				app := w.connect("connected")
				w.within(time.Minute, "initial set", w.sets("ann/a linux"))
				id := w.target("ann/a").ID
				w.github.Fail(func(r *http.Request) int {
					if strings.HasSuffix(r.URL.Path, "/actions/workflows") {
						return http.StatusBadGateway
					}
					return 0
				})
				w.github.Rename("ann/a", "ann/b")
				w.within(2*time.Minute, "same target during the outage", func() bool {
					return w.target("ann/b").ID == id
				})
				if restart {
					w.stop()
				}
				app.Removed = time.Now()
				if err := w.db.PutApp(w.Context(), app); err != nil {
					w.Fatal(err)
				}
				if restart {
					w.serve()
				} else {
					w.c.Refresh()
				}
				w.within(3*time.Minute, "scale set and App removed", func() bool {
					if w.apps() != 0 {
						return false
					}
					if got := w.github.ScaleSets(); len(got) != 0 {
						w.Fatalf("lost App before deleting scale sets: %v", got)
					}
					return true
				})
			}, func(w *world) { w.config = config.GitHub{Name: "connected"} })
		})
	}
}

func TestResumeInstallationDuringWorkflowOutage(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("ann", "User", "ann/a")
		w.within(time.Minute, "initial set", w.sets("ann/a linux"))
		id := w.target("ann/a").ID
		w.github.Suspend("ann", true)
		w.within(2*time.Minute, "suspended", w.says("ann/a", "suspended"))
		w.github.Rename("ann/a", "ann/b")
		w.github.Fail(func(r *http.Request) int {
			if strings.HasSuffix(r.URL.Path, "/actions/workflows") {
				return http.StatusBadGateway
			}
			return 0
		})
		w.github.Suspend("ann", false)
		w.within(3*time.Minute, "resumed the original target", func() bool {
			got := w.target("ann/b")
			return got.ID == id && !got.Gone
		})
		w.succeeds(3*time.Minute, w.job("ann/b", "linux", time.Second))
	})
}

// When a repository is deleted and recreated with the same name (new
// immutable GitHub ID), the retired target's old scale set is left (never
// permanently blocking the new target with foreign()), and the DB row is removed.
func TestRetiredTargetLeavesOldScaleSet(t *testing.T) {
	t.Run("recreated repo drains and deletes old scale set", func(t *testing.T) {
		inWorld(t, func(w *world) {
			w.github.Install("me", "User", "me/app")
			w.within(time.Minute, "initial scale set", w.sets("me/app linux"))
			oldID := w.target("me/app").ID

			// Keep a job running on the old scale set while recreating the repo.
			job := w.job("me/app", "linux", 10*time.Minute)
			time.Sleep(time.Minute)

			w.github.RecreateRepo("me/app")
			w.c.Refresh()

			w.within(2*time.Minute, "new target created and old target retired", func() bool {
				oldTgt, err := w.db.Target(w.Context(), oldID)
				if err != nil || !oldTgt.Gone || !strings.HasSuffix(oldTgt.URL, "#deleted-"+oldID) {
					return false
				}
				cur := w.target("me/app")
				return cur.ID != "" && cur.ID != oldID && !cur.Gone
			})
			// The running job completes cleanly and the old scale set is deleted.
			w.succeeds(15*time.Minute, job)
			// Match TestForeignScaleSet: after foreign() hits the 5m backoff cap,
			// the new target retries within 8m once the old scale set is deleted.
			w.within(8*time.Minute, "new target takes over and runs jobs", func() bool {
				cur := w.target("me/app")
				return cur.ID != "" && cur.Error == "" && len(w.github.ScaleSets()) == 1
			})
			w.succeeds(5*time.Minute, w.job("me/app", "linux", time.Second))
			sets, err := w.db.ScaleSets(w.Context())
			if err != nil {
				w.Fatal(err)
			}
			for _, s := range sets {
				if s.TargetID == oldID {
					w.Fatalf("retired target scale set row survived: %+v", s)
				}
			}
		})
	})

	t.Run("retired target leaves after restart without using deleted fragment URL", func(t *testing.T) {
		inWorld(t, func(w *world) {
			w.github.Install("me", "User", "me/app")
			w.within(time.Minute, "initial scale set", w.sets("me/app linux"))
			oldID := w.target("me/app").ID

			w.stop()
			w.github.RecreateRepo("me/app")
			// Persist the retired target state as if the controller crashed right
			// after ResolveGitHubTarget retired oldID and before leave started.
			if _, err := w.db.UpdateTarget(w.Context(), oldID, func(tgt *store.Target) error {
				tgt.Gone = true
				tgt.URL = tgt.URL + "#deleted-" + tgt.ID
				return nil
			}); err != nil {
				w.Fatal(err)
			}
			w.serve()

			w.within(3*time.Minute, "old scale set left and replaced", func() bool {
				sets, err := w.db.ScaleSets(w.Context())
				if err != nil {
					return false
				}
				for _, s := range sets {
					if s.TargetID == oldID {
						return false
					}
				}
				cur := w.target("me/app")
				return cur.ID != "" && cur.ID != oldID && cur.Error == "" && len(w.github.ScaleSets()) == 1
			})
			w.succeeds(3*time.Minute, w.job("me/app", "linux", time.Second))
		})
	})

	t.Run("retired target never deletes foreign scale set with same name", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			g := githubtest.NewInMemory(t)
			g.Install("me", "User", "me/app")
			w := newWorld(t, g)
			w.serve()
			w.machine("one", linux)
			w.within(time.Minute, "initial scale set", w.sets("me/app linux"))
			oldID := w.target("me/app").ID

			// Replace the remote scale set with a foreign one (different ID, same name).
			w.stop()
			g.RemoveSet("me/app", "linux")
			g2 := newWorld(t, g)
			g2.config.Only = []string{"me/app"}
			g.RecreateRepo("me/app")
			// Mark oldID retired in DB while its stale ScaleSet row still points to old RemoteID.
			if _, err := w.db.UpdateTarget(w.Context(), oldID, func(tgt *store.Target) error {
				tgt.Gone = true
				tgt.URL = tgt.URL + "#deleted-" + tgt.ID
				return nil
			}); err != nil {
				w.Fatal(err)
			}
			// Foreign server creates a new scale set named "linux" on me/app.
			g2.serve()
			g2.machine("one", linux)
			g2.within(2*time.Minute, "foreign scale set created", func() bool {
				return len(g.ScaleSets()) == 1 && g2.target("me/app").Error == ""
			})

			w.serve()
			// Our retired target forgets its stale DB row without deleting g2's scale set.
			w.within(2*time.Minute, "retired DB row forgotten", func() bool {
				sets, err := w.db.ScaleSets(w.Context())
				if err != nil {
					return false
				}
				for _, s := range sets {
					if s.TargetID == oldID {
						return false
					}
				}
				return true
			})
			if got := g.ScaleSets(); !slices.Equal(got, []string{"me/app linux"}) {
				w.Fatalf("foreign scale set was deleted: %v", got)
			}
			w.within(2*time.Minute, "new target reports foreign without deleting it", w.says("me/app", "already has a scale set"))
			g2.succeeds(3*time.Minute, g2.job("me/app", "linux", time.Second))
		})
	})

	t.Run("simultaneous rename collision does not leave live renamed target", func(t *testing.T) {
		db := storetest.Open(t)
		ctx := t.Context()
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		const appURL = "https://github.example"
		const instID = int64(10)
		box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
		if err != nil {
			t.Fatal(err)
		}
		f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
		if err != nil {
			t.Fatal(err)
		}
		// Seed tgt_a (repo ID 100, currently at ann/a) and tgt_c (repo ID 300, currently at ann/c).
		tgtA, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: targetKey(appURL, true, 100), App: "app", Name: "ann/a", URL: appURL + "/ann/a", InstallationID: instID, NewID: "tgt_a",
		})
		if err != nil {
			t.Fatal(err)
		}
		tgtC, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: targetKey(appURL, true, 300), App: "app", Name: "ann/c", URL: appURL + "/ann/c", InstallationID: instID, NewID: "tgt_c",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_a", TargetID: tgtA.ID, Label: "linux", RemoteID: 42}); err != nil {
			t.Fatal(err)
		}
		s := &source{
			app:     App{Name: "app", URL: appURL, ClientID: "Iv1.test", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "tok", nil })},
			policy:  config.Policy{Labels: []string{"linux"}},
			known:   true,
			connect: make(chan struct{}, 1),
			places: map[int64]*place{
				instID: {
					targetType: "User",
					known:      true,
					usable:     map[string]bool{"ann/a": true, "ann/b": true},
					// Process colliding ann/a (300) BEFORE renamed ann/b (100).
					wanted: []found{{300, "ann/a"}, {100, "ann/b"}},
				},
			},
		}
		c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, HTTP: http.DefaultClient, Log: log}
		c.init()
		c.sources = []*source{s}
		defer c.stop(func(duty) bool { return true })
		// Prevent started workers from talking to real network by using an unreachable transport.
		c.HTTP = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, context.Canceled
		})}
		if err := c.arrange(ctx, []*store.Target{tgtA, tgtC}); err != nil {
			t.Fatal(err)
		}
		for d := range c.running {
			if d.target == tgtA.ID && d.leave {
				t.Fatalf("live renamed target tgt_a was erroneously scheduled for leave: %+v", d)
			}
		}
		gotA, err := db.Target(ctx, tgtA.ID)
		if err != nil || gotA.Gone || gotA.Name != "ann/b" {
			t.Fatalf("tgt_a = %+v (err=%v), want Gone=false Name=ann/b", gotA, err)
		}
	})
}

// arrange stops the old worker before deleting a RemoteID==0 scale set
// row, and promotes it to a leave worker if the worker persisted a remote ID
// while stopping.
func TestArrangeStopsWorkerBeforeDeletingZeroRemoteSet(t *testing.T) {
	t.Parallel()

	t.Run("promotes to leave if worker persists remote ID while stopping", func(t *testing.T) {
		db := storetest.Open(t)
		ctx := t.Context()
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		const appURL = "https://github.example"
		const instID = int64(10)
		box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
		if err != nil {
			t.Fatal(err)
		}
		f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
		if err != nil {
			t.Fatal(err)
		}
		tgt := &store.Target{ID: "tgt_1", Kind: "github", App: "app", Name: "acme", URL: appURL + "/acme", InstallationID: instID}
		if err := db.PutTarget(ctx, tgt); err != nil {
			t.Fatal(err)
		}
		set := &store.ScaleSet{ID: "set_1", TargetID: tgt.ID, Label: "linux", RemoteID: 0}
		if err := db.PutScaleSet(ctx, set); err != nil {
			t.Fatal(err)
		}
		s := &source{
			app:     App{Name: "app", URL: appURL, ClientID: "Iv1.test", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "tok", nil })},
			policy:  config.Policy{Labels: []string{"other"}}, // linux removed
			known:   true,
			connect: make(chan struct{}, 1),
			places: map[int64]*place{
				instID: {targetType: "Organization", known: true, wanted: []found{{1, "acme"}}},
			},
		}
		c := &Controller{
			DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log,
			HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.Canceled
			})},
		}
		c.init()
		c.sources = []*source{s}
		defer c.stop(func(duty) bool { return true })

		// Register a fake running worker that persists RemoteID=123 during stop.
		wCtx, wStop := context.WithCancel(ctx)
		wDone := make(chan struct{})
		oldDuty := duty{source: s, target: tgt.ID, name: tgt.Name, installation: instID, label: "linux"}
		c.running[oldDuty] = &running{stop: wStop, done: wDone}
		go func() {
			defer close(wDone)
			<-wCtx.Done()
			updated := *set
			updated.RemoteID = 123
			_ = db.PutScaleSet(context.WithoutCancel(ctx), &updated)
		}()

		if err := c.arrange(ctx, []*store.Target{tgt}); err != nil {
			t.Fatal(err)
		}
		got, err := db.ScaleSet(ctx, tgt.ID, "linux")
		if err != nil {
			t.Fatalf("ScaleSet was deleted despite worker persisting RemoteID while stopping: %v", err)
		}
		if got.RemoteID != 123 {
			t.Fatalf("ScaleSet RemoteID = %d, want 123", got.RemoteID)
		}
		leaveDuty := duty{source: s, target: tgt.ID, name: tgt.Name, installation: instID, label: "linux", leave: true}
		if c.running[leaveDuty] == nil {
			t.Fatalf("expected leave worker started for promoted ScaleSet, running=%v", c.running)
		}
	})

	t.Run("deletes row after worker stops when RemoteID remains zero", func(t *testing.T) {
		db := storetest.Open(t)
		ctx := t.Context()
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		const appURL = "https://github.example"
		const instID = int64(10)
		box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
		if err != nil {
			t.Fatal(err)
		}
		f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
		if err != nil {
			t.Fatal(err)
		}
		tgt := &store.Target{ID: "tgt_1", Kind: "github", App: "app", Name: "acme", URL: appURL + "/acme", InstallationID: instID}
		if err := db.PutTarget(ctx, tgt); err != nil {
			t.Fatal(err)
		}
		set := &store.ScaleSet{ID: "set_1", TargetID: tgt.ID, Label: "linux", RemoteID: 0}
		if err := db.PutScaleSet(ctx, set); err != nil {
			t.Fatal(err)
		}
		s := &source{
			app:     App{Name: "app", URL: appURL, ClientID: "Iv1.test", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "tok", nil })},
			policy:  config.Policy{Labels: []string{"other"}},
			known:   true,
			connect: make(chan struct{}, 1),
			places: map[int64]*place{
				instID: {targetType: "Organization", known: true, wanted: []found{{1, "acme"}}},
			},
		}
		c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, HTTP: http.DefaultClient, Log: log}
		c.init()
		c.sources = []*source{s}

		var workerStopped atomic.Bool
		wCtx, wStop := context.WithCancel(ctx)
		wDone := make(chan struct{})
		oldDuty := duty{source: s, target: tgt.ID, name: tgt.Name, installation: instID, label: "linux"}
		c.running[oldDuty] = &running{stop: wStop, done: wDone}
		go func() {
			defer close(wDone)
			<-wCtx.Done()
			workerStopped.Store(true)
		}()

		if err := c.arrange(ctx, []*store.Target{tgt}); err != nil {
			t.Fatal(err)
		}
		if !workerStopped.Load() {
			t.Fatal("worker was not stopped")
		}
		if _, err := db.ScaleSet(ctx, tgt.ID, "linux"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ScaleSet deleted, got %v", err)
		}
	})
}

// Zero-FinishTime and out-of-order JobCompleted messages must not
// complete a newer attempt, overwrite its InstanceID/Result, or regress LastMsgID.
func TestStaleZeroFinishTimeAndOutOfOrderCompletion(t *testing.T) {
	t.Parallel()
	db := storetest.Open(t)
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	tgt := &store.Target{ID: "tgt_1", Kind: "github", App: "app", Name: "acme", URL: "https://github.example/acme"}
	if err := db.PutTarget(ctx, tgt); err != nil {
		t.Fatal(err)
	}
	set := &store.ScaleSet{ID: "set_1", TargetID: tgt.ID, Label: "linux", RemoteID: 10}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	vm1, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
	if err != nil {
		t.Fatal(err)
	}
	vm2, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		id     string
		runner string
	}{{vm1.ID, "runner-1"}, {vm2.ID, "runner-2"}} {
		if err := f.Update(ctx, pair.id, func(i *store.Instance) {
			i.Runner = pair.runner
		}); err != nil {
			t.Fatal(err)
		}
	}
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log}
	w := &worker{c: c, duty: duty{label: "linux"}, target: *tgt, set: set, log: log, lock: make(chan struct{}, 1), news: make(chan struct{}, 1)}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := func(reqID int64, q, a, s, fin time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			JobDisplayName: "build", QueueTime: q, ScaleSetAssignTime: a, RunnerAssignTime: s, FinishTime: fin,
		}
	}

	// Start attempt 2 on vm2 at MessageID 50.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          50,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-2", JobMessageBase: base(1, t0, t0.Add(time.Second), t0.Add(2*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	// Older MessageID 49 with zero FinishTime must be ignored without regressing LastMsgID.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            49,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-1", JobMessageBase: base(1, t0, time.Time{}, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err := db.JobByRequest(ctx, set.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != api.JobRunning || j.InstanceID != vm2.ID || j.LastMsgID != 50 {
		t.Fatalf("after older msgID 49: job = %+v, want running on %s with LastMsgID=50", j, vm2.ID)
	}

	// Newer MessageID 51 with zero FinishTime from runner-1 must not complete attempt 2 on vm2.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            51,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-1", JobMessageBase: base(1, t0, time.Time{}, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err = db.JobByRequest(ctx, set.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != api.JobRunning || j.InstanceID != vm2.ID {
		t.Fatalf("after zero-FinishTime completion from vm1: job = %+v, want running on %s", j, vm2.ID)
	}
	if gotVM1, err := db.Instance(ctx, vm1.ID); err != nil || gotVM1.State == api.InstanceEnding {
		t.Fatalf("vm1 should not have been finished by stale completion: %+v err=%v", gotVM1, err)
	}

	// Legitimate zero-FinishTime completion from runner-2 (matching InstanceID) succeeds.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            52,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-2", JobMessageBase: base(1, t0, t0.Add(time.Second), t0.Add(2*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err = db.JobByRequest(ctx, set.ID, 1)
	if err != nil || j.State != api.JobCompleted || j.Result != "succeeded" || j.InstanceID != vm2.ID {
		t.Fatalf("after matching vm2 completion: job = %+v (err=%v)", j, err)
	}

	// Attempt 1 completed with timestamp T1; attempt 2 reopened and canceled with zero FinishTime and no runner still completes.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            60,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "failed", RunnerName: "runner-1", JobMessageBase: base(2, t0, time.Time{}, time.Time{}, t0.Add(10*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	// Newer zero-FinishTime completion from vm1 while already completed with timestamp must not overwrite Result.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            61,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-2", JobMessageBase: base(2, t0, time.Time{}, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := db.JobByRequest(ctx, set.ID, 2)
	if err != nil || j2.State != api.JobCompleted || j2.Result != "failed" || j2.InstanceID != vm1.ID {
		t.Fatalf("after stale zero-FinishTime on timestamped completed job: job = %+v (err=%v)", j2, err)
	}
	// Reopen and cancel with zero FinishTime and empty RunnerName.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            62,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base(2, t0.Add(11*time.Second), time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: base(2, t0.Add(11*time.Second), t0.Add(12*time.Second), time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            63,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", RunnerName: "", JobMessageBase: base(2, t0.Add(11*time.Second), t0.Add(12*time.Second), time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err = db.JobByRequest(ctx, set.ID, 2)
	if err != nil || j2.State != api.JobCompleted || j2.Result != "canceled" {
		t.Fatalf("after legitimate cancel: job = %+v (err=%v)", j2, err)
	}
}

// source.sign stores only a SHA-256 fingerprint and zeroes the temporary
// plaintext PEM slice. commandFingerprint separates commands unambiguously.
func TestSourceKeyFingerprintAndZeroing(t *testing.T) {
	t.Parallel()
	g := githubtest.New(t)
	keyBuf := append([]byte(nil), g.KeyPEM...)
	want := keyFingerprint(g.KeyPEM)

	s := &source{app: App{Name: "app", URL: g.URL, ClientID: githubtest.ClientID}}
	s.sign(keyBuf, nil)
	if s.badKey != "" || s.app.Signer == nil {
		t.Fatalf("sign failed: badKey=%q signer=%v", s.badKey, s.app.Signer)
	}
	if s.key != want {
		t.Fatalf("source.key fingerprint mismatch: got %x, want %x", s.key, want)
	}
	for i, b := range keyBuf {
		if b != 0 {
			t.Fatalf("keyBuf[%d] = %d, want zeroed", i, b)
		}
	}

	c1 := commandFingerprint([]string{"kms-sign", "--key", "a"})
	c2 := commandFingerprint([]string{"kms-sign", "--key", "b"})
	c3 := commandFingerprint([]string{"kms-sign", "--key", "a"})
	if c1 == c2 || c1 != c3 || c1 == want {
		t.Fatalf("unexpected command fingerprints: c1=%x c2=%x c3=%x pem=%x", c1, c2, c3, want)
	}
}

// Regression: disconnect() must not delete a disconnected App while a retired
// (Gone) target still has scale sets that need cleanup or a running leave worker.
func TestDisconnectWaitsForRetiredTarget(t *testing.T) {
	t.Parallel()
	db := storetest.Open(t)
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	const appURL = "https://github.example"
	const instID = int64(10)

	app := &store.App{ID: "app_1", Name: "app", URL: appURL, ClientID: "Iv1.test", CreatedAt: time.Now(), Removed: time.Now()}
	if err := db.PutApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	retired := &store.Target{
		ID: "tgt_old", Kind: "github", App: "app", Name: "me/app",
		URL: appURL + "/me/app#deleted-tgt_old", InstallationID: instID, Gone: true,
	}
	if err := db.PutTarget(ctx, retired); err != nil {
		t.Fatal(err)
	}
	set := &store.ScaleSet{ID: "set_old", TargetID: retired.ID, Label: "linux", RemoteID: 42}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, HTTP: http.DefaultClient, Log: log}
	c.init()
	s := &source{
		app:    App{Name: "app", URL: appURL, ClientID: "Iv1.test"},
		stored: app,
		known:  true,
		rest:   &rest{},
		places: map[int64]*place{
			instID: {targetType: "User", known: true, usable: map[string]bool{"me/app": true}},
		},
	}
	c.sources = []*source{s}

	// Usable retired target with a scale set keeps the App.
	if err := c.disconnect(ctx, []*store.Target{retired}, nil); err != nil {
		t.Fatal(err)
	}
	if apps, err := db.Apps(ctx); err != nil || len(apps) != 1 {
		t.Fatalf("App was dropped while retired target still had a scale set: %+v err=%v", apps, err)
	}

	// Suspended installation or repo-list error also keeps the App.
	s.places[instID].suspended = true
	if err := c.disconnect(ctx, []*store.Target{retired}, nil); err != nil {
		t.Fatal(err)
	}
	if apps, err := db.Apps(ctx); err != nil || len(apps) != 1 {
		t.Fatalf("App was dropped while retired target's installation was suspended: %+v err=%v", apps, err)
	}
	s.places[instID].suspended = false
	s.places[instID].err = &Error{Status: http.StatusBadGateway}
	if err := c.disconnect(ctx, []*store.Target{retired}, nil); err != nil {
		t.Fatal(err)
	}
	if apps, err := db.Apps(ctx); err != nil || len(apps) != 1 {
		t.Fatalf("App was dropped while retired target's repo list failed: %+v err=%v", apps, err)
	}
	s.places[instID].err = nil

	// Once the scale set is gone, a running leave worker still keeps the App.
	if err := db.DeleteScaleSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	leaveDuty := duty{source: s, target: retired.ID, name: retired.Name, installation: instID, label: "linux", leave: true}
	c.running[leaveDuty] = &running{stop: func() {}, done: make(chan struct{})}
	if err := c.disconnect(ctx, []*store.Target{retired}, nil); err != nil {
		t.Fatal(err)
	}
	if apps, err := db.Apps(ctx); err != nil || len(apps) != 1 {
		t.Fatalf("App was dropped while retired target's leave worker was running: %+v err=%v", apps, err)
	}

	// Once both the scale set and leave worker are gone, the App is removed.
	delete(c.running, leaveDuty)
	if err := c.disconnect(ctx, []*store.Target{retired}, nil); err != nil {
		t.Fatal(err)
	}
	if apps, err := db.Apps(ctx); err != nil || len(apps) != 0 {
		t.Fatalf("App was not removed after retired target finished cleaning up: %+v err=%v", apps, err)
	}
}

// Regression: deferred RemoteID==0 rows of an installation marked unresolved
// must neither be deleted nor promoted to leave while an existing worker for
// that installation is retained; they are processed once the installation resolves.
func TestArrangeDefersZeroRemoteDeleteForUnresolvedInstallation(t *testing.T) {
	t.Parallel()
	for _, promoteRemoteID := range []int{0, 123} {
		t.Run(fmt.Sprintf("remoteID=%d", promoteRemoteID), func(t *testing.T) {
			db := storetest.Open(t)
			ctx := t.Context()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			const appURL = "https://github.example"
			const instID = int64(10)
			box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
			if err != nil {
				t.Fatal(err)
			}
			f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
			if err != nil {
				t.Fatal(err)
			}
			tgtA, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
				Key: targetKey(appURL, true, 100), App: "app", Name: "ann/a", URL: appURL + "/ann/a", InstallationID: instID, NewID: "tgt_a",
			})
			if err != nil {
				t.Fatal(err)
			}
			// Non-github target blocks resolving ann/block in the same installation.
			if err := db.PutTarget(ctx, &store.Target{ID: "tgt_gl", Kind: "gitlab", Name: "block", URL: appURL + "/ann/block"}); err != nil {
				t.Fatal(err)
			}
			setA := &store.ScaleSet{ID: "set_a", TargetID: tgtA.ID, Label: "linux", RemoteID: 0}
			if err := db.PutScaleSet(ctx, setA); err != nil {
				t.Fatal(err)
			}
			s := &source{
				app:     App{Name: "app", URL: appURL, ClientID: "Iv1.test", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "tok", nil })},
				policy:  config.Policy{Labels: []string{"other"}}, // linux removed
				known:   true,
				connect: make(chan struct{}, 1),
				places: map[int64]*place{
					instID: {
						targetType: "User",
						known:      true,
						usable:     map[string]bool{"ann/a": true, "ann/block": true},
						wanted:     []found{{100, "ann/a"}, {200, "ann/block"}},
					},
				},
			}
			c := &Controller{
				DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log,
				HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, context.Canceled
				})},
			}
			c.init()
			c.sources = []*source{s}
			defer c.stop(func(duty) bool { return true })

			wCtx, wStop := context.WithCancel(ctx)
			wDone := make(chan struct{})
			oldDuty := duty{source: s, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux"}
			c.running[oldDuty] = &running{stop: wStop, done: wDone}
			go func() {
				defer close(wDone)
				<-wCtx.Done()
			}()

			// If promoteRemoteID != 0, persist it during c.stop (via an unrelated
			// installation's worker stopping) so arrange saw RemoteID==0 at the top
			// and placed setA in toDelete, then DB has RemoteID!=0 when toDelete runs.
			if promoteRemoteID != 0 {
				oCtx, oStop := context.WithCancel(ctx)
				oDone := make(chan struct{})
				otherDuty := duty{source: s, target: "tgt_other", name: "other", installation: instID + 1, label: "linux"}
				c.running[otherDuty] = &running{stop: oStop, done: oDone}
				go func() {
					defer close(oDone)
					<-oCtx.Done()
					updated := *setA
					updated.RemoteID = promoteRemoteID
					_ = db.PutScaleSet(context.WithoutCancel(ctx), &updated)
				}()
			}
			if err := c.arrange(ctx, []*store.Target{tgtA}); err == nil {
				t.Fatal("expected unresolved target resolution error")
			}
			if c.running[oldDuty] == nil {
				t.Fatal("retained worker was stopped despite unresolved installation")
			}
			leaveDuty := duty{source: s, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux", leave: true}
			if c.running[leaveDuty] != nil {
				t.Fatal("leave worker was started while existing worker was retained")
			}
			got, err := db.ScaleSet(ctx, tgtA.ID, "linux")
			if err != nil {
				t.Fatalf("ScaleSet was deleted while installation was unresolved: %v", err)
			}
			if got.RemoteID != promoteRemoteID {
				t.Fatalf("ScaleSet RemoteID = %d, want %d", got.RemoteID, promoteRemoteID)
			}

			// Next round after the failing target is removed (installation resolved):
			// retained worker stops and the deferred row is deleted or promoted.
			s.places[instID].wanted = []found{{100, "ann/a"}}
			if err := c.arrange(ctx, []*store.Target{tgtA}); err != nil {
				t.Fatal(err)
			}
			if c.running[oldDuty] != nil {
				t.Fatal("old worker was not stopped after installation resolved")
			}
			if promoteRemoteID == 0 {
				if _, err := db.ScaleSet(ctx, tgtA.ID, "linux"); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("expected ScaleSet deleted after resolution, got %v", err)
				}
			} else {
				if c.running[leaveDuty] == nil {
					t.Fatal("expected leave worker started after resolution")
				}
			}
		})
	}
}

// While an installation is unresolved, arrange must not start
// a leave worker (RemoteID > 0) or a rotated-source worker alongside a retained
// worker for the same target and label; new targets without a retained worker
// may still start.
func TestArrangeDefersLeaveAndRotatedWorkerForUnresolvedInstallation(t *testing.T) {
	t.Parallel()
	const appURL = "https://github.example"
	const instID = int64(10)

	newFixture := func(t *testing.T, labels []string) (*Controller, *store.Store, *store.Target, *source) {
		t.Helper()
		db := storetest.Open(t)
		ctx := t.Context()
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
		if err != nil {
			t.Fatal(err)
		}
		f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
		if err != nil {
			t.Fatal(err)
		}
		tgtA, _, err := db.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
			Key: targetKey(appURL, true, 100), App: "app", Name: "ann/a", URL: appURL + "/ann/a", InstallationID: instID, NewID: "tgt_a",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Non-github target blocks resolving ann/block in the same installation.
		if err := db.PutTarget(ctx, &store.Target{ID: "tgt_gl", Kind: "gitlab", Name: "block", URL: appURL + "/ann/block"}); err != nil {
			t.Fatal(err)
		}
		if err := db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_a", TargetID: tgtA.ID, Label: "linux", RemoteID: 456}); err != nil {
			t.Fatal(err)
		}
		s := &source{
			app:     App{Name: "app", URL: appURL, ClientID: "Iv1.test", Signer: scaleset.JWTProviderFunc(func(context.Context) (string, error) { return "tok", nil })},
			policy:  config.Policy{Labels: labels},
			known:   true,
			connect: make(chan struct{}, 1),
			places: map[int64]*place{
				instID: {
					targetType: "User",
					known:      true,
					usable:     map[string]bool{"ann/a": true, "ann/block": true},
					wanted:     []found{{100, "ann/a"}, {200, "ann/block"}},
				},
			},
		}
		c := &Controller{
			DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log,
			HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.Canceled
			})},
		}
		c.init()
		c.sources = []*source{s}
		t.Cleanup(func() { c.stop(func(duty) bool { return true }) })
		return c, db, tgtA, s
	}

	t.Run("RemoteID>0 leave worker deferred while old worker retained", func(t *testing.T) {
		ctx := t.Context()
		c, _, tgtA, s := newFixture(t, []string{"other"})
		wCtx, wStop := context.WithCancel(ctx)
		wDone := make(chan struct{})
		oldDuty := duty{source: s, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux"}
		c.running[oldDuty] = &running{stop: wStop, done: wDone}
		go func() {
			defer close(wDone)
			<-wCtx.Done()
		}()

		if err := c.arrange(ctx, []*store.Target{tgtA}); err == nil {
			t.Fatal("expected unresolved target resolution error")
		}
		if c.running[oldDuty] == nil {
			t.Fatal("retained worker was stopped despite unresolved installation")
		}
		leaveDuty := duty{source: s, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux", leave: true}
		if c.running[leaveDuty] != nil {
			t.Fatal("leave worker started alongside retained worker during unresolved installation")
		}

		// Once resolved, old worker stops and leave worker starts.
		s.places[instID].wanted = []found{{100, "ann/a"}}
		if err := c.arrange(ctx, []*store.Target{tgtA}); err != nil {
			t.Fatal(err)
		}
		if c.running[oldDuty] != nil {
			t.Fatal("old worker was not stopped after installation resolved")
		}
		if c.running[leaveDuty] == nil {
			t.Fatal("leave worker did not start after installation resolved")
		}
	})

	t.Run("rotated source worker deferred while old source worker retained", func(t *testing.T) {
		ctx := t.Context()
		c, _, tgtA, s1 := newFixture(t, []string{"linux"})
		s2 := &source{
			app:     s1.app,
			policy:  s1.policy,
			known:   true,
			connect: make(chan struct{}, 1),
			places:  s1.places,
		}
		c.sources = []*source{s2}

		wCtx, wStop := context.WithCancel(ctx)
		wDone := make(chan struct{})
		oldDuty := duty{source: s1, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux"}
		c.running[oldDuty] = &running{stop: wStop, done: wDone}
		go func() {
			defer close(wDone)
			<-wCtx.Done()
		}()

		if err := c.arrange(ctx, []*store.Target{tgtA}); err == nil {
			t.Fatal("expected unresolved target resolution error")
		}
		if c.running[oldDuty] == nil {
			t.Fatal("retained old-source worker was stopped despite unresolved installation")
		}
		newDuty := duty{source: s2, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux"}
		if c.running[newDuty] != nil {
			t.Fatal("new-source worker started alongside retained old-source worker during unresolved installation")
		}

		s2.places[instID].wanted = []found{{100, "ann/a"}}
		if err := c.arrange(ctx, []*store.Target{tgtA}); err != nil {
			t.Fatal(err)
		}
		if c.running[oldDuty] != nil {
			t.Fatal("old-source worker was not stopped after resolution")
		}
		if c.running[newDuty] == nil {
			t.Fatal("new-source worker did not start after resolution")
		}
	})

	t.Run("non-leave target without retained worker still starts", func(t *testing.T) {
		ctx := t.Context()
		c, _, tgtA, s := newFixture(t, []string{"linux"})
		if err := c.arrange(ctx, []*store.Target{tgtA}); err == nil {
			t.Fatal("expected unresolved target resolution error")
		}
		wantDuty := duty{source: s, target: tgtA.ID, name: tgtA.Name, installation: instID, label: "linux"}
		if c.running[wantDuty] == nil {
			t.Fatal("expected non-leave worker without a retained sibling to start")
		}
	})
}

// Regression: zero-FinishTime stale completions for a pruned previous named
// runner must not clobber a running attempt with a different known instance or
// overwrite already completed jobs; same-message retry of Fleet.Finished still runs.
func TestStaleZeroFinishTimePrunedRunner(t *testing.T) {
	t.Parallel()
	db := storetest.Open(t)
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	tgt := &store.Target{ID: "tgt_1", Kind: "github", App: "app", Name: "acme", URL: "https://github.example/acme"}
	if err := db.PutTarget(ctx, tgt); err != nil {
		t.Fatal(err)
	}
	set := &store.ScaleSet{ID: "set_1", TargetID: tgt.ID, Label: "linux", RemoteID: 10}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	vm2, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Update(ctx, vm2.ID, func(i *store.Instance) {
		i.Runner = "runner-2"
	}); err != nil {
		t.Fatal(err)
	}
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log}
	w := &worker{c: c, duty: duty{label: "linux"}, target: *tgt, set: set, log: log, lock: make(chan struct{}, 1), news: make(chan struct{}, 1)}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := func(reqID int64) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			JobDisplayName: "build", QueueTime: t0, ScaleSetAssignTime: t0.Add(time.Second), RunnerAssignTime: t0.Add(2 * time.Second),
		}
	}

	// Start attempt 2 on vm2.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          10,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-2", JobMessageBase: base(1)}},
	}); err != nil {
		t.Fatal(err)
	}
	// Stale zero-FinishTime completion for pruned "runner-pruned" must not clobber vm2's running attempt.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            11,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-pruned", JobMessageBase: base(1)}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err := db.JobByRequest(ctx, set.ID, 1)
	if err != nil || j.State != api.JobRunning || j.InstanceID != vm2.ID || j.Result != "" {
		t.Fatalf("pruned runner clobbered running job: %+v err=%v", j, err)
	}
	if gotVM2, err := db.Instance(ctx, vm2.ID); err != nil || gotVM2.RunnerDone {
		t.Fatalf("pruned runner called Fleet.Finished on vm2: %+v err=%v", gotVM2, err)
	}

	// Complete job 1 on vm2 with zero FinishTime, then verify pruned runner does not overwrite it.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            12,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-2", JobMessageBase: base(1)}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            13,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-pruned", JobMessageBase: base(1)}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err = db.JobByRequest(ctx, set.ID, 1)
	if err != nil || j.State != api.JobCompleted || j.Result != "succeeded" || j.InstanceID != vm2.ID {
		t.Fatalf("pruned runner overwrote completed job: %+v err=%v", j, err)
	}

	// Already-completed job with zero LastFinishedAt and empty InstanceID must also not be overwritten.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            20,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", RunnerName: "", JobMessageBase: base(2)}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            21,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-pruned", JobMessageBase: base(2)}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := db.JobByRequest(ctx, set.ID, 2)
	if err != nil || j2.State != api.JobCompleted || j2.Result != "canceled" || j2.InstanceID != "" {
		t.Fatalf("pruned runner overwrote canceled job: %+v err=%v", j2, err)
	}

	// Same-message retry of Fleet.Finished must still succeed when PutJob already
	// committed MessageID/jobMsgCompleted before Fleet.Finished failed.
	vm3, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Update(ctx, vm3.ID, func(i *store.Instance) {
		i.Runner = "runner-3"
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          30,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-3", JobMessageBase: base(3)}},
	}); err != nil {
		t.Fatal(err)
	}
	j3, err := db.JobByRequest(ctx, set.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate PutJob having committed MessageID=31 (zero FinishTime) before Fleet.Finished ran.
	j3.State = api.JobCompleted
	j3.Result = "succeeded"
	j3.LastMsgID = 31
	j3.LastMsgParts = jobMsgCompleted
	if err := db.PutJob(ctx, j3); err != nil {
		t.Fatal(err)
	}
	// Force vm3 into a state where Finished hasn't run yet; retry of msg 31 must call Finished.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            31,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-3", JobMessageBase: base(3)}},
	}); err != nil {
		t.Fatal(err)
	}
	gotVM3, err := db.Instance(ctx, vm3.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotVM3.RunnerDone || gotVM3.FinishedAt.IsZero() {
		t.Fatalf("same-message retry did not call Fleet.Finished on vm3: RunnerDone=%t FinishedAt=%v", gotVM3.RunnerDone, gotVM3.FinishedAt)
	}
}

// #12: Bundled JobCompleted + stale JobStarted (same poll or redelivery) must
// not call Fleet.Started and revive a Silent/Ending VM back to Running.
func TestBundledCompletionAndStaleStartDoesNotReviveSilentVM(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "runherd.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	tgt := &store.Target{ID: "tgt_12", Kind: "github", App: "app", Name: "acme", URL: "https://github.example/acme"}
	if err := db.PutTarget(ctx, tgt); err != nil {
		t.Fatal(err)
	}
	set := &store.ScaleSet{ID: "set_12", TargetID: tgt.ID, Label: "linux", RemoteID: 12}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	launchSilent := func(runner string) *store.Instance {
		t.Helper()
		vm, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Update(ctx, vm.ID, func(i *store.Instance) {
			i.Runner = runner
			i.State = api.InstanceEnding
			i.Silent = true
			i.AssignedAt = t0
			i.FinishedAt = t0.Add(time.Minute)
		}); err != nil {
			t.Fatal(err)
		}
		return &vm
	}
	vm1 := launchSilent("runner-1")
	vm2 := launchSilent("runner-2")
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log}
	w := &worker{c: c, duty: duty{label: "linux"}, target: *tgt, set: set, log: log, lock: make(chan struct{}, 1), news: make(chan struct{}, 1)}
	base := func(reqID int64, s, fin time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			JobDisplayName: "build", QueueTime: t0, ScaleSetAssignTime: t0.Add(time.Second), RunnerAssignTime: s, FinishTime: fin,
		}
	}

	// 1. Bundled completion + stale start with positive MessageID (and redelivery).
	bundled := &scaleset.RunnerScaleSetMessage{
		MessageID:            100,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-1", JobMessageBase: base(1, t0.Add(2*time.Second), t0.Add(20*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "runner-1", JobMessageBase: base(1, t0.Add(2*time.Second), time.Time{})}},
	}
	if err := w.record(ctx, bundled); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, bundled); err != nil {
		t.Fatal(err)
	}
	j1, err := db.JobByRequest(ctx, set.ID, 1)
	if err != nil || j1.State != api.JobCompleted || j1.Result != "succeeded" {
		t.Fatalf("job 1 = %+v (err=%v), want completed/succeeded", j1, err)
	}
	got1, err := db.Instance(ctx, vm1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got1.State != api.InstanceEnding || !got1.RunnerDone || got1.FinishedAt.IsZero() {
		t.Fatalf("vm1 revived by bundled stale start: state=%s silent=%t runnerDone=%t finishedAt=%v", got1.State, got1.Silent, got1.RunnerDone, got1.FinishedAt)
	}

	// 2. Bundled completion (empty RunnerName) + stale start must not fill InstanceID or revive vm2.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            101,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", RunnerName: "", JobMessageBase: base(2, t0.Add(2*time.Second), t0.Add(20*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "runner-2", JobMessageBase: base(2, t0.Add(2*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := db.JobByRequest(ctx, set.ID, 2)
	if err != nil || j2.State != api.JobCompleted || j2.InstanceID != "" {
		t.Fatalf("job 2 = %+v (err=%v), want completed with empty InstanceID", j2, err)
	}
	got2, err := db.Instance(ctx, vm2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.State != api.InstanceEnding || got2.FinishedAt.IsZero() {
		t.Fatalf("vm2 revived by stale start with empty-runner completion: %+v", got2)
	}

	// 3. MessageID=0 bundled completion + stale start leaves vm3 Ending with FinishedAt intact.
	vm3 := launchSilent("runner-3")
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            0,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "failed", RunnerName: "runner-3", JobMessageBase: base(3, t0.Add(2*time.Second), t0.Add(20*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "runner-3", JobMessageBase: base(3, t0.Add(2*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	got3, err := db.Instance(ctx, vm3.ID)
	if err != nil || got3.State != api.InstanceEnding || !got3.RunnerDone || got3.FinishedAt.IsZero() {
		t.Fatalf("vm3 after zero-MessageID bundled completion+start = %+v (err=%v)", got3, err)
	}

	// 4. Stale start for vm4 while attempt 2 is already running on vm5 must not revive vm4.
	vm4 := launchSilent("runner-4")
	vm5 := launchSilent("runner-5")
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          102,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-5", JobMessageBase: base(4, t0.Add(30*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          103,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-4", JobMessageBase: base(4, t0.Add(2*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	got4, err := db.Instance(ctx, vm4.ID)
	if err != nil || got4.State != api.InstanceEnding || got4.FinishedAt.IsZero() {
		t.Fatalf("vm4 revived by stale start while vm5 runs attempt 2: %+v (err=%v)", got4, err)
	}
	got5, err := db.Instance(ctx, vm5.ID)
	if err != nil || got5.State != api.InstanceRunning || got5.Silent {
		t.Fatalf("vm5 should have been legitimately revived by its start message: %+v (err=%v)", got5, err)
	}

	// 5. Close/reopen DB preserves Ending/RunnerDone/FinishedAt on vm1.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	reopened, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got1, err = reopened.Instance(ctx, vm1.ID)
	if err != nil || got1.State != api.InstanceEnding || !got1.RunnerDone || got1.FinishedAt.IsZero() {
		t.Fatalf("vm1 after reopen = %+v (err=%v), want Ending with RunnerDone and FinishedAt", got1, err)
	}
}

// #16: Unseen stale non-zero FinishTime completions from earlier attempts must
// not complete a newer running attempt, while delayed provider FinishTime for
// the known current runner must still be accepted even when StartedAt fell back
// to local time.
func TestStaleNonZeroCompletionAndLocalStartFallback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "runherd.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	tgt := &store.Target{ID: "tgt_16", Kind: "github", App: "app", Name: "acme", URL: "https://github.example/acme"}
	if err := db.PutTarget(ctx, tgt); err != nil {
		t.Fatal(err)
	}
	set := &store.ScaleSet{ID: "set_16", TargetID: tgt.ID, Label: "linux", RemoteID: 16}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	newVM := func(runner string) *store.Instance {
		t.Helper()
		vm, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Update(ctx, vm.ID, func(i *store.Instance) { i.Runner = runner }); err != nil {
			t.Fatal(err)
		}
		return &vm
	}
	vmA := newVM("runner-A")
	vmB := newVM("runner-B")
	vmC := newVM("runner-C")
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log}
	w := &worker{c: c, duty: duty{label: "linux"}, target: *tgt, set: set, log: log, lock: make(chan struct{}, 1), news: make(chan struct{}, 1)}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := func(reqID int64, s, fin time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			JobDisplayName: "build", QueueTime: t0, ScaleSetAssignTime: t0.Add(time.Second), RunnerAssignTime: s, FinishTime: fin,
		}
	}

	// Attempt 0 finished at t+5, then attempt 2 started on runner-B at t+38.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            10,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-A", JobMessageBase: base(1, t0.Add(time.Second), t0.Add(5*time.Second))}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base(1, time.Time{}, t0.Add(5*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "runner-B", JobMessageBase: base(1, t0.Add(38*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}

	// Unseen non-zero stale completions (t+11, t+12, t+13) from known old runner,
	// pruned/unknown nonempty runner, and empty runner name must all be rejected.
	for _, tc := range []struct {
		msgID  int
		runner string
		fin    time.Time
	}{
		{11, "runner-A", t0.Add(11 * time.Second)},
		{12, "runner-pruned", t0.Add(12 * time.Second)},
		{13, "", t0.Add(13 * time.Second)},
	} {
		if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
			MessageID:            tc.msgID,
			JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: tc.runner, JobMessageBase: base(1, time.Time{}, tc.fin)}},
		}); err != nil {
			t.Fatal(err)
		}
		j, err := db.JobByRequest(ctx, set.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != api.JobRunning || j.InstanceID != vmB.ID || j.Result != "" || !j.FinishedAt.IsZero() || !j.LastFinishedAt.Equal(t0.Add(5*time.Second)) {
			t.Fatalf("after stale msg %d (%q): job = %+v", tc.msgID, tc.runner, j)
		}
	}
	if gotA, err := db.Instance(ctx, vmA.ID); err != nil || gotA.State == api.InstanceEnding {
		t.Fatalf("vmA should not be finished by stale completion: %+v err=%v", gotA, err)
	}

	// Reopen DB and verify state survived, then deliver runner-B's real completion at t+88.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	reopened, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	c.DB = reopened
	f2, err := fleet.Open(ctx, reopened, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	c.Fleet = f2
	set2, err := reopened.ScaleSet(ctx, tgt.ID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	w2 := &worker{c: c, duty: duty{label: "linux"}, target: *tgt, set: set2, log: log, lock: make(chan struct{}, 1), news: make(chan struct{}, 1)}

	if err := w2.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            14,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-B", JobMessageBase: base(1, t0.Add(38*time.Second), t0.Add(88*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err := reopened.JobByRequest(ctx, set.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != api.JobCompleted || j.Result != "succeeded" || j.InstanceID != vmB.ID || !j.FinishedAt.Equal(t0.Add(88*time.Second)) || j.FinishedAt.Sub(j.StartedAt) != 50*time.Second {
		t.Fatalf("after real completion: job = %+v (dur=%v)", j, j.FinishedAt.Sub(j.StartedAt))
	}

	// Missing RunnerAssignTime fallback: StartedAt falls back to local time.Now().
	// Distinct nonempty runners (both known and unknown) with nonzero finish must
	// still be rejected, while the known current runner's delayed provider finish
	// strictly before local StartedAt must be accepted.
	if err := w2.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          20,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-C", JobMessageBase: base(2, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := reopened.JobByRequest(ctx, set.ID, 2)
	if err != nil || j2.State != api.JobRunning || j2.InstanceID != vmC.ID || j2.StartedAt.IsZero() {
		t.Fatalf("job 2 start = %+v (err=%v)", j2, err)
	}
	earlier := j2.StartedAt.Add(-20 * time.Second)
	later := j2.StartedAt.Add(20 * time.Second)
	for _, tc := range []struct {
		msgID  int
		runner string
		fin    time.Time
	}{
		{21, "runner-A", earlier},
		{22, "runner-A", later},
		{23, "runner-pruned", earlier},
		{24, "runner-pruned", later},
	} {
		if err := w2.record(ctx, &scaleset.RunnerScaleSetMessage{
			MessageID:            tc.msgID,
			JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: tc.runner, JobMessageBase: base(2, time.Time{}, tc.fin)}},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := reopened.JobByRequest(ctx, set.ID, 2)
		if err != nil || got.State != api.JobRunning || got.InstanceID != vmC.ID {
			t.Fatalf("fallback job 2 clobbered by distinct runner msg %d (%q): %+v (err=%v)", tc.msgID, tc.runner, got, err)
		}
	}
	// Legitimate delayed provider FinishTime for known current runner-C.
	if err := w2.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            25,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-C", JobMessageBase: base(2, time.Time{}, earlier)}},
	}); err != nil {
		t.Fatal(err)
	}
	got2, err := reopened.JobByRequest(ctx, set.ID, 2)
	if err != nil || got2.State != api.JobCompleted || got2.Result != "succeeded" || got2.InstanceID != vmC.ID || !got2.FinishedAt.Equal(earlier) {
		t.Fatalf("known current runner delayed finish rejected: %+v (err=%v)", got2, err)
	}
}

// #20: Reopening a completed job (explicit JobAvailable or implicit
// JobAssigned/JobStarted) must clear the previous attempt's Result while
// preserving LastFinishedAt. Unacquired jobs in acquire must record "gone".
func TestReopenClearsStaleResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "runherd.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := githubtest.New(t)
	g.Install("acme", "Organization")
	w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)
	if ok, err := w.ensure(ctx); !ok || err != nil {
		t.Fatalf("ensure = (%t, %v)", ok, err)
	}
	sess, err := w.client.MessageSessionClient(ctx, w.set.RemoteID, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(ctx)
	w.session = sess

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := func(reqID int64, a, s, fin time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			JobDisplayName: "build", QueueTime: t0, ScaleSetAssignTime: a, RunnerAssignTime: s, FinishTime: fin,
		}
	}

	// 1. Explicit reopen via JobAvailable clears Result and preserves LastFinishedAt.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            1,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: base(101, time.Time{}, time.Time{}, t0.Add(10*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base(101, time.Time{}, time.Time{}, t0.Add(10*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j1, err := db.JobByRequest(ctx, w.set.ID, 101)
	if err != nil || j1.State != api.JobQueued || j1.Result != "" || !j1.LastFinishedAt.Equal(t0.Add(10*time.Second)) {
		t.Fatalf("after explicit reopen: job = %+v (err=%v)", j1, err)
	}
	// If acquire doesn't return it, Result becomes "gone" (not "abandoned").
	if err := w.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	j1, err = db.JobByRequest(ctx, w.set.ID, 101)
	if err != nil || j1.State != api.JobCompleted || j1.Result != "gone" {
		t.Fatalf("after unacquired reopen: job = %+v (err=%v), want completed/gone", j1, err)
	}

	// 2. Implicit reopen via JobAssigned clears Result.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            3,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "failed", JobMessageBase: base(102, time.Time{}, time.Time{}, t0.Add(10*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:           4,
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: base(102, t0.Add(15*time.Second), time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := db.JobByRequest(ctx, w.set.ID, 102)
	if err != nil || j2.State != api.JobAssigned || j2.Result != "" {
		t.Fatalf("after implicit assign reopen: job = %+v (err=%v)", j2, err)
	}

	// 3. Implicit reopen via JobStarted clears Result; subsequent completion sets succeeded.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            5,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: base(103, time.Time{}, time.Time{}, t0.Add(10*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          6,
		JobStartedMessages: []*scaleset.JobStarted{{JobMessageBase: base(103, time.Time{}, t0.Add(20*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	// Close/reopen DB and verify empty Result persists while running.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	reopened, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	w.c.DB = reopened
	j3, err := reopened.JobByRequest(ctx, w.set.ID, 103)
	if err != nil || j3.State != api.JobRunning || j3.Result != "" {
		t.Fatalf("after implicit start reopen + db reopen: job = %+v (err=%v)", j3, err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            7,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", JobMessageBase: base(103, time.Time{}, t0.Add(20*time.Second), t0.Add(30*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j3, err = reopened.JobByRequest(ctx, w.set.ID, 103)
	if err != nil || j3.State != api.JobCompleted || j3.Result != "succeeded" {
		t.Fatalf("after real completion: job = %+v (err=%v)", j3, err)
	}

	// 4. Pre-existing queued row with stale Result from old DB becomes "gone" if unacquired.
	old := &store.Job{ID: "job_old_queued", ScaleSetID: w.set.ID, TargetID: w.target.ID, RequestID: 104, Label: "linux", State: api.JobQueued, Result: "failed", QueuedAt: t0}
	if err := reopened.PutJob(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := w.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	j4, err := reopened.JobByRequest(ctx, w.set.ID, 104)
	if err != nil || j4.State != api.JobCompleted || j4.Result != "gone" {
		t.Fatalf("old queued row after unacquired = %+v (err=%v), want completed/gone", j4, err)
	}
	_ = log
}

// #21: AcquireJobs must not auto-retry via the SDK after a lost response, and
// an authoritative JobAssigned arriving after a synthetic "gone" from acquire
// must reopen the job even when provider time <= local FinishedAt or after a
// DB restart, while preserving legitimate "gone" for truly canceled jobs.
func TestAcquireLostResponseAndReconciliation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "runherd.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	g := githubtest.New(t)
	g.Install("acme", "Organization")
	var posts atomic.Int32
	g.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/acquirejobs") {
			posts.Add(1)
		}
		return false
	})
	g.Lose(func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/acquirejobs") && posts.Load() == 1
	})

	w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)
	if ok, err := w.ensure(ctx); !ok || err != nil {
		t.Fatalf("ensure = (%t, %v)", ok, err)
	}
	sess, err := w.client.MessageSessionClient(ctx, w.set.RemoteID, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(ctx)
	w.session = sess

	// Offer two jobs on fake GitHub: jAcq stays available for the first acquire,
	// jCancel is canceled before acquire.
	jAcq := g.Queue(&githubtest.Job{Repo: "acme/site", Label: "linux", Name: "acquire-me"})
	jCancel := g.Queue(&githubtest.Job{Repo: "acme/site", Label: "linux", Name: "cancel-me"})
	msg, err := sess.GetMessage(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if err := sess.DeleteMessage(ctx, msg.MessageID); err != nil {
		t.Fatal(err)
	}
	if len(msg.JobAvailableMessages) < 2 {
		// Wait for the second offer if it arrived separately.
		msg2, err := sess.GetMessage(ctx, msg.MessageID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.record(ctx, msg2); err != nil {
			t.Fatal(err)
		}
		if err := sess.DeleteMessage(ctx, msg2.MessageID); err != nil {
			t.Fatal(err)
		}
		msg.JobAvailableMessages = append(msg.JobAvailableMessages, msg2.JobAvailableMessages...)
	}
	var acqReqID, cancelReqID int64
	for _, j := range msg.JobAvailableMessages {
		switch j.JobDisplayName {
		case "acquire-me":
			acqReqID = j.RunnerRequestID
		case "cancel-me":
			cancelReqID = j.RunnerRequestID
		}
	}
	if acqReqID == 0 || cancelReqID == 0 {
		t.Fatalf("did not receive both offers: acq=%d cancel=%d", acqReqID, cancelReqID)
	}
	// Cancel jCancel on fake GitHub before acquire runs.
	g.Cancel(jCancel)
	_ = jAcq
	t0 := time.Now().UTC()

	// 1. First acquire hits post-commit EOF; SDK must NOT retry inside acquire.
	if err := w.acquire(retryOnceCtx(t)); err == nil {
		t.Fatal("expected error from lost acquirejobs response")
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("acquirejobs POST count = %d, want 1", n)
	}
	acqJob, err := db.JobByRequest(ctx, w.set.ID, acqReqID)
	if err != nil || acqJob.State != api.JobQueued {
		t.Fatalf("after lost acquire response: job = %+v (err=%v), want still queued", acqJob, err)
	}

	// 2. Simulate retry before JobAssigned arrives: fake GitHub returns [] so both
	// jobs become synthetic completed/gone.
	if err := w.acquire(retryOnceCtx(t)); err != nil {
		t.Fatal(err)
	}
	if n := posts.Load(); n != 2 {
		t.Fatalf("acquirejobs POST count = %d, want 2", n)
	}
	acqJob, err = db.JobByRequest(ctx, w.set.ID, acqReqID)
	if err != nil || acqJob.State != api.JobCompleted || acqJob.Result != "gone" {
		t.Fatalf("after empty retry: acqJob = %+v (err=%v), want synthetic completed/gone", acqJob, err)
	}
	// Close/reopen DB before JobAssigned arrives.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	reopened, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	w.c.DB = reopened
	reloadedSet, err := reopened.ScaleSet(ctx, w.target.ID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	w.set = reloadedSet

	// 3. Deliver authoritative JobAssigned with provider time 5s BEFORE local FinishedAt.
	// Use a MessageID newer than the offer message(s).
	baseMsgID := reloadedSet.LastMessageID + 10
	assignMsg := &scaleset.RunnerScaleSetMessage{
		MessageID: baseMsgID,
		Statistics: &scaleset.RunnerScaleSetStatistic{
			TotalAssignedJobs: 1,
		},
		JobAssignedMessages: []*scaleset.JobAssigned{{
			JobMessageBase: scaleset.JobMessageBase{
				RunnerRequestID: acqReqID, OwnerName: "acme", RepositoryName: "site",
				QueueTime: t0, ScaleSetAssignTime: acqJob.FinishedAt.Add(-5 * time.Second),
			},
		}},
	}
	if err := w.record(ctx, assignMsg); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, assignMsg); err != nil { // redelivery idempotent
		t.Fatal(err)
	}
	acqJob, err = reopened.JobByRequest(ctx, w.set.ID, acqReqID)
	if err != nil || acqJob.State != api.JobAssigned || acqJob.Result != "" {
		t.Fatalf("after authoritative JobAssigned: acqJob = %+v (err=%v), want assigned with empty Result", acqJob, err)
	}
	// Truly canceled job stays completed/gone (not lingering as queued).
	cancelJob, err := reopened.JobByRequest(ctx, w.set.ID, cancelReqID)
	if err != nil || cancelJob.State != api.JobCompleted || cancelJob.Result != "gone" {
		t.Fatalf("canceled job = %+v (err=%v), want completed/gone", cancelJob, err)
	}

	// 4. Re-offered job: stale JobAssigned <= LastFinishedAt must NOT reopen synthetic gone,
	// while attempt 2's JobAssigned > LastFinishedAt (even <= local FinishedAt) DOES reopen.
	p0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := reopened.PutJob(ctx, &store.Job{
		ID: "job_reoffer", ScaleSetID: w.set.ID, TargetID: w.target.ID,
		RequestID: 9001, Label: "linux", Repo: "acme/site",
		State: api.JobCompleted, Result: "gone", AcquireMiss: true,
		QueuedAt: p0, FinishedAt: time.Now().UTC(), LastFinishedAt: p0.Add(15 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	// Stale assign (t+10 <= LastFinishedAt t+15) rejected.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID: baseMsgID + 10,
		JobAssignedMessages: []*scaleset.JobAssigned{{
			JobMessageBase: scaleset.JobMessageBase{
				RunnerRequestID: 9001, OwnerName: "acme", RepositoryName: "site",
				ScaleSetAssignTime: p0.Add(10 * time.Second),
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	reoffer, err := reopened.JobByRequest(ctx, w.set.ID, 9001)
	if err != nil || reoffer.State != api.JobCompleted || reoffer.Result != "gone" {
		t.Fatalf("stale assign reopened synthetic gone: %+v (err=%v)", reoffer, err)
	}
	// Attempt 2 assign (t+20 > LastFinishedAt t+15, still <= local FinishedAt) accepted.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID: baseMsgID + 11,
		JobAssignedMessages: []*scaleset.JobAssigned{{
			JobMessageBase: scaleset.JobMessageBase{
				RunnerRequestID: 9001, OwnerName: "acme", RepositoryName: "site",
				ScaleSetAssignTime: p0.Add(20 * time.Second),
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	reoffer, err = reopened.JobByRequest(ctx, w.set.ID, 9001)
	if err != nil || reoffer.State != api.JobAssigned || reoffer.Result != "" {
		t.Fatalf("attempt 2 assign did not reopen synthetic gone: %+v (err=%v)", reoffer, err)
	}

	// 5. Same-message JobCompleted(Result="gone", FinishTime=0) + stale JobStarted
	// must NOT reopen the just-completed job.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            baseMsgID + 20,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "gone", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 9002, OwnerName: "acme", RepositoryName: "site", QueueTime: p0}}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 9002, OwnerName: "acme", RepositoryName: "site", QueueTime: p0, RunnerAssignTime: p0.Add(5 * time.Second)}}},
	}); err != nil {
		t.Fatal(err)
	}
	j9002, err := reopened.JobByRequest(ctx, w.set.ID, 9002)
	if err != nil || j9002.State != api.JobCompleted || j9002.Result != "gone" {
		t.Fatalf("same-message gone completion was reopened by stale start: %+v (err=%v)", j9002, err)
	}

	// 6. Real JobCompleted(Result="canceled", FinishTime) arriving on a synthetic gone job
	// replaces Result and synthetic local FinishedAt.
	if err := reopened.PutJob(ctx, &store.Job{
		ID: "job_cancel_late", ScaleSetID: w.set.ID, TargetID: w.target.ID,
		RequestID: 9003, Label: "linux", Repo: "acme/site",
		State: api.JobCompleted, Result: "gone", AcquireMiss: true,
		QueuedAt: p0, FinishedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	cancelTime := p0.Add(25 * time.Second)
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            baseMsgID + 30,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 9003, OwnerName: "acme", RepositoryName: "site", QueueTime: p0, FinishTime: cancelTime}}},
	}); err != nil {
		t.Fatal(err)
	}
	j9003, err := reopened.JobByRequest(ctx, w.set.ID, 9003)
	if err != nil || j9003.State != api.JobCompleted || j9003.Result != "canceled" || !j9003.FinishedAt.Equal(cancelTime) {
		t.Fatalf("late cancel did not update synthetic gone: %+v (err=%v)", j9003, err)
	}
}

func TestCompletionWithoutRunnerUsesOnlyProviderTimes(t *testing.T) {
	r := &store.Job{State: api.JobAssigned, InstanceID: "ins-current"}
	advance(r, api.JobRunning, time.Time{})
	finish := r.StartedAt.Add(-time.Second)
	if staleCompletion(r, finish, "", "") {
		t.Fatal("compared provider finish with local receipt time")
	}
	if !staleCompletion(r, finish, "old", "ins-old") {
		t.Fatal("accepted completion from another runner")
	}
	reopen(r)
	r.InstanceID = "ins-new"
	advance(r, api.JobRunning, finish.Add(time.Second))
	if !staleCompletion(r, finish, "", "") {
		t.Fatal("accepted a finish before the provider start time")
	}
}

// #16/#21 (review findings 3 & 4): stale non-zero completions must not clobber
// JobAssigned or empty-InstanceID JobRunning; zero-FinishTime completions must
// replace provisional AcquireMiss rows; superseding completions must update
// FinishedAt; and zero-timestamp JobAssigned/JobStarted must reopen re-offered
// AcquireMiss rows while rejecting stale non-zero timestamps.
func TestStaleCompletionAndAcquireMissEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := store.Open(ctx, "", filepath.Join(t.TempDir(), "runherd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes, Jobs: config.Jobs{MaxDuration: config.Duration(time.Hour), BootTimeout: config.Duration(5 * time.Minute)}}, log)
	if err != nil {
		t.Fatal(err)
	}
	tgt := &store.Target{ID: "tgt_f34", Kind: "github", App: "app", Name: "acme", URL: "https://github.example/acme"}
	if err := db.PutTarget(ctx, tgt); err != nil {
		t.Fatal(err)
	}
	set := &store.ScaleSet{ID: "set_f34", TargetID: tgt.ID, Label: "linux", RemoteID: 34}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	newVM := func(runner string) *store.Instance {
		t.Helper()
		vm, err := f.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: tgt.ID, ScaleSetID: set.ID, App: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Update(ctx, vm.ID, func(i *store.Instance) { i.Runner = runner }); err != nil {
			t.Fatal(err)
		}
		return &vm
	}
	vmA := newVM("runner-A")
	vmB := newVM("runner-B")
	c := &Controller{DB: db, Box: box, Fleet: f, Sizes: sizes, Log: log}
	w := &worker{c: c, duty: duty{label: "linux"}, target: *tgt, set: set, log: log, lock: make(chan struct{}, 1), news: make(chan struct{}, 1)}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := func(reqID int64, a, s, fin time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			JobDisplayName: "build", QueueTime: t0, ScaleSetAssignTime: a, RunnerAssignTime: s, FinishTime: fin,
		}
	}

	// 1. JobAssigned with provider AssignedAt (t+38) rejects unseen stale completions (t+11)
	// from known old runner, unknown runner, and empty runner without finishing vmA.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:           10,
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: base(1, t0.Add(38*time.Second), time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		msgID  int
		runner string
	}{
		{11, "runner-A"},
		{12, "runner-pruned"},
		{13, ""},
	} {
		if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
			MessageID:            tc.msgID,
			JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: tc.runner, JobMessageBase: base(1, time.Time{}, time.Time{}, t0.Add(11*time.Second))}},
		}); err != nil {
			t.Fatal(err)
		}
		j, err := db.JobByRequest(ctx, set.ID, 1)
		if err != nil || j.State != api.JobAssigned || j.Result != "" || !j.FinishedAt.IsZero() {
			t.Fatalf("JobAssigned clobbered by stale msg %d (%q): %+v (err=%v)", tc.msgID, tc.runner, j, err)
		}
	}
	if gotA, err := db.Instance(ctx, vmA.ID); err != nil || gotA.State == api.InstanceEnding {
		t.Fatalf("vmA should not be finished by stale completion on JobAssigned: %+v err=%v", gotA, err)
	}
	// Completion at the exact provider AssignedAt is accepted.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            14,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", JobMessageBase: base(1, time.Time{}, time.Time{}, t0.Add(38*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j1, err := db.JobByRequest(ctx, set.ID, 1)
	if err != nil || j1.State != api.JobCompleted || j1.Result != "canceled" || !j1.FinishedAt.Equal(t0.Add(38*time.Second)) {
		t.Fatalf("JobAssigned real completion rejected: %+v (err=%v)", j1, err)
	}

	// 1b. Local AssignedAt (from acquire / zero ScaleSetAssignTime) accepts an earlier
	// provider completion, and a subsequent provider JobAssigned replaces it so stale
	// completions are rejected afterward.
	localAssigned := &store.Job{ID: "job_local_assign", ScaleSetID: set.ID, TargetID: tgt.ID, RequestID: 2, Label: "linux", Repo: "acme/site", State: api.JobQueued, QueuedAt: t0}
	advance(localAssigned, api.JobAssigned, time.Time{})
	if err := db.PutJob(ctx, localAssigned); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            20,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", JobMessageBase: base(2, time.Time{}, time.Time{}, t0.Add(5*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := db.JobByRequest(ctx, set.ID, 2)
	if err != nil || j2.State != api.JobCompleted || j2.Result != "canceled" {
		t.Fatalf("local-AssignedAt job rejected earlier provider completion: %+v (err=%v)", j2, err)
	}
	localAssigned2 := &store.Job{ID: "job_local_assign2", ScaleSetID: set.ID, TargetID: tgt.ID, RequestID: 3, Label: "linux", Repo: "acme/site", State: api.JobQueued, QueuedAt: t0}
	advance(localAssigned2, api.JobAssigned, time.Time{})
	if err := db.PutJob(ctx, localAssigned2); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:           30,
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: base(3, t0.Add(38*time.Second), time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            31,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "runner-A", JobMessageBase: base(3, time.Time{}, time.Time{}, t0.Add(11*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j3, err := db.JobByRequest(ctx, set.ID, 3)
	if err != nil || j3.State != api.JobAssigned || j3.StartLocal || !j3.AssignedAt.Equal(t0.Add(38*time.Second)) {
		t.Fatalf("upgraded JobAssigned clobbered by stale completion: %+v (err=%v)", j3, err)
	}

	// 2. JobRunning with empty InstanceID and provider StartedAt (t+38) rejects unseen
	// stale completions (t+11) from known old runner, unknown runner, and empty runner.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          40,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-missing", JobMessageBase: base(4, time.Time{}, t0.Add(38*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		msgID  int
		runner string
	}{
		{41, "runner-A"},
		{42, "runner-pruned"},
		{43, ""},
	} {
		if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
			MessageID:            tc.msgID,
			JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: tc.runner, JobMessageBase: base(4, time.Time{}, time.Time{}, t0.Add(11*time.Second))}},
		}); err != nil {
			t.Fatal(err)
		}
		j, err := db.JobByRequest(ctx, set.ID, 4)
		if err != nil || j.State != api.JobRunning || j.InstanceID != "" || j.Result != "" {
			t.Fatalf("empty-InstanceID JobRunning clobbered by stale msg %d (%q): %+v (err=%v)", tc.msgID, tc.runner, j, err)
		}
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            44,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-B", JobMessageBase: base(4, time.Time{}, t0.Add(38*time.Second), t0.Add(88*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j4, err := db.JobByRequest(ctx, set.ID, 4)
	if err != nil || j4.State != api.JobCompleted || j4.Result != "succeeded" || j4.InstanceID != vmB.ID || !j4.FinishedAt.Equal(t0.Add(88*time.Second)) {
		t.Fatalf("empty-InstanceID JobRunning real completion rejected: %+v (err=%v)", j4, err)
	}

	// 3. Real zero-FinishTime JobCompleted replaces provisional AcquireMiss row and
	// prevents later stale JobAssigned/JobStarted or another zero-time completion.
	if err := db.PutJob(ctx, &store.Job{
		ID: "job_miss_zero_cancel", ScaleSetID: set.ID, TargetID: tgt.ID, RequestID: 5, Label: "linux", Repo: "acme/site",
		State: api.JobCompleted, Result: "gone", AcquireMiss: true, QueuedAt: t0, FinishedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            50,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "canceled", JobMessageBase: base(5, time.Time{}, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j5, err := db.JobByRequest(ctx, set.ID, 5)
	if err != nil || j5.State != api.JobCompleted || j5.Result != "canceled" || j5.AcquireMiss {
		t.Fatalf("zero-time cancel did not replace AcquireMiss: %+v (err=%v)", j5, err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:           51,
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: base(5, time.Time{}, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            52,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "failed", JobMessageBase: base(5, time.Time{}, time.Time{}, time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	j5, err = db.JobByRequest(ctx, set.ID, 5)
	if err != nil || j5.State != api.JobCompleted || j5.Result != "canceled" {
		t.Fatalf("finalized zero-time cancel was reopened or overwritten: %+v (err=%v)", j5, err)
	}

	// 4. Newer non-zero completion superseding an earlier JobCompleted (!AcquireMiss)
	// without an intervening start message updates FinishedAt along with LastFinishedAt.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            60,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "failed", RunnerName: "runner-A", JobMessageBase: base(6, time.Time{}, time.Time{}, t0.Add(11*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            61,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "runner-B", JobMessageBase: base(6, time.Time{}, time.Time{}, t0.Add(88*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j6, err := db.JobByRequest(ctx, set.ID, 6)
	if err != nil || j6.State != api.JobCompleted || j6.Result != "succeeded" || j6.InstanceID != vmB.ID ||
		!j6.FinishedAt.Equal(t0.Add(88*time.Second)) || !j6.LastFinishedAt.Equal(t0.Add(88*time.Second)) {
		t.Fatalf("superseding completion left stale FinishedAt: %+v (err=%v)", j6, err)
	}

	// 5. Re-offered AcquireMiss job (!LastFinishedAt.IsZero()) reopens on authoritative
	// zero-timestamp JobAssigned/JobStarted, while still rejecting stale non-zero times.
	for _, tc := range []struct {
		name  string
		reqID int64
		msgID int
		start bool
	}{
		{"assign", 7, 70, false},
		{"start", 8, 80, true},
	} {
		if err := db.PutJob(ctx, &store.Job{
			ID: "job_reoffer_zero_" + tc.name, ScaleSetID: set.ID, TargetID: tgt.ID, RequestID: tc.reqID, Label: "linux", Repo: "acme/site",
			State: api.JobCompleted, Result: "gone", AcquireMiss: true, QueuedAt: t0, FinishedAt: time.Now().UTC(), LastFinishedAt: t0.Add(15 * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		var m *scaleset.RunnerScaleSetMessage
		wantState := api.JobAssigned
		if tc.start {
			wantState = api.JobRunning
			m = &scaleset.RunnerScaleSetMessage{
				MessageID:          tc.msgID,
				JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-B", JobMessageBase: base(tc.reqID, time.Time{}, time.Time{}, time.Time{})}},
			}
		} else {
			m = &scaleset.RunnerScaleSetMessage{
				MessageID:           tc.msgID,
				JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: base(tc.reqID, time.Time{}, time.Time{}, time.Time{})}},
			}
		}
		if err := w.record(ctx, m); err != nil {
			t.Fatal(err)
		}
		j, err := db.JobByRequest(ctx, set.ID, tc.reqID)
		if err != nil || j.State != wantState || j.Result != "" || j.AcquireMiss || !j.StartLocal || !j.LastFinishedAt.Equal(t0.Add(15*time.Second)) {
			t.Fatalf("re-offered AcquireMiss zero-time %s = %+v (err=%v)", tc.name, j, err)
		}
	}
	if got := canReopenSyntheticGone(&store.Job{AcquireMiss: true, LastFinishedAt: t0.Add(15 * time.Second)}, t0.Add(15*time.Second)); got {
		t.Fatal("stale non-zero timestamp reopened re-offered AcquireMiss")
	}
	if got := canReopenSyntheticGone(&store.Job{AcquireMiss: false}, time.Time{}); got {
		t.Fatal("non-AcquireMiss job reopened via canReopenSyntheticGone")
	}
}

// #21 (review finding 4): w.acquire must not retry POST /acquirejobs on
// ambiguous 5xx responses, while preserving 401 session refresh and pre-acquire
// admin token exchange 401/403 retries within the worker's RetryConfig.Max.
func TestAcquireRetrySafetyAndCompatibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := store.Open(ctx, "", filepath.Join(t.TempDir(), "runherd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := githubtest.New(t)
	g.Install("acme", "Organization")

	var acquirePosts, regCalls atomic.Int32
	var failAcquire atomic.Int32
	var failRegOnce atomic.Bool
	g.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/acquirejobs") {
			acquirePosts.Add(1)
			if status := int(failAcquire.Load()); status != 0 {
				http.Error(rw, http.StatusText(status), status)
				return true
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions/runner-registration") {
			if failRegOnce.Load() {
				if regCalls.Add(1) == 1 {
					http.Error(rw, http.StatusText(http.StatusForbidden), http.StatusForbidden)
					return true
				}
				return false
			}
			// Issue a short-lived admin JWT (<60s remaining) so the SDK refreshes
			// it on the next acquire call, exercising pre-acquire 401/403 retry.
			claims := fmt.Sprintf(`{"exp":%d,"target":"acme"}`, time.Now().Add(30*time.Second).Unix())
			b64 := base64.RawURLEncoding.EncodeToString
			tok := b64([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64([]byte(claims)) + "." + b64([]byte("signature"))
			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"url":%q,"token":%q}`, g.URL+"/tenant/", tok)
			return true
		}
		return false
	})

	w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)
	if ok, err := w.ensure(ctx); !ok || err != nil {
		t.Fatalf("ensure = (%t, %v)", ok, err)
	}
	sess, err := w.client.MessageSessionClient(ctx, w.set.RemoteID, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(ctx)
	w.session = sess

	// Seed a queued job directly.
	if err := db.PutJob(ctx, &store.Job{
		ID: "job_acq_retry", ScaleSetID: w.set.ID, TargetID: w.target.ID,
		RequestID: 500, Label: "linux", Repo: "acme/site", State: api.JobQueued, QueuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Ambiguous 5xx responses (500, 502, 503, 504) must NOT be retried inside SDK.
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		acquirePosts.Store(0)
		failAcquire.Store(int32(status))
		if err := w.acquire(retryOnceCtx(t)); err == nil {
			t.Fatalf("status %d: expected error from acquire", status)
		}
		if n := acquirePosts.Load(); n != 1 {
			t.Fatalf("status %d: acquirejobs POST count = %d, want 1", status, n)
		}
		j, err := db.JobByRequest(ctx, w.set.ID, 500)
		if err != nil || j.State != api.JobQueued {
			t.Fatalf("status %d: job = %+v (err=%v), want still queued", status, j, err)
		}
	}
	failAcquire.Store(0)

	// 2. Expired session token (401 on acquirejobs) still refreshes session and succeeds.
	acquirePosts.Store(0)
	g.ExpireTokens()
	if err := w.acquire(retryOnceCtx(t)); err != nil {
		t.Fatalf("acquire with expired token failed: %v", err)
	}
	if n := acquirePosts.Load(); n != 2 {
		t.Fatalf("acquire with expired token POST count = %d, want 2 (401 + post-refresh)", n)
	}

	// 3. Pre-acquire admin token exchange 403 retry still runs within c.Max.
	if err := db.PutJob(ctx, &store.Job{
		ID: "job_acq_admin_retry", ScaleSetID: w.set.ID, TargetID: w.target.ID,
		RequestID: 501, Label: "linux", Repo: "acme/site", State: api.JobQueued, QueuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	regCalls.Store(0)
	failRegOnce.Store(true)
	if err := w.acquire(retryOnceCtx(t)); err != nil {
		t.Fatalf("acquire with transient admin token 403 failed: %v", err)
	}
	if n := regCalls.Load(); n != 2 {
		t.Fatalf("runner-registration calls = %d, want 2", n)
	}
}
