package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func putTestImage(t *testing.T, db *store.Store, id, name, digest string, diskGiB int64, recipe string, active bool, retiredAt time.Time) *store.Image {
	t.Helper()
	man, err := json.Marshal(api.ImageManifest{
		Name:     name,
		Platform: api.Platform{OS: api.Linux, Arch: api.X64},
		Digest:   digest,
		Size:     1 << 20,
		DiskGiB:  diskGiB,
	})
	if err != nil {
		t.Fatal(err)
	}
	img := &store.Image{
		ID:        id,
		Name:      name,
		Platform:  api.Platform{OS: api.Linux, Arch: api.X64},
		Digest:    digest,
		Size:      1 << 20,
		Manifest:  string(man),
		Recipe:    recipe,
		Active:    active,
		RetiredAt: retiredAt,
		CreatedAt: time.Now().UTC(),
	}
	if err := db.PutImage(t.Context(), img); err != nil {
		t.Fatal(err)
	}
	return img
}

func TestImageDiskRollbackWithoutTimestamp(t *testing.T) {
	disks := buildImageDiskMap([]*store.Image{
		{Name: "linux", Active: true, Manifest: `{"disk_gib":32}`},
		{Name: "linux", RetiredSeq: 1, Manifest: `{"disk_gib":64}`},
		{Name: "linux", Manifest: `{"disk_gib":128}`}, // Never activated.
	})
	if got := disks.maxUsable["linux"]; got != 64 {
		t.Fatalf("disk floor = %d GiB, want 64 for the previous active build", got)
	}
}

func TestImageDiskRollbackPerAgentDigest(t *testing.T) {
	db := storetest.Open(t)
	var activeDisk atomic.Int64
	activeDisk.Store(16)

	const (
		digest64  = "sha256:old64"
		digest16  = "sha256:new16"
		digestImp = "sha256:imported200"
	)
	now := time.Now().UTC()
	putTestImage(t, db, "img_old64", "linux", digest64, 64, "rec1", false, now.Add(-time.Minute))
	putTestImage(t, db, "img_new16", "linux", digest16, 16, "rec2", true, time.Time{})
	// Unactivated manual import must not inflate unknown/legacy reservations.
	putTestImage(t, db, "img_imp200", "linux", digestImp, 200, "", false, time.Time{})

	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
			"big":  {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 80 * config.GiB, Image: "linux"},
		},
		ImageDiskGiB: func(name string) int64 {
			if name == "linux" {
				return activeDisk.Load()
			}
			return 0
		},
	}
	p := newPoolWithDB(t, cfg, db)
	p.add("old", 8, 64)
	p.state["old"].Room.DiskGiB = 100
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest64}}
	p.step(0)

	// Worker holding old 64 GiB digest reserves 64 GiB even though active is 16 GiB.
	first, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if first.AgentID != "old" || first.Resources.DiskGiB != 64 {
		t.Fatalf("first = %+v, want on old with DiskGiB=64", first)
	}
	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB = %d, want 64", got)
	}
	// Second VM must not overcommit 100 GiB (64+64 > 100).
	second := p.launch("tiny", "s2")
	if p.on(second) != "" {
		t.Fatalf("second VM overcommitted old worker: %s", p.on(second))
	}
	p.end(second)

	// Even after old worker switches to digest16, the already-placed VM keeps 64 GiB.
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest16}}
	p.step(time.Second)
	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB after agent switched to digest16 = %d, want 64 preserved", got)
	}
	p.end(first.ID)
	p.step(time.Second)

	// Once old worker reports digest16 ready, new VMs shrink to 16 GiB.
	shrunk, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s3"})
	if err != nil || shrunk.Resources.DiskGiB != 16 {
		t.Fatalf("shrunk = %+v (err=%v), want DiskGiB=16", shrunk, err)
	}
	p.end(shrunk.ID)
	p.step(time.Second)

	// Room 40 GiB: worker on digest64 is blocked with 64 GiB verdict; worker on digest16 fits.
	p.state["old"].Room.DiskGiB = 40
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest64}}
	p.step(time.Second)
	verdicts, never := p.Blocked("tiny", nil)
	if never || len(verdicts) != 1 || !strings.Contains(verdicts[0].Reason, "has 40 GiB of disk for jobs, 64 needed") {
		t.Fatalf("Blocked(tiny) on old40 = (%+v, never=%v), want 40 vs 64 disk verdict", verdicts, never)
	}
	p.add("new", 8, 64)
	p.state["new"].Room.DiskGiB = 40
	p.state["new"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest16}}
	p.step(time.Second)
	if v, n := p.Blocked("tiny", nil); n || len(v) != 0 {
		t.Fatalf("Blocked(tiny) with new40 = (%+v, never=%v), want schedulable", v, n)
	}
	placedNew, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s4"})
	if err != nil || placedNew.AgentID != "new" || placedNew.Resources.DiskGiB != 16 {
		t.Fatalf("placedNew = %+v (err=%v), want on new with DiskGiB=16", placedNew, err)
	}
	p.end(placedNew.ID)

	// Legacy agent (empty Digest) and unknown Digest stay conservative at maxUsable (64 GiB, not 200 GiB unactivated import).
	p.state["old"].Room.DiskGiB = 100
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: ""}}
	p.state["new"].Room.DiskGiB = 10
	p.step(time.Second)
	legacy, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s5"})
	if err != nil || legacy.AgentID != "old" || legacy.Resources.DiskGiB != 64 {
		t.Fatalf("legacy = %+v (err=%v), want on old with conservative DiskGiB=64", legacy, err)
	}
	p.end(legacy.ID)
	p.step(time.Second)

	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: "sha256:unknown"}}
	p.step(time.Second)
	unk, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s6"})
	if err != nil || unk.AgentID != "old" || unk.Resources.DiskGiB != 64 {
		t.Fatalf("unknown digest = %+v (err=%v), want on old with conservative DiskGiB=64", unk, err)
	}
	p.end(unk.ID)
	p.step(time.Second)

	// Larger user-configured disk (80 GiB) is preserved.
	big, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "big", ScaleSetID: "s7"})
	if err != nil || big.Resources.DiskGiB != 80 {
		t.Fatalf("big = %+v (err=%v), want DiskGiB=80", big, err)
	}
	p.end(big.ID)
	p.step(time.Second)

	// Growth direction: active switches to 64 GiB while worker still reports digest16.
	// Server reserves conservative max(active=64, digest16=16) = 64 GiB.
	activeDisk.Store(64)
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest16}}
	p.step(time.Second)
	grown, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s8"})
	if err != nil || grown.AgentID != "old" || grown.Resources.DiskGiB != 64 {
		t.Fatalf("grown = %+v (err=%v), want conservative DiskGiB=64", grown, err)
	}
	p.end(grown.ID)
	p.step(time.Second)

	// Restart keeps disk map populated from DB without needing Refresh.
	activeDisk.Store(16)
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest64}}
	p.step(time.Second)
	p.restart(cfg)
	p.step(0)
	afterRestart, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s9"})
	if err != nil || afterRestart.AgentID != "old" || afterRestart.Resources.DiskGiB != 64 {
		t.Fatalf("afterRestart = %+v (err=%v), want on old with DiskGiB=64", afterRestart, err)
	}
}

