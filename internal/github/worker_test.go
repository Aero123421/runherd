package github

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/store"
)

func TestJob(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		job := w.job("acme/site", "linux", time.Minute)
		w.succeeds(3*time.Minute, job)
		w.quiet(2 * time.Minute)
		if err := w.target("acme").Error; err != "" {
			w.Error(err)
		}
		jobs, err := w.db.Jobs(w.Context(), store.JobFilter{})
		if err != nil || len(jobs) != 1 {
			w.Fatal(jobs, err)
		}
		if j := jobs[0]; j.Result != "succeeded" || j.InstanceID == "" || j.FinishedAt.Sub(j.StartedAt) < time.Minute {
			w.Errorf("%+v", j)
		}
	})
}

// Only a job that waits alone hears how long that took: among several, GitHub decides
// which one a VM gets. The last of them can be alone again.
func TestWaited(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "a scale set", w.sets("acme linux"))
		for _, count := range []int{1, 2} {
			var jobs []*githubtest.Job
			for range count {
				jobs = append(jobs, w.job("acme/site", "linux", time.Minute))
			}
			time.Sleep(bootTime + 10*time.Second)
			vms := w.fleet.Instances(nil)
			if len(vms) != count {
				w.Errorf("%d VMs for %d jobs", len(vms), count)
			}
			heard := 0
			for _, i := range vms {
				var a api.Assignment
				plain, err := w.box.Open("assignment/"+i.ID, i.Assignment)
				if err == nil {
					err = json.Unmarshal(plain, &a)
				}
				if err != nil {
					w.Fatal(err)
				}
				if time.Duration(a.GitHub.WaitedSeconds)*time.Second >= bootTime {
					heard++
				}
			}
			if heard > 1 || count == 1 && heard == 0 {
				w.Errorf("%d of %d jobs hear how long they have waited", heard, count)
			}
			w.succeeds(2*time.Minute, jobs...)
		}
	})
}

// A crash leaves a session behind that GitHub keeps for a while. VMs go on
// meanwhile, and so does everything else once GitHub has given up on it.
func TestCrash(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		running, waiting := w.job("acme/site", "linux", 20*time.Minute), w.job("acme/site", "linux", time.Minute)
		time.Sleep(10 * time.Second) // the VMs boot
		w.github.Fail(func(r *http.Request) int { return 500 })
		w.stop()
		w.github.Fail(func(r *http.Request) int { return 0 })
		later := w.job("acme/site", "linux", time.Minute)
		w.serve()
		w.within(time.Minute, "an explanation", func() bool { return w.target("acme").Error == string(errHeld) })
		w.succeeds(2*time.Minute, waiting) // needs no session
		w.succeeds(10*time.Minute, later)
		if err := w.target("acme").Error; err != "" {
			w.Error("still there:", err)
		}
		w.succeeds(20*time.Minute, running)
		w.quiet(2 * time.Minute)
	})
}

// Somebody else has the session: a second server with a copy of the database.
func TestHeldSession(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
		w.github.Hold("acme", "linux", true)
		w.within(2*time.Minute, "an explanation", func() bool { return w.target("acme").Error == string(errHeld) })
		w.github.Requests()
		time.Sleep(time.Hour)
		if n := w.github.Requests()["POST /tenant/_apis/runtime/runnerscalesets/{id}/sessions"]; n < 60 || n > 180 {
			w.Errorf("%d attempts in an hour", n)
		}
		job := w.job("acme/site", "linux", time.Second)
		w.github.Hold("acme", "linux", false)
		w.succeeds(3*time.Minute, job)
	})
}

// The server is stopped while GitHub opens a session. The next one must not wait
// until GitHub forgets it.
func TestStoppedWhileOpening(t *testing.T) {
	var opened chan struct{}
	var once sync.Once
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		<-opened
		w.stop()
		if s := w.github.Sessions(); len(s) != 0 {
			w.Errorf("left at GitHub: %q", s)
		}
		w.serve()
		w.succeeds(time.Minute, w.job("acme/site", "linux", time.Second))
	}, func(w *world) {
		opened = make(chan struct{})
		next := w.http.Transport
		w.http = &http.Client{Transport: watched(func(r *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(r)
			if err == nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions") {
				once.Do(func() {
					close(opened)
					select {
					case <-time.After(time.Second):
					case <-r.Context().Done():
						resp.Body.Close()
						err = r.Context().Err()
					}
				})
			}
			if err != nil {
				return nil, err
			}
			return resp, nil
		})}
	})
}

