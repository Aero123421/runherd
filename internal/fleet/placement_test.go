package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func TestHoldBlocksWarmClaimInLaunchAndPlace(t *testing.T) {
	t.Run("held machine rejects warm claim via Launch and placeWith", func(t *testing.T) {
		p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
		p.add("m", 8, 64)
		p.step(0)

		// Occupy 2 of 4 small slots with real jobs; warm keeps 1 more slot (6/8 used).
		r1 := launchInst(t, p, gh("bg1", "bg1")).ID
		r2 := launchInst(t, p, gh("bg2", "bg2")).ID
		p.step(time.Second)
		p.step(time.Second)
		warmID := readyWarmIDs(t, p, 1)[0]

		// Queue a large job and wait past holdAfter; releasing warm alone cannot fit it.
		large := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "large", App: "big", ScaleSetID: "big"}).ID
		p.step(holdAfter + 10*time.Second)
		if p.on(large) != "" {
			t.Fatalf("large unexpectedly placed: %q", p.on(large))
		}
		if w, ok := p.Instance(warmID); !ok || w.Purpose != api.PurposeWarm {
			t.Fatalf("warm changed unexpectedly before contention: %+v (ok=%v)", w, ok)
		}

		// Launch a small GitHub job and a small GitLab job: neither may steal the warm VM
		// on the held machine.
		ghSmall := launchInst(t, p, gh("sm", "sm"))
		glSmall := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1", SSHKey: "k"})
		if ghSmall.ID == warmID || ghSmall.State != api.InstancePending {
			t.Fatalf("GitHub Launch bypassed Hold and claimed warm: %+v", ghSmall)
		}
		if glSmall.ID == warmID || glSmall.State != api.InstancePending {
			t.Fatalf("GitLab Launch bypassed Hold and claimed warm: %+v", glSmall)
		}
		if w, ok := p.Instance(warmID); !ok || w.Purpose != api.PurposeWarm {
			t.Fatalf("warm VM was claimed through Hold: %+v (ok=%v)", w, ok)
		}
		assertAgentIndex(t, p.Fleet)
		_ = r1
		_ = r2
	})

	t.Run("non-held machine warm VM stays claimable while first machine is held", func(t *testing.T) {
		p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 2}}})
		p.add("m1", 8, 64)
		p.add("m2", 8, 64)
		setLabels(t, p, "m1", map[string]string{"pool": "a"})
		setLabels(t, p, "m2", map[string]string{"pool": "b"})
		p.step(0)

		// Put 2 real jobs on m1 (labels pool=a) and 2 on m2 (labels pool=b).
		for _, poolName := range []string{"a", "b"} {
			for range 2 {
				l := gh("bg-"+poolName, "bg-"+poolName)
				l.Machines = map[string]string{"pool": poolName}
				launchInst(t, p, l)
			}
		}
		p.step(time.Second)
		p.step(time.Second)

		// Hold m1 with a large job targeting pool=a past holdAfter.
		lLarge := Launch{Purpose: api.PurposeGitHub, Size: "large", App: "big", ScaleSetID: "big", Machines: map[string]string{"pool": "a"}}
		launchInst(t, p, lLarge)
		p.step(holdAfter + 10*time.Second)

		var warmOnM2 string
		for _, w := range p.warmOnes() {
			if w.AgentID == "m2" {
				warmOnM2 = w.ID
			}
		}
		if warmOnM2 == "" {
			// Put a warm VM on m2 explicitly if scheduler spread both elsewhere.
			p.end(p.warmOnes()[0].ID)
			p.step(time.Second)
			for _, w := range p.warmOnes() {
				if w.AgentID == "m2" {
					warmOnM2 = w.ID
				}
			}
		}
		if warmOnM2 == "" {
			t.Skip("no warm VM landed on m2")
		}
		got := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "small", App: "sm", ScaleSetID: "sm", Machines: map[string]string{"pool": "b"}})
		if got.ID != warmOnM2 || got.AgentID != "m2" {
			t.Fatalf("expected warm claim on unheld m2 (%s), got %+v", warmOnM2, got)
		}
		assertAgentIndex(t, p.Fleet)
	})
}

