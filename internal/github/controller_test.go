package github

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/store"
)

func (w *world) sets(want ...string) func() bool {
	return func() bool { return slices.Equal(w.github.ScaleSets(), want) }
}

func (w *world) says(target, part string) func() bool {
	return func() bool { return strings.Contains(w.target(target).Error, part) }
}

func (w *world) restart(edit func(*config.GitHub)) {
	w.Helper()
	w.stop()
	edit(&w.config)
	w.serve()
}

// A machine that is only switched off keeps its sizes, one that is removed takes
// them along, but not at once and not before the last job has ended.
func TestMachineGoes(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		off := w.machine("two", windows)
		both := w.sets("acme linux", "acme windows")
		w.within(time.Minute, "both sizes", both)
		off()
		waiting := w.job("acme/site", "windows", 30*time.Minute)
		time.Sleep(time.Hour)
		if !both() || w.github.State(waiting) == "completed" {
			w.Fatal("a machine that is offline lost its size:", w.github.ScaleSets())
		}
		w.github.Cancel(waiting)
		if err := w.fleet.RemoveAgent(w.Context(), "agt-two"); err != nil {
			w.Fatal(err)
		}
		time.Sleep(missingFor - time.Minute)
		if !both() {
			w.Fatal("the size went at once")
		}
		w.within(5*time.Minute, "the size to go", w.sets("acme linux"))

		// It comes back, and goes while a job runs.
		w.machine("two", windows)
		w.within(time.Minute, "the size to come back", both)
		running := w.job("acme/site", "windows", time.Hour)
		time.Sleep(time.Minute)
		w.restart(func(c *config.GitHub) { c.Labels = []string{"linux"} })
		late := w.job("acme/site", "windows", time.Minute)
		time.Sleep(30 * time.Minute)
		if !both() {
			w.Error("the scale set went before its last job")
		}
		w.succeeds(time.Hour, running)
		w.within(2*time.Minute, "the size to go", w.sets("acme linux"))
		if s := w.github.State(late); s != "queued" {
			w.Errorf("a new job was taken while leaving: %s", s)
		}
		w.quiet(2 * time.Minute)
		if sets, err := w.db.ScaleSets(w.Context()); err != nil || len(sets) != 1 {
			w.Error(sets, err)
		}
	})
}

// Jobs that wait for a VM do not keep a scale set that no machine can serve.
func TestLeaveWithoutMachine(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		off := w.machine("two", windows)
		w.within(time.Minute, "both sizes", w.sets("acme linux", "acme windows"))
		off()
		waiting := w.job("acme/site", "windows", time.Minute)
		time.Sleep(time.Minute)
		if err := w.fleet.RemoveAgent(w.Context(), "agt-two"); err != nil {
			w.Fatal(err)
		}
		w.within(missingFor+5*time.Minute, "the size to go", w.sets("acme linux"))
		if s := w.github.State(waiting); s != "queued" {
			w.Errorf("the job is %s", s)
		}
		w.quiet(2 * time.Minute)
	})
}

// The scale sets stay when GitHub does not answer, or lists nothing for a moment.
func TestUnreachableIsNotGone(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("me", "User", "me/one", "me/two")
		all := w.sets("me/one linux", "me/two linux")
		w.within(time.Minute, "both repositories", all)
		job := w.job("me/one", "linux", time.Hour)
		time.Sleep(time.Minute)
		w.github.Fail(func(r *http.Request) int {
			if strings.HasPrefix(r.URL.Path, "/api/v3/") {
				return http.StatusServiceUnavailable
			}
			return 0
		})
		time.Sleep(30 * time.Minute)
		if !w.says("me/one", "trouble")() || w.target("me/one").Gone {
			w.Errorf("%+v", w.target("me/one"))
		}
		w.github.Intercept(nil)
		w.succeeds(time.Hour, job)
		w.succeeds(3*time.Minute, w.job("me/two", "linux", time.Second))
		if !all() || w.target("me/one").Error != "" {
			w.Errorf("%v %+v", w.github.ScaleSets(), w.target("me/one"))
		}
	})
}

