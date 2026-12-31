//go:build unix

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/cli"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github/githubtest"
)

// token makes an access token. Whoever may open the server's socket is an
// administrator, everybody else needs one.
func (w *world) token(role api.Role) string {
	w.t.Helper()
	local := client.Local(filepath.Join(w.cfg.DataDir, client.SocketName))
	var token api.CreateTokenResponse
	eventually(w.t, "the local socket", func() bool {
		return local.Do(w.t.Context(), http.MethodPost, "tokens", api.CreateTokenRequest{Name: string(role), Role: role}, &token) == nil
	})
	return token.Secret.Reveal()
}

// TestCommands uses all commands that talk to a server, after one job has run and
// while another one does.
func TestCommands(t *testing.T) {
	w := newWorld(t, func(c *config.Server) {
		c.Warm = map[string]config.Warm{"runherd-linux-small": {Count: 1}}
	})
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, map[string]string{"room": "3"})
	w.ok(w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "past", Script: "true"}))
	g := newGate(t)
	running := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "present", Script: g.script()})
	g.started(t, 1)

	admin := w.token(api.RoleAdmin)
	t.Setenv(client.Env, admin)

	try := func(args ...string) (string, int) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := cli.Run(t.Context(), args, strings.NewReader(""), &out, &errOut)
		return out.String() + errOut.String(), code
	}
	// run expects a command to work and its output to match want.
	run := func(want string, args ...string) string {
		t.Helper()
		out, code := try(args...)
		if ok, _ := regexp.MatchString(want, out); code != 0 || !ok {
			t.Errorf("runherd %s: exit code %d, want %q, got:\n%s", strings.Join(args, " "), code, want, out)
		}
		return out
	}
	refuse := func(want string, args ...string) {
		t.Helper()
		out, code := try(args...)
		if ok, _ := regexp.MatchString(want, out); code == 0 || !ok {
			t.Errorf("runherd %s: exit code %d, want it to fail with %q, got:\n%s", strings.Join(args, " "), code, want, out)
		}
	}
	first := func(re, s string) string {
		t.Helper()
		x := regexp.MustCompile(re).FindString(s)
		if x == "" {
			t.Fatalf("no %s in:\n%s", re, s)
		}
		return x
	}

	run(`(?s)1 of 1 machine online, 1 job running.*acme .*runherd-linux`, "status")
	run("one +ready +"+api.HostPlatform().String(), "machine", "list")
	run(`(?s)one: ready.*room=3.*linux-x64 +ready`, "machine", "show", "one")
	run(`one `, "machine", "label", "one", "team=web", "room-")
	run(`team=web`, "machine", "show", "one")
	run(`one `, "machine", "drain", "one", "--reason", "new disk")
	run(`new disk`, "machine", "show", "one")
	run(`one `, "machine", "resume", "one")
	refuse(`nothing|two`, "machine", "show", "two")
	instructions := run(`(?s)runherd join -.*rhj1\.`, "machine", "add", "--label", "team=web")
	if strings.Contains(instructions, "join rhj1.") {
		t.Fatal("join instructions expose the token in command arguments")
	}

	jobs := run(`(?s)present.*past`, "job", "list")
	past := first(`job-[a-z0-9]+`, first(`job-[^\n]*past`, jobs))
	present := first(`job-[a-z0-9]+`, first(`job-[^\n]*present`, jobs))
	run(`(?s)past in acme/site: succeeded.*On one`, "job", "show", past)
	run(`present in acme/site`, "job", "show", present)
	eventually(t, "the VM that waits for a job", func() bool { out, _ := try("vm", "list"); return strings.Contains(out, "runherd-linux-small") })
	vm := first(`ins-[a-z0-9]+`, first(`ins-[^\n]*runherd-linux-small[^\n]*`, run(`running`, "vm", "list")))
	run(``, "vm", "stop", vm)
	run(``, "job", "stop", present, "--reason", "took too long")
	w.github.Cancel(running)

	run(`acme`, "target", "list")
	run(`acme`, "target", "pause", "acme")
	run(`paused`, "target", "list")
	run(`acme`, "target", "resume", "acme")
	run(`runherd-linux `, "size", "list")
	run(`linux-x64`, "image", "list")
	run(``, "pause", "--reason", "holidays")
	run(`holidays`, "status")
	run(``, "resume")

	run(``, "cache", "show")
	run(``, "cache", "list", "acme/site")
	run(`deleted`, "cache", "clear", "acme/site", "--prefix", "none")
	run(`deleted`, "cache", "clear", "--all")

	run(`test`, "github", "list")
	run(`(?s)\[\[runners\]\].*runherd-linux`, "gitlab", "config", "--group", "linux", "--size", "runherd-linux")
	viewer := first(`rht1\.[A-Za-z0-9_-]+`, run(`rht1\.`, "token", "create", "watcher", "--role", "viewer"))
	run(`watcher +viewer`, "token", "list")
	t.Setenv(client.Env, viewer)
	run(`one +ready`, "machine", "list")
	refuse(`needs the role`, "machine", "drain", "one")
	t.Setenv(client.Env, admin)
	run(``, "token", "delete", "watcher")
	t.Setenv(client.Env, viewer)
	refuse(`sign in|valid token`, "status")
	t.Setenv(client.Env, admin)

	run(`(?s)token.*new disk`, "audit", "list")
	run(``, "audit", "verify")

	// Programs read JSON, whatever the command.
	for _, args := range [][]string{
		{"status"}, {"machine", "list"}, {"machine", "show", "one"}, {"job", "list"}, {"job", "show", past}, {"vm", "list"}, {"target", "list"},
		{"size", "list"}, {"image", "list"}, {"cache", "show"}, {"cache", "list", "acme/site"}, {"github", "list"}, {"token", "list"}, {"audit", "list"}, {"audit", "verify"},
	} {
		if out, code := try(append(args, "--json")...); code != 0 || !json.Valid([]byte(out)) {
			t.Errorf("runherd %s --json: exit code %d, got:\n%s", strings.Join(args, " "), code, out)
		}
	}

	m.stop()
	run(`one is removed`, "machine", "remove", "one")
	run(`(?i)no machines|machine add`, "machine", "list")
}