func TestImageDiskRollbackWarmPoolNoThrash(t *testing.T) {
	db := storetest.Open(t)
	now := time.Now().UTC()
	const (
		digest64 = "sha256:old64"
		digest16 = "sha256:new16"
	)
	putTestImage(t, db, "img_old64", "linux", digest64, 64, "rec1", false, now.Add(-time.Minute))
	putTestImage(t, db, "img_new16", "linux", digest16, 16, "rec2", true, time.Time{})

	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		Warm: map[string]config.Warm{
			"tiny": {Count: 1},
		},
		ImageDiskGiB: func(name string) int64 {
			if name == "linux" {
				return 16
			}
			return 0
		},
	}
	p := newPoolWithDB(t, cfg, db)
	p.add("old", 8, 64)
	p.state["old"].Room.DiskGiB = 200
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest64}}
	p.step(0)
	p.step(time.Second)

	w := p.warmOnes()
	if len(w) != 1 || w[0].Resources.DiskGiB != 64 {
		t.Fatalf("warmOnes = %+v, want 1 warm VM at 64 GiB", w)
	}
	warmID := w[0].ID

	// Subsequent Ticks must not retire the 64 GiB warm VM while worker still holds digest64.
	p.step(time.Second)
	p.step(time.Second)
	if w2 := p.warmOnes(); len(w2) != 1 || w2[0].ID != warmID {
		t.Fatalf("warm VM thrashed on old64: before=%s after=%+v", warmID, w2)
	}

	// A pending job can claim the 64 GiB warm VM directly and keeps 64 GiB reserved.
	claimed, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", ScaleSetID: "s1"})
	if err != nil || claimed.ID != warmID || claimed.Resources.DiskGiB != 64 {
		t.Fatalf("claimed = %+v (err=%v), want %s with DiskGiB=64", claimed, err, warmID)
	}
	p.end(claimed.ID)
	p.step(time.Second)
	p.step(time.Second)

	// Once worker switches to digest16, the stale 64 GiB warm VM is retired and replaced at 16 GiB.
	oldWarm := p.warmOnes()[0].ID
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest16}}
	p.step(time.Second)
	if got, ok := p.Instance(oldWarm); ok && got.State != api.InstanceEnding && got.State != api.InstanceGone {
		t.Fatalf("old warm VM %s should be retired after digest16 ready, got %s", oldWarm, got.State)
	}
	p.step(time.Second)
	if w3 := p.warmOnes(); len(w3) != 1 || w3[0].Resources.DiskGiB != 16 {
		t.Fatalf("replacement warm VM = %+v, want 1 warm VM at 16 GiB", w3)
	}
}

