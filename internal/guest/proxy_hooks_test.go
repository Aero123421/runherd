package guest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestApplyJobEvent(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "event.json")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name      string
		event     string
		repo      string
		ref       string
		eventPath func(t *testing.T) string
		wantHead  string
		wantFork  bool
		wantDef   string
	}{
		{
			name:      "push valid",
			event:     "push",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"default_branch":"main"}}`) },
			wantDef:   "main",
		},
		{
			name:      "push missing file preserved",
			event:     "push",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.json") },
		},
		{
			name:      "workflow_dispatch invalid json preserved",
			event:     "workflow_dispatch",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{broken`) },
		},
		{
			name:  "pull_request same repo different case",
			event: "pull_request",
			repo:  "MyOrg/Repo",
			ref:   "refs/pull/1/merge",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"default_branch":"main"},"pull_request":{"head":{"repo":{"full_name":"myorg/repo"}}}}`)
			},
			wantHead: "myorg/repo",
			wantFork: false,
			wantDef:  "main",
		},
		{
			name:  "pull_request fork",
			event: "pull_request",
			repo:  "MyOrg/Repo",
			ref:   "refs/pull/2/merge",
			eventPath: func(t *testing.T) string {
				return write(t, `{"pull_request":{"head":{"repo":{"full_name":"other/repo"}}}}`)
			},
			wantHead: "other/repo",
			wantFork: true,
		},
		{
			name:      "pull_request missing event path fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return "" },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request unreadable file fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.json") },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request invalid json fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return write(t, `{not json`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request top-level null fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return write(t, `null`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request missing object fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return write(t, `{"repository":{"default_branch":"main"}}`) },
			wantHead:  "unknown",
			wantFork:  true,
			wantDef:   "main",
		},
		{
			name:      "pull_request null head repo fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return write(t, `{"pull_request":{"head":{"repo":null}}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request blank head repo fails closed",
			event:     "pull_request",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/3/merge",
			eventPath: func(t *testing.T) string { return write(t, `{"pull_request":{"head":{"repo":{"full_name":"  "}}}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request_target invalid json fails closed",
			event:     "pull_request_target",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{broken`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "pull_request_review missing object fails closed",
			event:     "pull_request_review",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:  "workflow_run same repo different case",
			event: "workflow_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"repository":{"default_branch":"main"},"workflow_run":{"head_repository":{"full_name":"MYORG/repo"}}}`)
			},
			wantHead: "MYORG/repo",
			wantFork: false,
			wantDef:  "main",
		},
		{
			name:  "workflow_run fork",
			event: "workflow_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"workflow_run":{"head_repository":{"full_name":"other/repo"}}}`)
			},
			wantHead: "other/repo",
			wantFork: true,
		},
		{
			name:      "workflow_run null head_repository fails closed",
			event:     "workflow_run",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{"workflow_run":{"head_repository":null}}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "workflow_run missing object fails closed",
			event:     "workflow_run",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `{}`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "workflow_run invalid json fails closed",
			event:     "workflow_run",
			repo:      "MyOrg/Repo",
			ref:       "refs/heads/main",
			eventPath: func(t *testing.T) string { return write(t, `[1,2,3]`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "empty event invalid json fails closed",
			event:     "",
			repo:      "MyOrg/Repo",
			eventPath: func(t *testing.T) string { return write(t, `{broken`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "empty event top-level null fails closed",
			event:     "",
			repo:      "MyOrg/Repo",
			eventPath: func(t *testing.T) string { return write(t, `null`) },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "empty event missing file fails closed",
			event:     "",
			repo:      "MyOrg/Repo",
			eventPath: func(t *testing.T) string { return "" },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:      "refs/pull with unexpected event missing file fails closed",
			event:     "push",
			repo:      "MyOrg/Repo",
			ref:       "refs/pull/9/merge",
			eventPath: func(t *testing.T) string { return "" },
			wantHead:  "unknown",
			wantFork:  true,
		},
		{
			name:  "both pull_request and workflow_run keeps fork",
			event: "workflow_run",
			repo:  "MyOrg/Repo",
			ref:   "refs/heads/main",
			eventPath: func(t *testing.T) string {
				return write(t, `{"pull_request":{"head":{"repo":{"full_name":"myorg/repo"}}},"workflow_run":{"head_repository":{"full_name":"other/repo"}}}`)
			},
			wantHead: "other/repo",
			wantFork: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := api.JobReport{Repository: tc.repo, Event: tc.event, Ref: tc.ref}
			applyJobEvent(&r, tc.eventPath(t))
			if r.HeadRepository != tc.wantHead || r.Fork() != tc.wantFork || r.DefaultBranch != tc.wantDef {
				t.Errorf("got head=%q fork=%v default=%q; want head=%q fork=%v default=%q",
					r.HeadRepository, r.Fork(), r.DefaultBranch, tc.wantHead, tc.wantFork, tc.wantDef)
			}
		})
	}
}

func TestGuestProxyMergeAndEndpoints(t *testing.T) {
	h := &Helper{
		Boot: api.Bootstrap{
			AgentURL: "http://10.213.0.1:7470",
			Network:  &api.GuestNetwork{Address: "10.213.7.9/32"},
		},
	}
	configured := api.Proxy{
		URL:    "http://proxy.lan:3128",
		Direct: []string{".corp.lan", "10.20.0.0/16"},
	}
	// With forwarder endpoints.
	f := &forwarder{forwarding: forwarding{Direct: []string{"10.213.7.9", "10.213.0.1", api.CacheHost}}}
	env := h.guestProxy(configured, f, "lower.example", "UPPER.example,10.213.0.1").Environment()
	const wantDirect = "localhost,127.0.0.1,::1,cache.runherd.internal,.corp.lan,10.20.0.0/16,lower.example,UPPER.example,10.213.0.1,10.213.7.9"
	want := []string{
		"http_proxy=http://proxy.lan:3128",
		"https_proxy=http://proxy.lan:3128",
		"no_proxy=" + wantDirect,
		"HTTP_PROXY=http://proxy.lan:3128",
		"HTTPS_PROXY=http://proxy.lan:3128",
		"NO_PROXY=" + wantDirect,
	}
	if !slices.Equal(env, want) {
		t.Errorf("with forwarder:\n got %q\nwant %q", env, want)
	}

	// Without forwarder (fallback to Boot.AgentURL and Boot.Network.Address).
	env = h.guestProxy(configured, nil, "lower.example", "UPPER.example").Environment()
	if !slices.Contains(env, "no_proxy="+wantDirect) || !slices.Contains(env, "NO_PROXY="+wantDirect) {
		t.Errorf("without forwarder: %q", env)
	}

	// With forwarder that only advertises loopback (as on macOS/Windows), the VM IP is still added.
	loopForwarder := &forwarder{forwarding: forwarding{Direct: []string{"127.0.0.1", "10.213.0.1", api.CacheHost}}}
	env = h.guestProxy(api.Proxy{URL: "http://proxy.lan:3128"}, loopForwarder).Environment()
	if !slices.Contains(env, "NO_PROXY=localhost,127.0.0.1,::1,cache.runherd.internal,10.213.0.1,10.213.7.9") {
		t.Errorf("loopback forwarder missing VM IP: %q", env)
	}

	// IPv6 agent URL.
	h.Boot.AgentURL = "http://[fd00::1]:7470"
	h.Boot.Network = nil
	env = h.guestProxy(api.Proxy{URL: "http://proxy.lan:3128"}, nil).Environment()
	if !slices.Contains(env, "NO_PROXY=localhost,127.0.0.1,::1,cache.runherd.internal,fd00::1") {
		t.Errorf("ipv6 agent: %q", env)
	}
}

func TestUpdateEnvironmentFile(t *testing.T) {
	const existing = "# header\nPATH=/usr/bin\nexport no_proxy=old.lan\nNO_PROXY=other.lan\nKEEP=1"
	env := api.Proxy{URL: "http://proxy.lan:3128", Direct: []string{"old.lan", "other.lan"}}.Environment()
	got, err := updateEnvironmentFile(existing, env)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "export no_proxy=old.lan\n") || strings.Contains(got, "NO_PROXY=other.lan\n") {
		t.Errorf("stale proxy lines remained:\n%s", got)
	}
	for _, want := range []string{"# header\n", "PATH=/usr/bin\n", "KEEP=1\n", "no_proxy=localhost,127.0.0.1,::1,cache.runherd.internal,old.lan,other.lan\n", "NO_PROXY=localhost,127.0.0.1,::1,cache.runherd.internal,old.lan,other.lan\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// Reject control characters without leaking the value in the error.
	badVal := "http://user:supersecret\nINJECT=1@proxy:3128"
	if _, err := updateEnvironmentFile("", []string{"http_proxy=" + badVal}); err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Errorf("got err=%v; want error without secret", err)
	}

	// Values with spaces are quoted safely without leaking quotes.
	quoted, err := formatEnvFileValue("http_proxy", "http://me:s p1@proxy:3128")
	if err != nil || quoted != `"http://me:s p1@proxy:3128"` {
		t.Errorf("formatEnvFileValue = %q, %v", quoted, err)
	}

	// Values with '#' are rejected without leaking the secret because pam_env(8) truncates comments before quotes.
	if _, err := formatEnvFileValue("http_proxy", "http://me:supersecret#1@proxy:3128"); err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Errorf("formatEnvFileValue with '#' = err %v; want error without secret", err)
	}
}

func TestApplyJobEventBoundedRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event.json")
	payload := `{"repository":{"default_branch":"main"},"pull_request":{"head":{"repo":{"full_name":"someone/fork"}}}}`
	if err := os.WriteFile(path, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}

	// At exact limit it parses normally.
	r := api.JobReport{Repository: "MyOrg/Repo", Event: "pull_request", Ref: "refs/pull/1/merge"}
	applyJobEventLimit(&r, path, int64(len(payload)))
	if r.HeadRepository != "someone/fork" || r.DefaultBranch != "main" {
		t.Errorf("at limit: got head=%q default=%q", r.HeadRepository, r.DefaultBranch)
	}

	// Over limit fails closed for PR events.
	r = api.JobReport{Repository: "MyOrg/Repo", Event: "pull_request", Ref: "refs/pull/1/merge"}
	applyJobEventLimit(&r, path, int64(len(payload))-1)
	if r.HeadRepository != "unknown" || !r.Fork() {
		t.Errorf("over limit PR: got head=%q fork=%v; want unknown, true", r.HeadRepository, r.Fork())
	}

	// Over limit preserves empty head for push events.
	r = api.JobReport{Repository: "MyOrg/Repo", Event: "push", Ref: "refs/heads/main"}
	applyJobEventLimit(&r, path, int64(len(payload))-1)
	if r.HeadRepository != "" || r.Fork() {
		t.Errorf("over limit push: got head=%q fork=%v; want empty, false", r.HeadRepository, r.Fork())
	}
}

func TestReplaceHelpersUseUniqueTempFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "file")
	unrelatedNew := target + ".new"
	if err := os.WriteFile(unrelatedNew, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(unrelatedNew); err != nil || string(got) != "keep me" {
		t.Errorf("unrelated %s = %q, %v; want %q", unrelatedNew, got, err, "keep me")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "hello" {
		t.Errorf("target = %q, %v; want %q", got, err, "hello")
	}

	// Failing rename (target is a non-empty directory) leaves no temp files and preserves .new.
	dirTarget := filepath.Join(dir, "dir")
	if err := os.Mkdir(dirTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirTarget, "child"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirNew := dirTarget + ".new"
	if err := os.WriteFile(dirNew, []byte("keep dir new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(dirTarget, []byte("nope"), 0o644); err == nil {
		t.Fatal("expected replaceFile over directory to fail")
	}
	if err := copyProgram(target, dirTarget); err == nil {
		t.Fatal("expected copyProgram over directory to fail")
	}
	if err := replaceLink(target, dirTarget); err == nil {
		t.Fatal("expected replaceLink over directory to fail")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %q", e.Name())
		}
	}
	if got, err := os.ReadFile(dirNew); err != nil || string(got) != "keep dir new" {
		t.Errorf("unrelated %s = %q, %v; want %q", dirNew, got, err, "keep dir new")
	}
}
