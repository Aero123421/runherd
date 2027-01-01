package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/httpjson"
)

type recordedReq struct {
	Method string
	Path   string
	Query  string
	Body   []byte
}

func startMockAdminServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) (func() (*client.Client, error), *[]recordedReq, *sync.Mutex) {
	t.Helper()
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var reqs []recordedReq
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recordedReq{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Body:   body,
		})
		mu.Unlock()
		handler(w, r, body)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return func() (*client.Client, error) { return client.Local(socket), nil }, &reqs, &mu
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func runWithClient(t *testing.T, open func() (*client.Client, error), out, errOut io.Writer, args ...string) int {
	t.Helper()
	c := &cli{
		in:     strings.NewReader(""),
		out:    printable{out},
		errOut: printable{errOut},
		open:   open,
	}
	root := c.root()
	root.SetArgs(args)
	root.SetIn(c.in)
	root.SetOut(out)
	root.SetErr(errOut)
	err := root.ExecuteContext(t.Context())
	if err == nil {
		err = c.writeErr
	}
	if err != nil {
		_, _ = io.WriteString(printable{errOut}, "runherd: "+err.Error()+"\n")
		return 1
	}
	return 0
}

func TestAuditListAfterFlag(t *testing.T) {
	open, reqs, mu := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		writeJSON(w, []api.AuditEvent{{Seq: 1, At: time.Unix(1700000000, 0), Actor: "admin", Action: "test"}})
	})

	// Omitting --after must not send after query parameter.
	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "audit", "list"); code != 0 {
		t.Fatalf("audit list failed (%d): %s", code, errOut.String())
	}
	// --after 0 must explicitly send after=0 (B-H26).
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "audit", "list", "--after", "0"); code != 0 {
		t.Fatalf("audit list --after 0 failed (%d): %s", code, errOut.String())
	}
	// --after 42 sends after=42.
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "audit", "list", "--after", "42"); code != 0 {
		t.Fatalf("audit list --after 42 failed (%d): %s", code, errOut.String())
	}
	// Negative --after is rejected locally without hitting server.
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "audit", "list", "--after", "-1"); code == 0 {
		t.Fatal("expected audit list --after -1 to fail")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*reqs) != 3 {
		t.Fatalf("got %d requests, want 3: %+v", len(*reqs), *reqs)
	}
	if strings.Contains((*reqs)[0].Query, "after=") {
		t.Errorf("omitted --after unexpectedly sent query %q", (*reqs)[0].Query)
	}
	if !strings.Contains((*reqs)[1].Query, "after=0") {
		t.Errorf("--after 0 sent query %q, want after=0", (*reqs)[1].Query)
	}
	if !strings.Contains((*reqs)[2].Query, "after=42") {
		t.Errorf("--after 42 sent query %q, want after=42", (*reqs)[2].Query)
	}

	// Help text must not falsely claim newest first ordering.
	c := &cli{out: &out, errOut: &errOut, open: open}
	cmd, _, err := c.root().Find([]string{"audit", "list"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(cmd.Short), "newest first") {
		t.Errorf("audit list help still claims newest first: %q", cmd.Short)
	}
}

