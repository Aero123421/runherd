package github

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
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

func TestJobStartedHook(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "runherd.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes}, log)
	if err != nil {
		t.Fatal(err)
	}
	type obs struct {
		size string
		wait time.Duration
	}
	var got []obs
	c := &Controller{
		DB: db, Box: box, Fleet: f, Log: log,
		JobStarted: func(size string, wait time.Duration) { got = append(got, obs{size, wait}) },
	}
	w := &worker{
		c:      c,
		duty:   duty{label: "linux-small"},
		target: store.Target{ID: "tgt_1", Name: "acme"},
		set:    &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux-small"},
		log:    log,
		lock:   make(chan struct{}, 1),
		news:   make(chan struct{}, 1),
	}
	msg := func(reqID int64, runner string, queued, assigned, started, finished time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			QueueTime: queued, ScaleSetAssignTime: assigned, RunnerAssignTime: started, FinishTime: finished,
		}
	}
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

	// 1. Normal lifecycle uses both GitHub timestamps, ignoring server clock, and ignores duplicates.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(1, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(1, "", t0, t0.Add(5*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "gone-vm", JobMessageBase: msg(1, "gone-vm", t0, t0.Add(5*time.Second), t0.Add(42*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "gone-vm", JobMessageBase: msg(1, "gone-vm", t0, t0.Add(5*time.Second), t0.Add(42*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 42 * time.Second}) {
		t.Fatalf("after normal + duplicate: got %+v, want [{linux-small 42s}]", got)
	}

	// 2. Mixed same-poll completion before start stays completed and does not emit.
	got = nil
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", JobMessageBase: msg(2, "", t0, time.Time{}, t0.Add(10*time.Second), t0.Add(20*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(2, "", t0, time.Time{}, t0.Add(10*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if j, err := db.JobByRequest(ctx, w.set.ID, 2); err != nil || j.State != api.JobCompleted || !j.StartedAt.IsZero() {
		t.Fatalf("req 2 = %+v (err=%v), want completed with zero StartedAt", j, err)
	}
	if len(got) != 0 {
		t.Fatalf("same-poll completed+started emitted %+v, want none", got)
	}

	// 3. Requeued in same poll (Completed -> Available -> Assigned -> Started) emits once for attempt 2.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: msg(3, "", t0, time.Time{}, time.Time{}, t0.Add(15*time.Second))}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(3, "", t0.Add(16*time.Second), time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(3, "", t0.Add(16*time.Second), t0.Add(18*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages: []*scaleset.JobStarted{
			{JobMessageBase: msg(3, "", t0.Add(16*time.Second), t0.Add(18*time.Second), t0.Add(29*time.Second), time.Time{})},
			{JobMessageBase: msg(3, "", t0.Add(16*time.Second), t0.Add(18*time.Second), t0.Add(29*time.Second), time.Time{})}, // duplicate in same poll
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 13 * time.Second}) {
		t.Fatalf("requeued same-poll: got %+v, want [{linux-small 13s}]", got)
	}

	// 4. Implicit reopen (Completed with earlier StartedAt -> Started with RunnerAssignTime > FinishedAt) emits once.
	got = nil
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{JobMessageBase: msg(4, "", t0, time.Time{}, t0.Add(5*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "failed", JobMessageBase: msg(4, "", t0, time.Time{}, t0.Add(5*time.Second), t0.Add(10*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(4, "", t0.Add(11*time.Second), time.Time{}, t0.Add(25*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (obs{"linux-small", 5 * time.Second}) || got[1] != (obs{"linux-small", 14 * time.Second}) {
		t.Fatalf("implicit reopen: got %+v, want 5s then 14s", got)
	}

	// 5. Inverted GitHub timestamps clamp to zero; missing QueueTime uses stored QueuedAt.
	got = nil
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", JobMessageBase: msg(5, "", t0, time.Time{}, time.Time{}, t0.Add(2*time.Second))}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(6, "", t0.Add(10*time.Second), time.Time{}, t0.Add(3*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(7, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(7, "", time.Time{}, time.Time{}, t0.Add(19*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (obs{"linux-small", 0}) || got[1] != (obs{"linux-small", 19 * time.Second}) {
		t.Fatalf("clamp/fallback: got %+v, want 0 then 19s", got)
	}

	// 6. Failed PutJob must not invoke JobStarted.
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{JobMessageBase: msg(8, "", t0, time.Time{}, t0.Add(7*time.Second), time.Time{})}},
	}); err == nil {
		t.Fatal("expected PutJob failure")
	}
	if len(got) != 0 {
		t.Fatalf("failed PutJob emitted %+v, want none", got)
	}
	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_jobs"); err != nil {
		t.Fatal(err)
	}

	// 7. Nil hook does not panic.
	c.JobStarted = nil
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		JobStartedMessages: []*scaleset.JobStarted{{JobMessageBase: msg(8, "", t0, time.Time{}, t0.Add(7*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRecordReplayedBatchNoDuplicateJobStarted(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "runherd.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	f, err := fleet.Open(ctx, db, box, fleet.Config{Sizes: sizes}, log)
	if err != nil {
		t.Fatal(err)
	}
	type obs struct {
		size string
		wait time.Duration
	}
	var got []obs
	c := &Controller{
		DB: db, Box: box, Fleet: f, Log: log,
		JobStarted: func(size string, wait time.Duration) { got = append(got, obs{size, wait}) },
	}
	set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux-small"}
	if err := db.PutScaleSet(ctx, set); err != nil {
		t.Fatal(err)
	}
	w := &worker{
		c:      c,
		duty:   duty{label: "linux-small"},
		target: store.Target{ID: "tgt_1", Name: "acme"},
		set:    set,
		log:    log,
		lock:   make(chan struct{}, 1),
		news:   make(chan struct{}, 1),
	}
	vm1 := &store.Instance{ID: "ins-vm1", Purpose: api.PurposeGitHub, Size: "linux-small", TargetID: "tgt_1", ScaleSetID: set.ID, State: api.InstanceRunning, Runner: "vm1"}
	vm2 := &store.Instance{ID: "ins-vm2", Purpose: api.PurposeGitHub, Size: "linux-small", TargetID: "tgt_1", ScaleSetID: set.ID, State: api.InstanceAssigned, Runner: "vm2"}
	if err := errors.Join(db.PutInstance(ctx, vm1), db.PutInstance(ctx, vm2)); err != nil {
		t.Fatal(err)
	}
	msg := func(reqID int64, runner string, queued, assigned, started, finished time.Time) scaleset.JobMessageBase {
		return scaleset.JobMessageBase{
			RunnerRequestID: reqID, OwnerName: "acme", RepositoryName: "site",
			QueueTime: queued, ScaleSetAssignTime: assigned, RunnerAssignTime: started, FinishTime: finished,
		}
	}
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

	// 1. Replay of Completed -> Available -> Assigned -> Started without MessageID
	// must not revert attempt 2, wipe InstanceID, or emit JobStarted twice.
	batch := &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", RunnerName: "vm1", JobMessageBase: msg(10, "vm1", t0, time.Time{}, time.Time{}, t0.Add(15*time.Second))}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(10, "", t0.Add(16*time.Second), time.Time{}, time.Time{}, t0.Add(15*time.Second))}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(10, "", t0.Add(16*time.Second), t0.Add(18*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "vm2", JobMessageBase: msg(10, "vm2", t0.Add(16*time.Second), t0.Add(18*time.Second), t0.Add(29*time.Second), time.Time{})}},
	}
	if err := w.record(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, batch); err != nil {
		t.Fatal(err)
	}
	// Replay of an older completion+available batch while attempt 2 is running must also be ignored.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            77,
		JobCompletedMessages: batch.JobCompletedMessages,
		JobAvailableMessages: batch.JobAvailableMessages,
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 13 * time.Second}) {
		t.Fatalf("got %+v, want single [{linux-small 13s}]", got)
	}
	j, err := db.JobByRequest(ctx, set.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != api.JobRunning || j.InstanceID != vm2.ID || !j.LastFinishedAt.Equal(t0.Add(15*time.Second)) {
		t.Fatalf("job after replay = %+v, want running on %s with LastFinishedAt=%v", j, vm2.ID, t0.Add(15*time.Second))
	}
	// Legitimate completion after attempt 2 still completes the job.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            78,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "succeeded", RunnerName: "vm2", JobMessageBase: msg(10, "vm2", t0.Add(16*time.Second), t0.Add(18*time.Second), t0.Add(29*time.Second), t0.Add(60*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	// Stale JobAvailable from attempt 1 must not reopen attempt 2's completed job.
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            79,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(10, "", t0.Add(16*time.Second), time.Time{}, time.Time{}, t0.Add(15*time.Second))}},
	}); err != nil {
		t.Fatal(err)
	}
	j, err = db.JobByRequest(ctx, set.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != api.JobCompleted || j.Result != "succeeded" {
		t.Fatalf("job after stale available = %+v, want completed/succeeded", j)
	}

	// 2. LastMessageID skips full replay of an already-persisted message.
	got = nil
	replayed := &scaleset.RunnerScaleSetMessage{
		MessageID:            80,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: msg(11, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(11, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(11, "", t0, t0.Add(time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(11, "", t0, t0.Add(time.Second), t0.Add(9*time.Second), time.Time{})}},
	}
	if err := w.record(ctx, replayed); err != nil {
		t.Fatal(err)
	}
	if w.set.LastMessageID != 80 {
		t.Fatalf("LastMessageID = %d, want 80", w.set.LastMessageID)
	}
	if err := w.record(ctx, replayed); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 9 * time.Second}) {
		t.Fatalf("zero-FinishTime replay with MessageID got %+v, want single 9s", got)
	}

	// 3. Failed PutScaleSet leaves LastMessageID untouched; retry still emits no duplicate.
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_ss BEFORE UPDATE ON scale_sets BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	got = nil
	partial := &scaleset.RunnerScaleSetMessage{
		MessageID:            81,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: msg(12, "", t0, time.Time{}, time.Time{}, t0.Add(5*time.Second))}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(12, "", t0.Add(6*time.Second), time.Time{}, time.Time{}, t0.Add(5*time.Second))}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(12, "", t0.Add(6*time.Second), t0.Add(7*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(12, "", t0.Add(6*time.Second), t0.Add(7*time.Second), t0.Add(20*time.Second), time.Time{})}},
	}
	if err := w.record(ctx, partial); err == nil {
		t.Fatal("expected PutScaleSet failure")
	}
	if w.set.LastMessageID != 80 {
		t.Fatalf("LastMessageID changed on failed PutScaleSet: got %d, want 80", w.set.LastMessageID)
	}
	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_ss"); err != nil {
		t.Fatal(err)
	}
	if err := w.record(ctx, partial); err != nil {
		t.Fatal(err)
	}
	if w.set.LastMessageID != 81 {
		t.Fatalf("LastMessageID after retry = %d, want 81", w.set.LastMessageID)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 14 * time.Second}) {
		t.Fatalf("retry after failed PutScaleSet got %+v, want single 14s", got)
	}

	// 4. Zero FinishTime + failed PutScaleSet + restart must still emit JobStarted once.
	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_ss_zero BEFORE UPDATE ON scale_sets BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	got = nil
	zeroMsg := &scaleset.RunnerScaleSetMessage{
		MessageID:            82,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: msg(13, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(13, "", t0.Add(6*time.Second), time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(13, "", t0.Add(6*time.Second), t0.Add(7*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(13, "", t0.Add(6*time.Second), t0.Add(7*time.Second), t0.Add(22*time.Second), time.Time{})}},
	}
	if err := w.record(ctx, zeroMsg); err == nil {
		t.Fatal("expected PutScaleSet failure for zero-FinishTime message")
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 16 * time.Second}) {
		t.Fatalf("first delivery of zero-FinishTime msg got %+v, want single 16s", got)
	}
	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_ss_zero"); err != nil {
		t.Fatal(err)
	}
	// Simulate restart: load scale set from DB with LastMessageID still 81.
	reloaded, err := db.ScaleSet(ctx, set.TargetID, set.Label)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.LastMessageID != 81 {
		t.Fatalf("reloaded LastMessageID = %d, want 81", reloaded.LastMessageID)
	}
	restarted := &worker{
		c:      c,
		duty:   duty{label: "linux-small"},
		target: store.Target{ID: "tgt_1", Name: "acme"},
		set:    reloaded,
		log:    log,
		lock:   make(chan struct{}, 1),
		news:   make(chan struct{}, 1),
	}
	if err := restarted.record(ctx, zeroMsg); err != nil {
		t.Fatal(err)
	}
	if restarted.set.LastMessageID != 82 {
		t.Fatalf("restarted LastMessageID = %d, want 82", restarted.set.LastMessageID)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 16 * time.Second}) {
		t.Fatalf("retry after restart with zero FinishTime got %+v, want single 16s", got)
	}
	j, err = db.JobByRequest(ctx, set.ID, 13)
	if err != nil || j.State != api.JobRunning {
		t.Fatalf("job 13 after restart retry = %+v (err=%v), want running", j, err)
	}

	// 5. Partial mid-message PutJob failure (zero FinishTime) + restart emits JobStarted once.
	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_avail BEFORE UPDATE ON jobs WHEN json_extract(NEW.doc, '$.State') = 'queued' BEGIN SELECT RAISE(ABORT, 'avail nope'); END"); err != nil {
		t.Fatal(err)
	}
	got = nil
	midFail := &scaleset.RunnerScaleSetMessage{
		MessageID:            83,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: msg(14, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(14, "", t0.Add(2*time.Second), time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(14, "", t0.Add(2*time.Second), t0.Add(3*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(14, "", t0.Add(2*time.Second), t0.Add(3*time.Second), t0.Add(12*time.Second), time.Time{})}},
	}
	if err := restarted.record(ctx, midFail); err == nil {
		t.Fatal("expected mid-message PutJob failure")
	}
	if len(got) != 0 {
		t.Fatalf("mid-message failure emitted %+v, want none", got)
	}
	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_avail"); err != nil {
		t.Fatal(err)
	}
	reloaded, err = db.ScaleSet(ctx, set.TargetID, set.Label)
	if err != nil {
		t.Fatal(err)
	}
	restarted2 := &worker{
		c:      c,
		duty:   duty{label: "linux-small"},
		target: store.Target{ID: "tgt_1", Name: "acme"},
		set:    reloaded,
		log:    log,
		lock:   make(chan struct{}, 1),
		news:   make(chan struct{}, 1),
	}
	if err := restarted2.record(ctx, midFail); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 10 * time.Second}) {
		t.Fatalf("mid-message restart retry got %+v, want single 10s", got)
	}
	if err := restarted2.record(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            84,
		JobCompletedMessages: []*scaleset.JobCompleted{{Result: "abandoned", JobMessageBase: msg(14, "", t0, time.Time{}, time.Time{}, time.Time{})}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: msg(14, "", t0.Add(20*time.Second), time.Time{}, time.Time{}, time.Time{})}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: msg(14, "", t0.Add(20*time.Second), t0.Add(21*time.Second), time.Time{}, time.Time{})}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: msg(14, "", t0.Add(20*time.Second), t0.Add(21*time.Second), t0.Add(35*time.Second), time.Time{})}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != (obs{"linux-small", 15 * time.Second}) {
		t.Fatalf("legitimate later zero-FinishTime requeue got %+v, want second 15s", got)
	}

	// 6. Duplicate entries for the same RequestID in one zero-FinishTime message stay idempotent across restart.
	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_ss_dup BEFORE UPDATE ON scale_sets BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	got = nil
	dupMsg := &scaleset.RunnerScaleSetMessage{
		MessageID: 85,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{Result: "abandoned", JobMessageBase: msg(15, "", t0, time.Time{}, time.Time{}, time.Time{})},
			{Result: "abandoned", JobMessageBase: msg(15, "", t0, time.Time{}, time.Time{}, time.Time{})},
		},
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: msg(15, "", t0.Add(4*time.Second), time.Time{}, time.Time{}, time.Time{})},
			{JobMessageBase: msg(15, "", t0.Add(4*time.Second), time.Time{}, time.Time{}, time.Time{})},
		},
		JobAssignedMessages: []*scaleset.JobAssigned{
			{JobMessageBase: msg(15, "", t0.Add(4*time.Second), t0.Add(5*time.Second), time.Time{}, time.Time{})},
			{JobMessageBase: msg(15, "", t0.Add(4*time.Second), t0.Add(5*time.Second), time.Time{}, time.Time{})},
		},
		JobStartedMessages: []*scaleset.JobStarted{
			{JobMessageBase: msg(15, "", t0.Add(4*time.Second), t0.Add(5*time.Second), t0.Add(15*time.Second), time.Time{})},
			{JobMessageBase: msg(15, "", t0.Add(4*time.Second), t0.Add(5*time.Second), t0.Add(15*time.Second), time.Time{})},
		},
	}
	if err := restarted2.record(ctx, dupMsg); err == nil {
		t.Fatal("expected PutScaleSet failure for duplicate-entry message")
	}
	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_ss_dup"); err != nil {
		t.Fatal(err)
	}
	reloaded, err = db.ScaleSet(ctx, set.TargetID, set.Label)
	if err != nil {
		t.Fatal(err)
	}
	restarted3 := &worker{
		c:      c,
		duty:   duty{label: "linux-small"},
		target: store.Target{ID: "tgt_1", Name: "acme"},
		set:    reloaded,
		log:    log,
		lock:   make(chan struct{}, 1),
		news:   make(chan struct{}, 1),
	}
	if err := restarted3.record(ctx, dupMsg); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (obs{"linux-small", 11 * time.Second}) {
		t.Fatalf("duplicate-entry restart retry got %+v, want single 11s", got)
	}
}

