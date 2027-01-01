package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

func startStopServer(t *testing.T, dataDir string, edit ...func(*config.Server)) (*testServer, func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{DataDir: dataDir, Listen: l.Addr().String(), UI: config.UI{Listen: "off"}}
	for _, e := range edit {
		e(&cfg)
	}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	var out io.Writer = io.Discard
	if testing.Verbose() {
		out = t.Output()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := New(ctx, cfg, slog.New(slog.NewTextHandler(out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.listener = l
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("server: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	select {
	case addr := <-s.Addr:
		return &testServer{Server: s, t: t, base: "https://" + addr}, stop
	case err := <-done:
		done <- err
		t.Fatalf("the server ended: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not start")
	}
	return nil, stop
}

func readImagesWorkKV(t *testing.T, s *testServer) map[string]imagesWork {
	t.Helper()
	raw, err := s.db.Get(t.Context(), imagesKey)
	if err != nil {
		t.Fatalf("get images kv: %v", err)
	}
	var out map[string]imagesWork
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal images kv: %v (%s)", err, raw)
	}
	return out
}

func TestImagesManualActivateAtomicallyCancelsWork(t *testing.T) {
	t.Run("persists activation and cancellation together across restart", func(t *testing.T) {
		dataDir := t.TempDir()
		s1, stop1 := startStopServer(t, dataDir)
		one := s1.imagesAgent("one", "qemu", imagesLinux)
		oneID := one.id()
		order := one.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected automatic build to start")
		}
		if kv := readImagesWorkKV(t, s1); kv["linux-x64"].ID != order.ID || kv["linux-x64"].Machine != oneID {
			t.Fatalf("unexpected kv before activate: %+v", kv)
		}

		// Import a manual image and make it activatable while the auto build is in flight.
		own := imagesManifest("linux-x64", imagesLinux, "c")
		imported, err := one.report(api.ImageBuiltRequest{Manifest: own})
		if err != nil {
			t.Fatal(err)
		}
		one.has("linux-x64", own.Digest)

		// Also have the old auto build reported and stored before activation.
		autoMan := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := one.report(api.ImageBuiltRequest{Build: order.ID, Manifest: autoMan}); err != nil {
			t.Fatal(err)
		}

		s1.images.mu.Lock()
		b := s1.images.build(imported.ID)
		if b == nil || b.Recipe != "" {
			s1.images.mu.Unlock()
			t.Fatalf("expected manual image %+v", b)
		}
		if err := s1.images.use(t.Context(), s1.Server, b, true); err != nil {
			s1.images.mu.Unlock()
			t.Fatal(err)
		}
		s1.images.mu.Unlock()

		// Both active image and cleared work must already be durably committed.
		kv := readImagesWorkKV(t, s1)
		if kv["linux-x64"].ID != "" || kv["linux-x64"].Machine != "" {
			t.Fatalf("work KV was not cleared atomically: %+v", kv["linux-x64"])
		}
		stop1()

		// Simulate a crash immediately before prune by opening the DB directly and
		// re-inserting the unactivated auto build row (without touching kv["images"]).
		db, err := store.Open(t.Context(), "", dataDir+"/"+store.File)
		if err != nil {
			t.Fatal(err)
		}
		staleAuto := &store.Image{
			ID: order.ID, Name: "linux-x64", Platform: imagesLinux,
			Digest: autoMan.Digest, Size: autoMan.Size, Recipe: "stale-recipe",
			BuiltOn: "one", CreatedAt: time.Now().UTC(),
		}
		if err := db.PutImage(t.Context(), staleAuto); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.PutInventory(t.Context(), oneID, api.InventoryRequest{
			Full:  true,
			Blobs: []api.BlobState{{Digest: autoMan.Digest, Size: autoMan.Size, Tier: "ssd"}},
		}); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		// Restart a real server on the same data directory.
		s2, stop2 := startStopServer(t, dataDir)
		defer stop2()

		s2.images.mu.Lock()
		active := s2.images.active("linux-x64")
		w := *s2.images.task("linux-x64")
		busy := s2.images.busy(oneID)
		s2.images.mu.Unlock()
		if active == nil || active.ID != imported.ID || active.Digest != own.Digest {
			t.Fatalf("manual image lost after restart: %+v", active)
		}
		if w.ID != "" || w.Machine != "" {
			t.Fatalf("stale build resurrected after restart: %+v", w)
		}
		if busy {
			t.Fatal("builder should not be busy after restart")
		}
	})

	t.Run("HTTP activate cancels work and rejects late auto report after restart", func(t *testing.T) {
		dataDir := t.TempDir()
		s1, stop1 := startStopServer(t, dataDir)
		one := s1.imagesAgent("one", "qemu", imagesLinux)
		oneID := one.id()
		order := one.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected automatic build to start")
		}
		own := imagesManifest("linux-x64", imagesLinux, "d")
		imported, err := one.report(api.ImageBuiltRequest{Manifest: own})
		if err != nil {
			t.Fatal(err)
		}
		one.has("linux-x64", own.Digest)

		if _, err := s1.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/api/v1/images/"+imported.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}
		kv := readImagesWorkKV(t, s1)
		if kv["linux-x64"].ID != "" || kv["linux-x64"].Machine != "" {
			t.Fatalf("work KV not cleared: %+v", kv["linux-x64"])
		}
		stop1()

		s2, stop2 := startStopServer(t, dataDir)
		defer stop2()

		s2.images.mu.Lock()
		active := s2.images.active("linux-x64")
		w := *s2.images.task("linux-x64")
		agentRow, err := s2.db.Agent(t.Context(), oneID)
		if err != nil {
			s2.images.mu.Unlock()
			t.Fatal(err)
		}
		_, reportErr := s2.images.reported(t.Context(), s2.Server, agentRow, api.ImageBuiltRequest{
			Build:    order.ID,
			Manifest: imagesManifest("linux-x64", imagesLinux, "e"),
		})
		s2.images.mu.Unlock()

		if active == nil || active.ID != imported.ID || active.Digest != own.Digest {
			t.Fatalf("active after restart = %+v", active)
		}
		if w.ID != "" || w.Machine != "" {
			t.Fatalf("work after restart = %+v", w)
		}
		if !httpjson.IsCode(reportErr, api.CodeConflict) {
			t.Fatalf("late report for cancelled build = %v, want conflict", reportErr)
		}
	})

	t.Run("reconciles pre-existing stale un-asked work for manual image on restart", func(t *testing.T) {
		dataDir := t.TempDir()
		s1, stop1 := startStopServer(t, dataDir)
		one := s1.imagesAgent("one", "qemu", imagesLinux)
		oneID := one.id()
		own := imagesManifest("linux-x64", imagesLinux, "f")
		imported, err := one.report(api.ImageBuiltRequest{Manifest: own})
		if err != nil {
			t.Fatal(err)
		}
		one.has("linux-x64", own.Digest)
		if _, err := s1.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/api/v1/images/"+imported.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}
		stop1()

		// Inject stale un-asked work into kv["images"] as if an older version crashed
		// between ActivateImage and db.Set.
		db, err := store.Open(t.Context(), "", dataDir+"/"+store.File)
		if err != nil {
			t.Fatal(err)
		}
		stale, err := json.Marshal(map[string]imagesWork{
			"linux-x64": {ID: "img-stale", Recipe: "old", Machine: oneID, Started: time.Now().UTC()},
		})
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Set(t.Context(), imagesKey, stale); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		s2, stop2 := startStopServer(t, dataDir)
		defer stop2()

		s2.images.mu.Lock()
		w := *s2.images.task("linux-x64")
		busy := s2.images.busy(oneID)
		s2.images.mu.Unlock()
		if w.ID != "" || w.Machine != "" {
			t.Fatalf("stale un-asked work survived restart: %+v", w)
		}
		if kv := readImagesWorkKV(t, s2); kv["linux-x64"].ID != "" || kv["linux-x64"].Machine != "" {
			t.Fatalf("cleaned work was not persisted: %+v", kv["linux-x64"])
		}
		if busy {
			t.Fatal("builder stuck busy after reconciling stale work")
		}
	})

	t.Run("preserves admin-requested build on manual image across restart", func(t *testing.T) {
		dataDir := t.TempDir()
		s1, stop1 := startStopServer(t, dataDir)
		one := s1.imagesAgent("one", "qemu", imagesLinux)
		oneID := one.id()
		own := imagesManifest("linux-x64", imagesLinux, "7")
		imported, err := one.report(api.ImageBuiltRequest{Manifest: own})
		if err != nil {
			t.Fatal(err)
		}
		one.has("linux-x64", own.Digest)
		admin := s1.person(api.RoleAdmin)
		if _, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/"+imported.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		order := one.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected admin-requested build to start")
		}
		stop1()

		s2, stop2 := startStopServer(t, dataDir)
		defer stop2()

		s2.images.mu.Lock()
		w := *s2.images.task("linux-x64")
		s2.images.mu.Unlock()
		if w.ID != order.ID || !w.Asked || w.Machine != oneID {
			t.Fatalf("admin-requested build lost on restart: %+v", w)
		}
	})

	t.Run("failed atomic activation does not mutate in-memory work", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		order := one.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected build order")
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s.images.mu.Lock()
		savedBefore := slices.Clone(s.images.saved)
		err := s.images.use(ctx, s.Server, &store.Image{ID: "nonexistent", Name: "linux-x64"}, true)
		workAfter := *s.images.task("linux-x64")
		savedAfter := slices.Clone(s.images.saved)
		s.images.mu.Unlock()
		if err == nil {
			t.Fatal("expected error with canceled context")
		}
		if workAfter.ID != order.ID || workAfter.Machine != one.id() {
			t.Fatalf("in-memory work mutated on failed activation: %+v", workAfter)
		}
		if !slices.Equal(savedBefore, savedAfter) {
			t.Fatalf("saved bytes mutated on failed activation: %s vs %s", savedBefore, savedAfter)
		}
	})
}