func TestAlreadyHelpedDoesNotAbortOtherMachineWarmReclaim(t *testing.T) {
	sizes := map[string]config.Size{
		"small":  {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"medium": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"large":  {OS: api.Linux, Arch: api.X64, CPU: 8, Memory: 16 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	p := newPool(t, Config{
		Sizes: sizes,
		Warm:  map[string]config.Warm{"small": {Count: 8}},
	})
	p.add("m1", 8, 64)
	p.add("m2", 8, 64)
	p.step(0)
	p.step(time.Second)
	if got := len(p.warmOnes()); got != 8 {
		t.Fatalf("want 8 ready warm VMs across m1/m2, got %d", got)
	}

	// Queue two distinct non-alike waiting jobs while paused so both run in one placeWith pass.
	pausePool(t, p, "maint")
	l1 := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "large", App: "a", ScaleSetID: "a"}).ID
	l2 := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "medium", App: "b", ScaleSetID: "b"}).ID
	pausePool(t, p, "")
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Both m1 and m2 must have warm VMs marked ending in the same placement pass.
	endingOn := map[string]int{}
	for _, i := range p.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeWarm && i.State == api.InstanceEnding }) {
		endingOn[i.AgentID]++
	}
	if endingOn["m1"] == 0 || endingOn["m2"] == 0 {
		t.Fatalf("expected warm reclamation on both m1 and m2, got endingOn=%v", endingOn)
	}
	if p.on(l1) != "" || p.on(l2) != "" {
		// On next tick after warm VMs depart, both must fit.
		t.Fatalf("expected jobs still pending while warm VMs end: l1=%q l2=%q", p.on(l1), p.on(l2))
	}
	p.step(time.Second)
	if p.on(l1) == "" || p.on(l2) == "" || p.on(l1) == p.on(l2) {
		t.Fatalf("expected l1 and l2 placed on separate machines, got l1=%q l2=%q", p.on(l1), p.on(l2))
	}
	assertAgentIndex(t, p.Fleet)
}

func TestGitLabMinVMsTwoReclaimsBothAheadOfGitHub(t *testing.T) {
	t.Run("two machines with one warm each reclaim both for gitlab", func(t *testing.T) {
		p := newPool(t, Config{
			MinVMs: 2,
			Warm:   map[string]config.Warm{"small": {Count: 2}},
		})
		p.add("m1", 2, 64)
		p.add("m2", 2, 64)
		p.step(0)
		p.step(time.Second)
		warmIDs := readyWarmIDs(t, p, 2)

		pausePool(t, p, "maint")
		gl1 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1"}).ID
		gl2 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1"}).ID
		gh1 := launchInst(t, p, gh("b", "b1")).ID
		pausePool(t, p, "")
		if err := p.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}

		// Both warm VMs must be ending to make room for gl1 and gl2, and gh1 must NOT claim either.
		for _, id := range warmIDs {
			w, ok := p.Instance(id)
			if !ok || w.Purpose != api.PurposeWarm || w.State != api.InstanceEnding {
				t.Fatalf("warm %s = %+v (ok=%v), want warm/ending for gitlab min_vms=2", id, w, ok)
			}
		}
		if g, _ := p.Instance(gh1); g.State != api.InstancePending || g.AgentID != "" {
			t.Fatalf("github job cut ahead of gitlab min_vms=2: %+v", g)
		}

		p.step(time.Second)
		if p.on(gl1) == "" || p.on(gl2) == "" || p.on(gh1) != "" {
			t.Fatalf("after warm exit: gl1=%q gl2=%q gh1=%q, want both gitlab placed and github pending", p.on(gl1), p.on(gl2), p.on(gh1))
		}
		assertAgentIndex(t, p.Fleet)
	})

	t.Run("does not over-reclaim when one gitlab VM is already placed", func(t *testing.T) {
		p := newPool(t, Config{
			MinVMs: 2,
			Warm:   map[string]config.Warm{"small": {Count: 2}},
		})
		p.add("m0", 2, 64)
		p.add("m1", 2, 64)
		p.add("m2", 2, 64)
		p.step(0)

		existing := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g0"}).ID
		p.step(time.Second)
		p.step(time.Second)
		if p.on(existing) == "" {
			t.Fatal("existing gitlab VM was not placed")
		}
		readyWarmIDs(t, p, 2)

		pausePool(t, p, "maint")
		gl1 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1"}).ID
		gl2 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1"}).ID
		gh1 := launchInst(t, p, gh("b", "b1")).ID
		pausePool(t, p, "")
		if err := p.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}

		endingWarm := 0
		for _, i := range p.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeWarm && i.State == api.InstanceEnding }) {
			endingWarm++
			_ = i
		}
		if endingWarm != 1 {
			t.Fatalf("ending warm count = %d, want 1 (only 1 more needed to reach min_vms=2)", endingWarm)
		}
		if _, ok := p.Instance(gh1); ok {
			t.Fatalf("expected pending github job %s to be closed after claiming the surplus warm VM", gh1)
		}
		claimedGH := p.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeGitHub && i.App == "b" })
		if len(claimedGH) != 1 || claimedGH[0].State != api.InstanceReady {
			t.Fatalf("expected 1 ready claimed github VM, got %+v", claimedGH)
		}
		_ = gl1
		_ = gl2
		assertAgentIndex(t, p.Fleet)
	})
}