func newEnsureWorker(t *testing.T, g *githubtest.Server, db *store.Store, target store.Target, set *store.ScaleSet, runnerGroup string, leave bool) *worker {
	t.Helper()
	if db == nil {
		db = storetest.Open(t)
	}
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	f, err := fleet.Open(t.Context(), db, box, fleet.Config{Sizes: sizes}, log)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := KeySigner(githubtest.ClientID, g.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if target.ID == "" {
		target = store.Target{ID: "tgt_1", Kind: "github", App: "app", Name: "acme", URL: g.URL + "/acme", InstallationID: 101}
		if err := db.PutTarget(t.Context(), &target); err != nil {
			t.Fatal(err)
		}
	}
	if set == nil {
		set = &store.ScaleSet{ID: "set_1", TargetID: target.ID, Label: "linux"}
	}
	if err := db.PutScaleSet(t.Context(), set); err != nil {
		t.Fatal(err)
	}
	src := &source{
		app:    App{Name: "app", URL: g.URL, ClientID: githubtest.ClientID, Signer: signer},
		policy: config.Policy{RunnerGroup: runnerGroup},
	}
	client, err := src.client(&target, g.HTTP())
	if err != nil {
		t.Fatal(err)
	}
	return &worker{
		c:      &Controller{DB: db, Box: box, Fleet: f, Log: log},
		duty:   duty{source: src, target: target.ID, name: target.Name, installation: target.InstallationID, label: set.Label, leave: leave},
		target: target,
		set:    set,
		client: client,
		limit:  &limit{},
		log:    log,
		lock:   make(chan struct{}, 1),
		news:   make(chan struct{}, 1),
	}
}

func retryOnceCtx(t *testing.T) context.Context {
	t.Helper()
	return scaleset.WithRequestRetry(t.Context(), func(c *scaleset.RetryConfig) { c.Max = 1 })
}

func TestCreateScaleSetLostResponseNoAutoRetry(t *testing.T) {
	t.Parallel()
	g := githubtest.New(t)
	g.Install("acme", "Organization")
	db := storetest.Open(t)
	var posts atomic.Int32
	g.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runnerscalesets") {
			posts.Add(1)
		}
		return false
	})
	g.Lose(func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runnerscalesets") && posts.Load() == 1
	})

	w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)
	if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil {
		t.Fatalf("first ensure = (%t, %v), want (false, err)", ok, err)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("POST count = %d, want 1 (SDK must not auto-retry CreateRunnerScaleSet)", n)
	}
	stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if stored.RemoteID != creating || stored.Group != scaleset.DefaultRunnerGroup {
		t.Fatalf("stored scale set = %+v, want RemoteID=%d Group=%q", stored, creating, scaleset.DefaultRunnerGroup)
	}

	// Simulate restart with a fresh worker loading the durable DB record.
	// Because the SDK exposes no reliable owner field, an existing matching
	// scale set must not be adopted automatically.
	g.Lose(nil)
	restarted := newEnsureWorker(t, g, db, w.target, stored, "", false)
	if ok, err := restarted.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
		t.Fatalf("restarted ensure = (%t, %v), want (false, ambiguous create error)", ok, err)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("POST count after ambiguous check = %d, want 1", n)
	}
	stored, err = db.ScaleSet(t.Context(), w.target.ID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if stored.RemoteID != creating || stored.Group != scaleset.DefaultRunnerGroup {
		t.Fatalf("scale set after ambiguous check = %+v, want RemoteID=%d Group=%q", stored, creating, scaleset.DefaultRunnerGroup)
	}
	// After explicit removal of the orphaned set at GitHub, a retry creates a new one.
	g.RemoveSet("acme", "linux")
	if ok, err := restarted.ensure(retryOnceCtx(t)); !ok || err != nil {
		t.Fatalf("ensure after removal = (%t, %v), want (true, nil)", ok, err)
	}
	if n := posts.Load(); n != 2 {
		t.Fatalf("POST count after explicit removal = %d, want 2", n)
	}
	stored, err = db.ScaleSet(t.Context(), w.target.ID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if stored.RemoteID <= 0 || stored.Group != scaleset.DefaultRunnerGroup {
		t.Fatalf("recovered scale set = %+v, want RemoteID>0 Group=%q", stored, scaleset.DefaultRunnerGroup)
	}
}

func TestCreateScaleSetAmbiguousResponsesRetainCreating(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"502 after commit", http.StatusBadGateway, `{"message":"bad gateway"}`},
		{"503 after commit", http.StatusServiceUnavailable, `{"message":"unavailable"}`},
		{"408 after commit", http.StatusRequestTimeout, `{"message":"request timeout"}`},
		{"200 invalid json after commit", http.StatusOK, `{not-json`},
		{"200 missing id after commit", http.StatusOK, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := githubtest.New(t)
			g.Install("acme", "Organization")
			db := storetest.Open(t)
			w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)
			var posts atomic.Int32
			g.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/runnerscalesets") {
					return false
				}
				posts.Add(1)
				var in scaleset.RunnerScaleSet
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Errorf("decode create body: %v", err)
				}
				// Commit the scale set directly via a real POST with no intercept.
				g.Intercept(nil)
				if _, err := w.client.CreateRunnerScaleSet(t.Context(), &in); err != nil {
					t.Errorf("commit scale set: %v", err)
				}
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(tc.status)
				_, _ = io.WriteString(rw, tc.body)
				return true
			})

			if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil {
				t.Fatalf("first ensure = (%t, %v), want (false, err)", ok, err)
			}
			if n := posts.Load(); n != 1 {
				t.Fatalf("POST count = %d, want 1", n)
			}
			stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
			if err != nil {
				t.Fatal(err)
			}
			if stored.RemoteID != creating || stored.Group != scaleset.DefaultRunnerGroup {
				t.Fatalf("stored = %+v, want RemoteID=%d Group=%q", stored, creating, scaleset.DefaultRunnerGroup)
			}
			// Must not auto-adopt the committed scale set without remote owner proof.
			if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
				t.Fatalf("recovery ensure = (%t, %v), want ambiguous create error", ok, err)
			}
			stored, err = db.ScaleSet(t.Context(), w.target.ID, "linux")
			if err != nil || stored.RemoteID != creating || stored.Group != scaleset.DefaultRunnerGroup {
				t.Fatalf("stored after check = %+v (err=%v), want RemoteID=%d Group=%q", stored, err, creating, scaleset.DefaultRunnerGroup)
			}
		})
	}
}

