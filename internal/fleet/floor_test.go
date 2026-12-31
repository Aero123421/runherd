package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func gh(app, ss string) Launch {
	return Launch{Purpose: api.PurposeGitHub, Size: "small", App: app, ScaleSetID: ss}
}

func launchInst(t *testing.T, p *pool, l Launch) store.Instance {
	t.Helper()
	p.clock = p.clock.Add(time.Second)
	i, err := p.Launch(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func pausePool(t *testing.T, p *pool, reason string) {
	t.Helper()
	var s *api.Pause
	if reason != "" {
		s = &api.Pause{Reason: reason}
	}
	if err := p.Pause(t.Context(), s); err != nil {
		t.Fatal(err)
	}
}

func readyWarmIDs(t *testing.T, p *pool, want int) []string {
	t.Helper()
	var ids []string
	for _, w := range p.warmOnes() {
		if w.State != api.InstanceReady {
			t.Fatalf("warm %s state=%s, want ready", w.ID, w.State)
		}
		ids = append(ids, w.ID)
	}
	if len(ids) != want {
		t.Fatalf("want %d ready warm VMs, got %v", want, ids)
	}
	return ids
}

func TestSchedulingFloors(t *testing.T) {
	p := newPool(t, Config{MinJobs: map[string]int{"a": 2}})
	p.add("m", 6, 64) // 3 small slots
	p.step(0)

	run := make([]string, 3)
	for i := range run {
		run[i] = launchInst(t, p, gh("b", "b1")).ID
	}
	p.step(time.Second)
	a1, bWait := launchInst(t, p, gh("a", "a1")).ID, launchInst(t, p, gh("b", "b2")).ID
	a2, a4 := launchInst(t, p, gh("a", "a1")).ID, launchInst(t, p, gh("a", "a2")).ID
	a3 := launchInst(t, p, gh("a", "a1")).ID
	if p.on(a1) != "" || p.on(run[0]) == "" {
		t.Fatalf("floor preempted running job: a1=%q run0=%q", p.on(a1), p.on(run[0]))
	}
	for _, id := range run {
		p.end(id)
	}
	p.step(time.Second)
	// "a" shares 2 floor turns across a1/a2 ahead of older bWait; bWait gets the 3rd.
	if p.on(a1) == "" || p.on(a4) == "" || p.on(bWait) == "" || p.on(a2) != "" || p.on(a3) != "" {
		t.Fatalf("got a1=%q a4=%q bWait=%q a2=%q a3=%q, want a1, a4, bWait",
			p.on(a1), p.on(a4), p.on(bWait), p.on(a2), p.on(a3))
	}
}

func TestFloorEligibilityMaxPauseAndGitLab(t *testing.T) {
	p := newPool(t, Config{
		MinJobs: map[string]int{"a": 2},
		MinVMs:  1,
		Warm:    map[string]config.Warm{"small": {Count: 1}},
	})
	p.add("m", 4, 64) // 2 small slots
	p.step(0)

	pausePool(t, p, "maint")
	p.step(time.Second)
	unfit, c2, c3 := gh("a", "a1"), gh("a", "a2"), gh("a", "a3")
	unfit.Machines, c2.Max, c3.Max = map[string]string{"team": "none"}, 1, 1
	aUnfit := launchInst(t, p, unfit).ID
	aMax, aOver := launchInst(t, p, c2).ID, launchInst(t, p, c3).ID
	if p.on(aMax) != "" {
		t.Fatalf("pause did not block below-floor job: %q", p.on(aMax))
	}
	pausePool(t, p, "")

	// Unfit job must not take "a"'s turn; Max: 1 holds; GitLab floor beats warm VMs.
	gl1 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1"}).ID
	gl2 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g2"}).ID
	p.step(time.Second)
	if p.on(aUnfit) != "" || p.on(aMax) == "" || p.on(aOver) != "" || p.on(gl1) == "" || p.on(gl2) != "" {
		t.Fatalf("got aUnfit=%q aMax=%q aOver=%q gl1=%q gl2=%q",
			p.on(aUnfit), p.on(aMax), p.on(aOver), p.on(gl1), p.on(gl2))
	}
	for _, w := range p.warmOnes() {
		if w.AgentID != "" {
			t.Fatalf("warm VM %s took capacity ahead of real jobs: %+v", w.ID, w)
		}
	}
	p.end(aMax)
	p.step(time.Second)
	if p.on(aOver) == "" || p.on(gl2) != "" {
		t.Fatalf("after ending aMax: aOver=%q gl2=%q, want aOver", p.on(aOver), p.on(gl2))
	}
	p.end(aOver)
	p.step(time.Second)
	if p.on(gl2) == "" {
		t.Fatal("unused capacity was not lent to gl2")
	}
}

func TestFloorDefaultZeroAndCachePreference(t *testing.T) {
	p := newPool(t, Config{MinJobs: map[string]int{"a": 1}})
	p.add("m1", 2, 64)
	p.add("m2", 2, 64)
	p.step(0)

	seed := launchInst(t, p, gh("a", "a1")).ID
	p.step(time.Second)
	seedOn := p.on(seed)
	p.NoteCache(seed, seedOn)
	p.end(seed)
	p.step(time.Second)

	pausePool(t, p, "maint")
	other, a := launchInst(t, p, gh("b", "b1")).ID, launchInst(t, p, gh("a", "a1")).ID
	pausePool(t, p, "")
	p.step(time.Second)
	if p.on(a) != seedOn || p.on(other) == "" {
		t.Fatalf("got a=%q (want cache hint %q), other=%q", p.on(a), seedOn, p.on(other))
	}
}

func TestFloorWarmFastPathContention(t *testing.T) {
	gl := Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1", SSHKey: "k"}
	for _, tc := range []struct {
		name               string
		minA, cpus, warmN  int
		capMax, existingGL bool
		contender          Launch
	}{
		{"resume keeps pending gitlab id", 1, 4, 1, false, true, gh("b", "b1")},
		{"gitlab contender returns warm id", 2, 8, 2, true, false, gl},
		{"github contender returns warm id", 1, 4, 2, false, false, gh("b", "b1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{
				MinJobs: map[string]int{"a": tc.minA},
				Warm:    map[string]config.Warm{"small": {Count: tc.warmN}},
			})
			p.add("m", tc.cpus, 64)
			p.step(0)
			p.step(time.Second)
			ids := readyWarmIDs(t, p, tc.warmN)

			if tc.capMax {
				c := gh("a", "a1")
				c.Max = 2
				a1, a2, a3 := launchInst(t, p, c).ID, launchInst(t, p, c).ID, launchInst(t, p, c).ID
				p.step(time.Second)
				if p.on(a3) != "" {
					t.Fatalf("a3 placed above Max: 2 on %q", p.on(a3))
				}
				pausePool(t, p, "maint")
				p.end(a1)
				p.step(time.Second)
				pausePool(t, p, "")
				p.step(time.Second)
				if p.on(a3) == "" {
					t.Fatal("a3 not placed after release+resume")
				}
				p.end(a2)
				p.end(a3)
				p.step(time.Second)
				p.step(time.Second)
				ids = readyWarmIDs(t, p, tc.warmN)
			}

			// Pause without ticking so ready warm VMs stay alive while jobs queue.
			pausePool(t, p, "maint")
			a := launchInst(t, p, gh("a", "a1")).ID
			var pausedGL string
			if tc.existingGL {
				req := Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g-paused"}
				pausedGL = launchInst(t, p, req).ID
				if i, _ := p.Instance(pausedGL); i.State != api.InstancePending || i.ID == ids[0] {
					t.Fatalf("paused launch claimed warm VM: %+v", i)
				}
			}
			pausePool(t, p, "")
			got := launchInst(t, p, tc.contender)

			claimID := ids[0]
			if tc.existingGL {
				if got.ID == ids[0] || got.State != api.InstancePending {
					t.Fatalf("normal launch got=%+v, want pending non-warm", got)
				}
				g, ok := p.Instance(pausedGL)
				if !ok || g.ID != pausedGL || g.State != api.InstanceBooting || g.AgentID != "m" {
					t.Fatalf("existing pending GitLab VM changed: %+v (ok=%v)", g, ok)
				}
			} else {
				if !slices.Contains(ids, got.ID) || got.State != api.InstanceReady ||
					got.Purpose != tc.contender.Purpose || got.App != tc.contender.App ||
					got.Group != tc.contender.Group || got.SSHKey != tc.contender.SSHKey {
					t.Fatalf("contender did not return warm ID: got=%+v ids=%v", got, ids)
				}
				if claimID == got.ID {
					claimID = ids[1]
				}
			}
			if w, ok := p.Instance(claimID); !ok || w.App != "a" || w.Purpose != api.PurposeGitHub {
				t.Fatalf("below-floor job did not claim warm VM %s: %+v (ok=%v)", claimID, w, ok)
			}
			if _, ok := p.Instance(a); ok {
				t.Fatalf("pending below-floor job %s still live after claiming %s", a, claimID)
			}
		})
	}
}

