package guest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func testForwarder(t *testing.T, agentURL string) *forwarder {
	t.Helper()
	agent, err := url.Parse(agentURL)
	if err != nil {
		t.Fatal(err)
	}
	return newForwarder(
		agent,
		vmToken,
		forwarding{URL: "http://127.0.0.1:7471", Key: "test-key", Direct: []string{"127.0.0.1", api.CacheHost}},
		filepath.Join(t.TempDir(), lostFile),
		slog.New(slog.DiscardHandler),
	)
}

func postUpstream(t *testing.T, srvURL, key, body string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srvURL+"/_runherd/upstream", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestUpstreamAllowlistAndTrust(t *testing.T) {
	f := testForwarder(t, "http://10.213.0.1:7470")
	srv := httptest.NewServer(f)
	defer srv.Close()

	// Fail closed before trusted assignment ServerURL is configured.
	if got := postUpstream(t, srv.URL, "test-key", `{"results_url":"https://results-receiver.actions.githubusercontent.com/"}`); got != http.StatusForbidden {
		t.Fatalf("before setAssignment: status = %d, want 403", got)
	}
	if err := f.setAssignment("", nil); err == nil {
		t.Fatal("empty server_url: expected error")
	}
	if got := postUpstream(t, srv.URL, "test-key", `{"results_url":"https://results-receiver.actions.githubusercontent.com/"}`); got != http.StatusForbidden {
		t.Fatalf("after failed empty setAssignment: status = %d, want 403", got)
	}
	// Empty results_url ping still succeeds for cache-only redirection.
	if got := postUpstream(t, srv.URL, "test-key", `{}`); got != http.StatusNoContent {
		t.Fatalf("empty results_url: status = %d, want 204", got)
	}

	// github.com trust.
	if err := f.setAssignment("https://github.com", nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com/"}`, http.StatusNoContent},
		{`{"results_url":"https://results.actions.githubusercontent.com/"}`, http.StatusNoContent},
		{`{"results_url":"https://results-west1.actions.githubusercontent.com/"}`, http.StatusNoContent},
		{`{"results_url":"https://github.com/"}`, http.StatusNoContent},
		{`{"results_url":"https://RESULTS-RECEIVER.ACTIONS.GITHUBUSERCONTENT.COM./"}`, http.StatusNoContent},
		{`{"results_url":"http://results-receiver.actions.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com:8443/"}`, http.StatusBadRequest},
		{`{"results_url":"https://token.actions.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://evil.actions.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://a.results-receiver.actions.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://raw.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://results.example/"}`, http.StatusBadRequest},
		{`{"results_url":"https://127.0.0.1/"}`, http.StatusBadRequest},
		{`{"results_url":"https://169.254.169.254/"}`, http.StatusBadRequest},
		{`{"results_url":"https://user:pass@results-receiver.actions.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com/#frag"}`, http.StatusBadRequest},
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com/?x=1"}`, http.StatusBadRequest},
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com/","proxy":"http://127.0.0.1:8080"}`, http.StatusForbidden},
	} {
		if got := postUpstream(t, srv.URL, "test-key", tc.body); got != tc.want {
			t.Errorf("github.com %s: status = %d, want %d", tc.body, got, tc.want)
		}
	}

	// GHEC data residency (*.ghe.com) trust with a trusted proxy.
	if err := f.setAssignment("https://octocorp.ghe.com", &api.Proxy{URL: "http://proxy.corp.lan:3128"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"results_url":"https://results-receiver.actions.octocorp.ghe.com/","proxy":"http://PROXY.CORP.LAN:3128/"}`, http.StatusNoContent},
		{`{"results_url":"https://octocorp.ghe.com/"}`, http.StatusNoContent},
		{`{"results_url":"https://results-receiver.actions.octocorp.ghe.com/","proxy":"http://evil.lan:3128"}`, http.StatusForbidden},
		{`{"results_url":"https://results-receiver.actions.other.ghe.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com/"}`, http.StatusBadRequest},
		{`{"results_url":"https://token.actions.octocorp.ghe.com/"}`, http.StatusBadRequest},
	} {
		if got := postUpstream(t, srv.URL, "test-key", tc.body); got != tc.want {
			t.Errorf("ghe.com %s: status = %d, want %d", tc.body, got, tc.want)
		}
	}

	// Configured private GHES server with custom port.
	if err := f.setAssignment("https://ghes.corp.internal:8443", nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body         string
		want         int
		allowPrivate bool
	}{
		{`{"results_url":"https://ghes.corp.internal:8443/_services/pipelines/abc/"}`, http.StatusNoContent, true},
		{`{"results_url":"https://results-receiver.actions.ghes.corp.internal:8443/"}`, http.StatusNoContent, true},
		{`{"results_url":"https://results.actions.ghes.corp.internal:8443/"}`, http.StatusNoContent, true},
		{`{"results_url":"https://results-west1.actions.ghes.corp.internal:8443/"}`, http.StatusNoContent, true},
		{`{"results_url":"https://results-receiver.ghes.corp.internal:8443/"}`, http.StatusNoContent, true},
		{`{"results_url":"https://results.ghes.corp.internal:8443/"}`, http.StatusNoContent, true},
		{`{"results_url":"https://results-receiver.actions.ghes.corp.internal/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://ghes.corp.internal/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://evil.ghes.corp.internal:8443/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://evil.actions.ghes.corp.internal:8443/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://token.actions.ghes.corp.internal:8443/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://a.results-receiver.actions.ghes.corp.internal:8443/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://results-receiver.other.corp.internal:8443/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://other.corp.internal:8443/"}`, http.StatusBadRequest, false},
		{`{"results_url":"https://results-receiver.actions.githubusercontent.com/"}`, http.StatusBadRequest, false},
	} {
		if got := postUpstream(t, srv.URL, "test-key", tc.body); got != tc.want {
			t.Errorf("ghes %s: status = %d, want %d", tc.body, got, tc.want)
		}
		if tc.want == http.StatusNoContent && f.github.Load().allowPrivate != tc.allowPrivate {
			t.Errorf("ghes %s: allowPrivate = %v, want %v", tc.body, f.github.Load().allowPrivate, tc.allowPrivate)
		}
	}

	// IP-literal and localhost GHES ServerURL must not match results subdomains.
	if err := f.setAssignment("https://10.0.0.5:8443", nil); err != nil {
		t.Fatal(err)
	}
	if got := postUpstream(t, srv.URL, "test-key", `{"results_url":"https://10.0.0.5:8443/"}`); got != http.StatusNoContent {
		t.Errorf("ip ghes exact: status = %d, want 204", got)
	}
	if got := postUpstream(t, srv.URL, "test-key", `{"results_url":"https://results.10.0.0.5:8443/"}`); got != http.StatusBadRequest {
		t.Errorf("ip ghes subdomain: status = %d, want 400", got)
	}
	if err := f.setAssignment("https://localhost:8443", nil); err != nil {
		t.Fatal(err)
	}
	if got := postUpstream(t, srv.URL, "test-key", `{"results_url":"https://results.localhost:8443/"}`); got != http.StatusBadRequest {
		t.Errorf("localhost subdomain: status = %d, want 400", got)
	}
}

func TestCheckDialAddress(t *testing.T) {
	f := testForwarder(t, "http://10.213.0.1:7470")
	f.addBlockedIP("10.213.0.2")

	for _, tc := range []struct {
		addr         string
		allowPrivate bool
		wantErr      bool
	}{
		// Public IP allowed.
		{"140.82.121.4:443", false, false},
		{"140.82.121.4:443", true, false},
		// Always blocked even with allowPrivate=true.
		{"127.0.0.1:443", false, true},
		{"127.0.0.1:443", true, true},
		{"[::1]:443", true, true},
		{"[::ffff:127.0.0.1]:443", true, true},
		{"0.0.0.0:443", true, true},
		{"169.254.169.254:80", true, true},
		{"[::ffff:169.254.169.254]:80", true, true},
		{"[fe80::1]:443", true, true},
		{"168.63.129.16:80", true, true},
		{"100.100.100.200:80", true, true},
		{"[fd00:ec2::254]:80", true, true},
		{"224.0.0.1:443", true, true},
		{"10.213.0.1:7470", true, true}, // agent IP
		{"10.213.0.2:7471", true, true}, // own VM IP
		// Blocked for public targets, allowed for private GHES / trusted proxy.
		{"10.0.0.5:443", false, true},
		{"10.0.0.5:443", true, false},
		{"172.16.0.10:443", false, true},
		{"172.16.0.10:443", true, false},
		{"192.168.1.50:443", false, true},
		{"192.168.1.50:443", true, false},
		{"100.64.0.1:443", false, true},
		{"100.64.0.1:443", true, false},
		{"[fc00::10]:443", false, true},
		{"[fc00::10]:443", true, false},
		{"[2001:db8::1]:443", false, true},
	} {
		err := f.checkDialAddress(tc.addr, tc.allowPrivate)
		if (err != nil) != tc.wantErr {
			t.Errorf("checkDialAddress(%q, %v) err = %v, wantErr = %v", tc.addr, tc.allowPrivate, err, tc.wantErr)
		}
	}
}

func TestToGitHubHeadersAndBasePath(t *testing.T) {
	f := testForwarder(t, "http://10.213.0.1:7470")
	if err := f.setAssignment("https://ghes.corp.internal:8443", nil); err != nil {
		t.Fatal(err)
	}
	var gotURI string
	var gotHeader http.Header
	f.toGitHub.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURI = r.URL.RequestURI()
		gotHeader = r.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	})
	f.github.Store(&github{origin: &url.URL{Scheme: "https", Host: "ghes.corp.internal:8443", Path: "/_services/pipelines/abc/"}, allowPrivate: true})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7471/twirp/github.actions.results.api.v1.ArtifactService/List?x=1", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer job-tok")
	req.Header.Set("X-Runherd-Token", "secret-vm-tok")
	req.Header.Set("X-Runherd-Extra", "internal")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Forwarded-Host", "evil")
	req.Header.Set("X-Forwarded-Proto", "http")
	req.Header.Set("Forwarded", "for=1.2.3.4")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotURI != "/_services/pipelines/abc/twirp/github.actions.results.api.v1.ArtifactService/List?x=1" {
		t.Errorf("got URI %q, want base path preserved", gotURI)
	}
	if gotHeader.Get("Authorization") != "Bearer job-tok" {
		t.Errorf("Authorization = %q, want job-tok preserved", gotHeader.Get("Authorization"))
	}
	for _, h := range []string{"X-Runherd-Token", "X-Runherd-Extra", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded", "Proxy-Authorization"} {
		if v := gotHeader.Get(h); v != "" {
			t.Errorf("header %s leaked: %q", h, v)
		}
	}

	// Empty origin path preserves RawPath and double slashes verbatim.
	f.github.Store(&github{origin: &url.URL{Scheme: "https", Host: "results-receiver.actions.githubusercontent.com", Path: "/"}})
	rawReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7471", nil)
	rawReq.URL.Path = "/a/b//c"
	rawReq.URL.RawPath = "/a%2Fb//c"
	rawReq.URL.RawQuery = "x=1;y=%zz"
	rec2 := httptest.NewRecorder()
	f.ServeHTTP(rec2, rawReq)
	if gotURI != "/a%2Fb//c?x=1;y=%zz" {
		t.Errorf("got raw URI %q, want %q", gotURI, "/a%2Fb//c?x=1;y=%zz")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestForwarderRejectsDotSegments(t *testing.T) {
	f := testForwarder(t, "http://10.213.0.1:7470")
	f.github.Store(&github{origin: &url.URL{Scheme: "https", Host: "results-receiver.actions.githubusercontent.com", Path: "/"}})
	for _, target := range []string{
		"/_runherd/../_runherd/upstream",
		"/_runherd/%2e%2e/upstream",
		"/_runherd/./upstream",
		"/_apis/artifactcache/../../secret",
		"/_apis/artifactcache/%2e%2e/secret",
		"/_apis/artifactcache/a%5cb",
		"/twirp/github.actions.results.api.v1.CacheService/../other",
		"/../secret",
		"/%2e%2e/secret",
		"/a/./b",
		"/a%5cb",
		"/a\\b",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		f.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, rec.Code)
		}
	}

	// validateServerURL and validateResultsURL also reject unsafe base paths.
	for _, raw := range []string{
		"https://ghes.corp.internal:8443/base/../other",
		"https://ghes.corp.internal:8443/base/%2e%2e/other",
		"https://ghes.corp.internal:8443/base/./other",
		"https://ghes.corp.internal:8443/base/a%5cb",
		"https://ghes.corp.internal:8443/base\\other",
	} {
		if _, err := validateServerURL(raw); err == nil {
			t.Errorf("validateServerURL(%q): expected error", raw)
		}
		server, _ := url.Parse("https://ghes.corp.internal:8443")
		if _, _, err := validateResultsURL(raw, server, "http://127.0.0.1:7471"); err == nil {
			t.Errorf("validateResultsURL(%q): expected error", raw)
		}
	}
	// Legitimate base path remains accepted.
	if _, err := validateServerURL("https://ghes.corp.internal:8443/_services/pipelines/abc/"); err != nil {
		t.Errorf("validateServerURL valid base path failed: %v", err)
	}
	server, _ := url.Parse("https://ghes.corp.internal:8443")
	if _, _, err := validateResultsURL("https://ghes.corp.internal:8443/_services/pipelines/abc/", server, "http://127.0.0.1:7471"); err != nil {
		t.Errorf("validateResultsURL valid base path failed: %v", err)
	}
}

func TestForwarderAgentBodyTimeout(t *testing.T) {
	stalled := make(chan struct{})
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"ok":`)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-stalled:
		case <-r.Context().Done():
		}
	}))
	defer agent.Close()
	defer close(stalled)

	f := testForwarder(t, agent.URL)
	f.agentBodyTimeout = 100 * time.Millisecond
	srv := httptest.NewServer(f)
	defer srv.Close()

	start := time.Now()
	resp, err := http.Post(srv.URL+cacheV2+"GetCacheEntryDownloadURL", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("stalled agent body took %v", took)
	}
	if !strings.Contains(string(body), `"ok":false`) {
		t.Errorf("got %d %q, want miss json", resp.StatusCode, body)
	}
}