func TestPolicyExcludes(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.github.Install("me", "User", "me/one", "me/two", "me/no-ci")
		w.within(time.Minute, "all accounts", w.sets("acme linux", "me/one linux", "me/two linux"))
		running := w.job("acme/site", "linux", time.Hour)
		time.Sleep(time.Minute)
		w.restart(func(c *config.GitHub) { c.Except = []string{"acme", "me/two"} })
		w.within(5*time.Minute, "the idle one to go", w.sets("acme linux", "me/one linux"))
		w.succeeds(time.Hour, running)
		w.within(5*time.Minute, "the other one to go", w.sets("me/one linux"))
		w.within(3*time.Minute, "the target to go", func() bool { return w.target("acme").Gone && w.target("me/two").Gone })

		// From a whole organization to one repository, and back.
		w.github.Repos("acme", "acme/site", "acme/other")
		w.restart(func(c *config.GitHub) { c.Except = nil })
		w.within(5*time.Minute, "all to be back", w.sets("acme linux", "me/one linux", "me/two linux"))
		w.restart(func(c *config.GitHub) { c.Only = []string{"acme/site"} })
		w.within(5*time.Minute, "one repository", w.sets("acme/site linux"))
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
		w.restart(func(c *config.GitHub) { c.Only = []string{"acme"} })
		w.within(5*time.Minute, "the organization", w.sets("acme linux"))
		w.quiet(2 * time.Minute)
	})
}

func TestRepositoriesComeAndGo(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("me", "User", "me/one")
		w.within(time.Minute, "one repository", w.sets("me/one linux"))
		w.github.Repos("me", "me/one", "me/two")
		w.within(2*time.Minute, "the second one", w.sets("me/one linux", "me/two linux"))

		// Under its new name it is the same one.
		id, job := w.target("me/two").ID, w.job("me/two", "linux", 10*time.Minute)
		time.Sleep(time.Minute)
		w.github.Rename("me/two", "me/new")
		w.succeeds(15*time.Minute, job)
		w.within(2*time.Minute, "the new name", w.sets("me/new linux", "me/one linux"))
		w.succeeds(3*time.Minute, w.job("me/new", "linux", time.Second))
		if got := w.target("me/new"); got.ID != id || got.Error != "" {
			w.Errorf("%+v", got)
		}

		// GitHub answers nothing about an archived one, so nothing can be deleted.
		w.github.Archive("me", "me/one")
		w.within(2*time.Minute, "the archived one to go", func() bool { return w.target("me/one").Gone })
		w.github.Repos("me")
		w.within(2*time.Minute, "the other one to go", func() bool { return w.target("me/new").Gone })
		w.quiet(2 * time.Minute)
	})
}

func TestRenamedOrganization(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "a scale set", w.sets("acme linux"))
		id := w.target("acme").ID
		w.github.Rename("acme", "emca")
		w.within(3*time.Minute, "the new name", func() bool { return w.target("emca").ID == id })
		w.succeeds(5*time.Minute, w.job("emca/site", "linux", time.Second))
	})
}

func TestSuspended(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.github.Install("other", "Organization")
		w.within(time.Minute, "both", w.sets("acme linux", "other linux"))
		w.github.Suspend("acme", true)
		w.within(2*time.Minute, "an explanation", w.says("acme", "suspended for acme. Lift that here: https://example.com/organizations/acme/settings/installations"))
		w.github.Requests()
		time.Sleep(time.Hour)
		if n := w.github.Requests()["POST /api/v3/app/installations/{id}/access_tokens"]; n > 5 {
			w.Errorf("%d attempts to get in", n)
		}
		if got := w.target("acme"); got.Gone || len(w.github.ScaleSets()) != 2 {
			w.Errorf("%+v %v", got, w.github.ScaleSets())
		}
		w.succeeds(3*time.Minute, w.job("other/site", "linux", time.Second))
		w.github.Suspend("acme", false)
		w.succeeds(8*time.Minute, w.job("acme/site", "linux", time.Second))
		if got := w.target("acme"); got.Error != "" {
			w.Errorf("%+v", got)
		}
	})
}