func TestExpiredMessageToken(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
		w.github.Requests()
		w.github.ExpireTokens()
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
		// Between the message and the answer to it.
		var once sync.Once
		w.github.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/acquirejobs") {
				once.Do(w.github.ExpireTokens)
			}
			return false
		})
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
		if n := w.github.Requests()["POST /tenant/_apis/runtime/runnerscalesets/{id}/sessions"]; n != 0 {
			w.Errorf("opened %d new sessions", n)
		}
	})
}

// tooMany makes requests whose path contains part fail as GitHub does when it is
// asked too often. It counts those that came although GitHub had said when to
// come back.
func tooMany(w *world, part string, status int, header, value string, until time.Time) *atomic.Int32 {
	var refused, early atomic.Int32
	w.github.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		if !time.Now().Before(until) || !strings.Contains(r.URL.Path, part) {
			return false
		}
		if refused.Add(1) > 1 {
			early.Add(1)
		}
		rw.Header().Set(header, value)
		if header == "X-RateLimit-Reset" {
			rw.Header().Set("X-RateLimit-Remaining", "0")
		}
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_, _ = rw.Write([]byte(`{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`))
		return true
	})
	return &early
}

func TestRateLimits(t *testing.T) {
	for _, c := range []struct {
		name, part    string
		status        int
		header, value string
		within        time.Duration // 20 minutes when 0
	}{
		{"primary, looking for repositories", "/installation/repositories", 403, "X-RateLimit-Reset", "946685700", 0}, // 2000-01-01 00:15
		{"primary, token", "/access_tokens", 403, "X-RateLimit-Reset", "946685700", 0},
		{"secondary, token", "/registration-token", 403, "Retry-After", "900", 0},
		{"secondary, session", "/sessions", 429, "Retry-After", "900", 0},
		{"secondary, jobs", "/acquirejobs", 429, "Retry-After", "900", 0},
		{"secondary, runner", "/generatejitconfig", 403, "Retry-After", "900", 0},
		{"wrong clock, looking for repositories", "/installation/repositories", 403, "X-RateLimit-Reset", "978307200", 75 * time.Minute}, // 2001
		{"wrong clock, token", "/registration-token", 403, "X-RateLimit-Reset", "978307200", 75 * time.Minute},
		{"nonsense", "/installation/repositories", 429, "Retry-After", "9223372037", 75 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Install("me", "User", "me/site")
				early := tooMany(w, c.part, c.status, c.header, c.value, time.Now().Add(15*time.Minute))
				job := w.job("me/site", "linux", time.Minute)
				w.succeeds(cmp.Or(c.within, 20*time.Minute), job)
				if n := early.Load(); n > 0 {
					w.Errorf("GitHub was asked %d times although it wanted a pause", n)
				}
				w.quiet(3 * time.Minute)
			})
		})
	}
}

// GitHub answers every request with an error for a while, or not at all.
func TestOutage(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter, *http.Request){
		"502": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "Bad Gateway", http.StatusBadGateway) },
		"silence": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // or the server does not notice that the client has gone
			<-r.Context().Done()
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Install("acme", "Organization")
				before, during := w.job("acme/site", "linux", 10*time.Minute), w.job("acme/site", "linux", time.Minute)
				time.Sleep(10 * time.Second)
				var down atomic.Bool
				down.Store(true)
				var asked atomic.Int32
				w.github.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
					if !down.Load() || strings.HasPrefix(r.URL.Path, "/runner/") {
						return false
					}
					asked.Add(1)
					fail(rw, r)
					return true
				})
				time.Sleep(45 * time.Minute)
				if n := asked.Load(); n > 700 {
					w.Errorf("%d requests in 45 minutes without an answer", n)
				} else {
					w.Logf("%d requests in 45 minutes without an answer", n)
				}
				if w.target("acme").Error == "" {
					w.Error("nobody is told")
				}
				down.Store(false)
				w.succeeds(15*time.Minute, before, during)
				w.quiet(5 * time.Minute)
				if err := w.target("acme").Error; err != "" {
					w.Error("still there:", err)
				}
			})
		})
	}
}

// Connections die without a word when a router starts anew, for example. All long
// polls share one if GitHub speaks HTTP/2.
func TestDeadConnections(t *testing.T) {
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(proto, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
					if !strings.HasPrefix(r.URL.Path, "/runner/") && r.Proto != proto {
						w.Errorf("a request with %s", r.Proto)
					}
					return false
				})
				w.github.Install("acme", "Organization")
				w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Second))
				w.quiet(2 * time.Minute)
				w.github.Cut()
				w.succeeds(5*time.Minute, w.job("acme/site", "linux", time.Second))
				w.quiet(5 * time.Minute)
				if err := w.target("acme").Error; err != "" {
					w.Error("still there:", err)
				}
			}, func(w *world) { w.http.Transport.(*http.Transport).ForceAttemptHTTP2 = proto == "HTTP/2.0" })
		})
	}
}