func TestLastSeenPreservedAcrossRestart(t *testing.T) {
	db := storetest.Open(t)
	p := newPoolWithDB(t, Config{}, db)
	twoDaysAgo := p.clock.Add(-53*time.Hour - 37*time.Minute).UTC().Truncate(time.Millisecond)
	p.add("w1", 4, 16)
	p.add("drained", 4, 16)
	p.add("never", 4, 16)

	// Set persisted LastSeen on w1 and drained; leave never zero.
	if _, err := p.db.UpdateAgent(t.Context(), "w1", func(a *store.Agent) error {
		a.LastSeen = twoDaysAgo
		a.State.Mode = "dedicated"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.UpdateAgent(t.Context(), "drained", func(a *store.Agent) error {
		a.LastSeen = twoDaysAgo
		a.Drained = true
		a.State.Mode = "shared"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.UpdateAgent(t.Context(), "never", func(a *store.Agent) error {
		a.LastSeen = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	find := func(name string) api.Machine {
		t.Helper()
		for _, m := range p.Machines() {
			if m.Name == name {
				return m
			}
		}
		t.Fatalf("missing machine %s", name)
		return api.Machine{}
	}

	// Place a live VM on w1 so we can verify restart grace still protects it.
	p.sync("w1")
	vm := p.launch("small", "s1")
	p.step(0)
	// Restore w1's and drained's old DB LastSeen before restart (simulating workers silent for 53h37m).
	if _, err := p.db.UpdateAgent(t.Context(), "w1", func(a *store.Agent) error {
		a.LastSeen = twoDaysAgo
		a.SyncGeneration = 2
		a.SyncSession = "sess-2"
		a.SyncSeq = 17
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.UpdateAgent(t.Context(), "drained", func(a *store.Agent) error {
		a.LastSeen = twoDaysAgo
		a.Drained = true
		a.State.Mode = "shared"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.UpdateAgent(t.Context(), "never", func(a *store.Agent) error {
		a.LastSeen = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Restart twice without any worker reconnect.
	for range 2 {
		p.clock = p.clock.Add(time.Minute)
		p.restart(Config{})
		m := find("w1")
		if m.Online {
			t.Fatalf("w1 should be offline after restart")
		}
		if !m.LastSeen.Equal(twoDaysAgo) {
			t.Fatalf("w1.LastSeen = %v, want persisted %v", m.LastSeen, twoDaysAgo)
		}
		d := find("drained")
		if d.Online || !d.LastSeen.Equal(twoDaysAgo) {
			t.Fatalf("drained = online:%v last_seen:%v, want offline/%v", d.Online, d.LastSeen, twoDaysAgo)
		}
		n := find("never")
		if n.Online || !n.LastSeen.IsZero() {
			t.Fatalf("never = online:%v last_seen:%v, want offline/zero", n.Online, n.LastSeen)
		}
		// Restart grace still keeps the VM on w1 alive (Tick uses a.seen, not LastSeen).
		if err := p.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		if i, ok := p.Instance(vm); !ok || i.State == api.InstanceEnding || i.State == api.InstanceGone {
			t.Fatalf("VM on w1 lost restart grace protection: %+v (ok=%v)", i, ok)
		}
	}

	// Stale report must be rejected without touching LastSeen.
	if _, err := p.Sync(t.Context(), "w1", api.SyncRequest{
		Generation: 2, Session: "sess-2", Seq: 17, State: *p.state["w1"],
	}); !errors.Is(err, ErrStale) {
		t.Fatalf("stale sync err = %v, want ErrStale", err)
	}
	if m := find("w1"); m.Online || !m.LastSeen.Equal(twoDaysAgo) {
		t.Fatalf("after stale sync w1 = online:%v last_seen:%v, want offline/%v", m.Online, m.LastSeen, twoDaysAgo)
	}

	// Failed saveAgent (canceled context) must not advance LastSeen or Online.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Sync(canceled, "w1", api.SyncRequest{
		Generation: 2, Session: "sess-2", Seq: 19, State: *p.state["w1"],
		Instances: []api.InstanceStatus{{ID: vm, Phase: api.PhaseReady}},
	}); err == nil {
		t.Fatal("expected canceled sync error")
	}
	if m := find("w1"); m.Online || !m.LastSeen.Equal(twoDaysAgo) {
		t.Fatalf("after failed saveAgent w1 = online:%v last_seen:%v, want offline/%v", m.Online, m.LastSeen, twoDaysAgo)
	}

	// Real accepted report updates LastSeen and persists it; going silent 65s later keeps it.
	if _, err := p.Sync(t.Context(), "w1", api.SyncRequest{
		Generation: 2, Session: "sess-2", Seq: 19, State: *p.state["w1"],
		Instances: []api.InstanceStatus{{ID: vm, Phase: api.PhaseReady}},
	}); err != nil {
		t.Fatal(err)
	}
	acceptedAt := p.clock
	if m := find("w1"); !m.Online || !m.LastSeen.Equal(acceptedAt) {
		t.Fatalf("after accepted sync w1 = online:%v last_seen:%v, want online/%v", m.Online, m.LastSeen, acceptedAt)
	}
	p.clock = p.clock.Add(65 * time.Second)
	if m := find("w1"); m.Online || !m.LastSeen.Equal(acceptedAt) {
		t.Fatalf("after 65s silence w1 = online:%v last_seen:%v, want offline/%v", m.Online, m.LastSeen, acceptedAt)
	}
}

func TestRestStatePersistsAcrossRestartAndResetsOnStart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(dir, "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Sizes: map[string]config.Size{
			"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		Jobs: config.Jobs{
			MaxDuration: config.Duration(6 * time.Hour),
			BootTimeout: config.Duration(5 * time.Minute),
		},
	}

	clock := time.Now().UTC().Truncate(time.Millisecond)
	open := func(initial bool) (*store.Store, *Fleet) {
		var db *store.Store
		var err error
		if initial {
			db, err = store.Open(t.Context(), "", dbPath)
		} else {
			db, err = store.OpenManaged(t.Context(), "", dbPath)
		}
		if err != nil {
			t.Fatal(err)
		}
		f, err := Open(t.Context(), db, box, cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		f.now, f.opened = func() time.Time { return clock }, clock
		return db, f
	}

	db, f := open(true)
	if err := f.AddAgent(t.Context(), &store.Agent{ID: "a", Name: "a", CreatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	if err := f.AddAgent(t.Context(), &store.Agent{ID: "z", Name: "z", CreatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	// Make "a" slightly larger so scheduler always prefers "a" when both are eligible.
	if _, err := f.UpdateAgent(t.Context(), "a", func(a *store.Agent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var seq uint64 = 1
	syncBig := func(f *Fleet, id string, cpus int, vms ...api.InstanceStatus) {
		seq++
		if _, err := f.Sync(t.Context(), id, api.SyncRequest{
			Generation: 1, Session: "s1", Seq: seq,
			Facts: api.Facts{Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
			State: api.AgentState{
				Accepting: true, Room: api.Resources{CPU: cpus, MemoryMiB: 64 << 10, DiskGiB: 1000}, CPURatio: 1,
				Images: []api.ImageState{{Name: "linux", Phase: "ready"}},
			},
			Instances: vms,
		}); err != nil {
			t.Fatal(err)
		}
	}
	syncBig(f, "a", 36)
	syncBig(f, "z", 6)

	// Verify exponential backoff (1, 2, 4, 8, 15, 15) survives real SQLite close/reopen.
	wantRests := []time.Duration{
		1 * time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		15 * time.Minute,
		15 * time.Minute,
	}
	for idx, want := range wantRests {
		clock = clock.Add(time.Second)
		ins, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
		if err != nil {
			t.Fatal(err)
		}
		if ins.AgentID != "a" {
			t.Fatalf("attempt %d: placed on %s, want a", idx+1, ins.AgentID)
		}
		// Report pre-job failure.
		syncBig(f, "a", 36, api.InstanceStatus{ID: ins.ID, Phase: api.PhaseFailed, Message: fmt.Sprintf("boom %d", idx+1)})
		failedAt := clock
		clock = clock.Add(7 * time.Second)

		// Close and reopen SQLite store + fleet.
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, f = open(false)
		syncBig(f, "a", 36)
		syncBig(f, "z", 6)

		var ma api.Machine
		for _, m := range f.Machines() {
			if m.Name == "a" {
				ma = m
			}
		}
		rem := ma.RestingUntil.Sub(clock)
		wantRem := want - 7*time.Second
		if rem != wantRem || !ma.RestingSince.Equal(failedAt) || ma.RestReason != fmt.Sprintf("boom %d", idx+1) {
			t.Fatalf("attempt %d after restart: rest=(rem=%v since=%v reason=%q), want (%v, %v, boom %d)",
				idx+1, rem, ma.RestingSince, ma.RestReason, wantRem, failedAt, idx+1)
		}

		// While resting, next VM goes to healthy z, not failed a.
		alt, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
		if err != nil || alt.AgentID != "z" {
			t.Fatalf("attempt %d: while a rests, placed on %q (err=%v), want z", idx+1, alt.AgentID, err)
		}
		if err := f.End(t.Context(), alt.ID, "done"); err != nil {
			t.Fatal(err)
		}
		syncBig(f, "z", 6)

		// Advance past expiry; sync so agents remain online and streak continues on next failure without resetting to 1m.
		clock = clock.Add(want)
		syncBig(f, "a", 36)
		syncBig(f, "z", 6)
	}

	// Idle heartbeats must not overwrite or clear persisted rest state.
	// Single resting worker test: VM stays pending until rest expires.
	clock = clock.Add(time.Second)
	f1, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
	if err != nil || f1.AgentID != "a" {
		t.Fatalf("f1 = %+v (err=%v), want on a", f1, err)
	}
	// Launch a sibling VM on a before f1 fails.
	fSib, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
	if err != nil || fSib.AgentID != "a" {
		t.Fatalf("fSib = %+v (err=%v), want on a", fSib, err)
	}
	syncBig(f, "a", 36,
		api.InstanceStatus{ID: f1.ID, Phase: api.PhaseFailed, Message: "batch fail"},
		api.InstanceStatus{ID: fSib.ID, Phase: api.PhaseReady},
	)
	// Restart and fail sibling from the same batch: must not double-count or extend rest.
	prevUntil := f.Agent("a").RestUntil
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, f = open(false)
	syncBig(f, "a", 36, api.InstanceStatus{ID: fSib.ID, Phase: api.PhaseFailed, Message: "sibling fail"})
	if got := f.Agent("a").RestUntil; !got.Equal(prevUntil) {
		t.Fatalf("sibling failure after restart changed RestUntil: %v -> %v", prevUntil, got)
	}

	// Successful job start on a resting worker resets cooldown durably.
	clock = clock.Add(time.Second)
	okVM, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
	if err != nil {
		t.Fatal(err)
	}
	// Place directly on a by simulating an existing sibling VM placed earlier.
	clock = clock.Add(time.Minute)
	if err := f.Update(t.Context(), okVM.ID, func(i *store.Instance) {
		i.AgentID, i.State, i.PlacedAt = "a", api.InstanceAssigned, clock.Add(-20*time.Minute)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Started(t.Context(), okVM.ID, "job-ok"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, f = open(false)
	if row := f.Agent("a"); row.RestFailures != 0 || !row.RestUntil.IsZero() || row.RestReason != "" {
		t.Fatalf("after job start + restart, agent rest = (%d, %v, %q), want cleared",
			row.RestFailures, row.RestUntil, row.RestReason)
	}
	syncBig(f, "a", 36, api.InstanceStatus{ID: okVM.ID, Phase: api.PhaseRunning})
	if err := f.End(t.Context(), okVM.ID, "done"); err != nil {
		t.Fatal(err)
	}
	syncBig(f, "a", 36)

	// Next failure after reset restarts backoff at 1m (not 15m).
	clock = clock.Add(time.Second)
	afterReset, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
	if err != nil || afterReset.AgentID != "a" {
		t.Fatalf("afterReset = %+v (err=%v), want on a", afterReset, err)
	}
	syncBig(f, "a", 36, api.InstanceStatus{ID: afterReset.ID, Phase: api.PhaseFailed, Message: "fresh fail"})
	if got := f.Agent("a").RestUntil.Sub(clock); got != time.Minute {
		t.Fatalf("first failure after reset rested %v, want 1m", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRestStateBackwardClockJumpAndCrashRecovery(t *testing.T) {
	db := storetest.Open(t)
	cfg := Config{
		Sizes: map[string]config.Size{
			"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
	}
	p := newPoolWithDB(t, cfg, db)
	p.add("a", 8, 16)
	p.step(0)

	// Simulate persisted failure from a clock 2 hours ahead of restart clock.
	future := p.clock.Add(2 * time.Hour).UTC()
	if _, err := p.db.UpdateAgent(t.Context(), "a", func(a *store.Agent) error {
		a.RestFailures = 2
		a.RestFailedAt = future
		a.RestUntil = future.Add(2 * time.Minute)
		a.RestReason = "clock skew fail"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.restart(cfg)
	p.step(0)

	// Rest duration must be capped to restDuration(2) = 2m from restart, not 2h2m.
	rem, reason := p.rests("a")
	if rem != 2*time.Minute || reason != "clock skew fail" {
		t.Fatalf("rest after backward clock jump = (%v, %q), want (2m, %q)", rem, reason, "clock skew fail")
	}

	// Pre-restart sibling placed before future failedAt must not double-count.
	sib := &store.Instance{
		ID: "ins_sib", AgentID: "a", Purpose: api.PurposeGitHub, Size: "small",
		Platform:  api.Platform{OS: api.Linux, Arch: api.X64},
		Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 10},
		Image:     "linux", State: api.InstanceReady, CreatedAt: future.Add(-time.Second), PlacedAt: future.Add(-time.Second),
	}
	if err := p.db.PutInstance(t.Context(), sib); err != nil {
		t.Fatal(err)
	}
	p.addLive(sib)
	p.vms["a"][sib.ID] = api.InstanceStatus{ID: sib.ID, Phase: api.PhaseFailed, Message: "old sibling"}
	p.step(0)
	if got := p.Agent("a").RestFailures; got != 2 {
		t.Fatalf("old sibling double-counted after backward clock jump: RestFailures=%d, want 2", got)
	}

	// After rest expires, a brand-new VM placed after restart MUST count as failure #3 (4m).
	p.step(2 * time.Minute)
	fresh := p.launch("small", "s1")
	if p.on(fresh) != "a" {
		t.Fatalf("fresh VM not placed on a after capped rest expired")
	}
	p.sync("a")
	p.fails(fresh)
	p.step(time.Second)
	if gotRem, _ := p.rests("a"); gotRem != 4*time.Minute {
		t.Fatalf("new failure after backward clock jump rested %v, want 4m (streak 3)", gotRem)
	}

	// Recover a rest reset when PutInstance committed a newer StartedAt before a crash.
	started := &store.Instance{
		ID: "ins_started", AgentID: "a", Purpose: api.PurposeGitHub, Size: "small",
		Platform:  api.Platform{OS: api.Linux, Arch: api.X64},
		Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 10},
		Image:     "linux", State: api.InstanceRunning, CreatedAt: p.clock, PlacedAt: p.clock, StartedAt: p.clock.Add(time.Second),
		JobID: "job-recovered",
	}
	if err := p.db.PutInstance(t.Context(), started); err != nil {
		t.Fatal(err)
	}
	p.restart(cfg)
	if r, _ := p.rests("a"); r != 0 {
		t.Fatalf("expected rest cleared on Open from live started instance, got %v", r)
	}
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if row := p.Agent("a"); row.RestFailures != 0 || !row.RestUntil.IsZero() || row.RestReason != "" {
		t.Fatalf("expected recovered rest clear flushed to DB, got (%d, %v, %q)", row.RestFailures, row.RestUntil, row.RestReason)
	}
}

func TestObserveCanceledDuringLoadImageDisks(t *testing.T) {
	db := storetest.Open(t)
	p := newPoolWithDB(t, Config{}, db)
	p.add("a", 8, 16)
	p.step(0)

	// Mark agent incomplete from a previous report (unsynced is already false).
	incompleteState := *p.state["a"]
	incompleteState.Accepting = false
	incompleteState.Reason = "probe failed"
	if _, err := p.Sync(t.Context(), "a", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 2,
		Facts: api.Facts{Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
		State: incompleteState, InventoryIncomplete: true,
	}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	ag := p.agents["a"]
	prevSeen, prevHeard, prevIncomplete := ag.seen, ag.heard, ag.incomplete
	prevFacts, prevState := ag.row.Facts, ag.row.State
	prevSession, prevSeq := ag.session, ag.seq
	prevDBSeq := ag.row.SyncSeq
	prevDBLastSeen := ag.row.LastSeen
	p.mu.Unlock()
	if !prevIncomplete {
		t.Fatal("expected agent to be incomplete before canceled observe")
	}

	// Cancel ctx with imagesDirty=true (and also check an unseen ready digest):
	// observe must return context.Canceled without mutating agent memory or DB.
	for _, tc := range []struct {
		name   string
		dirty  bool
		images []api.ImageState
		seq    uint64
	}{
		{name: "images_dirty", dirty: true, images: []api.ImageState{{Name: "linux", Phase: "ready"}}, seq: 3},
		{name: "unseen_digest", dirty: false, images: []api.ImageState{{Name: "linux", Phase: "ready", Digest: "sha256:new"}}, seq: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.mu.Lock()
			p.imagesDirty = tc.dirty
			p.mu.Unlock()

			nextState := *p.state["a"]
			nextState.Accepting = true
			nextState.Reason = ""
			nextState.Images = tc.images
			nextFacts := api.Facts{Hostname: "changed", Backends: prevFacts.Backends}

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := p.Sync(canceled, "a", api.SyncRequest{
				Generation: 1, Session: "s1", Seq: tc.seq,
				Facts: nextFacts, State: nextState,
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Sync err = %v, want context.Canceled", err)
			}

			p.mu.Lock()
			ag := p.agents["a"]
			gotSeen, gotHeard, gotIncomplete := ag.seen, ag.heard, ag.incomplete
			gotFacts, gotState := ag.row.Facts, ag.row.State
			gotSession, gotSeq := ag.session, ag.seq
			gotDBSeq, gotDBLastSeen := ag.row.SyncSeq, ag.row.LastSeen
			p.mu.Unlock()

			if !gotSeen.Equal(prevSeen) || gotHeard != prevHeard || gotIncomplete != prevIncomplete {
				t.Fatalf("agent flags mutated: seen=%v heard=%v incomplete=%v, want seen=%v heard=%v incomplete=%v",
					gotSeen, gotHeard, gotIncomplete, prevSeen, prevHeard, prevIncomplete)
			}
			if gotFacts.Hostname != prevFacts.Hostname || gotState.Accepting != prevState.Accepting || gotState.Reason != prevState.Reason {
				t.Fatalf("agent facts/state mutated: hostname=%q state=%+v, want hostname=%q state=%+v",
					gotFacts.Hostname, gotState, prevFacts.Hostname, prevState)
			}
			if gotSession != prevSession || gotSeq != prevSeq || gotDBSeq != prevDBSeq || !gotDBLastSeen.Equal(prevDBLastSeen) {
				t.Fatalf("agent session/db mutated: session=%q seq=%d dbSeq=%d dbLastSeen=%v, want session=%q seq=%d dbSeq=%d dbLastSeen=%v",
					gotSession, gotSeq, gotDBSeq, gotDBLastSeen, prevSession, prevSeq, prevDBSeq, prevDBLastSeen)
			}
			if id := p.launch("small", "s1"); p.on(id) != "" {
				t.Fatalf("VM unexpectedly scheduled on canceled incomplete agent: %s", p.on(id))
			} else {
				p.end(id)
			}
		})
	}
}

func TestRestStateRepeatedRestartAfterBackwardClockJump(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(dir, "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Sizes: map[string]config.Size{
			"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		Jobs: config.Jobs{
			MaxDuration: config.Duration(6 * time.Hour),
			BootTimeout: config.Duration(5 * time.Minute),
		},
	}

	clock := time.Now().UTC().Truncate(time.Millisecond)
	open := func(initial bool) (*store.Store, *Fleet) {
		t.Helper()
		var db *store.Store
		var err error
		if initial {
			db, err = store.Open(t.Context(), "", dbPath)
		} else {
			db, err = store.OpenManaged(t.Context(), "", dbPath)
		}
		if err != nil {
			t.Fatal(err)
		}
		f, err := Open(t.Context(), db, box, cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		f.now, f.opened = func() time.Time { return clock }, clock
		return db, f
	}
	var seq uint64
	syncA := func(f *Fleet, vms ...api.InstanceStatus) {
		t.Helper()
		seq++
		if _, err := f.Sync(t.Context(), "a", api.SyncRequest{
			Generation: 1, Session: "s1", Seq: seq,
			Facts: api.Facts{Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
			State: api.AgentState{
				Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 1000}, CPURatio: 1,
				Images: []api.ImageState{{Name: "linux", Phase: "ready"}},
			},
			Instances: vms,
		}); err != nil {
			t.Fatal(err)
		}
	}

	db, f := open(true)
	if err := f.AddAgent(t.Context(), &store.Agent{ID: "a", Name: "a", CreatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	// Persist failure from a clock 2 hours ahead.
	future := clock.Add(2 * time.Hour)
	if _, err := db.UpdateAgent(t.Context(), "a", func(a *store.Agent) error {
		a.RestFailures = 2
		a.RestFailedAt = future
		a.RestUntil = future.Add(2 * time.Minute)
		a.RestReason = "clock skew fail"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Add a pre-restart sibling placed before future failedAt.
	sib := &store.Instance{
		ID: "ins_sib", AgentID: "a", Purpose: api.PurposeGitHub, Size: "small",
		Platform:  api.Platform{OS: api.Linux, Arch: api.X64},
		Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 10},
		Image:     "linux", State: api.InstanceReady, CreatedAt: future.Add(-time.Second), PlacedAt: future.Add(-time.Second),
	}
	if err := db.PutInstance(t.Context(), sib); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// First restart: Tick clamps and persists RestFailedAt and RestUntil,
	// and a pre-restart sibling from before the backward clock jump must not double-count.
	db, f = open(false)
	if err := f.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	row1 := f.Agent("a")
	if !row1.RestFailedAt.Equal(clock) || !row1.RestUntil.Equal(clock.Add(2*time.Minute)) {
		t.Fatalf("first restart did not persist clamped rest: failedAt=%v until=%v (clock=%v)",
			row1.RestFailedAt, row1.RestUntil, clock)
	}
	syncA(f, api.InstanceStatus{ID: sib.ID, Phase: api.PhaseFailed, Message: "old sibling"})
	if got := f.Agent("a").RestFailures; got != 2 {
		t.Fatalf("old sibling double-counted: RestFailures=%d, want 2", got)
	}

	// After capped rest expires, place a fresh VM and restart a second time before it fails.
	clock = clock.Add(2*time.Minute + 10*time.Second)
	syncA(f)
	fresh, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
	if err != nil || fresh.AgentID != "a" {
		t.Fatalf("fresh VM = %+v (err=%v), want placed on a after capped rest expired", fresh, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Second restart: must NOT re-arm the expired cooldown.
	db, f = open(false)
	syncA(f, api.InstanceStatus{ID: fresh.ID, Phase: api.PhaseReady})
	if m := f.Machines()[0]; !m.RestingUntil.IsZero() {
		t.Fatalf("second restart re-armed expired cooldown: RestingUntil=%v (clock=%v)", m.RestingUntil, clock)
	}
	// Failure of fresh VM placed after capped rest expiry MUST count as failure #3 (4m).
	syncA(f, api.InstanceStatus{ID: fresh.ID, Phase: api.PhaseFailed, Message: "fresh fail"})
	if got := f.Agent("a"); got.RestFailures != 3 || got.RestUntil.Sub(clock) != 4*time.Minute {
		t.Fatalf("fresh failure after second restart = (failures=%d rem=%v), want (3, 4m)",
			got.RestFailures, got.RestUntil.Sub(clock))
	}

	// Job start clears ALL rest fields including RestFailedAt so restRestored is false after restart.
	okVM, err := f.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Update(t.Context(), okVM.ID, func(i *store.Instance) {
		i.AgentID, i.State, i.PlacedAt = "a", api.InstanceAssigned, clock
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.Started(t.Context(), okVM.ID, "job-ok"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, f = open(false)
	row3 := f.Agent("a")
	if row3.RestFailures != 0 || !row3.RestFailedAt.IsZero() || !row3.RestUntil.IsZero() || row3.RestReason != "" {
		t.Fatalf("after job start + restart, rest row = %+v, want all zero", row3)
	}
	f.mu.Lock()
	restRestored := f.agents["a"].restRestored
	f.mu.Unlock()
	if restRestored {
		t.Fatal("expected restRestored=false after job start cleared RestFailedAt")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestImageDiskPreUpgradeLiveVMAndMakeRoom(t *testing.T) {
	db := storetest.Open(t)
	now := time.Now().UTC()
	const (
		digest64 = "sha256:old64"
		digest16 = "sha256:new16"
	)
	putTestImage(t, db, "img_old64", "linux", digest64, 64, "rec1", false, now.Add(-time.Minute))
	putTestImage(t, db, "img_new16", "linux", digest16, 16, "rec2", true, time.Time{})

	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		ImageDiskGiB: func(name string) int64 {
			if name == "linux" {
				return 16
			}
			return 0
		},
	}
	p := newPoolWithDB(t, cfg, db)
	p.add("old", 8, 64)
	p.state["old"].Room.DiskGiB = 100
	p.state["old"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: digest64}}
	p.step(0)

	// Simulate upgrading from v0.1.1 with a live VM saved at active 16 GiB on a worker
	// still holding retired digest64 (64 GiB).
	preUpgrade := &store.Instance{
		ID: "ins_preupgrade", AgentID: "old", Purpose: api.PurposeGitHub, Size: "tiny",
		Platform:  api.Platform{OS: api.Linux, Arch: api.X64},
		Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 16},
		Image:     "linux", State: api.InstanceRunning, CreatedAt: p.clock, PlacedAt: p.clock, StartedAt: p.clock,
	}
	if err := p.db.PutInstance(t.Context(), preUpgrade); err != nil {
		t.Fatal(err)
	}
	p.vms["old"][preUpgrade.ID] = api.InstanceStatus{ID: preUpgrade.ID, Phase: api.PhaseRunning}
	p.restart(cfg)
	p.step(0)

	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB for pre-upgrade live VM on digest64 = %d, want 64", got)
	}
	// Second tiny VM (64 GiB on digest64) must not overbook 100 GiB (64+64 > 100).
	second := p.launch("tiny", "s2")
	if p.on(second) != "" {
		t.Fatalf("second VM overbooked pre-upgrade live VM on %s", p.on(second))
	}
	p.end(second)

	// When the pre-upgrade VM is ending, makeRoom releases the full 64 GiB so a waiting job can hold/fit old.
	if err := p.End(t.Context(), preUpgrade.ID, "done"); err != nil {
		t.Fatal(err)
	}
	waiting := &store.Instance{
		ID: "ins_wait", Purpose: api.PurposeGitHub, Size: "tiny",
		Platform:  api.Platform{OS: api.Linux, Arch: api.X64},
		Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 16},
		Image:     "linux", State: api.InstancePending, CreatedAt: p.clock.Add(-holdAfter - time.Second),
	}
	if err := p.db.PutInstance(t.Context(), waiting); err != nil {
		t.Fatal(err)
	}
	p.addLive(waiting)
	p.mu.Lock()
	machines := p.machines()
	hold, err := p.makeRoom(t.Context(), p.clock, machines, waiting,
		map[string][]*store.Instance{"old": {p.live[preUpgrade.ID]}},
		map[string][]*store.Instance{},
	)
	p.mu.Unlock()
	if err != nil || hold == nil || hold.ID != "old" {
		t.Fatalf("makeRoom = (%+v, err=%v), want hold on old after releasing 64 GiB", hold, err)
	}

	// Blocked reports real Room.DiskGiB = 0 and need = 64 (not -1 sentinel).
	p.state["old"].Room.DiskGiB = 0
	p.step(time.Second)
	verdicts, never := p.Blocked("tiny", nil)
	if never || len(verdicts) != 1 || verdicts[0].Reason != "has 0 GiB of disk for jobs, 64 needed" {
		t.Fatalf("Blocked(tiny) at 0 GiB = (%+v, never=%v), want exact 0 vs 64 verdict", verdicts, never)
	}
}

func TestUnknownDigestsPrunedOnLoadImageDisks(t *testing.T) {
	db := storetest.Open(t)
	p := newPoolWithDB(t, Config{}, db)
	p.add("a", 8, 16)
	p.state["a"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: "sha256:d1"}}
	p.step(0)

	p.mu.Lock()
	if !p.unknownDigests[[2]string{"linux", "sha256:d1"}] {
		p.mu.Unlock()
		t.Fatal("expected sha256:d1 in unknownDigests")
	}
	p.mu.Unlock()

	// Drop d1 and report d2: loadImageDisks runs for d2 and prunes stale d1.
	p.state["a"].Images = []api.ImageState{{Name: "linux", Phase: "ready", Digest: "sha256:d2"}}
	p.step(time.Second)

	p.mu.Lock()
	hasD1 := p.unknownDigests[[2]string{"linux", "sha256:d1"}]
	hasD2 := p.unknownDigests[[2]string{"linux", "sha256:d2"}]
	p.mu.Unlock()
	if hasD1 || !hasD2 {
		t.Fatalf("unknownDigests = (d1=%v, d2=%v), want (false, true)", hasD1, hasD2)
	}
}
