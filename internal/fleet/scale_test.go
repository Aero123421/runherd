package fleet

import (
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/store"
)

// newScaleFleet seeds a saturated fleet and mixed multi-tenant backlog in memory.
func newScaleFleet(agents int, floors bool) *Fleet {
	now := time.Unix(1_700_000_000, 0).UTC()
	sizes := map[string]config.Size{
		"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"large": {OS: api.Linux, Arch: api.X64, CPU: 8, Memory: 16 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	cfg := Config{Sizes: sizes}
	if floors {
		cfg.MinJobs, cfg.MinVMs = map[string]int{"floor-a": 10, "floor-b": 10}, 10
	}
	f := &Fleet{
		cfg: cfg, log: slog.New(slog.DiscardHandler), now: func() time.Time { return now }, opened: now,
		agents: make(map[string]*agent, agents), live: make(map[string]*store.Instance, agents*5),
		byAgent: make(map[string]map[string]*store.Instance, agents),
		wakes:   map[string]chan struct{}{},
	}
	pools := []map[string]string{nil, {"pool": "a"}, {"pool": "b"}}
	apps := []string{"floor-a", "floor-b", "t-0", "t-1", "t-2", "t-3"}
	small := sizes["small"]
	for i := range agents {
		id := fmt.Sprintf("m-%d", i)
		pool := []string{"b", "a", "a", "a"}[i%4]
		a := newAgent(&store.Agent{
			ID: id, Name: id, Labels: map[string]string{"pool": pool}, CreatedAt: now,
			Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{small.Platform()}}}},
			State: api.AgentState{
				Accepting: true, CPURatio: 1, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 1000},
				Images: []api.ImageState{{Name: "linux", Phase: "ready"}},
			},
		})
		a.seen, f.agents[id] = now, a
		for slot := range 4 {
			insID, bg := fmt.Sprintf("run-%d-%d", i, slot), fmt.Sprintf("bg-%d", (i+slot)%4)
			f.addLive(&store.Instance{
				ID: insID, AgentID: id, Purpose: api.PurposeGitHub, Size: "small",
				Platform: small.Platform(), Resources: small.Resources(), Image: small.Image,
				App: bg, ScaleSetID: bg, State: api.InstanceRunning, CreatedAt: now.Add(-time.Hour),
			})
		}
		sizeName := []string{"large", "small", "small", "small"}[i%4]
		sz, app := sizes[sizeName], apps[i%len(apps)]
		job := &store.Instance{
			ID: fmt.Sprintf("pend-%d", i), Purpose: api.PurposeGitHub, Size: sizeName,
			Platform: sz.Platform(), Resources: sz.Resources(), Image: sz.Image,
			Machines: pools[i%len(pools)], App: app, ScaleSetID: app, State: api.InstancePending,
			CreatedAt: now.Add(-time.Duration(i%60+1) * time.Second),
		}
		if i%4 == 3 {
			job.Purpose, job.App, job.ScaleSetID = api.PurposeGitLab, "", ""
			job.Group = fmt.Sprintf("gl-%d", i/4%2)
		}
		f.addLive(job)
	}
	return f
}

func verifySaturated(b *testing.B, f *Fleet, want int) {
	b.Helper()
	ms, now, has := f.machines(), f.now(), f.placed()
	var running, pending, floored int
	var kinds []*store.Instance
	for _, i := range f.live {
		switch i.State {
		case api.InstanceRunning:
			running++
		case api.InstancePending:
			pending++
			if f.belowFloor(i, has) {
				floored++
			}
			if !slices.ContainsFunc(kinds, func(v *store.Instance) bool { return f.alike(v, i) }) {
				kinds = append(kinds, i)
				if r := f.request(i); !slices.ContainsFunc(ms, func(m *scheduler.Machine) bool { return m.Could(now, r) }) {
					b.Fatalf("kind %s/%s/%v matches no machine", i.Purpose, i.Size, i.Machines)
				} else if m, _ := scheduler.Pick(now, ms, r); m != nil {
					b.Fatalf("kind %s/%s/%v unexpectedly fits on %s", i.Purpose, i.Size, i.Machines, m.ID)
				}
			}
		default:
			b.Fatalf("unexpected state %s for %s", i.State, i.ID)
		}
	}
	if len(f.agents) != want || running != want*4 || pending != want || (f.hasFloors() && floored == 0) {
		b.Fatalf("agents=%d running=%d pending=%d floored=%d (want %d/%d/%d)", len(f.agents), running, pending, floored, want, want*4, want)
	}
}

func BenchmarkPlaceScale(b *testing.B) {
	for _, agents := range []int{100, 500, 1000} {
		for _, mode := range []string{"default", "floors"} {
			b.Run(fmt.Sprintf("%d/%s", agents, mode), func(b *testing.B) {
				f, ctx := newScaleFleet(agents, mode == "floors"), b.Context()
				verifySaturated(b, f, agents)
				place := func() {
					f.mu.Lock()
					err := f.place(ctx)
					f.mu.Unlock()
					if err != nil {
						b.Fatal(err)
					}
				}
				place()
				verifySaturated(b, f, agents)
				for b.Loop() {
					place()
				}
			})
		}
	}
}