func TestImagesFollowAtomicallyClearsWork(t *testing.T) {
	dataDir := t.TempDir()
	s1, stop1 := startStopServer(t, dataDir)
	one := s1.imagesAgent("one", "qemu", imagesLinux)
	oneID := one.id()
	order := one.spec("linux-x64").Build
	if order == nil {
		t.Fatal("expected build order")
	}
	man := imagesManifest("linux-x64", imagesLinux, "8")
	if _, err := one.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
		t.Fatal(err)
	}
	one.state.Images = []api.ImageState{{Name: "linux-x64", Digest: man.Digest, Phase: "ready"}}
	one.sync()
	s1.step()

	// Immediately after the single step(), the image must be active, the spec
	// must NOT carry stale build/built info, and kv["images"] must be cleared.
	spec := one.sync().Settings.Images
	i := slices.IndexFunc(spec, func(img api.ImageSpec) bool { return img.Name == "linux-x64" })
	if i < 0 || spec[i].Build != nil || spec[i].Digest != man.Digest {
		t.Fatalf("spec after follow = %+v", spec)
	}
	if kv := readImagesWorkKV(t, s1); kv["linux-x64"].ID != "" || kv["linux-x64"].Machine != "" {
		t.Fatalf("work KV not cleared after follow: %+v", kv["linux-x64"])
	}
	stop1()

	s2, stop2 := startStopServer(t, dataDir)
	defer stop2()

	s2.images.mu.Lock()
	active := s2.images.active("linux-x64")
	busy := s2.images.busy(oneID)
	s2.images.mu.Unlock()
	if active == nil || active.Digest != man.Digest {
		t.Fatalf("active image after restart = %+v", active)
	}
	if busy {
		t.Fatal("builder stuck busy after restart")
	}
}