func TestThrowAwayBehaviorAndDetach(t *testing.T) {
	// Down agent: detachBody keeps r.Body open for throwAway, returns 201 and writes lost file once.
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("caches/-1 must not hit agent")
	}))
	agentURL := agent.URL
	agent.Close()

	f := testForwarder(t, agentURL)
	srv := httptest.NewServer(f)
	defer srv.Close()

	payload := bytes.Repeat([]byte("a"), 2<<20)
	req, _ := http.NewRequest(http.MethodPatch, srv.URL+cacheV1+"caches/42", bytes.NewReader(payload))
	req.Header.Set("User-Agent", "buildkit/v0.26")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Ms-Request-Id") == "" {
		t.Fatalf("PATCH down agent: status = %d, headers = %v", resp.StatusCode, resp.Header)
	}
	info1, err := os.Stat(f.lost)
	if err != nil {
		t.Fatalf("lost file missing: %v", err)
	}
	// Remove lost file and call throwAway again: sync.Once must not recreate it.
	if err := os.Remove(f.lost); err != nil {
		t.Fatal(err)
	}
	req2, _ := http.NewRequest(http.MethodPatch, srv.URL+cacheV1+"caches/-1", bytes.NewReader([]byte("x")))
	req2.Header.Set("User-Agent", "buildkit/v0.26")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("caches/-1: status = %d, want 201", resp2.StatusCode)
	}
	if _, err := os.Stat(f.lost); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lost file was rewritten despite sync.Once (orig=%v, err=%v)", info1.ModTime(), err)
	}

	// Body read error must NOT return 201.
	badReq := httptest.NewRequest(http.MethodPut, nowhere, io.NopCloser(errReader{}))
	rec := httptest.NewRecorder()
	f.throwAway(rec, badReq)
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Connection") != "close" {
		t.Errorf("read error: status = %d conn = %q, want 502 close", rec.Code, rec.Header().Get("Connection"))
	}

	// Active transport reader must NOT be raced or return 201.
	db := &detachBody{r: io.NopCloser(strings.NewReader("abc")), active: 1}
	ctx := context.WithValue(context.Background(), agentBodyStateKey{}, &agentBodyState{body: db})
	busyReq := httptest.NewRequest(http.MethodPatch, cacheV1+"caches/1", db).WithContext(ctx)
	busyRec := httptest.NewRecorder()
	f.throwAway(busyRec, busyReq)
	if busyRec.Code != http.StatusBadGateway || busyRec.Header().Get("Connection") != "close" {
		t.Errorf("busy body: status = %d conn = %q, want 502 close", busyRec.Code, busyRec.Header().Get("Connection"))
	}

	// Content-Length above maxThrowAwayBytes returns 413 without reading.
	bigReq := httptest.NewRequest(http.MethodPut, nowhere, nil)
	bigReq.Body = io.NopCloser(errReader{})
	bigReq.ContentLength = maxThrowAwayBytes + 1
	bigRec := httptest.NewRecorder()
	f.throwAway(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized: status = %d, want 413", bigRec.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestLimitListenerAndUpgradeClose(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := newLimitListener(raw, 2)
	defer l.Close()

	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	c1, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	s1 := <-accepted
	s2 := <-accepted

	// Third connection is rejected while 2 are open.
	c3, err := net.Dial("tcp", raw.Addr().String())
	if err == nil {
		_ = c3.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 1)
		if _, rerr := c3.Read(buf); rerr == nil {
			t.Error("third connection should be closed when limit is reached")
		}
		c3.Close()
	}

	// closeAll terminates tracked connections.
	l.closeAll()
	var wg sync.WaitGroup
	for _, sc := range []net.Conn{s1, s2} {
		wg.Go(func() {
			defer sc.Close()
			if _, err := sc.Write([]byte("x")); err == nil {
				// peer may still buffer locally, so also verify closed state via Read
				if _, rerr := sc.Read(make([]byte, 1)); rerr == nil {
					t.Error("tracked conn was not closed")
				}
			}
		})
	}
	wg.Wait()
}

func TestStartForwarderClosesUpgradeOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	h := &Helper{
		Boot:     api.Bootstrap{Version: 1, Instance: "i", AgentURL: "http://127.0.0.1:1", Token: vmToken},
		StateDir: t.TempDir(),
		Log:      slog.New(slog.DiscardHandler),
	}
	f, err := h.startForwarder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.setAssignment("https://github.com", nil); err != nil {
		t.Fatal(err)
	}
	f.github.Store(&github{origin: &url.URL{Scheme: "https", Host: "results-receiver.actions.githubusercontent.com"}, allowPrivate: false})
	upgraded := make(chan struct{})
	f.toGitHub.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		pr, pw := io.Pipe()
		close(upgraded)
		return &http.Response{
			StatusCode: http.StatusSwitchingProtocols,
			Header:     http.Header{"Connection": {"Upgrade"}, "Upgrade": {"echo"}},
			Body:       &upgradeRW{r: pr, w: pw},
		}, nil
	})
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, "GET /sock HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade failed: %v %v", resp, err)
	}
	<-upgraded
	cancel()
	_, err = conn.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("upgraded connection stayed open after ctx cancel")
	}
}

type upgradeRW struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (u *upgradeRW) Read(p []byte) (int, error)  { return u.r.Read(p) }
func (u *upgradeRW) Write(p []byte) (int, error) { return u.w.Write(p) }
func (u *upgradeRW) Close() error                { _ = u.w.Close(); return u.r.Close() }