func TestMachineLabelUsesAtomicLabelChanges(t *testing.T) {
	open, reqs, mu := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method == http.MethodGet {
			t.Errorf("unexpected GET %s; machine label must not GET before PATCH", r.URL.Path)
		}
		writeJSON(w, api.Machine{Name: "one", Labels: map[string]string{"team": "web", "keep": "yes"}})
	})

	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "machine", "label", "one", "team=web", "old-", "flip=1", "flip-", "back-", "back=2"); code != 0 {
		t.Fatalf("machine label failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "one has the labels: keep=yes team=web.") {
		t.Errorf("unexpected human output: %q", out.String())
	}

	mu.Lock()
	if len(*reqs) != 1 {
		mu.Unlock()
		t.Fatalf("got %d requests, want 1 PATCH", len(*reqs))
	}
	req := (*reqs)[0]
	mu.Unlock()
	if req.Method != http.MethodPatch || req.Path != "/api/v1/machines/one" {
		t.Fatalf("got %s %s, want PATCH /api/v1/machines/one", req.Method, req.Path)
	}
	var payload struct {
		LabelChanges map[string]*string `json:"label_changes"`
		Labels       map[string]string  `json:"labels"`
	}
	if err := json.Unmarshal(req.Body, &payload); err != nil {
		t.Fatalf("decode body %s: %v", req.Body, err)
	}
	if payload.Labels != nil {
		t.Errorf("unexpected full labels field in body: %s", req.Body)
	}
	want := map[string]*string{
		"team": new("web"),
		"old":  nil,
		"flip": nil,
		"back": new("2"),
	}
	if len(payload.LabelChanges) != len(want) {
		t.Fatalf("label_changes = %s, want %d keys", req.Body, len(want))
	}
	for k, wv := range want {
		gv, ok := payload.LabelChanges[k]
		if !ok {
			t.Errorf("missing key %q in %s", k, req.Body)
			continue
		}
		if (wv == nil) != (gv == nil) || (wv != nil && *wv != *gv) {
			t.Errorf("key %q = %v, want %v", k, gv, wv)
		}
	}

	// JSON mode outputs the updated machine.
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "machine", "label", "one", "team=web", "--json"); code != 0 {
		t.Fatalf("machine label --json failed (%d): %s", code, errOut.String())
	}
	if !json.Valid(out.Bytes()) {
		t.Errorf("invalid JSON: %q", out.String())
	}

	// Invalid label specs fail without contacting the server.
	mu.Lock()
	before := len(*reqs)
	mu.Unlock()
	for _, bad := range []string{"-", "=value", "noval"} {
		out.Reset()
		errOut.Reset()
		if code := runWithClient(t, open, &out, &errOut, "machine", "label", "one", bad); code == 0 {
			t.Errorf("expected machine label %q to fail", bad)
		}
	}
	mu.Lock()
	after := len(*reqs)
	mu.Unlock()
	if after != before {
		t.Errorf("invalid label args sent %d requests", after-before)
	}
}

func TestMachineAddUsesStdinJoinCommand(t *testing.T) {
	const joinTok = "rhj1.secret-join-token-value"
	open, _, _ := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		writeJSON(w, api.CreateJoinResponse{
			Join:      api.Secret(joinTok),
			ExpiresAt: time.Unix(1800000000, 0),
		})
	})

	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "machine", "add"); code != 0 {
		t.Fatalf("machine add failed (%d): %s", code, errOut.String())
	}
	text := out.String()
	if !strings.Contains(text, "sudo runherd join -") || !strings.Contains(text, "runherd join -") {
		t.Errorf("expected stdin join instructions, got:\n%s", text)
	}
	if strings.Contains(text, "runherd join "+joinTok) {
		t.Errorf("join token must not appear in join command argv:\n%s", text)
	}
	if !strings.Contains(text, joinTok) {
		t.Errorf("join token must still be shown for stdin paste:\n%s", text)
	}

	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "machine", "add", "--json"); code != 0 {
		t.Fatalf("machine add --json failed (%d): %s", code, errOut.String())
	}
	var got api.CreateJoinResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Join.Reveal() != joinTok {
		t.Errorf("unexpected JSON %q (err=%v)", out.String(), err)
	}
}