func TestCreateScaleSetHonorsTrueConflict(t *testing.T) {
	t.Parallel()
	for _, startID := range []int{0, creating} {
		name := "fresh create"
		if startID == creating {
			name = "pending create"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := githubtest.New(t)
			g.Install("acme", "Organization")
			db := storetest.Open(t)
			initial := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: startID}
			if startID == creating {
				initial.Group = scaleset.DefaultRunnerGroup
			}
			w := newEnsureWorker(t, g, db, store.Target{}, initial, "", false)
			var posts atomic.Int32
			g.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/runnerscalesets") {
					return false
				}
				posts.Add(1)
				// Another controller wins the race between GET (nil) and POST.
				g.Intercept(nil)
				if _, err := w.client.CreateRunnerScaleSet(t.Context(), &scaleset.RunnerScaleSet{
					Name: "linux", RunnerGroupID: 1, Labels: []scaleset.Label{{Name: "linux"}},
					RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
				}); err != nil {
					t.Errorf("seed racing scale set: %v", err)
				}
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(rw, `{"typeName":"GitHub.Actions.Runtime.WebApi.Exception","message":"a scale set with this name exists already"}`)
				return true
			})

			if startID == creating {
				if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
					t.Fatalf("ensure = (%t, %v), want ambiguous create conflict error", ok, err)
				}
				if n := posts.Load(); n != 1 {
					t.Fatalf("POST count = %d, want 1", n)
				}
				stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
				if err != nil {
					t.Fatal(err)
				}
				if stored.RemoteID != creating || stored.Group != scaleset.DefaultRunnerGroup {
					t.Fatalf("after 409 on pending create stored = %+v, want RemoteID=%d Group=%q", stored, creating, scaleset.DefaultRunnerGroup)
				}
				if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
					t.Fatalf("follow-up ensure = (%t, %v), want ambiguous create error", ok, err)
				}
				return
			}
			if ok, err := w.ensure(retryOnceCtx(t)); ok || !errors.Is(err, scaleset.ConflictError) {
				t.Fatalf("ensure = (%t, %v), want (false, ConflictError)", ok, err)
			}
			if n := posts.Load(); n != 1 {
				t.Fatalf("POST count = %d, want 1", n)
			}
			stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
			if err != nil {
				t.Fatal(err)
			}
			if stored.RemoteID != 0 || stored.Group != "" {
				t.Fatalf("after 409 stored = %+v, want RemoteID=0 Group=\"\"", stored)
			}
			if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "did not make") {
				t.Fatalf("follow-up ensure = (%t, %v), want foreign scale set error", ok, err)
			}
		})
	}
}