func TestAtomicClaimPendingRollbackAndSavedOrder(t *testing.T) {
	t.Run("failed claimPending leaves warm and pending untouched", func(t *testing.T) {
		var events []store.Instance
		p := newPool(t, Config{
			Warm: map[string]config.Warm{"small": {Count: 1}},
			Saved: func(_, next store.Instance) {
				events = append(events, next)
			},
		})
		p.add("m", 4, 64)
		p.step(0)
		p.step(time.Second)
		warmID := readyWarmIDs(t, p, 1)[0]

		pausePool(t, p, "maint")
		pendID := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1", SSHKey: "k"}).ID
		pausePool(t, p, "")

		// Force PutInstance to fail JSON encoding on the pending record inside ClaimInstance.
		p.mu.Lock()
		pend := p.live[pendID]
		pend.FinishedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		beforeEvents := len(events)
		claimed, err := p.placeWith(t.Context(), pend, nil)
		p.mu.Unlock()
		var marshalErr *json.MarshalerError
		if !errors.As(err, &marshalErr) {
			t.Fatalf("expected marshal error, got %v", err)
		}
		if claimed != nil {
			t.Fatalf("placeWith returned claimed warm VM on error: %+v", claimed)
		}
		if len(events) != beforeEvents {
			t.Fatalf("Saved fired %d times on rolled-back claimPending", len(events)-beforeEvents)
		}
		// Verify both DB and in-memory state rolled back atomically.
		wMem, _ := p.Instance(warmID)
		wDB, _ := p.db.Instance(t.Context(), warmID)
		if wMem.Purpose != api.PurposeWarm || wDB.Purpose != api.PurposeWarm {
			t.Fatalf("warm mutated on rollback: mem=%+v db=%+v", wMem, wDB)
		}
		pMem, ok := p.Instance(pendID)
		pDB, _ := p.db.Instance(t.Context(), pendID)
		if !ok || pMem.State != api.InstancePending || pDB.State != api.InstancePending {
			t.Fatalf("pending mutated on rollback: ok=%v mem=%+v db=%+v", ok, pMem, pDB)
		}
		assertAgentIndex(t, p.Fleet)

		// Also verify canceled context leaves both untouched.
		p.mu.Lock()
		pend.FinishedAt = time.Time{}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		claimed, err = p.placeWith(canceled, pend, nil)
		p.mu.Unlock()
		if !errors.Is(err, context.Canceled) || claimed != nil {
			t.Fatalf("canceled placeWith = (%+v, %v), want (nil, context.Canceled)", claimed, err)
		}
		if wDB, _ = p.db.Instance(t.Context(), warmID); wDB.Purpose != api.PurposeWarm {
			t.Fatalf("warm changed on canceled claimPending: %+v", wDB)
		}
		assertAgentIndex(t, p.Fleet)
	})

	t.Run("successful claimPending preserves Saved event order", func(t *testing.T) {
		type ev struct {
			id   string
			prev api.InstanceState
			next api.InstanceState
			purp api.Purpose
		}
		var got []ev
		p := newPool(t, Config{
			Warm: map[string]config.Warm{"small": {Count: 1}},
			Saved: func(prev, next store.Instance) {
				got = append(got, ev{next.ID, prev.State, next.State, next.Purpose})
			},
		})
		p.add("m", 4, 64)
		p.step(0)
		p.step(time.Second)
		warmID := readyWarmIDs(t, p, 1)[0]

		pausePool(t, p, "maint")
		pendID := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1", SSHKey: "k"}).ID
		pausePool(t, p, "")
		got = nil

		p.mu.Lock()
		pend := p.live[pendID]
		claimed, err := p.placeWith(t.Context(), pend, nil)
		p.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if claimed == nil || claimed.ID != warmID {
			t.Fatalf("claimed = %+v, want %s", claimed, warmID)
		}
		want := []ev{
			{warmID, api.InstanceReady, api.InstanceReady, api.PurposeGitLab},
			{pendID, api.InstancePending, api.InstanceGone, api.PurposeGitLab},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Saved order = %+v, want %+v", got, want)
		}
		assertAgentIndex(t, p.Fleet)
	})
}

