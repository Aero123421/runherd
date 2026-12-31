package fleet

import (
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func launchBurst(t *testing.T, p *pool, n int) int {
	t.Helper()
	var ids []string
	ready := 0
	for range n {
		id := p.launch("small", "x")
		ids = append(ids, id)
		if i, _ := p.Instance(id); i.State == api.InstanceReady {
			ready++
		}
	}
	p.step(time.Second)
	for _, id := range ids {
		p.end(id)
	}
	p.step(time.Second)
	return ready
}

func runBursts(t *testing.T, warm config.Warm, bursts, size int) (int, int, int, *Fleet) {
	t.Helper()
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": warm}})
	p.add("m", 16, 64)
	p.step(0)
	p.step(time.Second)
	ready := 0
	for bi := range bursts {
		if bi > 0 {
			p.step(time.Minute)
		}
		ready += launchBurst(t, p, size)
	}
	return ready, bursts * size, len(p.warmOnes()), p.Fleet
}

func setLabels(t *testing.T, p *pool, id string, labels map[string]string) {
	t.Helper()
	if _, err := p.UpdateAgent(t.Context(), id, func(a *store.Agent) error { a.Labels = labels; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestAdaptiveWarmBurstsAndExpiry(t *testing.T) {
	fr, tot, _, ff := runBursts(t, config.Warm{Count: 1}, 3, 3)
	ar, _, aw, af := runBursts(t, config.Warm{Count: 1, Max: 4, IdleTimeout: config.Duration(10 * time.Minute)}, 3, 3)
	t.Logf("3x3 bursts: fixed(1)=%d/%d adaptive(1..4)=%d/%d warm=%d", fr, tot, ar, tot, aw)
	if fr != 3 || ar != 7 || aw != 3 || ff.demand != nil || af.demand == nil {
		t.Fatalf("got fixed=%d/%d (demand=%v), adapt=%d/%d warm=%d", fr, tot, ff.demand, ar, tot, aw)
	}
	f0, _, _, _ := runBursts(t, config.Warm{Count: 0}, 3, 3)
	a0, _, _, _ := runBursts(t, config.Warm{Count: 0, Max: 4, IdleTimeout: config.Duration(10 * time.Minute)}, 3, 3)
	t.Logf("3x3 bursts: fixed(0)=%d/%d adaptive(0..4)=%d/%d", f0, tot, a0, tot)
	if f0 != 0 || a0 != 6 {
		t.Fatalf("got fixed(0)=%d/%d adaptive(0..4)=%d/%d", f0, tot, a0, tot)
	}
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 0, Max: 3, IdleTimeout: config.Duration(10 * time.Minute)}}})
	p.add("m", 16, 64)
	p.step(0)
	for range 3 {
		p.step(time.Minute)
	}
	if len(p.warmOnes()) != 0 || p.demand != nil {
		t.Fatalf("idle preboots inflated pool: warm=%d demand=%v", len(p.warmOnes()), p.demand)
	}
	launchBurst(t, p, 5)
	if got := len(p.warmOnes()); got != 3 {
		t.Fatalf("burst of 5 with max=3 warmed %d, want 3", got)
	}
	for range 6 {
		p.step(time.Minute)
	}
	if got := len(p.warmOnes()); got != 3 {
		t.Fatalf("repeated syncs changed warm pool to %d, want 3", got)
	}
	launchBurst(t, p, 1) // refreshes level 1 only; levels 2..3 age out first
	p.step(4 * time.Minute)
	if got := len(p.warmOnes()); got != 1 {
		t.Fatalf("after step-down warm=%d, want 1", got)
	}
	p.step(6 * time.Minute)
	if len(p.warmOnes()) != 0 || len(p.demand) != 0 {
		t.Fatalf("after idle_timeout warm=%d demand=%v, want 0", len(p.warmOnes()), p.demand)
	}
}