func TestCreateScaleSetPendingSafety(t *testing.T) {
	t.Parallel()
	t.Run("does not adopt or delete matching or mismatched scale set", func(t *testing.T) {
		t.Parallel()
		for _, disableUpdate := range []bool{false, true} {
			for _, leave := range []bool{false, true} {
				name := map[bool]string{false: "serve", true: "leave"}[leave] + map[bool]string{false: "-mismatched", true: "-matching"}[disableUpdate]
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					g := githubtest.New(t)
					g.Install("acme", "Organization")
					db := storetest.Open(t)
					set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: scaleset.DefaultRunnerGroup}
					w := newEnsureWorker(t, g, db, store.Target{}, set, "", leave)
					other, err := w.client.CreateRunnerScaleSet(t.Context(), &scaleset.RunnerScaleSet{
						Name: "linux", RunnerGroupID: 1, Labels: []scaleset.Label{{Name: "linux"}},
						RunnerSetting: scaleset.RunnerSetting{DisableUpdate: disableUpdate},
					})
					if err != nil {
						t.Fatal(err)
					}
					ok, err := w.ensure(retryOnceCtx(t))
					if ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
						t.Fatalf("ensure = (%t, %v), want ambiguous create error", ok, err)
					}
					stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
					if err != nil || stored.RemoteID != creating || stored.Group != scaleset.DefaultRunnerGroup {
						t.Fatalf("stored = %+v (err=%v), want RemoteID=%d Group=%q", stored, err, creating, scaleset.DefaultRunnerGroup)
					}
					got, err := w.client.GetRunnerScaleSetByID(t.Context(), other.ID)
					if err != nil || got.RunnerSetting.DisableUpdate != disableUpdate {
						t.Fatalf("existing scale set was touched: %+v err=%v", got, err)
					}
				})
			}
		}
	})

	t.Run("retains pending creation when runner group changes", func(t *testing.T) {
		t.Parallel()
		g := githubtest.New(t)
		g.Install("acme", "Organization")
		g.AddGroup("acme", "group-a")
		g.AddGroup("acme", "group-b")
		db := storetest.Open(t)
		set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: "group-a"}
		w := newEnsureWorker(t, g, db, store.Target{}, set, "group-b", false)
		gb, err := w.client.GetRunnerGroupByName(t.Context(), "group-b")
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "group-a") {
			t.Fatalf("ensure with changed group = (%t, %v), want pending group-a error", ok, err)
		}
		stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
		if err != nil || stored.RemoteID != creating || stored.Group != "group-a" {
			t.Fatalf("stored = %+v (err=%v), want RemoteID=%d Group=group-a", stored, err, creating)
		}
		if sets, err := w.client.ListRunnerScaleSets(t.Context(), gb.ID); err != nil || len(sets) != 0 {
			t.Fatalf("must not create scale set in group-b: %+v err=%v", sets, err)
		}
	})

	t.Run("leave never deletes matching scale set in recorded group", func(t *testing.T) {
		t.Parallel()
		g := githubtest.New(t)
		g.Install("acme", "Organization")
		g.AddGroup("acme", "group-a")
		g.AddGroup("acme", "group-b")
		db := storetest.Open(t)
		set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: "group-a"}
		w := newEnsureWorker(t, g, db, store.Target{}, set, "group-b", true)
		ga, err := w.client.GetRunnerGroupByName(t.Context(), "group-a")
		if err != nil {
			t.Fatal(err)
		}
		gb, err := w.client.GetRunnerGroupByName(t.Context(), "group-b")
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := w.client.CreateRunnerScaleSet(t.Context(), &scaleset.RunnerScaleSet{
			Name: "linux", RunnerGroupID: ga.ID, Labels: []scaleset.Label{{Name: "linux"}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		other, err := w.client.CreateRunnerScaleSet(t.Context(), &scaleset.RunnerScaleSet{
			Name: "linux", RunnerGroupID: gb.ID, Labels: []scaleset.Label{{Name: "linux"}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
			t.Fatalf("leave ensure = (%t, %v), want ambiguous create error", ok, err)
		}
		if w.set.RemoteID != creating || w.set.Group != "group-a" {
			t.Fatalf("leave mutated RemoteID=%d Group=%q, want %d group-a", w.set.RemoteID, w.set.Group, creating)
		}
		if got, err := w.client.GetRunnerScaleSetByID(t.Context(), candidate.ID); err != nil || got.ID != candidate.ID {
			t.Fatalf("group-a scale set changed: %+v err=%v", got, err)
		}
		if got, err := w.client.GetRunnerScaleSetByID(t.Context(), other.ID); err != nil || got.ID != other.ID {
			t.Fatalf("group-b scale set changed: %+v err=%v", got, err)
		}
		// Once the operator deletes the set in group-a, leave forgets its row without touching group-b.
		if err := w.client.DeleteRunnerScaleSet(t.Context(), candidate.ID); err != nil {
			t.Fatal(err)
		}
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err != nil {
			t.Fatalf("leave ensure after removal = (%t, %v), want (false, nil)", ok, err)
		}
		if _, err := db.ScaleSet(t.Context(), w.target.ID, "linux"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected scale set row deleted, got err=%v", err)
		}
		if got, err := w.client.GetRunnerScaleSetByID(t.Context(), other.ID); err != nil || got.ID != other.ID {
			t.Fatalf("group-b scale set changed after leave: %+v err=%v", got, err)
		}
	})

	t.Run("legacy pending creation with empty group stays unresolved", func(t *testing.T) {
		t.Parallel()
		for _, leave := range []bool{false, true} {
			t.Run(map[bool]string{false: "serve", true: "leave"}[leave], func(t *testing.T) {
				t.Parallel()
				g := githubtest.New(t)
				g.Install("acme", "Organization")
				db := storetest.Open(t)
				set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: ""}
				w := newEnsureWorker(t, g, db, store.Target{}, set, "", leave)
				if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "runner group was not recorded") {
					t.Fatalf("ensure = (%t, %v), want unknown runner group error", ok, err)
				}
				stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
				if err != nil || stored.RemoteID != creating || stored.Group != "" {
					t.Fatalf("stored = %+v (err=%v), want RemoteID=%d Group=\"\"", stored, err, creating)
				}
			})
		}
	})

	t.Run("admin-confirmed recovery of legacy empty group stays safe", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		g := githubtest.New(t)
		g.Install("acme", "Organization")
		g.AddGroup("acme", "group-a")
		g.AddGroup("acme", "group-b")
		db := storetest.Open(t)
		set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: ""}
		w := newEnsureWorker(t, g, db, store.Target{}, set, "group-a", false)

		// Reject unconfirmed, missing group, and non-pending requests.
		if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{TargetID: w.target.ID, Label: "linux", Group: "group-a", Confirmed: false}); err == nil {
			t.Fatal("expected error without confirmation")
		}
		if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{TargetID: w.target.ID, Label: "linux", Group: "   ", Confirmed: true}); err == nil {
			t.Fatal("expected error for blank org group")
		}

		// Confirm group-a while an existing scale set with the same name is present.
		ga, err := w.client.GetRunnerGroupByName(ctx, "group-a")
		if err != nil {
			t.Fatal(err)
		}
		existing, err := w.client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name: "linux", RunnerGroupID: ga.ID, Labels: []scaleset.Label{{Name: "linux"}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		wake := make(chan struct{})
		w.c.pendingWake.Store(pendingKey{w.target.ID, w.label}, wake)
		if err := w.c.ResolvePendingScaleSet(ctx, PendingScaleSetOptions{TargetID: w.target.ID, Label: "linux", Group: "group-a", Confirmed: true}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-wake:
		default:
			t.Fatal("resolving a group did not wake its worker")
		}
		// Reject changing an already recorded group.
		if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{TargetID: w.target.ID, Label: "linux", Group: "group-b", Confirmed: true}); err == nil {
			t.Fatal("expected error replacing recorded group")
		}
		// Live worker's trouble() must not clobber the resolved group back to blank.
		w.trouble(ctx, 0, errors.New("temporary error"))
		stored, err := db.ScaleSet(ctx, w.target.ID, "linux")
		if err != nil || stored.RemoteID != creating || stored.Group != "group-a" {
			t.Fatalf("after trouble stored = %+v (err=%v), want RemoteID=%d Group=group-a", stored, err, creating)
		}
		// Next ensure checks group-a and still refuses to adopt/update/delete existing.
		w.set.Group = ""
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "unknown result") {
			t.Fatalf("ensure with existing set = (%t, %v), want ambiguous create error", ok, err)
		}
		got, err := w.client.GetRunnerScaleSetByID(ctx, existing.ID)
		if err != nil || got.ID != existing.ID {
			t.Fatalf("existing scale set was touched: %+v err=%v", got, err)
		}
		// Once the operator deletes the orphaned set, ensure recovers cleanly.
		if err := w.client.DeleteRunnerScaleSet(ctx, existing.ID); err != nil {
			t.Fatal(err)
		}
		if ok, err := w.ensure(retryOnceCtx(t)); !ok || err != nil {
			t.Fatalf("ensure after removal = (%t, %v), want (true, nil)", ok, err)
		}
		stored, err = db.ScaleSet(ctx, w.target.ID, "linux")
		if err != nil || stored.RemoteID <= 0 || stored.Group != "group-a" {
			t.Fatalf("recovered = %+v (err=%v), want RemoteID>0 Group=group-a", stored, err)
		}
		// Resolving an already-created scale set must fail.
		if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{TargetID: w.target.ID, Label: "linux", Group: "group-a", Confirmed: true}); err == nil {
			t.Fatal("expected error for non-pending scale set")
		}
	})

	t.Run("admin-confirmed recovery rejects non-default group on repo", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		g := githubtest.New(t)
		g.Install("me", "User", "me/site")
		db := storetest.Open(t)
		target := store.Target{ID: "tgt_repo", Kind: "github", App: "app", Name: "me/site", URL: g.URL + "/me/site", InstallationID: 101}
		if err := db.PutTarget(ctx, &target); err != nil {
			t.Fatal(err)
		}
		set := &store.ScaleSet{ID: "set_repo", TargetID: target.ID, Label: "linux", RemoteID: creating, Group: ""}
		w := newEnsureWorker(t, g, db, target, set, "", true)
		if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{TargetID: target.ID, Label: "linux", Group: "custom", Confirmed: true}); err == nil {
			t.Fatal("expected error for non-default repo group")
		}
		if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{TargetID: target.ID, Label: "linux", Group: "", Confirmed: true}); err != nil {
			t.Fatal(err)
		}
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err != nil {
			t.Fatalf("leave ensure after repo recovery = (%t, %v), want (false, nil)", ok, err)
		}
		if _, err := db.ScaleSet(ctx, target.ID, "linux"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected repo scale set deleted, got %v", err)
		}
	})

	t.Run("pending creation with no remote set recovers cleanly", func(t *testing.T) {
		t.Parallel()
		g := githubtest.New(t)
		g.Install("acme", "Organization")
		db := storetest.Open(t)
		set := &store.ScaleSet{ID: "set_1", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: scaleset.DefaultRunnerGroup}
		w := newEnsureWorker(t, g, db, store.Target{}, set, "", false)
		if ok, err := w.ensure(retryOnceCtx(t)); !ok || err != nil {
			t.Fatalf("ensure = (%t, %v), want (true, nil)", ok, err)
		}
		stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
		if err != nil || stored.RemoteID <= 0 || stored.Group != scaleset.DefaultRunnerGroup {
			t.Fatalf("stored = %+v (err=%v), want RemoteID>0 Group=%q", stored, err, scaleset.DefaultRunnerGroup)
		}
	})

	t.Run("fresh 400 and definiteNoCreate branches", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			err  error
			want bool
		}{
			{"unsent actions request", errors.New(`failed to create new actions service request: failed to issue update token if needed: 502 Bad Gateway`), true},
			{"unsent validation", errors.New(`validating runner scale set: invalid label`), true},
			{"unsent marshal", errors.New(`failed to marshal runner scale set: boom`), true},
			{"http 400", &Error{Status: http.StatusBadRequest, Message: "bad request"}, true},
			{"http 404", &Error{Status: http.StatusNotFound, Message: "not found"}, true},
			{"http 409", &Error{Status: http.StatusConflict, Message: "conflict"}, true},
			{"BadRequestError", scaleset.BadRequestError, true},
			{"UnauthorizedError", scaleset.UnauthorizedError, true},
			{"NotFoundError", scaleset.NotFoundError, true},
			{"ConflictError", scaleset.ConflictError, true},
			{"dial OpError", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, true},
			{"tls verify error", &tls.CertificateVerificationError{Err: errors.New("bad cert")}, true},
			{"x509 unknown authority", x509.UnknownAuthorityError{}, true},
			{"x509 hostname error", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "github.example"}, true},
			{"x509 invalid cert", x509.CertificateInvalidError{}, true},
			{"http 408 ambiguous", &Error{Status: http.StatusRequestTimeout, Message: "request timeout"}, false},
			{"http 502 ambiguous", &Error{Status: http.StatusBadGateway, Message: "bad gateway"}, false},
			{"http 503 ambiguous", &Error{Status: http.StatusServiceUnavailable, Message: "unavailable"}, false},
			{"deadline exceeded ambiguous", context.DeadlineExceeded, false},
			{"eof ambiguous", io.EOF, false},
			{"read OpError ambiguous", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}, false},
		} {
			if got := definiteNoCreate(tc.err); got != tc.want {
				t.Errorf("definiteNoCreate(%s) = %t, want %t (err=%v)", tc.name, got, tc.want, tc.err)
			}
		}

		g := githubtest.New(t)
		g.Install("acme", "Organization")
		db := storetest.Open(t)
		w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)
		g.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runnerscalesets") {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(rw, `{"message":"bad request"}`)
				return true
			}
			return false
		})
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil {
			t.Fatalf("ensure = (%t, %v), want (false, err)", ok, err)
		}
		stored, err := db.ScaleSet(t.Context(), w.target.ID, "linux")
		if err != nil {
			t.Fatal(err)
		}
		if stored.RemoteID != 0 || stored.Group != "" {
			t.Fatalf("stored = %+v, want RemoteID=0 Group=\"\"", stored)
		}
	})
}