func TestGitLabConfigHTTPSAndTokenName(t *testing.T) {
	var createdToken api.CreateTokenRequest
	open, reqs, mu := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/api/v1/sizes":
			writeJSON(w, []api.Size{{Name: "runherd-linux", Platform: api.Platform{OS: api.Linux, Arch: api.X64}}})
		case "/api/v1/gitlab/cache":
			writeJSON(w, api.GitLabCacheResponse{ServerAddress: "cache.runherd.internal:7470", Bucket: "runherd", Region: "us-east-1", AccessKey: "ak", SecretKey: "sk"})
		case "/api/v1/tokens":
			_ = json.Unmarshal(body, &createdToken)
			writeJSON(w, api.CreateTokenResponse{Secret: "rht1.gitlab-secret"})
		default:
			http.NotFound(w, r)
		}
	})

	// Plain http:// must be rejected by default without calling the server.
	for _, badURL := range []string{"http://gitlab.example.com", "https://:8080", "ftp://gitlab.example.com"} {
		var out, errOut bytes.Buffer
		if code := runWithClient(t, open, &out, &errOut, "gitlab", "config", "--url", badURL); code == 0 {
			t.Errorf("expected --url %q to be rejected", badURL)
		}
	}
	mu.Lock()
	if len(*reqs) != 0 {
		t.Errorf("rejected --url sent %d requests", len(*reqs))
	}
	mu.Unlock()

	// Explicit --allow-insecure-http permits http:// and warns only on stderr.
	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "gitlab", "config", "--url", "http://gitlab.internal", "--allow-insecure-http", "--group", "linux"); code != 0 {
		t.Fatalf("gitlab config --allow-insecure-http failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[[runners]]") || strings.Contains(out.String(), "warning:") {
		t.Errorf("unexpected TOML stdout: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "insecure http://") {
		t.Errorf("expected warning on stderr, got: %q", errOut.String())
	}

	// Group names with slashes and >40 chars produce valid server token names while keeping exact target.
	longGroup := "team/" + strings.Repeat("a", 90)
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "gitlab", "config", "--url", "https://gitlab.example.com", "--group", longGroup, "--json"); code != 0 {
		t.Fatalf("gitlab config long slash group --json failed (%d): %s", code, errOut.String())
	}
	adminNameRe := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	if !adminNameRe.MatchString(createdToken.Name) {
		t.Errorf("generated token name %q violates server adminName", createdToken.Name)
	}
	if len(createdToken.Targets) != 1 || createdToken.Targets[0] != longGroup {
		t.Errorf("token targets = %v, want exact [%q]", createdToken.Targets, longGroup)
	}
	var jsonOut struct {
		URL    string `json:"url"`
		Group  string `json:"group"`
		Access string `json:"access"`
		Config string `json:"config"`
	}
	if err := json.Unmarshal(out.Bytes(), &jsonOut); err != nil {
		t.Fatalf("gitlab config --json invalid JSON: %v\n%s", err, out.String())
	}
	if jsonOut.Group != longGroup || jsonOut.Access != "rht1.gitlab-secret" || !strings.Contains(jsonOut.Config, "[[runners]]") {
		t.Errorf("unexpected gitlab config --json payload: %+v", jsonOut)
	}

	// Verify gitlabTokenName uniqueness & constraints directly.
	now := time.Date(2026, 12, 31, 15, 30, 0, 0, time.UTC)
	if got := gitlabTokenName("linux", now); got != "gitlab-linux-20261231-153000" {
		t.Errorf("simple group name = %q", got)
	}
	for _, g := range []string{"team/a", "team-a", strings.Repeat("x", 41), strings.Repeat("x", 100), "a/b/c/d/e"} {
		tok := gitlabTokenName(g, now)
		if !adminNameRe.MatchString(tok) {
			t.Errorf("gitlabTokenName(%q) = %q fails adminName regex", g, tok)
		}
	}
	if gitlabTokenName("team/a", now) == gitlabTokenName("team-a", now) {
		t.Error("team/a and team-a collided on token name")
	}
	if gitlabTokenName(strings.Repeat("x", 99)+"a", now) == gitlabTokenName(strings.Repeat("x", 99)+"b", now) {
		t.Error("long groups differing at last char collided on token name")
	}
}

func TestJSONOutputAcrossCommands(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	open, _, _ := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})

	cases := [][]string{
		{"image", "build", "linux-x64", "--json"},
		{"github", "remove", "app-1", "--json"},
		{"github", "resolve-pending", "acme/app", "runherd-linux", "--group", "default", "--confirm", "--json"},
		{"token", "delete", "tok-1", "--json"},
		{"logout", "--json"},
		{"machine", "remove", "one", "--json"},
		{"job", "stop", "job-1", "--json"},
		{"vm", "stop", "ins-1", "--json"},
		{"pause", "--json"},
		{"resume", "--json"},
	}
	for _, args := range cases {
		var out, errOut bytes.Buffer
		if code := runWithClient(t, open, &out, &errOut, args...); code != 0 {
			t.Errorf("%v failed (%d): %s", args, code, errOut.String())
			continue
		}
		if !json.Valid(out.Bytes()) {
			t.Errorf("%v produced invalid JSON: %q", args, out.String())
		}
	}
}