// Uninstalling takes our access away at once. VMs that wait for a job end, and
// the scale set is ours again after a new installation.
func TestUninstalled(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		waiting := w.job("acme/site", "linux", time.Minute)
		time.Sleep(5 * time.Second) // the VM boots
		w.github.Uninstall("acme")
		w.c.Refresh()
		w.within(10*time.Second, "the target to go", func() bool { return w.target("acme").Gone })
		none := func() bool { return len(w.fleet.Instances(nil)) == 0 }
		w.within(time.Minute, "the VM to end", none)
		if _, err := w.fleet.Launch(w.Context(), fleet.Launch{Purpose: api.PurposeGitHub, Size: "linux", TargetID: w.target("acme").ID}); err != nil {
			w.Fatal(err)
		}
		w.within(10*time.Minute, "a VM that came too late to end", none)
		time.Sleep(time.Hour)
		if err := w.target("acme").Error; err != "" {
			w.Error(err)
		}
		w.github.Install("acme", "Organization")
		w.succeeds(8*time.Minute, waiting, w.job("acme/site", "linux", time.Second))
		if got := w.target("acme"); got.Gone || got.Error != "" || len(w.github.ScaleSets()) != 1 {
			w.Errorf("%+v %v", got, w.github.ScaleSets())
		}
	})
}

// Two installations share an organization by accident.
func TestForeignScaleSet(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := githubtest.NewInMemory(t)
		g.Install("acme", "Organization")
		a, b := newWorld(t, g), newWorld(t, g)
		a.serve()
		a.machine("one", linux)
		a.succeeds(3*time.Minute, a.job("acme/site", "linux", time.Second))
		b.serve()
		b.machine("one", linux)
		b.within(2*time.Minute, "an explanation", b.says("acme", `acme already has a scale set named "linux" that this server did not make`))
		g.Requests()
		time.Sleep(time.Hour)
		if n := g.Requests()["GET /tenant/_apis/runtime/runnerscalesets"]; n > 30 {
			b.Errorf("%d looks in an hour", n)
		}
		a.succeeds(3*time.Minute, a.job("acme/site", "linux", time.Second))
		if a.target("acme").Error != "" || len(g.ScaleSets()) != 1 {
			a.Error(a.target("acme").Error, g.ScaleSets())
		}
		// Leaving must not delete it either.
		b.restart(func(c *config.GitHub) { c.Except = []string{"acme"} })
		time.Sleep(15 * time.Minute)
		if len(g.ScaleSets()) != 1 {
			b.Error("the other server's scale set was deleted")
		}
		b.restart(func(c *config.GitHub) { c.Except = nil })
		// The first one leaves, so the second may have the name.
		a.restart(func(c *config.GitHub) { c.Except = []string{"acme"} })
		b.within(8*time.Minute, "the second server to take over", func() bool { return b.target("acme").Error == "" && len(g.Sessions()) == 1 })
		b.succeeds(3*time.Minute, b.job("acme/site", "linux", time.Second))
	})
}

// The answer to "make a scale set" gets lost, and then the server crashes.
// Because GitHub's scale set API exposes no owner field, the server must not
// adopt the existing scale set automatically; once an operator removes the
// orphaned set at GitHub, it creates a new one and continues.
func TestLostCreation(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Lose(func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runnerscalesets")
		})
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "a scale set", w.sets("acme linux"))
		w.stop()
		w.github.Lose(nil)
		w.serve()
		w.within(time.Minute, "an explanation", w.says("acme", "unknown result"))
		if got := w.github.Sessions(); len(got) != 0 {
			w.Fatalf("must not open a session on an unverified scale set: %v", got)
		}
		w.github.RemoveSet("acme", "linux")
		w.succeeds(5*time.Minute, w.job("acme/site", "linux", time.Second))
		if err := w.target("acme").Error; err != "" {
			w.Error(err)
		}
	})
}