func TestSaveCreatingFailureLeavesMemoryUntouched(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db, err := store.Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	g := githubtest.New(t)
	g.Install("acme", "Organization")
	var posts atomic.Int32
	g.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runnerscalesets") {
			posts.Add(1)
		}
		return false
	})
	w := newEnsureWorker(t, g, db, store.Target{}, nil, "", false)

	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_scale_sets_update BEFORE UPDATE ON scale_sets BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, "CREATE TRIGGER fail_scale_sets_insert BEFORE INSERT ON scale_sets BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil {
		t.Fatalf("ensure with failing PutScaleSet = (%t, %v), want (false, err)", ok, err)
	}
	if posts.Load() != 0 {
		t.Fatalf("POST count = %d, want 0 when saving creating fails", posts.Load())
	}
	if w.set.RemoteID != 0 || w.set.Group != "" {
		t.Fatalf("in-memory scale set mutated on failed save: %+v, want RemoteID=0 Group=\"\"", w.set)
	}
	stored, err := db.ScaleSet(ctx, w.target.ID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if stored.RemoteID != 0 || stored.Group != "" {
		t.Fatalf("stored scale set = %+v, want RemoteID=0 Group=\"\"", stored)
	}

	// Gone scale sets skip both mutation and database writes.
	w.gone = true
	if err := w.saveRemote(ctx, creating, ""); err != nil {
		t.Fatalf("save on gone worker returned %v, want nil", err)
	}
	if w.set.RemoteID != 0 {
		t.Fatalf("save on gone worker changed RemoteID to %d", w.set.RemoteID)
	}
	w.gone = false

	// On retry after DB recovers, an unrelated matching scale set must not be adopted.
	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_scale_sets_update; DROP TRIGGER fail_scale_sets_insert"); err != nil {
		t.Fatal(err)
	}
	other, err := w.client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name: "linux", RunnerGroupID: 1, Labels: []scaleset.Label{{Name: "linux"}},
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "did not make") {
		t.Fatalf("retry ensure = (%t, %v), want foreign scale set error", ok, err)
	}
	if w.set.RemoteID != 0 || w.set.Group != "" {
		t.Fatalf("in-memory scale set after retry = %+v, want RemoteID=0 Group=\"\"", w.set)
	}
	stored, err = db.ScaleSet(ctx, w.target.ID, "linux")
	if err != nil || stored.RemoteID != 0 || stored.Group != "" {
		t.Fatalf("stored scale set after retry = %+v (err=%v), want RemoteID=0 Group=\"\"", stored, err)
	}
	if got, err := w.client.GetRunnerScaleSetByID(ctx, other.ID); err != nil || got.ID != other.ID {
		t.Fatalf("unrelated scale set changed: %+v err=%v", got, err)
	}
}