func TestCacheListLimitAndTruncationNotice(t *testing.T) {
	var sentQuery string
	entries := make([]api.CacheEntry, 2)
	for i := range entries {
		entries[i] = api.CacheEntry{Key: "k" + string(rune('a'+i)), Size: 1024, Scope: "main"}
	}
	open, _, _ := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		sentQuery = r.URL.RawQuery
		writeJSON(w, entries)
	})

	// When len(entries) == limit, human output warns that results may be truncated.
	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "cache", "list", "acme/app", "--limit", "2"); code != 0 {
		t.Fatalf("cache list --limit 2 failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(sentQuery, "limit=2") {
		t.Errorf("sent query %q, want limit=2", sentQuery)
	}
	if !strings.Contains(out.String(), "Showing the first 2 entries") {
		t.Errorf("expected truncation note, got:\n%s", out.String())
	}

	// JSON output remains a pure array without truncation text.
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "cache", "list", "acme/app", "--limit", "2", "--json"); code != 0 {
		t.Fatalf("cache list --json failed (%d): %s", code, errOut.String())
	}
	var decoded []api.CacheEntry
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || len(decoded) != 2 {
		t.Errorf("unexpected JSON %q (err=%v)", out.String(), err)
	}

	// When len(entries) < limit, no truncation notice is shown.
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "cache", "list", "acme/app", "--limit", "5"); code != 0 {
		t.Fatalf("cache list --limit 5 failed (%d): %s", code, errOut.String())
	}
	if strings.Contains(out.String(), "Showing the first") {
		t.Errorf("unexpected truncation note:\n%s", out.String())
	}

	// Out-of-range limits fail locally.
	for _, bad := range []string{"0", "1001"} {
		out.Reset()
		errOut.Reset()
		if code := runWithClient(t, open, &out, &errOut, "cache", "list", "acme/app", "--limit", bad); code == 0 {
			t.Errorf("expected cache list --limit %s to fail", bad)
		}
	}
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		return len(p) - 1, nil
	}
	return 0, nil
}

func TestStdoutWriteErrorsSurfaced(t *testing.T) {
	boom := errors.New("broken pipe")
	open, _, _ := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case "/api/v1/overview":
			writeJSON(w, api.Overview{Machines: []api.Machine{{Name: "one", Online: true}}})
		case "/api/v1/machines":
			writeJSON(w, []api.Machine{{Name: "one", Online: true}})
		case "/api/v1/sizes":
			writeJSON(w, []api.Size{{Name: "runherd-linux", Platform: api.Platform{OS: api.Linux, Arch: api.X64}}})
		case "/api/v1/gitlab/cache":
			writeJSON(w, api.GitLabCacheResponse{ServerAddress: "cache:7470"})
		case "/api/v1/tokens":
			writeJSON(w, api.CreateTokenResponse{Secret: "rht1.s"})
		default:
			writeJSON(w, []api.Machine{})
		}
	})

	for _, args := range [][]string{
		{"status"},
		{"status", "--json"},
		{"machine", "list"},
		{"gitlab", "config", "--url", "https://gitlab.example.com"},
		{"image", "build", "linux-x64"},
	} {
		var errOut bytes.Buffer
		if code := runWithClient(t, open, failingWriter{boom}, &errOut, args...); code != 1 || !strings.Contains(errOut.String(), "broken pipe") {
			t.Errorf("%v with failing stdout: code=%d stderr=%q", args, code, errOut.String())
		}
	}

	// Standby human output also surfaces stdout write errors.
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
		return nil, httpjson.Errorf(api.CodeNotLeader, "")
	})}
	go srv.Serve(l)
	defer srv.Close()
	var errOut bytes.Buffer
	if code := runWithClient(t, func() (*client.Client, error) { return client.Local(socket), nil }, failingWriter{boom}, &errOut, "status"); code != 1 || !strings.Contains(errOut.String(), "broken pipe") {
		t.Errorf("standby status with failing stdout: code=%d stderr=%q", code, errOut.String())
	}

	// Short write without error is surfaced as io.ErrShortWrite.
	if _, err := (printable{shortWriter{}}).Write([]byte("hello")); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("printable short write err = %v, want io.ErrShortWrite", err)
	}
}