func TestImagesSizesChangeDropsStaleWork(t *testing.T) {
	linuxARM := api.Platform{OS: api.Linux, Arch: api.ARM64}
	dataDir := t.TempDir()
	x64Sizes := func(c *config.Server) {
		c.Sizes = map[string]config.Size{"my-x64": {OS: api.Linux, Arch: api.X64}}
	}
	arm64Sizes := func(c *config.Server) {
		c.Sizes = map[string]config.Size{"my-arm64": {OS: api.Linux, Arch: api.ARM64}}
	}

	s1, stop1 := startStopServer(t, dataDir, x64Sizes)
	one := s1.imagesAgent("one", "qemu", imagesLinux, linuxARM)
	oneID := one.id()

	// Finish one linux-x64 build so a completed image exists in DB.
	firstOrder := one.spec("linux-x64").Build
	if firstOrder == nil {
		t.Fatal("expected first linux-x64 build")
	}
	doneMan := imagesManifest("linux-x64", imagesLinux, "1")
	if _, err := one.report(api.ImageBuiltRequest{Build: firstOrder.ID, Manifest: doneMan}); err != nil {
		t.Fatal(err)
	}
	one.has("linux-x64", doneMan.Digest)

	// Start a second linux-x64 build so builder one is busy.
	if _, err := s1.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/api/v1/images/linux-x64/build", nil, nil); err != nil {
		t.Fatal(err)
	}
	staleOrder := one.spec("linux-x64").Build
	if staleOrder == nil || staleOrder.ID == firstOrder.ID {
		t.Fatalf("expected second linux-x64 build, got %+v", staleOrder)
	}
	s1.images.mu.Lock()
	wasBusy := s1.images.busy(oneID)
	s1.images.mu.Unlock()
	if !wasBusy {
		t.Fatal("expected builder one to be busy")
	}
	stop1()

	// Restart with sizes changed to only use linux-arm64; built-in linux-x64
	// remains in cfg.Images.
	s2, stop2 := startStopServer(t, dataDir, arm64Sizes)
	if _, stillBuiltin := s2.cfg.Images["linux-x64"]; !stillBuiltin {
		t.Fatal("test precondition failed: linux-x64 should remain in cfg.Images")
	}

	// Stale linux-x64 work must be dropped AND persisted.
	if kv := readImagesWorkKV(t, s2); kv["linux-x64"].ID != "" || kv["linux-x64"].Machine != "" {
		t.Fatalf("stale linux-x64 work persisted in KV: %+v", kv)
	} else if _, exists := kv["linux-x64"]; exists {
		t.Fatalf("stale linux-x64 entry remained in KV: %+v", kv)
	}

	// Builder one must no longer be busy and must be eligible to build linux-arm64.
	s2.images.mu.Lock()
	busy := s2.images.busy(oneID)
	chosen := s2.images.choose([]api.Machine{{
		ID:     oneID,
		Name:   "one",
		Online: true,
		Facts:  one.facts,
		State:  api.AgentState{Accepting: true, Room: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}},
	}}, s2.cfg.Images["linux-arm64"], "", time.Now().UTC())
	agentRow, err := s2.db.Agent(t.Context(), oneID)
	if err != nil {
		s2.images.mu.Unlock()
		t.Fatal(err)
	}
	_, lateErr := s2.images.reported(t.Context(), s2.Server, agentRow, api.ImageBuiltRequest{
		Build:    staleOrder.ID,
		Manifest: imagesManifest("linux-x64", imagesLinux, "2"),
	})
	s2.images.mu.Unlock()
	if busy {
		t.Fatal("builder one remained busy after sizes change restart")
	}
	if chosen == nil || chosen.ID != oneID {
		t.Fatalf("builder one was not eligible to build linux-arm64: %+v", chosen)
	}
	if !httpjson.IsCode(lateErr, api.CodeConflict) {
		t.Fatalf("late report for dropped build = %v, want conflict", lateErr)
	}

	// Completed linux-x64 image and its digest must be preserved.
	rows, err := s2.db.Images(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rows, func(i *store.Image) bool { return i.Name == "linux-x64" && i.Digest == doneMan.Digest && i.Active }) {
		t.Fatalf("completed linux-x64 image was not preserved: %+v", rows)
	}
	if !slices.Contains(s2.images.digests(), doneMan.Digest) {
		t.Fatalf("completed linux-x64 digest dropped from protection list: %v", s2.images.digests())
	}
	stop2()

	// Re-adding linux-x64 to sizes on a subsequent restart must NOT resurrect the stale work.
	s3, stop3 := startStopServer(t, dataDir, x64Sizes)
	defer stop3()
	s3.images.mu.Lock()
	w := *s3.images.task("linux-x64")
	s3.images.mu.Unlock()
	if w.ID == staleOrder.ID {
		t.Fatalf("stale build resurrected after re-adding size: %+v", w)
	}
}

func TestImagesSizesChangeDropsStaleMacWork(t *testing.T) {
	dataDir := t.TempDir()
	s1, stop1 := startStopServer(t, dataDir, func(c *config.Server) {
		c.Sizes = map[string]config.Size{"my-mac": {OS: api.MacOS, Arch: api.ARM64}}
	})
	mac := s1.imagesAgent("mac", "tart", imagesMac)
	if mac.spec("macos-arm64").Build == nil {
		t.Fatal("expected macos-arm64 build")
	}
	stop1()

	s2, stop2 := startStopServer(t, dataDir, func(c *config.Server) {
		c.Sizes = map[string]config.Size{"my-linux": {OS: api.Linux, Arch: api.X64}}
	})
	defer stop2()
	if _, exists := readImagesWorkKV(t, s2)["macos-arm64"]; exists {
		t.Fatalf("stale macos-arm64 work persisted in KV: %+v", readImagesWorkKV(t, s2))
	}
}
