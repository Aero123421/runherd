package github

import (
	"context"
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