func TestOpenBrowserStripsAccessEnvAndChecksScheme(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("linux non-root test")
	}
	bin := t.TempDir()
	out := filepath.Join(t.TempDir(), "seen")
	script := "#!/bin/sh\nprintf '%s|%s\\n' \"$1\" \"${RUNHERD_ACCESS:-UNSET}\" > '" + out + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "xdg-open"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("DISPLAY", ":0")
	t.Setenv(client.Env, "secret-token")

	// Non-http(s) scheme must be ignored.
	openBrowser("file:///etc/passwd")
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(out); err == nil {
		t.Fatal("openBrowser launched non-http(s) URL")
	}

	// Valid URL launches with RUNHERD_ACCESS stripped.
	openBrowser("https://runherd.example.com/login")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(out)
		if err == nil {
			got := strings.TrimSpace(string(b))
			if got != "https://runherd.example.com/login|UNSET" {
				t.Errorf("xdg-open saw %q, want URL with RUNHERD_ACCESS unset", got)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("xdg-open did not run")
}

func TestValidDurationRejectsSubSecond(t *testing.T) {
	var tokenTTL, joinTTL int64
	open, reqs, mu := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/api/v1/tokens":
			var req api.CreateTokenRequest
			_ = json.Unmarshal(body, &req)
			tokenTTL = req.TTLSeconds
			writeJSON(w, api.CreateTokenResponse{Secret: "rht1.s"})
		case "/api/v1/join":
			var req api.CreateJoinRequest
			_ = json.Unmarshal(body, &req)
			joinTTL = req.TTLSeconds
			writeJSON(w, api.CreateJoinResponse{Join: "rhj1.j", ExpiresAt: time.Unix(1800000000, 0)})
		default:
			http.NotFound(w, r)
		}
	})

	for _, bad := range []string{"0s", "0d", "500ms", "0.5s", "999ms"} {
		for _, args := range [][]string{
			{"token", "create", "ci", "--valid", bad},
			{"machine", "add", "--valid", bad},
		} {
			var out, errOut bytes.Buffer
			if code := runWithClient(t, open, &out, &errOut, args...); code == 0 || !strings.Contains(errOut.String(), "at least 1s") {
				t.Errorf("%v: code=%d stderr=%q, want at least 1s error", args, code, errOut.String())
			}
		}
	}
	mu.Lock()
	if len(*reqs) != 0 {
		t.Errorf("invalid --valid sent %d requests", len(*reqs))
	}
	mu.Unlock()

	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "token", "create", "ci", "--valid", "1s"); code != 0 || tokenTTL != 1 {
		t.Errorf("token create --valid 1s: code=%d ttl=%d stderr=%q", code, tokenTTL, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := runWithClient(t, open, &out, &errOut, "machine", "add", "--valid", "1s"); code != 0 || joinTTL != 1 {
		t.Errorf("machine add --valid 1s: code=%d ttl=%d stderr=%q", code, joinTTL, errOut.String())
	}
}

func TestMachineAddUsesValidation(t *testing.T) {
	open, reqs, mu := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req api.CreateJoinRequest
		_ = json.Unmarshal(body, &req)
		writeJSON(w, api.CreateJoinResponse{Join: "rhj1.j", ExpiresAt: time.Unix(1800000000, 0)})
	})

	for _, bad := range []string{"0", "-1", "10001"} {
		var out, errOut bytes.Buffer
		if code := runWithClient(t, open, &out, &errOut, "machine", "add", "--uses", bad); code == 0 || !strings.Contains(errOut.String(), "--uses") {
			t.Errorf("machine add --uses %s: code=%d stderr=%q", bad, code, errOut.String())
		}
	}
	mu.Lock()
	if len(*reqs) != 0 {
		t.Errorf("invalid --uses sent %d requests", len(*reqs))
	}
	mu.Unlock()

	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "machine", "add", "--uses", "3"); code != 0 || !strings.Contains(out.String(), "for 3 machines until") {
		t.Errorf("machine add --uses 3: code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
}

func TestGitLabConfigURLValidationAndRedactedWarning(t *testing.T) {
	const secret = "gitlab-secret-pw"
	open, reqs, mu := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/api/v1/sizes":
			writeJSON(w, []api.Size{{Name: "runherd-linux", Platform: api.Platform{OS: api.Linux, Arch: api.X64}}})
		case "/api/v1/gitlab/cache":
			writeJSON(w, api.GitLabCacheResponse{ServerAddress: "cache:7470"})
		case "/api/v1/tokens":
			writeJSON(w, api.CreateTokenResponse{Secret: "rht1.s"})
		default:
			http.NotFound(w, r)
		}
	})

	badURLs := []string{
		"https://user:" + secret + "@gitlab.example.com",
		"http://user:" + secret + "@gitlab.example.com",
		"https://gitlab.example.com?token=" + secret,
		"https://gitlab.example.com?",
		"https://gitlab.example.com#" + secret,
		"https://gitlab.example.com#",
		"https://gitlab.example.com:",
		"https://gitlab.example.com:0",
		"https://gitlab.example.com:99999",
		"https://gitlab.example.com:0443",
		" https://gitlab.example.com",
		"https://[::1",
	}
	for _, raw := range badURLs {
		var out, errOut bytes.Buffer
		args := []string{"gitlab", "config", "--url", raw, "--allow-insecure-http"}
		if code := runWithClient(t, open, &out, &errOut, args...); code == 0 {
			t.Errorf("expected --url %q to be rejected", raw)
		}
		if strings.Contains(errOut.String(), secret) {
			t.Errorf("--url %q leaked secret in stderr: %q", raw, errOut.String())
		}
	}
	mu.Lock()
	if len(*reqs) != 0 {
		t.Errorf("rejected URLs sent %d requests", len(*reqs))
	}
	mu.Unlock()

	// Relative path URL on HTTPS is allowed.
	var out, errOut bytes.Buffer
	if code := runWithClient(t, open, &out, &errOut, "gitlab", "config", "--url", "https://example.com/gitlab"); code != 0 {
		t.Fatalf("relative path GitLab URL rejected (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"https://example.com/gitlab"`) {
		t.Errorf("expected relative URL in TOML: %s", out.String())
	}
}