func TestFloorCanReclaimWarmCapacity(t *testing.T) {
	for _, first := range []Launch{
		{Purpose: api.PurposeGitHub, Size: "large", App: "a", ScaleSetID: "a1"},
		{Purpose: api.PurposeGitLab, Size: "small", Group: "g"},
	} {
		t.Run(string(first.Purpose), func(t *testing.T) {
			p := newPool(t, Config{
				MinJobs: map[string]int{"a": 1}, MinVMs: 1,
				Warm: map[string]config.Warm{"small": {Count: 1}},
			})
			p.add("m", p.cfg.Sizes[first.Size].CPU, 64)
			p.step(0)
			p.step(time.Second)
			warm := readyWarmIDs(t, p, 1)[0]
			pausePool(t, p, "maint")
			waiting := launchInst(t, p, first)
			pausePool(t, p, "")
			// The waiting job needs the capacity, but cannot use this warm VM's ID.
			later := launchInst(t, p, gh("b", "b1"))
			if later.ID == warm || later.State != api.InstancePending {
				t.Fatal("new launch took the warm VM ahead of the waiting job")
			}
			p.step(time.Second)
			if p.on(waiting.ID) != "m" || p.on(later.ID) != "" {
				t.Fatal("the waiting job did not get the reclaimed slot")
			}
		})
	}
}