func TestHasLabelsRequiresKeyPresence(t *testing.T) {
	if hasLabels(nil, map[string]string{"gpu": ""}) {
		t.Fatal("nil labels matched empty-value requirement")
	}
	if hasLabels(map[string]string{"other": "1"}, map[string]string{"gpu": ""}) {
		t.Fatal("missing key matched empty-value requirement")
	}
	if !hasLabels(map[string]string{"gpu": ""}, map[string]string{"gpu": ""}) {
		t.Fatal("explicit empty-value label failed to match")
	}
	if !hasLabels(map[string]string{"gpu": "a100"}, map[string]string{"gpu": "a100"}) {
		t.Fatal("matching label failed")
	}
}

func TestNewGitLabLaunchClaimsSecondWarmPastNowhere(t *testing.T) {
	for _, tc := range []struct {
		name   string
		minVMs int
	}{
		{"without floor", 0},
		{"with floor min_vms=2", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{
				MinVMs: tc.minVMs,
				Warm:   map[string]config.Warm{"small": {Count: 2}},
			})
			p.add("m1", 2, 64)
			p.add("m2", 2, 64)
			p.step(0)
			p.step(time.Second)
			warmIDs := readyWarmIDs(t, p, 2)
			warmHost := map[string]string{}
			for _, id := range warmIDs {
				warmHost[id] = p.on(id)
			}
			if warmHost[warmIDs[0]] == warmHost[warmIDs[1]] {
				t.Fatalf("expected warm VMs on separate hosts, got %v", warmHost)
			}

			// Persist an existing pending GitLab VM that cannot claim a warm VM.
			pausePool(t, p, "maint")
			gl1 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g1", SSHKey: "k1"}).ID
			pausePool(t, p, "")

			// A newly launched same-size GitLab VM should claim the second host's
			// ready warm VM instead of short-circuiting on gl1's nowhere entry or
			// destroying the second warm VM at floor.
			gl2 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g2", SSHKey: "k2"})
			if !slices.Contains(warmIDs, gl2.ID) || gl2.State != api.InstanceReady ||
				gl2.Purpose != api.PurposeGitLab || gl2.Group != "g2" || gl2.SSHKey != "k2" {
				t.Fatalf("new GitLab Launch did not claim second warm VM: got=%+v warmIDs=%v", gl2, warmIDs)
			}
			otherWarm := warmIDs[0]
			if gl2.ID == otherWarm {
				otherWarm = warmIDs[1]
			}
			if w, ok := p.Instance(otherWarm); !ok || w.Purpose != api.PurposeWarm || w.State != api.InstanceEnding {
				t.Fatalf("expected first warm %s to be ending for gl1, got %+v (ok=%v)", otherWarm, w, ok)
			}
			if g1, ok := p.Instance(gl1); !ok || g1.State != api.InstancePending || g1.AgentID != "" {
				t.Fatalf("expected existing pending gl1 to remain pending, got %+v (ok=%v)", g1, ok)
			}

			p.step(time.Second)
			if p.on(gl1) != warmHost[otherWarm] {
				t.Fatalf("expected gl1 on %q after warm exit, got %q", warmHost[otherWarm], p.on(gl1))
			}
			assertAgentIndex(t, p.Fleet)
		})
	}
}