func TestUISSHForward(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"https://localhost/login", "ssh -N -L 443:localhost:443 SERVER", true},
		{"http://localhost/login", "ssh -N -L 80:localhost:80 SERVER", true},
		{"http://localhost:7480/login", "ssh -N -L 7480:localhost:7480 SERVER", true},
		{"http://127.0.0.1:7480/login", "ssh -N -L 7480:127.0.0.1:7480 SERVER", true},
		{"https://127.0.0.1/login", "ssh -N -L 443:127.0.0.1:443 SERVER", true},
		{"http://[::1]:7480/login", "ssh -N -L 7480:[::1]:7480 SERVER", true},
		{"https://sub.localhost/login", "ssh -N -L 443:sub.localhost:443 SERVER", true},
		{"https://ci.example.com/login", "", false},
	}
	for _, tc := range cases {
		got, ok := uiSSHForward(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("uiSSHForward(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestJobStateDuringRetry(t *testing.T) {
	for _, state := range []api.JobState{api.JobAssigned, api.JobRunning, api.JobCompleted} {
		j := api.Job{State: state, Result: "failed"}
		want := string(state)
		if state == api.JobCompleted {
			want = "failed"
		}
		if got := jobState(j); got != want {
			t.Errorf("jobState(%s) = %q, want %q", state, got, want)
		}
	}
}

func TestJobAverageCPU(t *testing.T) {
	for milli, want := range map[int]string{0: "", 1: "0.001 cores", 1000: "1 core", 2375: "2.375 cores"} {
		var out bytes.Buffer
		c := &cli{out: &out}
		c.job(api.JobDetail{Outcome: &api.RunResult{AvgCPUMilli: milli}})
		if strings.Contains(out.String(), "Average CPU usage") != (want != "") || !strings.Contains(out.String(), want) {
			t.Errorf("%d millicores: %s", milli, out.String())
		}
	}
}
