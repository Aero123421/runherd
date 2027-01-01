package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

var buildRoom = api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64}

func (m *imagesAgent) setMode(mode string, room api.Resources) {
	m.s.t.Helper()
	m.state.Mode = mode
	m.state.Room = room
	m.settings()
}

func (s *testServer) unservedAt(name string) time.Time {
	s.images.mu.Lock()
	defer s.images.mu.Unlock()
	return s.images.unserved[name]
}

func (s *testServer) lostAt(name string) time.Time {
	s.images.mu.Lock()
	defer s.images.mu.Unlock()
	return s.images.lost[name]
}

func (s *testServer) ageUnserved(name string, d time.Duration) {
	s.t.Helper()
	s.images.mu.Lock()
	if s.images.unserved[name].IsZero() {
		s.images.mu.Unlock()
		s.t.Fatalf("expected %s to be marked unserved", name)
	}
	s.images.unserved[name] = s.images.unserved[name].Add(-d)
	s.images.mu.Unlock()
	s.step()
}

func (s *testServer) clearWork(name string) {
	s.t.Helper()
	s.images.mu.Lock()
	*s.images.task(name) = imagesWork{}
	s.images.mu.Unlock()
	s.step()
}

func (s *testServer) problemBySubject(subject string) (api.Problem, bool) {
	for _, p := range s.images.problems(s.Server) {
		if p.Subject == subject {
			return p, true
		}
	}
	return api.Problem{}, false
}

func TestImagesSharedVsDedicatedPriority(t *testing.T) {
	t.Run("dedicated beats idle qemu peer-capable shared", func(t *testing.T) {
		s := startServer(t)
		shared := s.imagesAgent("workstation", "qemu", imagesLinux)
		shared.setMode("shared", buildRoom)
		dedicated := s.imagesAgent("builder", "tart", imagesLinux)
		dedicated.facts.PeerURL = ""
		dedicated.setMode("dedicated", buildRoom)
		// Even while the dedicated builder has a job running, lacks a PeerURL, and
		// uses a non-QEMU backend, it must win over an idle shared workstation.
		s.images.mu.Lock()
		// Ensure neither machine is excluded for already building an image.
		s.images.work = map[string]*imagesWork{}
		able := s.fleet.Machines()
		for i := range able {
			if able[i].Name == "builder" {
				able[i].Instances = 1
			}
		}
		got := s.images.choose(able, s.cfg.Images["linux-x64"], "", time.Now().UTC())
		s.images.mu.Unlock()
		if got == nil || got.Name != "builder" {
			t.Fatalf("choose = %v, want builder", got)
		}
	})

	t.Run("schedule beats shared", func(t *testing.T) {
		s := startServer(t)
		shared := s.imagesAgent("workstation", "qemu", imagesLinux)
		shared.setMode("shared", buildRoom)
		sched := s.imagesAgent("nightly", "tart", imagesLinux)
		sched.setMode("schedule", buildRoom)
		s.clearWork("linux-x64")
		if got, _ := imagesBuilder(t, shared, sched); got != sched {
			t.Fatalf("builder = %s, want nightly", got.name)
		}
	})

	t.Run("single machine shared setup remains useful", func(t *testing.T) {
		s := startServer(t)
		shared := s.imagesAgent("laptop", "qemu", imagesLinux)
		shared.setMode("shared", buildRoom)
		if got := shared.spec("linux-x64").Build; got == nil {
			t.Fatal("single shared workstation should build when it is the only eligible machine")
		}
	})

	t.Run("explicit builder labels override mode priority", func(t *testing.T) {
		s := startServer(t, func(c *config.Server) {
			c.Images = map[string]config.Image{"linux-x64": {Builders: map[string]string{"role": "builder"}}}
		})
		dedicated := s.imagesAgent("dedicated", "qemu", imagesLinux)
		dedicated.setMode("dedicated", buildRoom)
		shared := s.imagesAgent("shared", "qemu", imagesLinux)
		if _, err := s.fleet.UpdateAgent(t.Context(), shared.id(), func(a *store.Agent) error {
			a.Labels = map[string]string{"role": "builder"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		shared.setMode("shared", buildRoom)
		if got, _ := imagesBuilder(t, dedicated, shared); got != shared {
			t.Fatalf("builder = %s, want labeled shared", got.name)
		}
	})

	t.Run("resource, drain, failed-builder, and resting constraints still apply", func(t *testing.T) {
		now := time.Now().UTC()
		base := func(id, mode, peer string, room api.Resources) api.Machine {
			return api.Machine{
				ID: id, Name: id, Online: true,
				Facts: api.Facts{PeerURL: peer, Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{imagesLinux}}}},
				State: api.AgentState{Mode: mode, Accepting: true, Room: room},
			}
		}
		s := startServer(t)
		img := s.cfg.Images["linux-x64"]
		cases := []struct {
			name string
			able []api.Machine
			fail string
			want string
		}{
			{
				name: "too small dedicated loses to capable shared",
				able: []api.Machine{
					base("small-ded", "dedicated", "https://a:7471", api.Resources{CPU: 1, MemoryMiB: 4 << 10}),
					base("ok-shared", "shared", "https://b:7471", buildRoom),
				},
				want: "ok-shared",
			},
			{
				name: "drained dedicated loses to shared",
				able: []api.Machine{
					func() api.Machine {
						m := base("drained-ded", "dedicated", "https://a:7471", buildRoom)
						m.Drained = true
						return m
					}(),
					base("ok-shared", "shared", "https://b:7471", buildRoom),
				},
				want: "ok-shared",
			},
			{
				name: "failed dedicated loses to healthy shared",
				able: []api.Machine{
					base("failed-ded", "dedicated", "https://a:7471", buildRoom),
					base("ok-shared", "shared", "https://b:7471", buildRoom),
				},
				fail: "failed-ded",
				want: "ok-shared",
			},
			{
				name: "resting dedicated loses to healthy shared",
				able: []api.Machine{
					func() api.Machine {
						m := base("rest-ded", "dedicated", "https://a:7471", buildRoom)
						m.RestingUntil = now.Add(time.Minute)
						return m
					}(),
					base("ok-shared", "shared", "https://b:7471", buildRoom),
				},
				want: "ok-shared",
			},
			{
				name: "slash-only PeerURL loses to usable PeerURL among dedicated",
				able: []api.Machine{
					base("slash-ded", "dedicated", "/", buildRoom),
					base("ok-ded", "dedicated", "https://b:7471", buildRoom),
				},
				want: "ok-ded",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s.images.mu.Lock()
				got := s.images.choose(tc.able, img, tc.fail, now)
				s.images.mu.Unlock()
				if got == nil || got.ID != tc.want {
					t.Fatalf("choose = %v, want %s", got, tc.want)
				}
			})
		}
	})
}