// The server alone is cut off, from GitHub and from its machines. A runner that
// waits gets a job just before its machine is back, or just after. Or it never
// does, because the App is uninstalled while the server restarts.
func TestCutOff(t *testing.T) {
	for _, first := range []string{"job", "machine", "goodbye"} {
		t.Run(first+" first", func(t *testing.T) {
			inWorld(t, func(w *world) {
				is := func(state api.InstanceState) func() bool {
					return func() bool {
						return len(w.fleet.Instances(func(i *store.Instance) bool { return i.State == state })) == 1
					}
				}
				w.github.Install("acme", "Organization")
				w.github.Intercept(noJobs)
				job := w.job("acme/site", "linux", 10*time.Minute)
				w.within(time.Minute, "a runner", is(api.InstanceAssigned))
				w.online.Store(nil)
				var jobs atomic.Bool
				w.github.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
					if strings.HasPrefix(r.URL.Path, "/runner/") {
						return !jobs.Load() && noJobs(rw, r)
					}
					rw.WriteHeader(http.StatusBadGateway)
					return true
				})
				w.within(3*time.Minute, "the VM to be given up", is(api.InstanceEnding))
				if first == "goodbye" {
					w.stop()
					w.github.Uninstall("acme")
					w.github.Intercept(noJobs)
					w.serve()
					w.within(time.Minute, "the VM to end", func() bool { return len(w.fleet.Instances(nil)) == 0 })
					time.Sleep(time.Minute) // for the runner's last request
					return
				}
				if first == "machine" {
					w.online.Store(w.fleet)
					time.Sleep(time.Minute)
				}
				jobs.Store(true)
				w.within(time.Minute, "the job to start", func() bool { return w.github.State(job) == "running" })
				w.online.Store(w.fleet)
				w.within(time.Minute, "the VM to come back", is(api.InstanceRunning))
				w.github.Intercept(nil)
				w.succeeds(12*time.Minute, job)
				w.quiet(3 * time.Minute)
			})
		})
	}
}

// Somebody deletes a runner that waits for its job.
func TestRunnerDeletedByHand(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		first := w.job("acme/site", "linux", time.Minute)
		// GitHub forgets the first runner as soon as it has made it.
		var once sync.Once
		w.github.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/runner/job" {
				once.Do(func() {
					for _, name := range w.github.Runners() {
						w.github.RemoveRunner(name)
					}
				})
			}
			return false
		})
		w.succeeds(5*time.Minute, first)
		w.quiet(2 * time.Minute)
	})
}

// GitHub makes a runner, but its answer gets lost.
func TestRunnerExists(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		job := w.job("acme/site", "linux", time.Minute)
		var lost atomic.Int32
		w.github.Lose(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/generatejitconfig") && lost.Add(1) == 1
		})
		w.succeeds(5*time.Minute, job)
		if lost.Load() < 2 {
			w.Error("the runner was registered at once")
		}
		w.quiet(2 * time.Minute)
	})
}

// A job is canceled at every moment of its life.
func TestCancel(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		time.Sleep(time.Second)
		for d := time.Duration(0); d < 100*time.Second; d += 1100 * time.Millisecond {
			job := w.job("acme/site", "linux", time.Minute)
			time.AfterFunc(d, func() { w.github.Cancel(job) })
		}
		time.Sleep(2 * time.Minute)
		w.quiet(5 * time.Minute)
	})
}

// A job is canceled just as we ask GitHub for something.
func TestCancelBetween(t *testing.T) {
	for _, part := range []string{"/acquirejobs", "/generatejitconfig", "/runner/job", "/runner/result"} {
		t.Run(part, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Install("acme", "Organization")
				job := w.job("acme/site", "linux", time.Minute)
				var once sync.Once
				w.github.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
					if strings.HasSuffix(r.URL.Path, part) {
						once.Do(func() { w.github.Cancel(job) })
					}
					return false
				})
				time.Sleep(2 * time.Minute)
				w.quiet(5 * time.Minute)
				w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Minute))
			})
		})
	}
}