func TestLostFirstCreationInWorld(t *testing.T) {
	inWorld(t, func(w *world) {
		var posts atomic.Int32
		w.github.Lose(func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runnerscalesets") && posts.Add(1) == 1
		})
		w.github.Install("acme", "Organization")
		w.within(time.Minute, "an explanation", w.says("acme", "unknown result"))
		if n := posts.Load(); n != 1 {
			w.Errorf("POST count = %d, want 1", n)
		}
		if got := w.github.Sessions(); len(got) != 0 {
			w.Errorf("must not open a session on an unverified scale set: %v", got)
		}
		w.github.RemoveSet("acme", "linux")
		w.succeeds(5*time.Minute, w.job("acme/site", "linux", time.Second))
		if err := w.target("acme").Error; err != "" {
			w.Error(err)
		}
	})
}

func TestPendingSyncEnsureTroubleRace(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		g := githubtest.New(t)
		g.Install("acme", "Organization")
		g.AddGroup("acme", "group-a")
		set := &store.ScaleSet{ID: "set_race", TargetID: "tgt_1", Label: "linux", RemoteID: creating, Group: ""}
		w := newEnsureWorker(t, g, db, store.Target{}, set, "group-a", false)

		// Verify the operator-facing error mentions the CLI recovery command.
		if ok, err := w.ensure(retryOnceCtx(t)); ok || err == nil || !strings.Contains(err.Error(), "runherd github resolve-pending acme linux --group <RUNNER_GROUP> --confirm") {
			t.Fatalf("ensure = (%t, %v), want error with resolve-pending CLI command", ok, err)
		}

		// Race ensure() against trouble() (which runs syncPendingFromDB under w.lock)
		// while an admin resolves the legacy empty group concurrently.
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			for range 20 {
				_, _ = w.ensure(retryOnceCtx(t))
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for n := range 20 {
				w.trouble(ctx, 1, fmt.Errorf("temp %d", n))
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if err := ResolvePendingScaleSet(ctx, db, PendingScaleSetOptions{
				TargetID: w.target.ID, Label: "linux", Group: "group-a", Confirmed: true,
			}); err != nil {
				t.Errorf("resolve pending group: %v", err)
			}
		}()
		close(start)
		wg.Wait()

		stored, err := db.ScaleSet(ctx, w.target.ID, "linux")
		if err != nil {
			t.Fatal(err)
		}
		if stored.Group != "group-a" {
			t.Fatalf("stored group = %q, want group-a", stored.Group)
		}
	})
}