func TestImagesUnservedReappearanceAndRebuild(t *testing.T) {
	s := startServer(t)
	one := s.imagesAgent("one", "qemu", imagesLinux)
	one.setMode("dedicated", buildRoom)
	two := s.imagesAgent("two", "qemu", imagesLinux)
	two.setMode("dedicated", buildRoom)

	// Build active image on one.
	b, _ := imagesBuilder(t, one, two)
	order := b.spec("linux-x64").Build
	man := imagesManifest("linux-x64", imagesLinux, "a")
	if _, err := b.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
		t.Fatal(err)
	}
	b.has("linux-x64", man.Digest)
	other := two
	if b == two {
		other = one
	}

	// Holder loses PeerURL (slash-only) while other online machine lacks the digest.
	origURL := b.facts.PeerURL
	b.facts.PeerURL = "/"
	b.settings()
	if got := other.spec("linux-x64"); len(got.Sources) != 0 {
		t.Fatalf("sources = %+v, want none", got.Sources)
	}
	if !s.lostAt("linux-x64").IsZero() {
		t.Fatalf("lost = %v, want zero while online holder exists", s.lostAt("linux-x64"))
	}
	if s.unservedAt("linux-x64").IsZero() {
		t.Fatal("expected unserved timer to start when all online holders lack a usable PeerURL")
	}
	// During grace window: no rebuild, no problem.
	s.ageUnserved("linux-x64", 5*time.Minute)
	if b.spec("linux-x64").Build != nil || other.spec("linux-x64").Build != nil {
		t.Fatal("unexpected rebuild during unserved grace window")
	}
	if _, ok := s.problemBySubject("linux-x64"); ok {
		t.Fatal("unexpected problem during unserved grace window")
	}

	// Reappearance before grace expires clears unserved and restores sources without rebuilding.
	b.facts.PeerURL = origURL
	b.settings()
	if !s.unservedAt("linux-x64").IsZero() {
		t.Fatalf("unserved = %v, want zero after usable PeerURL returns", s.unservedAt("linux-x64"))
	}
	if got := other.spec("linux-x64"); len(got.Sources) != 1 || got.Sources[0].Agent != b.id() {
		t.Fatalf("sources = %+v, want %s", got.Sources, b.name)
	}

	// Remove holder's PeerURL again and let the grace window expire: rebuild must go to
	// the peer-capable eligible dedicated builder (other), even if busy, not the URL-less idle holder (b).
	b.facts.PeerURL = ""
	b.settings()
	s.images.mu.Lock()
	able := s.fleet.Machines()
	for i := range able {
		if able[i].ID == other.id() {
			able[i].Instances = 1
		}
	}
	picked := s.images.chooseFor(able, s.cfg.Images["linux-x64"], "", time.Now().UTC(), true)
	s.images.mu.Unlock()
	if picked == nil || picked.ID != other.id() {
		t.Fatalf("chooseFor(needPeer) = %v, want busy peer-capable %s", picked, other.name)
	}
	s.ageUnserved("linux-x64", imagesLostTime+time.Second)
	if got := b.spec("linux-x64").Build; got != nil {
		t.Fatalf("URL-less holder %s should not be chosen to rebuild: %+v", b.name, got)
	}
	rebuild := other.spec("linux-x64").Build
	if rebuild == nil {
		t.Fatalf("expected peer-capable builder %s to start rebuild", other.name)
	}
	// Once the peer-capable builder finishes, unserved clears and the old holder gets sources.
	man2 := imagesManifest("linux-x64", imagesLinux, "b")
	if _, err := other.report(api.ImageBuiltRequest{Build: rebuild.ID, Manifest: man2}); err != nil {
		t.Fatal(err)
	}
	other.has("linux-x64", man2.Digest)
	if !s.unservedAt("linux-x64").IsZero() {
		t.Fatalf("unserved = %v, want zero after peer-capable rebuild completes", s.unservedAt("linux-x64"))
	}
	if got := b.spec("linux-x64"); got.Digest != man2.Digest || len(got.Sources) != 1 || got.Sources[0].Agent != other.id() {
		t.Fatalf("old holder should fetch new build from %s, got %+v", other.name, got)
	}
}