// No runner picks the job up in time, so GitHub takes it back and offers it
// again.
func TestRequeue(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		job := w.job("acme/site", "linux", time.Minute)
		for range 3 {
			w.within(time.Minute, "the job to be ours", func() bool { return w.github.State(job) == "assigned" })
			time.Sleep(3 * time.Second)
			w.github.Requeue(job)
			time.Sleep(time.Second)
		}
		w.succeeds(5*time.Minute, job)
		w.quiet(3 * time.Minute)
		jobs, err := w.db.Jobs(w.Context(), store.JobFilter{})
		if err != nil || len(jobs) != 1 || jobs[0].Result != "succeeded" || jobs[0].InstanceID == "" {
			w.Errorf("%+v %v", jobs[0], err)
		}
	})
}

// Somebody deletes the scale set at GitHub while jobs run and wait.
func TestScaleSetDeletedByHand(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		running := w.job("acme/site", "linux", 10*time.Minute)
		time.Sleep(time.Minute)
		waiting := w.job("acme/site", "linux", time.Minute)
		time.Sleep(5 * time.Second)
		w.github.RemoveSet("acme", "linux")
		w.succeeds(5*time.Minute, waiting)
		w.within(10*time.Minute, "the VM to end", func() bool { return len(w.fleet.Instances(nil)) == 0 })
		if w.github.State(running) != "completed" {
			w.Error("the running job was not left alone")
		}
		w.quiet(3 * time.Minute)
		if got := w.github.ScaleSets(); len(got) != 1 {
			w.Error(got)
		}
	})
}

// Two of three VMs get a runner and the third is too many. GitHub is slow with the
// second runner, so the first has a job by the time the third VM ends.
func TestSurplus(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		w.github.Fail(func(r *http.Request) int {
			if strings.HasSuffix(r.URL.Path, "/generatejitconfig") {
				return http.StatusServiceUnavailable
			}
			return 0
		})
		var jobs []*githubtest.Job
		for range 3 {
			jobs = append(jobs, w.job("acme/site", "linux", time.Minute))
			time.Sleep(time.Second)
		}
		w.within(time.Minute, "three VMs", func() bool {
			return len(w.fleet.Instances(func(i *store.Instance) bool { return i.State == api.InstanceReady })) == 3
		})
		synctest.Wait()
		one := worker{c: w.c, target: w.target("acme"), limit: &limit{}, log: w.log, lock: make(chan struct{}, 1), surplusSince: time.Now()}
		for one.duty = range w.c.running {
		}
		w.stop()
		w.github.Fail(nil)
		first := strings.TrimPrefix(w.fleet.Instances(nil)[0].ID, "ins-")
		w.github.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/generatejitconfig") {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				if !strings.Contains(string(body), first) {
					time.Sleep(5 * time.Second)
				}
			}
			return false
		})
		time.Sleep(surplusFor)
		var err error
		if one.set, err = w.db.ScaleSet(w.Context(), one.target.ID, "linux"); err != nil {
			w.Fatal(err)
		}
		if one.client, err = one.source.client(&one.target, w.http); err != nil {
			w.Fatal(err)
		}
		one.set.Assigned = 2
		if _, err := one.reconcile(w.Context()); err != nil {
			w.Fatal(err)
		}
		w.serve()
		w.succeeds(3*time.Minute, jobs...)
		w.quiet(3 * time.Minute)
	})
}