func TestAdaptiveWarmHoursPauseAndBackpressure(t *testing.T) {
	hours, err := config.ParseHours("08:00-20:00")
	if err != nil {
		t.Fatal(err)
	}
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 0, Max: 3, IdleTimeout: config.Duration(10 * time.Minute), Hours: hours}}})
	p.clock = time.Date(2026, 12, 28, 7, 55, 0, 0, time.Local)
	p.add("m", 4, 16) // 2 small slots
	p.step(0)
	launchBurst(t, p, 1)
	p.step(6 * time.Minute) // 08:01 inside hours
	if got := len(p.warmOnes()); got != 0 {
		t.Fatalf("off-hours job inflated warm pool to %d", got)
	}
	j1, j2, j3 := p.launch("small", "x"), p.launch("small", "x"), p.launch("small", "x")
	if p.on(j3) != "" {
		t.Fatalf("expected j3 pending under backpressure, got %s", p.on(j3))
	}
	p.step(time.Second)
	for _, id := range []string{j1, j2, j3} {
		p.end(id)
	}
	p.step(time.Second)
	if got := len(p.warmOnes()); got != 2 {
		t.Fatalf("warm under backpressure = %d, want 2", got)
	}
	if err := p.Pause(t.Context(), &api.Pause{Reason: "maint"}); err != nil {
		t.Fatal(err)
	}
	pausedJob := p.launch("small", "x")
	if i, _ := p.Instance(pausedJob); i.State != api.InstancePending || i.AgentID != "" {
		t.Fatalf("paused launch claimed/placed VM: %+v", i)
	}
	if got := len(p.warmOnes()); got != 2 {
		t.Fatalf("paused warm before tick = %d, want 2", got)
	}
	p.step(time.Second)
	if got := len(p.warmOnes()); got != 0 {
		t.Fatalf("paused warm = %d, want 0", got)
	}
}

func TestWarmMachinesLabelsAndStaleDiscard(t *testing.T) {
	sizes := map[string]config.Size{"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"}}
	cfg := Config{Sizes: sizes, Warm: map[string]config.Warm{"small": {Count: 0, Max: 2, IdleTimeout: config.Duration(10 * time.Minute), Machines: map[string]string{"team": "web"}}}}
	p := newPool(t, cfg)
	for _, m := range []string{"web", "db"} {
		p.add(m, 8, 32)
		setLabels(t, p, m, map[string]string{"team": m})
	}
	p.step(0)
	launch := func(team string) string {
		i, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", Machines: map[string]string{"team": team}})
		if err != nil {
			t.Fatal(err)
		}
		p.step(time.Second)
		p.end(i.ID)
		p.step(time.Second)
		return i.ID
	}
	launch("db")
	if got := len(p.warmOnes()); got != 0 {
		t.Fatalf("ineligible db demand warmed %d web VMs", got)
	}
	launch("web")
	w := p.warmOnes()
	if len(w) != 1 || w[0].AgentID != "web" || w[0].State != api.InstanceReady {
		t.Fatalf("warm after web demand = %+v, want 1 ready on web", w)
	}
	staleID := w[0].ID
	setLabels(t, p, "web", map[string]string{"team": "other"})
	if p.launch("small", "x") == staleID {
		t.Fatalf("claimed stale warm VM %s after label change", staleID)
	}
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if i, ok := p.Instance(staleID); !ok || i.State != api.InstanceEnding {
		t.Fatalf("stale warm VM = %+v (ok=%v), want ending", i, ok)
	}
	cfg.Warm = map[string]config.Warm{"small": {Count: 1, Machines: map[string]string{"team": "db"}}}
	p.restart(cfg)
	p.step(time.Second)
	w = p.warmOnes()
	if len(w) != 1 || w[0].AgentID != "db" {
		t.Fatalf("warm after machines change restart = %+v, want 1 on db", w)
	}
	cfg.Warm = map[string]config.Warm{"small": {Count: 1, Machines: map[string]string{"team": "other"}}}
	prevID := w[0].ID
	p.restart(cfg)
	if i, ok := p.Instance(prevID); !ok || i.State != api.InstanceEnding {
		t.Fatalf("warm VM %s after restart label change = %+v (ok=%v), want ending", prevID, i, ok)
	}
}

func TestWarmClaimMachinesAndBatchedDemand(t *testing.T) {
	sizes := map[string]config.Size{"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"}}
	p := newPool(t, Config{Sizes: sizes, Warm: map[string]config.Warm{"small": {Count: 1, Max: 3, IdleTimeout: config.Duration(10 * time.Minute), Machines: map[string]string{"team": "web"}}}})
	p.add("web", 8, 32)
	setLabels(t, p, "web", map[string]string{"team": "web", "role": "ci"})
	p.step(0)
	p.step(time.Second)
	claimed, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", Machines: map[string]string{"role": "ci"}})
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Machines["role"] != "ci" || claimed.Machines["team"] != "" {
		t.Fatalf("claimed Machines = %v, want map[role:ci]", claimed.Machines)
	}
	// Pause to queue 3 jobs, then unpause so one placeWith pass places all 3.
	if err := p.Pause(t.Context(), &api.Pause{Reason: "hold"}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		p.launch("small", "x")
	}
	if err := p.Pause(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	p.step(0)
	levels := p.demand["small"]
	if len(levels) != 3 || levels[1].IsZero() || levels[2].IsZero() {
		t.Fatalf("batched demand levels = %v, want levels 2 and 3 stamped", levels)
	}
}