func TestImagesUnservedNoFutileRebuildAndFeedback(t *testing.T) {
	t.Run("no machine can serve peers", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.facts.PeerURL = ""
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.facts.PeerURL = "/"
		two.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, one, two)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := b.report(api.ImageBuiltRequest{Build: b.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		b.has("linux-x64", man.Digest)
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		if one.spec("linux-x64").Build != nil || two.spec("linux-x64").Build != nil {
			t.Fatal("must not start futile rebuild loop when no machine has a usable PeerURL")
		}
		prob, ok := s.problemBySubject("linux-x64")
		if !ok || !strings.Contains(prob.Message, "no usable peer URL") || !strings.Contains(prob.Fix, "peer.listen") {
			t.Fatalf("problem = %+v (ok=%v), want actionable peer URL feedback", prob, ok)
		}

		// Reappearance after problem clears both unserved and problem.
		b.facts.PeerURL = "https://" + b.name + ":7471"
		b.settings()
		if !s.unservedAt("linux-x64").IsZero() {
			t.Fatal("expected unserved to clear once usable PeerURL returns")
		}
		if prob, ok := s.problemBySubject("linux-x64"); ok {
			t.Fatalf("expected problem to clear after reappearance, got %+v", prob)
		}
	})

	t.Run("manually imported image on linux does not rebuild", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.facts.PeerURL = ""
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.setMode("dedicated", buildRoom)

		own := imagesManifest("linux-x64", imagesLinux, "c")
		got, err := one.report(api.ImageBuiltRequest{Manifest: own})
		if err != nil {
			t.Fatal(err)
		}
		one.has("linux-x64", own.Digest)
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/"+got.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		if one.spec("linux-x64").Build != nil || two.spec("linux-x64").Build != nil {
			t.Fatal("manually imported image must not trigger automatic rebuild")
		}
		prob, ok := s.problemBySubject("linux-x64")
		if !ok || !strings.Contains(prob.Message, "no usable peer URL") || !strings.Contains(prob.Fix, "image build linux-x64") {
			t.Fatalf("problem = %+v (ok=%v), want manual import peer URL feedback", prob, ok)
		}
	})

	t.Run("eligible dedicated without peer URL blocks shared takeover", func(t *testing.T) {
		s := startServer(t)
		ded := s.imagesAgent("ded", "qemu", imagesLinux)
		ded.facts.PeerURL = ""
		ded.setMode("dedicated", buildRoom)
		shared := s.imagesAgent("shared", "qemu", imagesLinux)
		shared.setMode("shared", buildRoom)

		order := ded.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected dedicated builder to be chosen")
		}
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := ded.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		ded.has("linux-x64", man.Digest)
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		if ded.spec("linux-x64").Build != nil || shared.spec("linux-x64").Build != nil {
			t.Fatal("must neither rebuild on URL-less dedicated nor hand build to shared workstation")
		}
		prob, ok := s.problemBySubject("linux-x64")
		if !ok || !strings.Contains(prob.Message, "shared workstations") || !strings.Contains(prob.Fix, "peer.listen") {
			t.Fatalf("problem = %+v (ok=%v), want dedicated peer URL feedback", prob, ok)
		}
	})

	t.Run("non-buildable OS image does not suggest image build", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "hyperv", imagesWindows)
		one.facts.PeerURL = ""
		one.settings()
		two := s.imagesAgent("two", "hyperv", imagesWindows)
		two.settings()

		man := imagesManifest("windows-x64", imagesWindows, "d")
		got, err := one.report(api.ImageBuiltRequest{Manifest: man})
		if err != nil {
			t.Fatal(err)
		}
		one.has("windows-x64", man.Digest)
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/"+got.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}
		s.ageUnserved("windows-x64", imagesLostTime+time.Second)

		prob, ok := s.problemBySubject("windows-x64")
		if !ok || !strings.Contains(prob.Message, "no usable peer URL") || strings.Contains(prob.Fix, "image build") {
			t.Fatalf("problem = %+v (ok=%v), want Windows peer URL feedback without image build", prob, ok)
		}
	})

	t.Run("backoff on eligible peer builder suppresses unserved no-rebuild message", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, one, two)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := b.report(api.ImageBuiltRequest{Build: b.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		b.has("linux-x64", man.Digest)
		other := two
		if b == two {
			other = one
		}
		b.facts.PeerURL = ""
		b.settings()
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)
		order := other.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected peer-capable builder to rebuild")
		}
		if _, err := other.report(api.ImageBuiltRequest{Build: order.ID, Error: "transient"}); err != nil {
			t.Fatal(err)
		}
		s.step()
		if prob, ok := s.problemBySubject("linux-x64"); !ok || !strings.Contains(prob.Message, "failed") || strings.Contains(prob.Message, "no usable peer URL") {
			t.Fatalf("expected failure backoff problem instead of unserved no-rebuild, got %+v (ok=%v)", prob, ok)
		}
	})

	t.Run("inventory-only URL-less holder transitions cleanly with lost", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, one, two)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := b.report(api.ImageBuiltRequest{Build: b.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		b.has("linux-x64", man.Digest)

		// Move copy to inventory only and remove PeerURL.
		if err := s.db.PutInventory(t.Context(), b.id(), api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: man.Digest, Size: 100, Tier: "ssd"}}}); err != nil {
			t.Fatal(err)
		}
		b.state.Images = nil
		b.facts.PeerURL = ""
		b.settings()
		if !s.lostAt("linux-x64").IsZero() || s.unservedAt("linux-x64").IsZero() {
			t.Fatalf("lost=%v unserved=%v, want lost=zero unserved!=zero", s.lostAt("linux-x64"), s.unservedAt("linux-x64"))
		}

		// When inventory copy disappears too, state switches from unserved to lost.
		if err := s.db.PutInventory(t.Context(), b.id(), api.InventoryRequest{Full: true}); err != nil {
			t.Fatal(err)
		}
		s.step()
		if !s.unservedAt("linux-x64").IsZero() || s.lostAt("linux-x64").IsZero() {
			t.Fatalf("lost=%v unserved=%v, want lost!=zero unserved=zero", s.lostAt("linux-x64"), s.unservedAt("linux-x64"))
		}
		if prob, ok := s.problemBySubject("linux-x64"); ok && strings.Contains(prob.Message, "no usable peer URL") {
			t.Fatalf("unexpected unserved problem once holder vanished: %+v", prob)
		}

		// Another machine coming online with the digest and a usable PeerURL clears lost.
		other := two
		if b == two {
			other = one
		}
		other.has("linux-x64", man.Digest)
		if !s.lostAt("linux-x64").IsZero() || !s.unservedAt("linux-x64").IsZero() {
			t.Fatalf("lost=%v unserved=%v, want both zero", s.lostAt("linux-x64"), s.unservedAt("linux-x64"))
		}
		if got := b.spec("linux-x64"); !slices.ContainsFunc(got.Sources, func(src api.BlobSource) bool { return src.Agent == other.id() }) {
			t.Fatalf("expected source %s, got %+v", other.name, got.Sources)
		}
	})
}