// During a pause the jobs that run go on. All others are left to GitHub.
func TestPause(t *testing.T) {
	for name, pause := range map[string]func(w *world, on bool) error{
		"everything": func(w *world, on bool) error {
			if on {
				return w.fleet.Pause(w.Context(), &api.Pause{Reason: "test"})
			}
			return w.fleet.Pause(w.Context(), nil)
		},
		"one target": func(w *world, on bool) error {
			_, err := w.db.UpdateTarget(w.Context(), w.target("acme").ID, func(t *store.Target) error { t.Paused = on; return nil })
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Install("acme", "Organization")
				running := w.job("acme/site", "linux", 10*time.Minute)
				w.within(2*time.Minute, "a job", func() bool { return w.github.State(running) == "running" })
				w.github.Intercept(noJobs)
				registered := w.job("acme/site", "linux", time.Minute)
				w.within(time.Minute, "a second runner", func() bool { return len(w.github.Runners()) == 2 })
				var asked atomic.Bool
				w.github.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
					if !strings.HasSuffix(r.URL.Path, "/generatejitconfig") {
						return noJobs(rw, r)
					}
					asked.Store(true)
					rw.WriteHeader(http.StatusBadGateway)
					return true
				})
				ready := w.job("acme/site", "linux", time.Minute)
				w.within(time.Minute, "a VM that is ready for a runner", asked.Load)
				time.Sleep(2 * time.Second) // the next attempt is due
				asked.Store(false)

				if err := pause(w, true); err != nil {
					w.Fatal(err)
				}
				w.within(time.Minute, "the VMs without a job to end", func() bool {
					return len(w.fleet.Instances(nil)) == 1 && len(w.github.Runners()) == 1
				})
				if asked.Load() {
					w.Error("a VM was to get a runner")
				}
				w.github.Intercept(nil)
				held, canceled := w.job("acme/site", "linux", time.Minute), w.job("acme/site", "linux", time.Minute)
				time.Sleep(time.Hour)
				w.succeeds(time.Second, running)
				if n := len(w.fleet.Instances(nil)); n > 0 || w.github.State(held) != "available" || w.github.State(registered) != "assigned" || w.github.State(ready) != "assigned" {
					w.Errorf("%d VMs, jobs %s, %s and %s", n, w.github.State(held), w.github.State(registered), w.github.State(ready))
				}
				w.github.Cancel(canceled)
				if err := pause(w, false); err != nil {
					w.Fatal(err)
				}
				w.succeeds(3*time.Minute, registered, ready, held)
				w.quiet(3 * time.Minute)
			})
		})
	}
}

// noJobs has GitHub give no jobs to runners.
func noJobs(rw http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/runner/job" {
		return false
	}
	time.Sleep(time.Second)
	rw.WriteHeader(http.StatusNoContent)
	return true
}

// A runner gets no job although one waits. When it did not even get through to
// GitHub, its machine is to blame.
func TestNoJob(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"none for it": noJobs,
		"no way to GitHub": func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/runner/job" {
				return false
			}
			rw.WriteHeader(http.StatusBadGateway)
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.github.Install("acme", "Organization")
				w.within(time.Minute, "a scale set", w.sets("acme linux"))
				w.github.Intercept(answer)
				job := w.job("acme/site", "linux", time.Minute)
				time.Sleep(joblessFor / 2)
				w.restart(func(*config.GitHub) {}) // its time begins anew
				time.Sleep(joblessFor - time.Second)
				if len(w.github.Runners()) != 1 {
					w.Error("the runner was given up too early")
				}
				w.within(2*time.Minute, "the runner to go", func() bool { return len(w.github.Runners()) == 0 })
				w.github.Intercept(nil)
				blamed := name == "no way to GitHub"
				if m := w.fleet.Machines()[0]; m.RestingUntil.IsZero() == blamed || m.NoGitHubSince.IsZero() == blamed {
					w.Errorf("rests until %v (%s), no way to GitHub since %v", m.RestingUntil, m.RestReason, m.NoGitHubSince)
				}
				w.succeeds(4*time.Minute, job)
				if m := w.fleet.Machines()[0]; !m.RestingUntil.IsZero() || !m.NoGitHubSince.IsZero() {
					w.Error("a job was done, but the machine is still blamed")
				}
				w.quiet(3 * time.Minute)
			})
		})
	}
}

// The database comes from a backup that knows nothing of what happened since.
func TestRestoredDatabase(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		time.Sleep(time.Minute)
		// A job from back then, whose end nobody will tell us. By the clock of that
		// time its VM ends tomorrow.
		set, err := w.db.ScaleSet(w.Context(), w.target("acme").ID, "linux")
		if err != nil {
			w.Fatal(err)
		}
		old := &store.Job{ID: "job-old", ScaleSetID: set.ID, TargetID: set.TargetID, RequestID: 1, State: api.JobRunning, Repo: "acme/site", QueuedAt: time.Now()}
		vm := &store.Instance{
			ID: "ins-old", Purpose: api.PurposeGitHub, Size: "linux", TargetID: set.TargetID, ScaleSetID: set.ID,
			State: api.InstanceGone, Runner: "linux-old", JobID: old.ID, FinishedAt: time.Now().Add(24 * time.Hour),
		}
		if err := errors.Join(w.db.PutJob(w.Context(), old), w.db.PutInstance(w.Context(), vm)); err != nil {
			w.Fatal(err)
		}
		w.within(10*time.Minute, "the old job to be closed", func() bool {
			j, err := w.db.Job(w.Context(), old.ID)
			return err == nil && j.State == api.JobCompleted && j.Result == "gone"
		})
		w.succeeds(3*time.Minute, w.job("acme/site", "linux", time.Minute))
	})
}