func TestDismissProtectsAssignedWithoutRunnerIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := githubtest.New(t)
	g.Install("acme", "Organization")
	var runnerLookups atomic.Int32
	g.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/runners") && r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "runner-groups") && !strings.Contains(r.URL.Path, "runnerscalesets") {
			runnerLookups.Add(1)
		}
		return false
	})
	db := storetest.Open(t)
	set := &store.ScaleSet{ID: "set_h5", TargetID: "tgt_h5", Label: "linux", RemoteID: 42, Group: scaleset.DefaultRunnerGroup}
	w := newEnsureWorker(t, g, db, store.Target{}, set, "", false)

	inst := &store.Instance{
		ID: "ins-restored-1", Purpose: api.PurposeGitHub, Size: "linux",
		TargetID: w.target.ID, ScaleSetID: set.ID,
		State: api.InstanceAssigned, AssignedAt: time.Now().Add(-joblessFor - time.Minute),
		Runner: "", RunnerID: 0,
	}
	if err := db.PutInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}

	ended := false
	gone, err := w.dismiss(ctx, inst, func() error { ended = true; return nil })
	if gone || err != nil {
		t.Fatalf("dismiss = (%t, %v), want (false, nil)", gone, err)
	}
	if ended {
		t.Fatal("dismiss ended an assigned VM without runner name or ID")
	}
	if runnerLookups.Load() != 0 {
		t.Fatalf("GetRunnerByName was called %d times for empty runner identity", runnerLookups.Load())
	}
	stored, err := db.Instance(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != api.InstanceAssigned || stored.RunnerDone {
		t.Fatalf("stored instance changed: %+v", stored)
	}

	// removeRunner itself must refuse empty name + zero ID.
	if err := w.removeRunner(ctx, inst); err == nil {
		t.Fatal("removeRunner accepted empty runner name and zero runner ID")
	}
	if runnerLookups.Load() != 0 {
		t.Fatalf("removeRunner called GitHub %d times for empty runner identity", runnerLookups.Load())
	}
}
