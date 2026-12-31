package github

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/github/githubtest"
)

// For an hour everything goes wrong at random: requests to GitHub fail, or only
// their answers get lost, tokens expire, sessions end, the server restarts, no
// machine reaches it, and people cancel jobs and pause everything. No job may get
// lost.
func TestChaos(t *testing.T) {
	for seed, rate := range []int{5, 15, 30} {
		t.Run(fmt.Sprintf("%d%% errors", rate), func(t *testing.T) {
			inWorld(t, func(w *world) {
				var mu sync.Mutex
				random := rand.New(rand.NewPCG(uint64(seed), 0))
				roll := func(n int) int {
					mu.Lock()
					defer mu.Unlock()
					return random.IntN(n)
				}
				w.machine("two", linux)
				w.machine("three", windows)
				w.github.Install("acme", "Organization")
				w.github.Install("ann", "User", "ann/a", "ann/b")
				w.within(5*time.Minute, "scale sets", func() bool { return len(w.github.ScaleSets()) == 6 })

				var calm atomic.Bool
				spared := func(r *http.Request) bool {
					// GitHub's client keeps others waiting at a mutex while it repeats
					// these, and synctest's time stands still then.
					token := strings.HasSuffix(r.URL.Path, "token") || strings.HasSuffix(r.URL.Path, "tokens") ||
						strings.HasSuffix(r.URL.Path, "/runner-registration") || r.Method == http.MethodPatch
					return calm.Load() || token || strings.HasPrefix(r.URL.Path, "/runner/")
				}
				w.github.Fail(func(r *http.Request) int {
					if spared(r) || roll(100) >= rate {
						return 0
					}
					return []int{429, 500, 502, 503, 504}[roll(5)]
				})
				w.github.Lose(func(r *http.Request) bool { return !spared(r) && roll(200) < rate })

				var jobs []*githubtest.Job
				canceled := map[*githubtest.Job]bool{}
				for start := time.Now(); time.Since(start) < time.Hour; time.Sleep(time.Duration(roll(120)) * time.Second) {
					switch event := roll(14); {
					case event == 0:
						w.stop()
						time.Sleep(time.Duration(roll(200)) * time.Second)
						w.serve()
					case event == 1:
						w.github.ExpireTokens()
					case event == 2:
						w.github.DropSessions()
					case event == 3:
						if err := w.fleet.Pause(w.Context(), &api.Pause{}); err != nil {
							w.Fatal(err)
						}
						time.Sleep(time.Duration(roll(120)) * time.Second)
						if err := w.fleet.Pause(w.Context(), nil); err != nil {
							w.Fatal(err)
						}
					case event == 4:
						w.online.Store(nil)
						time.Sleep(time.Duration(roll(300)) * time.Second)
						w.online.Store(w.fleet)
					case event == 5 && len(jobs) > 0:
						if j := jobs[roll(len(jobs))]; w.github.State(j) != "completed" && w.github.State(j) != "running" {
							w.github.Cancel(j)
							canceled[j] = true
						}
					default:
						for range 1 + roll(4) {
							repo := []string{"acme/site", "acme/app", "ann/a", "ann/b"}[roll(4)]
							size := []string{"linux", "linux", "windows"}[roll(3)]
							jobs = append(jobs, w.job(repo, size, time.Duration(10+roll(1200))*time.Second))
						}
					}
				}
				calm.Store(true)
				w.Logf("%d jobs, %d canceled", len(jobs), len(canceled))
				for _, j := range jobs {
					if !canceled[j] {
						w.succeeds(time.Hour, j)
					}
				}
				w.quiet(30 * time.Minute)
			})
		})
	}
}