func TestImagesUnservedBusyBuilder(t *testing.T) {
	t.Run("single busy peer-capable dedicated builder is distinguished from absent peer URL", func(t *testing.T) {
		s := startServer(t)
		holder := s.imagesAgent("holder", "qemu", imagesLinux)
		holder.setMode("dedicated", buildRoom)
		peer := s.imagesAgent("peer", "qemu", imagesLinux)
		peer.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, holder, peer)
		if b != holder {
			holder, peer = peer, holder
		}
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := holder.report(api.ImageBuiltRequest{Build: holder.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		holder.has("linux-x64", man.Digest)
		holder.facts.PeerURL = ""
		holder.settings()

		s.images.mu.Lock()
		s.images.work["other-image"] = &imagesWork{ID: "img_other", Machine: peer.id()}
		s.images.mu.Unlock()
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		if holder.spec("linux-x64").Build != nil || peer.spec("linux-x64").Build != nil {
			t.Fatal("must not start rebuild on URL-less holder or busy peer builder")
		}
		prob, ok := s.problemBySubject("linux-x64")
		if !ok || !strings.Contains(prob.Message, "busy building another image") || !strings.Contains(prob.Message, peer.name) {
			t.Fatalf("problem = %+v (ok=%v), want busy-builder message naming %s", prob, ok, peer.name)
		}
		if strings.Contains(prob.Message, "No eligible dedicated builder has a usable peer URL") || strings.Contains(prob.Fix, "No rebuild is started until a builder can serve peers") {
			t.Fatalf("problem falsely blames missing peer URL: %+v", prob)
		}

		// During backoff, a busy eligible peer-capable builder still suppresses the unserved problem.
		s.images.mu.Lock()
		w := s.images.task("linux-x64")
		w.Recipe = imagesRecipe(s.images.instructions(s.Server, s.cfg.Images["linux-x64"]))
		w.fail(time.Now().UTC(), "transient")
		s.images.mu.Unlock()
		s.step()
		if prob, ok := s.problemBySubject("linux-x64"); !ok || !strings.Contains(prob.Message, "failed") || strings.Contains(prob.Message, "no usable peer URL") {
			t.Fatalf("expected failure backoff problem instead of unserved problem, got %+v (ok=%v)", prob, ok)
		}
	})

	t.Run("multiple busy peer-capable builders and single busy shared builder", func(t *testing.T) {
		now := time.Now().UTC()
		s := startServer(t)
		img := s.cfg.Images["linux-x64"]
		active := &store.Image{ID: "img_1", Name: "linux-x64", Digest: "sha256:aaa", Recipe: "r1"}
		holder := api.Machine{
			ID: "h", Name: "holder", Online: true,
			Facts: api.Facts{Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{imagesLinux}}}},
			State: api.AgentState{Mode: "dedicated", Accepting: true, Room: buildRoom, Images: []api.ImageState{{Name: "linux-x64", Phase: "ready", Digest: active.Digest}}},
		}
		peerA := api.Machine{
			ID: "a", Name: "peer-a", Online: true,
			Facts: api.Facts{PeerURL: "https://a:7471", Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{imagesLinux}}}},
			State: api.AgentState{Mode: "dedicated", Accepting: true, Room: buildRoom},
		}
		peerB := api.Machine{
			ID: "b", Name: "peer-b", Online: true,
			Facts: api.Facts{PeerURL: "https://b:7471", Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{imagesLinux}}}},
			State: api.AgentState{Mode: "dedicated", Accepting: true, Room: buildRoom},
		}
		s.images.mu.Lock()
		s.images.unserved["linux-x64"] = now.Add(-imagesLostTime - time.Second)
		s.images.work["other-a"] = &imagesWork{ID: "img_a", Machine: "a"}
		s.images.work["other-b"] = &imagesWork{ID: "img_b", Machine: "b"}
		var got api.Problem
		s.images.judgeUnserved(func(_ string, q api.Problem) { got = q }, "linux-x64", img, active, []api.Machine{holder, peerA, peerB}, now)
		s.images.mu.Unlock()
		if !strings.Contains(got.Message, "builders peer-a, peer-b are busy building another image") {
			t.Fatalf("plural busy problem = %+v", got)
		}

		// When only a shared workstation is eligible and busy, report it as busy.
		shared := peerA
		shared.Name, shared.State.Mode = "laptop", "shared"
		holderNoRoom := holder
		holderNoRoom.State.Room = api.Resources{CPU: 1, MemoryMiB: 1 << 10}
		s.images.mu.Lock()
		got = api.Problem{}
		s.images.work = map[string]*imagesWork{"other-a": {ID: "img_a", Machine: "a"}}
		s.images.judgeUnserved(func(_ string, q api.Problem) { got = q }, "linux-x64", img, active, []api.Machine{holderNoRoom, shared}, now)
		s.images.mu.Unlock()
		if !strings.Contains(got.Message, "builder laptop is busy building another image") {
			t.Fatalf("single shared busy problem = %+v", got)
		}
	})

	t.Run("busy peer-capable shared does not mask missing peer URL on eligible dedicated", func(t *testing.T) {
		s := startServer(t)
		ded := s.imagesAgent("ded", "qemu", imagesLinux)
		ded.facts.PeerURL = ""
		ded.setMode("dedicated", buildRoom)
		shared := s.imagesAgent("shared", "qemu", imagesLinux)
		shared.setMode("shared", buildRoom)

		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := ded.report(api.ImageBuiltRequest{Build: ded.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		ded.has("linux-x64", man.Digest)
		s.images.mu.Lock()
		s.images.work["other-image"] = &imagesWork{ID: "img_other", Machine: shared.id()}
		s.images.mu.Unlock()
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		prob, ok := s.problemBySubject("linux-x64")
		if !ok || !strings.Contains(prob.Message, "shared workstations are not used to replace it") {
			t.Fatalf("problem = %+v (ok=%v), want dedicated peer-URL problem", prob, ok)
		}
	})
}

func TestImagesManualRebuildUnserved(t *testing.T) {
	t.Run("auto-built unserved prefers peer-capable dedicated over idle URL-less qemu dedicated", func(t *testing.T) {
		s := startServer(t)
		holder := s.imagesAgent("holder", "qemu", imagesLinux)
		holder.facts.PeerURL = ""
		holder.setMode("dedicated", buildRoom)
		peer := s.imagesAgent("peer", "tart", imagesLinux)
		peer.setMode("dedicated", buildRoom)

		order := holder.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected initial qemu build on holder")
		}
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := holder.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		holder.has("linux-x64", man.Digest)
		if s.unservedAt("linux-x64").IsZero() {
			t.Fatal("expected linux-x64 to be unserved")
		}

		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if holder.spec("linux-x64").Build != nil {
			t.Fatal("manual rebuild must not pick idle URL-less dedicated builder over peer-capable dedicated builder")
		}
		if peer.spec("linux-x64").Build == nil {
			t.Fatal("expected manual rebuild on peer-capable dedicated builder")
		}
	})

	t.Run("manually imported unserved prefers peer-capable dedicated over idle URL-less qemu dedicated", func(t *testing.T) {
		s := startServer(t)
		holder := s.imagesAgent("holder", "qemu", imagesLinux)
		holder.facts.PeerURL = ""
		holder.setMode("dedicated", buildRoom)
		peer := s.imagesAgent("peer", "tart", imagesLinux)
		peer.setMode("dedicated", buildRoom)

		man := imagesManifest("linux-x64", imagesLinux, "b")
		got, err := holder.report(api.ImageBuiltRequest{Manifest: man})
		if err != nil {
			t.Fatal(err)
		}
		holder.has("linux-x64", man.Digest)
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/"+got.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}
		if s.unservedAt("linux-x64").IsZero() {
			t.Fatal("expected imported linux-x64 to be unserved")
		}

		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if holder.spec("linux-x64").Build != nil {
			t.Fatal("manual rebuild must not pick idle URL-less dedicated holder")
		}
		if peer.spec("linux-x64").Build == nil {
			t.Fatal("expected manual rebuild on peer-capable dedicated builder")
		}
	})

	t.Run("waits when peer-capable dedicated builder is busy building another image", func(t *testing.T) {
		s := startServer(t)
		holder := s.imagesAgent("holder", "qemu", imagesLinux)
		holder.facts.PeerURL = ""
		holder.setMode("dedicated", buildRoom)
		peer := s.imagesAgent("peer", "tart", imagesLinux)
		peer.setMode("dedicated", buildRoom)

		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := holder.report(api.ImageBuiltRequest{Build: holder.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		holder.has("linux-x64", man.Digest)

		s.images.mu.Lock()
		s.images.work["other-image"] = &imagesWork{ID: "img_other", Machine: peer.id()}
		s.images.mu.Unlock()
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if holder.spec("linux-x64").Build != nil || peer.spec("linux-x64").Build != nil {
			t.Fatal("manual rebuild should wait for busy peer-capable dedicated builder instead of falling back to URL-less holder")
		}
		s.images.mu.Lock()
		delete(s.images.work, "other-image")
		s.images.mu.Unlock()
		s.step()
		if peer.spec("linux-x64").Build == nil {
			t.Fatal("expected manual rebuild to start on peer-capable dedicated builder once idle")
		}
	})

	t.Run("falls back to local dedicated when no peer-capable eligible builder exists", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.facts.PeerURL = ""
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.facts.PeerURL = ""
		two.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, one, two)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := b.report(api.ImageBuiltRequest{Build: b.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		b.has("linux-x64", man.Digest)
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if one.spec("linux-x64").Build == nil && two.spec("linux-x64").Build == nil {
			t.Fatal("manual rebuild should still proceed locally when no peer-capable builder exists")
		}
	})

	t.Run("single local shared and explicit shared builder are preserved", func(t *testing.T) {
		s := startServer(t)
		solo := s.imagesAgent("solo", "qemu", imagesLinux)
		solo.facts.PeerURL = ""
		solo.setMode("shared", buildRoom)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := solo.report(api.ImageBuiltRequest{Build: solo.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		solo.has("linux-x64", man.Digest)
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if solo.spec("linux-x64").Build == nil {
			t.Fatal("single local URL-less shared machine should accept manual rebuild")
		}

		// Explicit builder labels route manual rebuild of an unserved image to the
		// labeled peer-capable shared machine, ignoring an unlabeled dedicated machine
		// and preferring peer capability over an idle URL-less labeled shared holder.
		s2 := startServer(t, func(c *config.Server) {
			c.Images = map[string]config.Image{"linux-x64": {Builders: map[string]string{"role": "builder"}}}
		})
		ded := s2.imagesAgent("ded", "qemu", imagesLinux)
		ded.facts.PeerURL = ""
		ded.setMode("dedicated", buildRoom)
		holderShared := s2.imagesAgent("holder-shared", "qemu", imagesLinux)
		holderShared.facts.PeerURL = ""
		peerShared := s2.imagesAgent("peer-shared", "tart", imagesLinux)
		for _, m := range []*imagesAgent{holderShared, peerShared} {
			if _, err := s2.fleet.UpdateAgent(t.Context(), m.id(), func(a *store.Agent) error {
				a.Labels = map[string]string{"role": "builder"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			m.setMode("shared", buildRoom)
		}
		order := holderShared.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected initial build on labeled qemu shared machine")
		}
		man2 := imagesManifest("linux-x64", imagesLinux, "b")
		if _, err := holderShared.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man2}); err != nil {
			t.Fatal(err)
		}
		holderShared.has("linux-x64", man2.Digest)
		if s2.unservedAt("linux-x64").IsZero() {
			t.Fatal("expected linux-x64 to be unserved")
		}
		if _, err := s2.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if ded.spec("linux-x64").Build != nil || holderShared.spec("linux-x64").Build != nil || peerShared.spec("linux-x64").Build == nil {
			t.Fatalf("expected peer-shared to receive manual rebuild (ded=%v holder-shared=%v peer-shared=%v)",
				ded.spec("linux-x64").Build, holderShared.spec("linux-x64").Build, peerShared.spec("linux-x64").Build)
		}
	})
}

func TestImagesUnservedDoesNotBlockRecipeOrPeriodicRebuild(t *testing.T) {
	t.Run("recipe change rebuilds locally when no peer builder exists", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.facts.PeerURL = ""
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.facts.PeerURL = ""
		two.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, one, two)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := b.report(api.ImageBuiltRequest{Build: b.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		b.has("linux-x64", man.Digest)
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		if one.spec("linux-x64").Build != nil || two.spec("linux-x64").Build != nil {
			t.Fatal("unchanged unserved image must not rebuild without a peer builder")
		}

		img := s.cfg.Images["linux-x64"]
		img.Provision += "\necho updated"
		s.cfg.Images["linux-x64"] = img
		s.step()
		if one.spec("linux-x64").Build == nil && two.spec("linux-x64").Build == nil {
			t.Fatal("expected recipe change to trigger rebuild even while unserved with no peer builder")
		}
	})

	t.Run("expired image rebuilds locally when no peer builder exists", func(t *testing.T) {
		s := startServer(t)
		one := s.imagesAgent("one", "qemu", imagesLinux)
		one.facts.PeerURL = ""
		one.setMode("dedicated", buildRoom)
		two := s.imagesAgent("two", "qemu", imagesLinux)
		two.facts.PeerURL = ""
		two.setMode("dedicated", buildRoom)

		b, _ := imagesBuilder(t, one, two)
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := b.report(api.ImageBuiltRequest{Build: b.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		b.has("linux-x64", man.Digest)
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		active := s.images.active("linux-x64")
		active.CreatedAt = time.Now().UTC().Add(-s.cfg.Images["linux-x64"].Rebuild.D() - time.Hour)
		if err := s.db.PutImage(t.Context(), active); err != nil {
			t.Fatal(err)
		}
		s.step()
		if one.spec("linux-x64").Build == nil && two.spec("linux-x64").Build == nil {
			t.Fatal("expected periodic rebuild of expired image even while unserved with no peer builder")
		}
	})
}

func TestImagesPeerBuilderEligibilityAndHolders(t *testing.T) {
	t.Run("one-CPU peer machine does not count as eligible peer builder", func(t *testing.T) {
		s := startServer(t)
		local := s.imagesAgent("local", "qemu", imagesLinux)
		local.facts.PeerURL = ""
		local.setMode("dedicated", buildRoom)
		tiny := s.imagesAgent("tiny", "qemu", imagesLinux)
		tiny.setMode("dedicated", api.Resources{CPU: 1, MemoryMiB: 4 << 10, DiskGiB: 64})

		order := local.spec("linux-x64").Build
		if order == nil {
			t.Fatal("expected local 4-CPU builder to build initially")
		}
		man := imagesManifest("linux-x64", imagesLinux, "a")
		if _, err := local.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		local.has("linux-x64", man.Digest)
		s.ageUnserved("linux-x64", imagesLostTime+time.Second)

		if tiny.spec("linux-x64").Build != nil || local.spec("linux-x64").Build != nil {
			t.Fatalf("must not pick 1-CPU tiny or URL-less local for unserved rebuild (tiny=%v local=%v)",
				tiny.spec("linux-x64").Build, local.spec("linux-x64").Build)
		}
		s.images.mu.Lock()
		hasPeer := s.images.hasPeerBuilder(s.fleet.Machines(), s.cfg.Images["linux-x64"], "", time.Now().UTC())
		s.images.mu.Unlock()
		if hasPeer {
			t.Fatal("hasPeerBuilder must ignore 1-CPU peer machine")
		}

		// Manual rebuild must still use the healthy 4-CPU local builder instead of the 1-CPU peer.
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/linux-x64/build", nil, nil); err != nil {
			t.Fatal(err)
		}
		if tiny.spec("linux-x64").Build != nil || local.spec("linux-x64").Build == nil {
			t.Fatalf("manual rebuild should pick 4-CPU local over 1-CPU peer (tiny=%v local=%v)",
				tiny.spec("linux-x64").Build, local.spec("linux-x64").Build)
		}
	})

	t.Run("non-able inventory holder serves active build to able machines", func(t *testing.T) {
		s := startServer(t)
		linux := s.imagesAgent("linux-node", "qemu", imagesLinux)
		linux.setMode("dedicated", buildRoom)
		winOne := s.imagesAgent("win-one", "hyperv", imagesWindows)
		winTwo := s.imagesAgent("win-two", "hyperv", imagesWindows)

		man := imagesManifest("windows-x64", imagesWindows, "e")
		got, err := winOne.report(api.ImageBuiltRequest{Manifest: man})
		if err != nil {
			t.Fatal(err)
		}
		winOne.has("windows-x64", man.Digest)
		if _, err := s.person(api.RoleAdmin).Do(t.Context(), "POST", "/api/v1/images/"+got.ID+"/activate", nil, nil); err != nil {
			t.Fatal(err)
		}

		// Remove the image from winOne so only the Linux machine (not able for windows-x64) holds it.
		winOne.state.Images = nil
		winOne.settings()
		if err := s.db.PutInventory(t.Context(), linux.id(), api.InventoryRequest{
			Full: true, Blobs: []api.BlobState{{Digest: man.Digest, Size: 100, Tier: "ssd"}},
		}); err != nil {
			t.Fatal(err)
		}
		s.step()

		if !s.lostAt("windows-x64").IsZero() || !s.unservedAt("windows-x64").IsZero() {
			t.Fatalf("lost=%v unserved=%v, want both zero when non-able holder can serve", s.lostAt("windows-x64"), s.unservedAt("windows-x64"))
		}
		spec := winTwo.spec("windows-x64")
		if len(spec.Sources) != 1 || spec.Sources[0].Agent != linux.id() {
			t.Fatalf("win-two sources = %+v, want non-able holder %s", spec.Sources, linux.name)
		}

		// If the non-able holder has an invalid PeerURL, omit it and mark unserved rather than lost.
		linux.facts.PeerURL = "http://bad.example:7444"
		linux.settings()
		if got := winTwo.spec("windows-x64"); len(got.Sources) != 0 {
			t.Fatalf("win-two sources with invalid holder URL = %+v, want none", got.Sources)
		}
		if !s.lostAt("windows-x64").IsZero() || s.unservedAt("windows-x64").IsZero() {
			t.Fatalf("lost=%v unserved=%v, want lost=zero unserved!=zero for invalid PeerURL holder", s.lostAt("windows-x64"), s.unservedAt("windows-x64"))
		}
	})

	t.Run("peer URL validation rejects invalid URLs and accepts valid HTTPS origins", func(t *testing.T) {
		valid := []string{
			"https://host:7444",
			"https://host:7444/",
			"https://host",
			"https://[::1]:7444",
			"https://10.0.0.2:7444/",
		}
		for _, raw := range valid {
			if !imagesHasPeerURL(raw) {
				t.Errorf("imagesHasPeerURL(%q) = false, want true", raw)
			}
		}
		invalid := []string{
			"",
			"/",
			"//",
			"http://host:7444",
			"ftp://host:7444",
			"not-a-url",
			"https://",
			"https://:7444",
			"https://host:",
			"https://host:0",
			"https://host:65536",
			"https://host:07444",
			"https://host:abc",
			"https://user:pass@host:7444",
			"https://host:7444?a=1",
			"https://host:7444?",
			"https://host:7444#frag",
			"https://host:7444/sub",
			"https://host:7444//",
			"https://[10.0.0.1]:7444",
			" https://host:7444",
			"https://host:7444\n",
		}
		for _, raw := range invalid {
			if imagesHasPeerURL(raw) {
				t.Errorf("imagesHasPeerURL(%q) = true, want false", raw)
			}
		}
	})
}

func TestImagesChooseExcludesTooSmall(t *testing.T) {
	s := startServer(t)
	small := s.imagesAgent("small", "qemu", imagesLinux)
	small.setMode("dedicated", api.Resources{CPU: 1, MemoryMiB: 4 << 10, DiskGiB: 64})
	s.images.mu.Lock()
	*s.images.task("linux-x64") = imagesWork{}
	s.images.mu.Unlock()
	s.step()
	if order := small.spec("linux-x64").Build; order != nil {
		t.Fatalf("machine failing CanBuild must not be assigned a build, got %+v", order)
	}

	// Once a capable machine joins, it gets the build immediately without backoff.
	capable := s.imagesAgent("capable", "qemu", imagesLinux)
	capable.setMode("dedicated", buildRoom)
	if order := capable.spec("linux-x64").Build; order == nil {
		t.Fatal("capable machine should be assigned the build immediately")
	}
}