func TestLauncherHTTPSProxyOnlySetsNoProxy(t *testing.T) {
	f := testForwarder(t, "http://10.213.0.1:7470")
	srv := httptest.NewServer(f)
	defer srv.Close()
	file := filepath.Join(t.TempDir(), forwardingFile)
	data := `{"url":"` + srv.URL + `","key":"test-key","direct":["10.213.0.2","10.213.0.1","cache.runherd.internal"]}`
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("http_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTPS_PROXY", "http://proxy.lan:3128")
	t.Setenv("all_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("RUNHERD_URL", "")
	t.Setenv("ACTIONS_RESULTS_URL", "")
	t.Setenv("ACTIONS_CACHE_URL", srv.URL+"/")

	if err := redirect(file); err != nil {
		t.Fatal(err)
	}
	want := "10.213.0.2,10.213.0.1,cache.runherd.internal"
	if got := os.Getenv("no_proxy"); got != want {
		t.Errorf("no_proxy = %q, want %q", got, want)
	}
	if got := os.Getenv("NO_PROXY"); got != want {
		t.Errorf("NO_PROXY = %q, want %q", got, want)
	}
}

func TestInstallLauncherDoesNotDuplicateHookBinary(t *testing.T) {
	dir := t.TempDir()
	nodeDir := filepath.Join(dir, "externals", "node24", "bin")
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nodePath := filepath.Join(nodeDir, exe("node"))
	if err := os.WriteFile(nodePath, []byte("fake-node"), 0o755); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")
	h := &Helper{
		RunnerDir: dir,
		StateDir:  stateDir,
		account:   &account{}, // simulate dedicated job user
	}
	if err := h.installLauncher(forwarding{URL: "http://127.0.0.1:7471", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	extCopy := filepath.Join(dir, "externals", exe("runherd-guest"))
	if _, err := os.Stat(extCopy); err != nil {
		t.Fatal(err)
	}
	hookCopy := filepath.Join(stateDir, "bin", exe("runherd-guest"))
	if _, err := os.Stat(hookCopy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("installLauncher should not copy hook binary to %s (err=%v)", hookCopy, err)
	}
}

type deadlineRecorder struct {
	httptest.ResponseRecorder
	reads  []time.Time
	writes []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.reads = append(d.reads, t)
	return nil
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.writes = append(d.writes, t)
	return nil
}

func TestUpstreamAndThrowAwayClearDeadlines(t *testing.T) {
	f := testForwarder(t, "http://10.213.0.1:7470")
	if err := f.setAssignment("https://github.com", nil); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7471/_runherd/upstream", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer test-key")
	rec := &deadlineRecorder{ResponseRecorder: *httptest.NewRecorder()}
	f.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("upstream status = %d, want 204", rec.Code)
	}
	if len(rec.reads) < 2 || rec.reads[0].IsZero() || !rec.reads[len(rec.reads)-1].IsZero() {
		t.Errorf("upstream read deadlines = %v, want set then cleared", rec.reads)
	}
	if len(rec.writes) < 2 || rec.writes[0].IsZero() || !rec.writes[len(rec.writes)-1].IsZero() {
		t.Errorf("upstream write deadlines = %v, want set then cleared", rec.writes)
	}

	putReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7471"+nowhere, strings.NewReader("abc"))
	putRec := &deadlineRecorder{ResponseRecorder: *httptest.NewRecorder()}
	f.throwAway(putRec, putReq)
	if putRec.Code != http.StatusCreated {
		t.Fatalf("throwAway status = %d, want 201", putRec.Code)
	}
	if len(putRec.reads) < 2 || putRec.reads[0].IsZero() || !putRec.reads[len(putRec.reads)-1].IsZero() {
		t.Errorf("throwAway read deadlines = %v, want set then cleared", putRec.reads)
	}
}

func TestApplyGitHubAssignmentEmptyServerURLAndNoProxy(t *testing.T) {
	// Environment names are case insensitive on Windows. Set the desired value last.
	t.Setenv("no_proxy", "")
	t.Setenv("NO_PROXY", "ghes.corp.internal")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")

	f := testForwarder(t, "http://10.213.0.1:7470")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h := &Helper{
		Boot: api.Bootstrap{Version: 1, Instance: "i", AgentURL: "http://10.213.0.1:7470", Token: vmToken},
		Log:  slog.New(slog.DiscardHandler),
	}
	existing := h.existingGuestNoProxy()

	// Empty ServerURL from older servers defaults to https://github.com.
	if err := h.applyGitHubAssignment(f, &api.GitHubAssignment{ServerURL: ""}, nil, existing); err != nil {
		t.Fatal(err)
	}
	if got := postUpstream(t, srv.URL, "test-key", `{"results_url":"https://results-receiver.actions.githubusercontent.com/"}`); got != http.StatusNoContent {
		t.Fatalf("empty ServerURL default: status = %d, want 204", got)
	}

	// Pre-existing NO_PROXY entries are merged into the forwarder's proxy config.
	if err := h.applyGitHubAssignment(f, &api.GitHubAssignment{ServerURL: "https://ghes.corp.internal"}, &api.Proxy{URL: "http://proxy.corp.lan:3128"}, existing); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://ghes.corp.internal/")
	if got, err := f.trust.Load().proxyFunc(u); err != nil || got != nil {
		t.Fatalf("proxyFunc(%s) = %v, %v; want direct (nil)", u, got, err)
	}
	other, _ := url.Parse("https://other.example/")
	if got, err := f.trust.Load().proxyFunc(other); err != nil || got == nil {
		t.Fatalf("proxyFunc(%s) = %v, %v; want proxy", other, got, err)
	}
}