func TestRunnerGroup(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "an explanation", w.says("acme", `acme has no runner group named "trusted". Create it here`))
		w.github.AddGroup("acme", "trusted")
		job := w.job("acme/site", "linux", time.Second)
		w.succeeds(10*time.Minute, job)
		if err := w.target("acme").Error; err != "" {
			w.Error(err)
		}

		// GitHub moves the runners of a deleted group to one that everybody may use.
		w.github.RemoveGroup("acme", "trusted")
		w.within(checkEvery+2*time.Minute, "an explanation", w.says("acme", "no runner group"))
		if got := w.github.Sessions(); len(got) != 0 {
			w.Error("still listening:", got)
		}
		w.github.AddGroup("acme", "trusted")
		w.succeeds(10*time.Minute, w.job("acme/site", "linux", time.Second))
		if n := len(w.github.ScaleSets()); n != 1 {
			w.Error(n, "scale sets")
		}
	}, func(w *world) { w.config.RunnerGroup = "trusted" })
}

// connect stores an App as the server does when an administrator connects one.
func (w *world) connect(name string) *store.App {
	w.Helper()
	sealed, err := w.box.Seal("app/app-"+name, w.github.KeyPEM)
	if err != nil {
		w.Fatal(err)
	}
	a := &store.App{ID: "app-" + name, Name: name, URL: w.github.URL, ClientID: githubtest.ClientID, KeySealed: sealed, CreatedAt: time.Now()}
	if err := w.db.PutApp(w.Context(), a); err != nil {
		w.Fatal(err)
	}
	w.c.Refresh()
	return a
}

func (w *world) apps() int {
	apps, err := w.db.Apps(w.Context())
	if err != nil {
		w.Fatal(err)
	}
	return len(apps)
}

func TestDisconnectedApp(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.github.Install("me", "User", "me/one")
		app := w.connect("connected")
		w.within(5*time.Second, "scale sets", w.sets("acme linux", "me/one linux"))
		job := w.job("acme/site", "linux", 10*time.Minute)
		time.Sleep(time.Minute)
		app.Removed = time.Now().Add(-2 * disconnectFor) // by a clock that was wrong
		if err := w.db.PutApp(w.Context(), app); err != nil {
			w.Fatal(err)
		}
		w.c.Refresh()
		w.within(time.Minute, "the idle scale set to go", w.sets("acme linux"))
		if w.apps() != 1 {
			w.Fatal("the App went before its last scale set")
		}
		w.succeeds(10*time.Minute, job)
		w.within(time.Minute, "all to go", func() bool { return len(w.github.ScaleSets()) == 0 && w.apps() == 0 })
		w.within(time.Minute, "the targets to go", func() bool { return w.target("acme").Gone && w.target("me/one").Gone })
		w.quiet(2 * time.Minute)
	}, func(w *world) { w.config = config.GitHub{Name: "connected"} })
}

// An App whose key GitHub no longer accepts can be disconnected all the same.
func TestDisconnectedDeadApp(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		app := w.connect("connected")
		w.within(time.Minute, "a scale set", w.sets("acme linux"))
		w.github.Fail(func(r *http.Request) int {
			if strings.HasPrefix(r.URL.Path, "/api/v3/app") {
				return http.StatusUnauthorized
			}
			return 0
		})
		if known, problem := w.c.Status("connected"); !known || problem != "" {
			w.Errorf("an App that works: %t %q", known, problem)
		}
		w.within(10*time.Minute, "an explanation", w.says("acme", "does not accept the App's key"))
		if _, problem := w.c.Status("connected"); !strings.Contains(problem, "does not accept the App's key") {
			w.Errorf("an App with a revoked key: %q", problem)
		}
		app.Removed = time.Now()
		if err := w.db.PutApp(w.Context(), app); err != nil {
			w.Fatal(err)
		}
		w.within(10*time.Minute, "the App to go", func() bool { return w.apps() == 0 && w.target("acme").Gone })
	}, func(w *world) { w.config = config.GitHub{Name: "connected"} })
}