func TestYoungFloorJobDoesNotBlockAgedFloorHolds(t *testing.T) {
	large := func(app, ss string) Launch {
		return Launch{Purpose: api.PurposeGitHub, Size: "large", App: app, ScaleSetID: ss}
	}
	for _, tc := range []struct {
		name     string
		minB     int
		agedJobs int
	}{
		{"exact floor holds both machines", 3, 2},
		{"over-subscribed floor exhausts hold cleanly", 4, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{MinJobs: map[string]int{"a": 1, "b": tc.minB}})
			// m0 can only fit small VMs; it holds app B's 1 already-placed job.
			p.add("m0", 2, 64)
			p.step(0)
			b0 := launchInst(t, p, gh("b", "b0")).ID
			p.step(time.Second)
			if p.on(b0) != "m0" {
				t.Fatalf("expected b0 on m0, got %q", p.on(b0))
			}

			// m1 and m2 are full of running small jobs.
			p.add("m1", 8, 64)
			p.add("m2", 8, 64)
			p.step(time.Second)
			var m1Jobs, m2Jobs []string
			for range 8 {
				launchInst(t, p, gh("bg", "bg"))
			}
			p.step(time.Second)
			for _, i := range p.Instances(func(i *store.Instance) bool { return i.App == "bg" }) {
				switch i.AgentID {
				case "m1":
					m1Jobs = append(m1Jobs, i.ID)
				case "m2":
					m2Jobs = append(m2Jobs, i.ID)
				}
			}
			if len(m1Jobs) != 4 || len(m2Jobs) != 4 {
				t.Fatalf("expected 4 small jobs on each of m1 and m2, got %d and %d", len(m1Jobs), len(m2Jobs))
			}

			// Queue aged large jobs for app B (> holdAfter), then a young large job
			// for app A (0 placed -> gets turn 0 ahead of app B's 1 placed).
			agedIDs := make([]string, tc.agedJobs)
			for idx := range agedIDs {
				agedIDs[idx] = launchInst(t, p, large("b", "b-large")).ID
			}
			p.step(holdAfter + 10*time.Second)

			// Free one small slot on each of m1 and m2 while paused, then run a single
			// placement pass with young a1, aged b1/b2(/b3), and small contenders.
			pausePool(t, p, "maint")
			p.end(m1Jobs[0])
			p.end(m2Jobs[0])
			p.step(time.Second)
			a1 := launchInst(t, p, large("a", "a-large")).ID
			bg1 := launchInst(t, p, gh("bg", "bg-wait")).ID
			bg2 := launchInst(t, p, gh("bg", "bg-wait")).ID
			pausePool(t, p, "")
			if err := p.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}

			if p.on(bg1) != "" || p.on(bg2) != "" {
				t.Fatalf("small jobs bypassed aged floor holds: bg1=%q bg2=%q", p.on(bg1), p.on(bg2))
			}
			if p.on(a1) != "" {
				t.Fatalf("a1 unexpectedly placed while m1/m2 lacked room: %q", p.on(a1))
			}

			// Drain remaining small jobs on m1 and m2: app A (turn 0, min_jobs=1)
			// takes one machine and app B (turn 1, min_jobs=3) takes the other;
			// ending a1 then lets app B reach 3 placed.
			for _, id := range append(m1Jobs[1:], m2Jobs[1:]...) {
				p.end(id)
			}
			p.step(time.Second)
			if p.on(a1) == "" {
				t.Fatal("expected young below-floor job a1 to take its fair turn once m1/m2 drained")
			}
			countPlacedB := func() int {
				n := 0
				if p.on(b0) != "" {
					n++
				}
				for _, id := range agedIDs {
					if p.on(id) != "" {
						n++
					}
				}
				return n
			}
			if got := countPlacedB(); got != 2 {
				t.Fatalf("expected 2 placed jobs for app B alongside a1, got %d", got)
			}
			p.end(a1)
			p.step(time.Second)
			if got := countPlacedB(); got != 3 {
				t.Fatalf("expected 3 placed jobs for app B (b0 + 2 large) after a1 exited, got %d", got)
			}
			assertAgentIndex(t, p.Fleet)
		})
	}
}