// TestConnectGitHub creates an App with the command and a browser on this computer.
// Only the server can reach GitHub's API, and it alone gets to see the App's key.
func TestConnectGitHub(t *testing.T) {
	w := newWorld(t, func(c *config.Server) { c.GitHub = nil })
	w.github.Install("acme", "Organization")
	viewer, admin := w.token(api.RoleViewer), w.token(api.RoleAdmin)
	t.Setenv("PATH", t.TempDir()) // the command finds no real browser there
	args := []string{"github", "connect", "--org", "acme", "--url", w.github.URL}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	t.Setenv(client.Env, viewer)
	var out strings.Builder
	if code := cli.Run(ctx, args, strings.NewReader(""), &out, &out); code == 0 || !strings.Contains(out.String(), "needs the role admin") {
		t.Errorf("exit code %d:\n%s", code, &out)
	}

	t.Setenv(client.Env, admin)
	r, pipe := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, args, strings.NewReader(""), pipe, pipe)
		pipe.Close()
	}()
	lines := bufio.NewScanner(r)
	for lines.Scan() && !strings.HasPrefix(lines.Text(), "  http://127.0.0.1:") {
	}
	browser := w.github.HTTP()
	browser.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/installations/new") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	resp, err := browser.Get(strings.TrimSpace(lines.Text()))
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	form := regexp.MustCompile(`(?s)action="([^"]+)".*name="manifest" value="([^"]+)"`).FindSubmatch(page)
	if err != nil || form == nil {
		t.Fatalf("%v:\n%s", err, page)
	}
	resp, err = browser.PostForm(html.UnescapeString(string(form[1])), url.Values{"manifest": {html.UnescapeString(string(form[2]))}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if to := resp.Header.Get("Location"); to != w.github.URL+"/github-apps/runherd-test/installations/new" {
		t.Errorf("the browser ends with %s at %q", resp.Status, to)
	}
	rest, err := io.ReadAll(r)
	if code := <-done; err != nil || code != 0 || !strings.Contains(string(rest), "GitHub is connected as runherd-test.") {
		t.Errorf("exit code %d, %v:\n%s", code, err, rest)
	}
	eventually(t, "the account that the App serves", func() bool {
		var out strings.Builder
		cli.Run(ctx, []string{"target", "list"}, strings.NewReader(""), &out, &out)
		return strings.Contains(out.String(), "acme")
	})
	out.Reset()
	args = append(args, "--app-name", "runherd-test")
	if code := cli.Run(ctx, args, strings.NewReader(""), &out, &out); code == 0 || !strings.Contains(out.String(), "choose another --app-name") {
		t.Errorf("exit code %d:\n%s", code, &out)
	}
}