// Two Apps are installed on the same account, and one of them goes.
func TestTwoApps(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "a scale set", w.sets("acme linux"))
		app := w.connect("connected")
		time.Sleep(5 * time.Minute)
		if got := w.target("acme"); got.App != "app" || got.Error != "" || len(w.github.Sessions()) != 1 {
			w.Errorf("%+v %v", got, w.github.Sessions())
		}
		app.Removed = time.Now()
		if err := w.db.PutApp(w.Context(), app); err != nil {
			w.Fatal(err)
		}
		w.within(3*time.Minute, "the App to go", func() bool { return w.apps() == 0 })
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
	})
}

// What an idle installation asks of GitHub's REST API in an hour.
func TestIdleRequests(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("me", "User", "me/one", "me/two", "me/three")
		time.Sleep(10 * time.Minute)
		w.github.Requests()
		time.Sleep(time.Hour)
		total := 0
		for pattern, n := range w.github.Requests() {
			if strings.Contains(pattern, "/api/v3/") {
				total += n
			}
			w.Log(n, pattern)
		}
		if total > 180 {
			w.Errorf("%d requests to the REST API in an hour", total)
		}
	})
}

// max_jobs is for all accounts of an App together. Jobs that wait for a machine
// do not count.
func TestMaxJobs(t *testing.T) {
	inWorld(t, func(w *world) {
		off := w.machine("two", windows)
		w.github.Install("acme", "Organization")
		w.github.Install("me", "User", "me/site")
		w.within(time.Minute, "scale sets", w.sets("acme linux", "acme windows", "me/site linux", "me/site windows"))
		off()
		for range 3 {
			w.job("acme/app", "windows", time.Minute)
		}
		time.Sleep(3 * time.Minute)
		var jobs []*githubtest.Job
		for range 3 {
			jobs = append(jobs, w.job("acme/app", "linux", time.Minute), w.job("me/site", "linux", time.Minute))
		}
		ctx, cancel := context.WithCancel(w.Context())
		defer cancel()
		var most atomic.Int32
		go func() {
			for sleep(ctx, time.Second) == nil {
				n := len(w.fleet.Instances(func(i *store.Instance) bool { return i.Placed() && i.App == "app" }))
				most.Store(max(most.Load(), int32(n)))
			}
		}()
		w.succeeds(10*time.Minute, jobs...)
		if n := most.Load(); n != 2 {
			w.Errorf("there were up to %d VMs, want 2", n)
		}
	}, func(w *world) { w.config.MaxJobs = 2 })
}

// A personal account has no runners of its own, so each of its repositories needs a
// scale set and a long poll.
func TestManyRepositories(t *testing.T) {
	for proto, connections := range map[string]int{"HTTP/1.1": 150, "HTTP/2.0": 1} {
		t.Run(proto, func(t *testing.T) {
			inWorld(t, func(w *world) {
				var repos []string
				for i := range 60 {
					repos = append(repos, fmt.Sprintf("me/repo%d", i))
				}
				w.github.Install("me", "User", repos...)
				w.within(10*time.Second, "sessions", func() bool { return len(w.github.Sessions()) == len(repos) })
				requests := 0
				for _, n := range w.github.Requests() {
					requests += n
				}
				time.Sleep(2 * time.Minute)
				if _, made := w.github.Connections(); made > connections || requests > 500 {
					w.Errorf("%d connections, %d requests at the start", made, requests)
				}
				var jobs []*githubtest.Job
				for _, repo := range repos[50:] {
					jobs = append(jobs, w.job(repo, "linux", time.Minute))
				}
				w.succeeds(3*time.Minute, jobs...)
			}, func(w *world) { w.http.Transport.(*http.Transport).ForceAttemptHTTP2 = proto == "HTTP/2.0" })
		})
	}
}