func TestFloorHoldAfterDisjointPoolsAndAlikeNowhere(t *testing.T) {
	job := func(size, app, label string) Launch {
		l := Launch{Purpose: api.PurposeGitHub, Size: size, App: app, ScaleSetID: app + label}
		if label != "" {
			l.Machines = map[string]string{"pool": label}
		}
		return l
	}
	for _, tc := range []struct {
		name               string
		disjoint, oldFloor bool
	}{
		{"disjoint young floor", true, false},
		{"disjoint old floor", true, true},
		{"alike younger pass0 nowhere", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{MinJobs: map[string]int{"floorA": 1}})
			p.add("mA", 8, 64)
			poolA, poolB, target := "", "", "mA"
			if tc.disjoint {
				p.add("mB", 8, 64)
				setLabels(t, p, "mA", map[string]string{"pool": "a"})
				setLabels(t, p, "mB", map[string]string{"pool": "b"})
				poolA, poolB, target = "a", "b", "mB"
			}
			p.step(0)
			var run []string
			for range 4 {
				if tc.disjoint {
					launchInst(t, p, job("small", "bg", poolA))
				}
				run = append(run, launchInst(t, p, job("small", "bg", poolB)).ID)
			}
			p.step(time.Second)

			large := launchInst(t, p, job("large", "norm", poolB)).ID
			var floor string
			if tc.oldFloor {
				floor = launchInst(t, p, job("large", "floorA", poolA)).ID
				p.step(holdAfter + 10*time.Second)
			} else {
				p.step(holdAfter + 10*time.Second)
				floor = launchInst(t, p, job("large", "floorA", poolA)).ID
			}
			for range 10 {
				run = append(run, launchInst(t, p, job("small", "bg", poolB)).ID)
				p.step(10 * time.Second)
				if p.on(large) == target || (!tc.disjoint && p.on(floor) == target) {
					return
				}
				for i, id := range run {
					if p.on(id) == target {
						p.end(id)
						run = slices.Delete(run, i, i+1)
						break
					}
				}
			}
			t.Fatalf("large job starved: large=%q floor=%q", p.on(large), p.on(floor))
		})
	}
}
