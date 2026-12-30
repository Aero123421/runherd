package github

import (
	"cmp"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"runherd/internal/api"
	"runherd/internal/store"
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

func TestPause(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		running := w.job("acme/site", "linux", 10*time.Minute)
		time.Sleep(time.Minute)
		if err := w.fleet.Pause(w.Context(), &api.Pause{Reason: "test"}); err != nil {
			w.Fatal(err)
		}
		held := w.job("acme/site", "linux", time.Minute)
		canceled := w.job("acme/site", "linux", time.Minute)
		time.Sleep(time.Hour)
		if s := w.github.State(held); s != "available" {
			w.Errorf("a job was taken while paused: %s", s)
		}
		w.succeeds(time.Second, running)
		w.github.Cancel(canceled)
		if err := w.fleet.Pause(w.Context(), nil); err != nil {
			w.Fatal(err)
		}
		w.succeeds(3*time.Minute, held)

		// The same for one target.
		if _, err := w.db.UpdateTarget(w.Context(), w.target("acme").ID, func(t *store.Target) error { t.Paused = true; return nil }); err != nil {
			w.Fatal(err)
		}
		time.Sleep(time.Minute)
		held = w.job("acme/site", "linux", time.Minute)
		time.Sleep(time.Hour)
		if s := w.github.State(held); s != "available" {
			w.Errorf("a job was taken while its target was paused: %s", s)
		}
		if _, err := w.db.UpdateTarget(w.Context(), w.target("acme").ID, func(t *store.Target) error { t.Paused = false; return nil }); err != nil {
			w.Fatal(err)
		}
		w.succeeds(3*time.Minute, held)
		w.quiet(3 * time.Minute)
	})
}

// The database comes from a backup that knows nothing of what happened since.
func TestRestoredDatabase(t *testing.T) {
	inWorld(t, func(w *world) {
		w.github.Install("acme", "Organization")
		time.Sleep(time.Minute)
		// A job from back then, whose end nobody will tell us.
		set, err := w.db.ScaleSet(w.Context(), w.target("acme").ID, "linux")
		if err != nil {
			w.Fatal(err)
		}
		old := &store.Job{ID: "job-old", ScaleSetID: set.ID, TargetID: set.TargetID, RequestID: 1, State: api.JobRunning, Repo: "acme/site", QueuedAt: time.Now()}
		if err := w.db.PutJob(w.Context(), old); err != nil {
			w.Fatal(err)
		}
		w.within(10*time.Minute, "the old job to be closed", func() bool {
			j, err := w.db.Job(w.Context(), old.ID)
			return err == nil && j.State == api.JobCompleted && j.Result == "gone"
		})
	})
}
