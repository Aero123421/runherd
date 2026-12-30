//go:build unix

package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"runherd/internal/api"
	"runherd/internal/cli"
	"runherd/internal/client"
	"runherd/internal/config"
	"runherd/internal/github/githubtest"
)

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

	// Whoever may open the socket is an administrator; everybody else needs a token.
	local := client.Local(filepath.Join(w.cfg.DataDir, client.SocketName))
	var token api.CreateTokenResponse
	eventually(t, "the local socket", func() bool {
		return local.Do(t.Context(), http.MethodPost, "tokens", api.CreateTokenRequest{Name: "admin", Role: api.RoleAdmin}, &token) == nil
	})
	t.Setenv(client.Env, token.Secret.Reveal())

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
	run(`(?s)one is ready.*room=3.*linux-x64 +ready`, "machine", "show", "one")
	run(`one `, "machine", "label", "one", "team=web", "room-")
	run(`team=web`, "machine", "show", "one")
	run(`one `, "machine", "drain", "one", "--reason", "new disk")
	run(`new disk`, "machine", "show", "one")
	run(`one `, "machine", "resume", "one")
	refuse(`nothing|two`, "machine", "show", "two")
	run(`runherd join rhj1\.`, "machine", "add", "--label", "team=web")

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
	t.Setenv(client.Env, token.Secret.Reveal())
	run(``, "token", "delete", "watcher")
	t.Setenv(client.Env, viewer)
	refuse(`sign in|valid token`, "status")
	t.Setenv(client.Env, token.Secret.Reveal())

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
