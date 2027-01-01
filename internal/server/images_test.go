package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/cache"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/image"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

var (
	imagesLinux   = api.Platform{OS: api.Linux, Arch: api.X64}
	imagesWindows = api.Platform{OS: api.Windows, Arch: api.X64}
	imagesMac     = api.Platform{OS: api.MacOS, Arch: api.ARM64}
)

// imagesAgent is a machine that says about itself what a test wants.
type imagesAgent struct {
	s     *testServer
	name  string
	link  *agent.Link
	seq   uint64
	facts api.Facts
	state api.AgentState
}

func (s *testServer) imagesAgent(name, backend string, guests ...api.Platform) *imagesAgent {
	m := &imagesAgent{
		s: s, name: name,
		facts: api.Facts{Hostname: name, PeerURL: "https://" + name + ":7471", Backends: []api.BackendFacts{{Name: backend, Guests: guests}}},
		state: api.AgentState{Accepting: true, Room: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}},
	}
	m.link = s.machine(name, m.facts)
	m.settings()
	return m
}

func (m *imagesAgent) id() string {
	for _, x := range m.s.fleet.Machines() {
		if x.Name == m.name {
			return x.ID
		}
	}
	m.s.t.Fatalf("there is no machine %s", m.name)
	return ""
}

// sync reports the machine's state and returns what the machine should do.
func (m *imagesAgent) sync() (resp api.SyncResponse) {
	m.s.t.Helper()
	m.seq++
	req := api.SyncRequest{Session: "s", Seq: m.seq, Facts: m.facts, State: m.state, Instances: []api.InstanceStatus{}}
	if _, err := m.link.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/sync", req, &resp); err != nil {
		m.s.t.Fatal(err)
	}
	return resp
}

// settings is sync after the server has thought about the machine's state.
func (m *imagesAgent) settings() (resp api.SyncResponse) {
	m.s.t.Helper()
	for range 2 {
		resp = m.sync()
		m.s.step()
	}
	return resp
}

func (m *imagesAgent) spec(image string) api.ImageSpec {
	m.s.t.Helper()
	for _, i := range m.settings().Settings.Images {
		if i.Name == image {
			return i
		}
	}
	m.s.t.Fatalf("%s should have the image %s", m.name, image)
	return api.ImageSpec{}
}

// has makes the machine say that it has a build.
func (m *imagesAgent) has(image, digest string) {
	m.s.t.Helper()
	m.state.Images = []api.ImageState{{Name: image, Digest: digest, Phase: "ready"}}
	m.settings()
}

func (m *imagesAgent) report(in api.ImageBuiltRequest) (api.Image, error) {
	var out api.Image
	_, err := m.link.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/images/built", in, &out)
	return out, err
}

func (s *testServer) step() {
	s.t.Helper()
	if err := s.images.step(s.t.Context(), s.Server); err != nil {
		s.t.Fatal(err)
	}
}

// later pretends that some time has passed for the work on an image.
func (s *testServer) later(image string, d time.Duration) {
	s.t.Helper()
	s.images.mu.Lock()
	w := s.images.task(image)
	w.Started, w.FailedAt = w.Started.Add(-d), w.FailedAt.Add(-d)
	s.images.mu.Unlock()
	s.step()
}

// source changes what an image is made from. In real life that takes a restart.
func (s *testServer) source(image, address string) {
	s.t.Helper()
	s.images.mu.Lock()
	img := s.cfg.Images[image]
	img.Source = address
	s.cfg.Images[image] = img
	s.images.mu.Unlock()
	s.step()
}

func (s *testServer) imagesList() []api.Image {
	s.t.Helper()
	var out []api.Image
	if _, err := s.person(api.RoleViewer).Do(s.t.Context(), http.MethodGet, "/api/v1/images", nil, &out); err != nil {
		s.t.Fatal(err)
	}
	return out
}

func imagesManifest(name string, p api.Platform, c string) *api.ImageManifest {
	return &api.ImageManifest{Name: name, Platform: p, Digest: "sha256:" + strings.Repeat(c, 64), Size: 100, DiskGiB: 64, RunnerVersion: "2.330.0"}
}

// imagesBuilder returns the machine that was told to build, and the others.
func imagesBuilder(t *testing.T, machines ...*imagesAgent) (*imagesAgent, []*imagesAgent) {
	t.Helper()
	i := slices.IndexFunc(machines, func(m *imagesAgent) bool { return m.spec("linux-x64").Build != nil })
	if i < 0 {
		t.Fatal("no machine was told to build")
	}
	others := slices.Delete(slices.Clone(machines), i, i+1)
	for _, m := range others {
		if m.spec("linux-x64").Build != nil {
			t.Fatal("two machines were told to build")
		}
	}
	return machines[i], others
}

func TestImagesBuild(t *testing.T) {
	s := startServer(t, func(c *config.Server) {
		c.Images = map[string]config.Image{"linux-x64": {Provision: "echo mine"}}
		c.Network.Proxy = "http://proxy.lan:3128"
	})
	b, others := imagesBuilder(t, s.imagesAgent("one", "qemu", imagesLinux), s.imagesAgent("two", "qemu", imagesLinux), s.imagesAgent("three", "qemu", imagesLinux))
	order := b.spec("linux-x64").Build
	if order.Source != s.cfg.Images["linux-x64"].Source || order.Provision != "echo mine" || order.Proxy == nil || order.Proxy.URL != "http://proxy.lan:3128" {
		t.Errorf("order = %+v", order)
	}
	if again := b.spec("linux-x64").Build; again.ID != order.ID {
		t.Errorf("the order changed without a reason: %s, %s", order.ID, again.ID)
	}
	if l := s.imagesList(); l[0].ID != order.ID || l[0].Machines[0].Phase != "building" {
		t.Errorf("the build is not visible: %+v", l[0])
	}

	m := imagesManifest("linux-x64", imagesLinux, "a")
	if _, err := others[0].report(api.ImageBuiltRequest{Build: order.ID, Manifest: m}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("another machine may answer: %v", err)
	}
	if _, err := b.report(api.ImageBuiltRequest{Build: "img-old", Manifest: m}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("an old build is accepted: %v", err)
	}
	wrong := *m
	wrong.Platform = imagesWindows
	if _, err := b.report(api.ImageBuiltRequest{Build: order.ID, Manifest: &wrong}); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Errorf("a wrong manifest is accepted: %v", err)
	}
	first, err := b.report(api.ImageBuiltRequest{Build: order.ID, Manifest: m})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := b.report(api.ImageBuiltRequest{Build: order.ID, Manifest: m}); err != nil || again.ID != first.ID {
		t.Errorf("the same report again: %+v, %v", again, err)
	}
	if !slices.Contains(s.images.digests(), m.Digest) {
		t.Error("the cache may delete the new build")
	}

	// Only the machine that claims to have the build hears of it, until it is seen to
	// have it.
	spec := b.spec("linux-x64")
	if spec.Build != nil || spec.Digest != m.Digest {
		t.Errorf("the builder should have %+v", spec)
	}
	if err := pki.Verify(b.settings().Settings.SigningKey, []byte(spec.Manifest), spec.Signature); err != nil {
		t.Errorf("signature: %v", err)
	}
	var signed api.ImageManifest
	if err := json.Unmarshal([]byte(spec.Manifest), &signed); err != nil || signed.Digest != m.Digest || signed.RunnerVersion != "2.330.0" {
		t.Errorf("manifest = %+v, %v", signed, err)
	}
	if got := others[0].spec("linux-x64"); got.Digest != "" {
		t.Errorf("others are sent to a machine that has shown nothing: %+v", got)
	}
	b.has("linux-x64", m.Digest)
	for _, o := range others {
		if got := o.spec("linux-x64"); got.Digest != m.Digest || len(got.Sources) != 1 || got.Sources[0].URL != b.facts.PeerURL+api.PeerBlobPath+m.Digest {
			t.Errorf("%s should have %+v", o.name, got)
		}
	}

	// A machine that finishes changes nothing for those that have the image.
	others[0].has("linux-x64", m.Digest)
	before := b.settings().Revision
	others[1].has("linux-x64", m.Digest)
	if after := b.settings().Revision; after != before {
		t.Error("the builder's settings changed because another machine finished")
	}
	if got := others[0].spec("linux-x64"); got.Sources != nil {
		t.Errorf("sources for a machine that has the image: %+v", got.Sources)
	}
	l := s.imagesList()
	i := slices.IndexFunc(l, func(i api.Image) bool { return i.Name == "linux-x64" })
	if !l[i].Active || l[i].BuiltOn != b.name || len(l[i].Machines) != 3 || l[i].Manifest.Digest != m.Digest {
		t.Errorf("list = %+v", l[i])
	}
}

func TestImagesFailure(t *testing.T) {
	s := startServer(t)
	one, two := s.imagesAgent("one", "qemu", imagesLinux), s.imagesAgent("two", "tart", imagesLinux)
	b, others := imagesBuilder(t, one, two)
	if b != one {
		t.Error("QEMU should come first")
	}
	order := b.spec("linux-x64").Build
	if _, err := b.report(api.ImageBuiltRequest{Build: order.ID, Error: "no space left"}); err != nil {
		t.Fatal(err)
	}
	if one.spec("linux-x64").Build != nil || two.spec("linux-x64").Build != nil {
		t.Error("the next attempt should wait a moment")
	}
	q := s.images.problems(s.Server)
	if len(q) != 1 || q[0].Subject != "linux-x64" || !strings.Contains(q[0].Message, "on one): no space left") || q[0].Since.IsZero() {
		t.Errorf("problems = %+v", q)
	}
	if l := s.imagesList(); l[0].Machines[0].Phase != "failed" || !strings.Contains(l[0].Machines[0].Message, "no space left") {
		t.Errorf("the failure is not visible: %+v", l[0])
	}

	// Another machine is next, although it is not the best one.
	s.later("linux-x64", time.Minute)
	second := others[0].spec("linux-x64").Build
	if second == nil || second.ID == order.ID {
		t.Fatalf("the other machine should build now, not %+v", second)
	}
	// It takes too long.
	s.later("linux-x64", 2*time.Hour)
	if q := s.images.problems(s.Server); len(q) != 1 || !strings.Contains(q[0].Message, "attempt 2") {
		t.Errorf("problems = %+v", q)
	}
	s.later("linux-x64", time.Minute)
	if one.spec("linux-x64").Build != nil {
		t.Error("the pause should grow")
	}
	s.later("linux-x64", time.Minute)
	if one.spec("linux-x64").Build == nil {
		t.Fatal("the first machine should try again")
	}
	// It is removed.
	if err := s.fleet.RemoveAgent(t.Context(), one.id()); err != nil {
		t.Fatal(err)
	}
	s.step()
	s.later("linux-x64", time.Hour)
	third := two.spec("linux-x64").Build
	if third == nil {
		t.Fatal("the machine that is left should build")
	}
	// It says that it is done, but does not have the build.
	m := imagesManifest("linux-x64", imagesLinux, "a")
	if _, err := two.report(api.ImageBuiltRequest{Build: third.ID, Manifest: m}); err != nil {
		t.Fatal(err)
	}
	row, err := s.db.Images(t.Context())
	if err != nil || len(row) != 1 {
		t.Fatal(row, err)
	}
	row[0].CreatedAt = row[0].CreatedAt.Add(-time.Hour)
	if err := s.db.PutImage(t.Context(), row[0]); err != nil {
		t.Fatal(err)
	}
	s.step()
	if row, _ := s.db.Images(t.Context()); len(row) != 0 || slices.Contains(s.images.digests(), m.Digest) {
		t.Errorf("a build that nobody has is kept: %+v", row)
	}
	if q := s.images.problems(s.Server); len(q) != 1 || !strings.Contains(q[0].Message, "does not have it") {
		t.Errorf("problems = %+v", q)
	}
}

func TestImagesBuilders(t *testing.T) {
	s := startServer(t, func(c *config.Server) {
		c.Images = map[string]config.Image{"linux-x64": {Builders: map[string]string{"role": "builder"}}}
	})
	desktop, drained, asleep := s.imagesAgent("desktop", "qemu", imagesLinux), s.imagesAgent("drained", "qemu", imagesLinux), s.imagesAgent("asleep", "qemu", imagesLinux)
	for _, m := range []*imagesAgent{drained, asleep} {
		if _, err := s.fleet.UpdateAgent(t.Context(), m.id(), func(a *store.Agent) error {
			a.Labels, a.Drained = map[string]string{"role": "builder"}, m == drained
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	asleep.state.Accepting = false
	for _, m := range []*imagesAgent{asleep, drained, desktop} {
		if b := m.spec("linux-x64").Build; b != nil && m != asleep {
			t.Errorf("%s should not build", m.name)
		}
	}
	s.images.mu.Lock()
	*s.images.task("linux-x64") = imagesWork{} // asleep was chosen before it went to sleep
	s.images.mu.Unlock()
	s.step()
	if asleep.spec("linux-x64").Build != nil {
		t.Error("a machine that takes no work should not build")
	}
	if q := s.images.problems(s.Server); len(q) != 1 || !strings.Contains(q[0].Fix, "role=builder") {
		t.Errorf("problems = %+v", q)
	}
	if _, err := desktop.report(api.ImageBuiltRequest{Manifest: imagesManifest("linux-x64", imagesLinux, "b")}); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Errorf("a machine without the label may import: %v", err)
	}
	asleep.state.Accepting = true
	if asleep.spec("linux-x64").Build == nil {
		t.Error("the builder should build once it accepts work")
	}

	// Another one, which only lacks what matters less than room for the VM.
	if _, err := s.fleet.UpdateAgent(t.Context(), drained.id(), func(a *store.Agent) error { a.Drained = false; return nil }); err != nil {
		t.Fatal(err)
	}
	drained.facts.PeerURL = ""
	drained.state.Room, asleep.state.Room = api.Resources{CPU: 2, MemoryMiB: 2 << 10}, api.Resources{CPU: 1, MemoryMiB: 64 << 10}
	drained.settings()
	asleep.settings()
	s.images.mu.Lock()
	*s.images.task("linux-x64") = imagesWork{}
	s.images.mu.Unlock()
	s.step()
	if drained.spec("linux-x64").Build == nil {
		t.Error("a machine was told to build that is too small for it")
	}
}

// TestImagesRollback goes through several builds, back to an older one, and on.
func TestImagesRollback(t *testing.T) {
	s := startServer(t)
	m, admin := s.imagesAgent("one", "qemu", imagesLinux), s.person(api.RoleAdmin)
	do := func(path string) error {
		_, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/"+path, nil, nil)
		return err
	}
	// spare are the builds that the list calls usable, and the machines that have them.
	spare := func() (out []string) {
		for _, i := range s.imagesList() {
			if i.Usable {
				out = append(out, i.ID)
				for _, m := range i.Machines {
					out = append(out, m.Machine+" "+m.Phase)
				}
			}
		}
		return out
	}
	build := func(c string) (id, digest string) {
		t.Helper()
		order := m.spec("linux-x64").Build
		if order == nil {
			t.Fatalf("nobody builds %s", c)
		}
		man := imagesManifest("linux-x64", imagesLinux, c)
		if _, err := m.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
			t.Fatal(err)
		}
		m.has("linux-x64", man.Digest)
		if got := m.spec("linux-x64"); got.Build != nil || got.Digest != man.Digest {
			t.Fatalf("after build %s the machine should have %+v", c, got)
		}
		return order.ID, man.Digest
	}
	// older makes all builds look older than they are.
	older := func() {
		rows, err := s.db.Images(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			r.CreatedAt = r.CreatedAt.Add(-8 * 24 * time.Hour)
			if err := s.db.PutImage(t.Context(), r); err != nil {
				t.Fatal(err)
			}
		}
		s.step()
	}
	_, first := build("1")
	older()
	secondID, second := build("2")
	if d := s.images.digests(); !slices.Equal(d, []string{first, second}) {
		t.Errorf("digests = %v", d)
	}
	older()
	_, third := build("3")
	if d := s.images.digests(); !slices.Equal(d, []string{second, third}) {
		t.Errorf("the active and the previous build should be kept, not %v", d)
	}

	// The third one is bad. Going back takes a machine that has the second one, and
	// must not start another build of the same.
	if err := do(secondID + "/activate"); !httpjson.IsCode(err, api.CodeConflict) || spare() != nil {
		t.Errorf("a build that nobody has was activated: %v, and the list offers %q", err, spare())
	}
	if err := s.db.PutInventory(t.Context(), m.id(), api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: second, Size: 100, Tier: "ssd"}}}); err != nil {
		t.Fatal(err)
	}
	if got := spare(); !slices.Equal(got, []string{secondID, "one ready"}) {
		t.Errorf("the list offers %q", got)
	}
	if err := do(secondID + "/activate"); err != nil {
		t.Fatal(err)
	}
	if got := m.spec("linux-x64"); got.Digest != second || got.Build != nil {
		t.Errorf("after going back the machine should have %+v", got)
	}
	m.has("linux-x64", second)
	if err := do("linux-x64/build"); err != nil {
		t.Fatal(err)
	}
	if err := do("linux-x64/build"); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("a second build beside the first: %v", err)
	}
	_, fourth := build("4")
	if d := s.images.digests(); !slices.Equal(d, []string{second, fourth}) {
		t.Errorf("the build that was active before should be kept, not %v", d)
	}
	if err := do("windows-x64/build"); !httpjson.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "image import windows-x64") {
		t.Errorf("a Windows build: %v", err)
	}
	if err := do("nothing/build"); !httpjson.IsCode(err, api.CodeNotFound) {
		t.Errorf("an unknown image: %v", err)
	}

	// Another source is a reason to build. If the result is no good either, going
	// back is still possible.
	s.source("linux-x64", "https://example.com/other.img")
	if b := m.spec("linux-x64").Build; b == nil || b.Source != "https://example.com/other.img" {
		t.Errorf("order = %+v", b)
	}
	build("5")
	if err := s.db.PutInventory(t.Context(), m.id(), api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: fourth, Size: 100, Tier: "ssd"}}}); err != nil {
		t.Fatal(err)
	}
	for _, i := range s.imagesList() {
		if i.Manifest != nil && i.Manifest.Digest == fourth {
			if err := do(i.ID + "/activate"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := m.spec("linux-x64"); got.Digest != fourth || got.Build != nil {
		t.Errorf("after going back to the old source the machine should have %+v", got)
	}
}

// TestImagesWithdrawn changes the source of an image while it is being built.
func TestImagesWithdrawn(t *testing.T) {
	s := startServer(t)
	m := s.imagesAgent("one", "qemu", imagesLinux)
	before := m.spec("linux-x64").Build
	s.source("linux-x64", "https://example.com/other.img")
	after := m.spec("linux-x64").Build
	if before == nil || after == nil || after.ID == before.ID || after.Source != "https://example.com/other.img" {
		t.Fatalf("order = %+v, then %+v", before, after)
	}
	if _, err := m.report(api.ImageBuiltRequest{Build: before.ID, Manifest: imagesManifest("linux-x64", imagesLinux, "a")}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("the result of the old order is accepted: %v", err)
	}
	// What failed with the old source may work with the new one.
	if _, err := m.report(api.ImageBuiltRequest{Build: after.ID, Error: "not found"}); err != nil {
		t.Fatal(err)
	}
	s.source("linux-x64", "https://example.com/third.img")
	if b := m.spec("linux-x64").Build; b == nil || b.Source != "https://example.com/third.img" {
		t.Errorf("a new source should be tried at once, not %+v", b)
	}
}

// TestImagesGone loses a machine during a build, and later the only copy of the
// result.
func TestImagesGone(t *testing.T) {
	s := startServer(t)
	one := s.imagesAgent("one", "qemu", imagesLinux)
	one.spec("linux-x64")
	silent := func(d time.Duration) string {
		now := time.Now().Add(d)
		s.images.mu.Lock()
		defer s.images.mu.Unlock()
		if err := s.images.follow(t.Context(), s.Server, "linux-x64", []api.Machine{{ID: one.id(), Name: "one", LastSeen: now.Add(-d - time.Hour)}}, now); err != nil {
			t.Fatal(err)
		}
		return s.images.task("linux-x64").Error
	}
	if e := silent(2 * time.Minute); e != "" {
		t.Errorf("an agent may restart during a build: %s", e)
	}
	if e := silent(6 * time.Minute); !strings.Contains(e, "went offline") {
		t.Errorf("error = %q", e)
	}
	s.later("linux-x64", time.Hour)
	man := imagesManifest("linux-x64", imagesLinux, "a")
	if _, err := one.report(api.ImageBuiltRequest{Build: one.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
		t.Fatal(err)
	}
	one.has("linux-x64", man.Digest)
	one.state.Images = nil // its disk was replaced
	if got := one.spec("linux-x64"); got.Digest != man.Digest || got.Sources != nil || got.Build != nil {
		t.Errorf("another machine with the image may come back, but the settings are %+v", got)
	}
	s.images.mu.Lock()
	s.images.lost["linux-x64"] = s.images.lost["linux-x64"].Add(-time.Hour)
	s.images.mu.Unlock()
	if one.spec("linux-x64").Build == nil {
		t.Error("nobody has the image, so there should be a new one")
	}
}

func TestImagesImport(t *testing.T) {
	s := startServer(t)
	one, two := s.imagesAgent("one", "hyperv", imagesWindows), s.imagesAgent("two", "hyperv", imagesWindows)
	if got := one.spec("windows-x64"); got.Digest != "" || got.Build != nil {
		t.Errorf("without an import there is nothing to have, not %+v", got)
	}
	if q := s.images.problems(s.Server); len(q) != 1 || !strings.Contains(q[0].Fix, "runherd image import windows-x64") {
		t.Errorf("problems = %+v", q)
	}
	man := imagesManifest("windows-x64", imagesWindows, "c")
	got, err := one.report(api.ImageBuiltRequest{Manifest: man})
	if err != nil || got.ID == "" || got.Active {
		t.Fatalf("import: %+v, %v", got, err)
	}
	if again, err := one.report(api.ImageBuiltRequest{Manifest: man}); err != nil || again.ID != got.ID {
		t.Errorf("the same import again: %+v, %v", again, err)
	}
	if q := s.images.problems(s.Server); len(q) != 1 || !strings.Contains(q[0].Fix, "activate "+got.ID) {
		t.Errorf("problems = %+v", q)
	}
	if one.spec("windows-x64").Digest != "" || two.spec("windows-x64").Digest != "" {
		t.Error("an import is used before anybody has allowed it")
	}
	if !slices.Contains(s.images.digests(), man.Digest) {
		t.Error("the cache may delete the import")
	}
	if _, err := one.report(api.ImageBuiltRequest{Manifest: imagesManifest("other", imagesWindows, "d")}); !httpjson.IsCode(err, api.CodeNotFound) {
		t.Errorf("an unknown image: %v", err)
	}

	path := "/api/v1/images/" + got.ID + "/activate"
	for role, targets := range map[api.Role][]string{api.RoleOperator: nil, api.RoleAdmin: {"my-org"}} {
		if _, err := s.person(role, targets...).Do(t.Context(), http.MethodPost, path, nil, nil); !httpjson.IsCode(err, api.CodeForbidden) {
			t.Errorf("%s %v may activate: %v", role, targets, err)
		}
	}
	admin := s.person(api.RoleAdmin)
	if _, err := admin.Do(t.Context(), http.MethodPost, path, nil, nil); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("a build that nobody has was activated: %v", err)
	}
	if err := s.db.PutInventory(t.Context(), one.id(), api.InventoryRequest{Full: true, Blobs: []api.BlobState{{Digest: man.Digest, Size: 100, Tier: "hdd"}}}); err != nil {
		t.Fatal(err)
	}
	var active api.Image
	if _, err := admin.Do(t.Context(), http.MethodPost, path, nil, &active); err != nil || !active.Active {
		t.Fatalf("activate: %+v, %v", active, err)
	}
	if got := two.spec("windows-x64"); got.Digest != man.Digest || len(got.Sources) != 1 || got.Sources[0] != (api.BlobSource{Agent: one.id(), URL: one.facts.PeerURL + api.PeerBlobPath + man.Digest, Tier: "hdd"}) {
		t.Errorf("the other machine should have %+v", got)
	}
	events, err := s.db.Audit(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var done []string
	for _, e := range events {
		if e.Actor != "test" {
			done = append(done, e.Actor+" "+e.Action+" "+e.Object)
		}
	}
	if want := []string{"machine:one image.import windows-x64", "token:admin image.activate windows-x64"}; !slices.Equal(done, want) {
		t.Errorf("audit log = %q", done)
	}
}

// TestImagesChosen activates the image of a person for a system that Runherd can
// build images for. No build replaces it, neither one that is on its way nor a new
// one while the machine that has the image is off, unless a person asks for one.
func TestImagesChosen(t *testing.T) {
	s := startServer(t)
	one, two := s.imagesAgent("one", "qemu", imagesLinux), s.imagesAgent("two", "qemu", imagesLinux)
	b, _ := imagesBuilder(t, one, two)
	order := b.spec("linux-x64").Build
	own := imagesManifest("linux-x64", imagesLinux, "c")
	got, err := one.report(api.ImageBuiltRequest{Manifest: own})
	if err != nil {
		t.Fatal(err)
	}
	one.has("linux-x64", own.Digest)
	admin := s.person(api.RoleAdmin)
	if _, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/"+got.ID+"/activate", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.report(api.ImageBuiltRequest{Build: order.ID, Manifest: imagesManifest("linux-x64", imagesLinux, "a")}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("a build that was on its way is still wanted: %v", err)
	}

	one.state.Images = nil // as good as off
	one.settings()
	s.images.mu.Lock()
	s.images.lost["linux-x64"] = s.images.lost["linux-x64"].Add(-time.Hour)
	s.images.mu.Unlock()
	for _, m := range []*imagesAgent{one, two} {
		if got := m.spec("linux-x64"); got.Digest != own.Digest || got.Build != nil {
			t.Errorf("the chosen image is replaced: %+v", got)
		}
	}
	if q := s.images.problems(s.Server); len(q) != 1 || !strings.HasPrefix(q[0].Fix, "Start one ") || !strings.Contains(q[0].Fix, "image build linux-x64") {
		t.Errorf("problems = %+v", q)
	}
	if _, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/linux-x64/build", nil, nil); err != nil {
		t.Fatal(err)
	}
	imagesBuilder(t, one, two)
}

func TestImagesMac(t *testing.T) {
	s := startServer(t)
	one, two := s.imagesAgent("one", "tart", imagesMac, api.Platform{OS: api.Linux, Arch: api.ARM64}), s.imagesAgent("two", "tart", imagesMac)
	a, b := one.spec("macos-arm64").Build, two.spec("macos-arm64").Build
	if a == nil || b == nil || *a != *b || a.Source != s.cfg.Images["macos-arm64"].Source {
		t.Fatalf("every Mac should make the same image, not %+v and %+v", a, b)
	}
	// The order survives a restart of the server.
	var again imagesPart
	if err := again.open(t.Context(), s.Server); err != nil {
		t.Fatal(err)
	}
	if got := again.task("macos-arm64").ID; got != a.ID {
		t.Errorf("after a restart the Macs would start again: %s, %s", a.ID, got)
	}
	if _, err := s.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/api/v1/images/macos-arm64/build", nil, nil); err != nil {
		t.Fatal(err)
	}
	c := one.spec("macos-arm64").Build
	if c == nil || c.ID == a.ID {
		t.Errorf("an administrator asked for a new image, but the Macs keep %+v", c)
	}
	s.later("macos-arm64", 8*24*time.Hour)
	if d := one.spec("macos-arm64").Build; d == nil || d.ID == c.ID {
		t.Errorf("a week later the Macs should make a new image, not keep %+v", d)
	}
}

// TestImagesRejoin removes the only machine of a kind and adds it again. When the
// first answer names no build, the machine deletes the one that it has.
func TestImagesRejoin(t *testing.T) {
	s := startServer(t)
	pc, mac := s.imagesAgent("pc", "qemu", imagesLinux), s.imagesAgent("mac", "tart", imagesMac)
	man := imagesManifest("linux-x64", imagesLinux, "a")
	if _, err := pc.report(api.ImageBuiltRequest{Build: pc.spec("linux-x64").Build.ID, Manifest: man}); err != nil {
		t.Fatal(err)
	}
	pc.has("linux-x64", man.Digest)
	order := mac.spec("macos-arm64").Build
	for _, m := range []*imagesAgent{pc, mac} {
		if err := s.fleet.RemoveAgent(t.Context(), m.id()); err != nil {
			t.Fatal(err)
		}
	}
	s.step()
	for _, m := range []*imagesAgent{pc, mac} {
		m.link = s.machine(m.name, m.facts)
		if got := m.sync().Settings.Images; len(got) != 1 || m == pc && got[0].Digest != man.Digest || m == mac && (got[0].Build == nil || got[0].Build.ID != order.ID) {
			t.Errorf("%s hears first of %+v", m.name, got)
		}
	}
}

// TestImagesUnused checks that machines need not prepare what no size can start.
func TestImagesUnused(t *testing.T) {
	s := startServer(t, func(c *config.Server) { c.Sizes = map[string]config.Size{"small": {OS: api.Linux, Arch: api.ARM64}} })
	m := s.imagesAgent("mac", "tart", imagesMac, api.Platform{OS: api.Linux, Arch: api.ARM64})
	images := m.settings().Settings.Images
	if len(images) != 1 || images[0].Name != "linux-arm64" {
		t.Errorf("images = %+v", images)
	}
}

func TestImagesNearest(t *testing.T) {
	var all []api.BlobSource
	for _, c := range "abcdefgh" {
		all = append(all, api.BlobSource{Agent: string(c)})
	}
	load, kept := map[string]int{}, 0
	for n := range 100 {
		m := "machine-" + string(rune('A'+n))
		full, fewer := imagesNearest(all, m), imagesNearest(all[1:], m)
		if len(full) != 3 {
			t.Fatalf("%s gets %d sources", m, len(full))
		}
		load[full[0].Agent]++
		if slices.Equal(full, fewer) {
			kept++
		}
	}
	if len(load) != len(all) || kept < 40 {
		t.Errorf("load = %v, %d of 100 machines keep their sources when one goes", load, kept)
	}
	if got := imagesNearest(all[:1], "a"); len(got) != 0 {
		t.Errorf("a machine is sent to itself: %+v", got)
	}
}

// TestImagesPeerTransfer exercises the real path from the server's image source
// selection through image.Manager and cache.Cache.Bring to cache.ServePeers over
// mTLS.
func TestImagesPeerTransfer(t *testing.T) {
	s := startServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	log := slog.New(slog.DiscardHandler)
	start := func(name string, fn func() error) {
		done := make(chan error, 1)
		go func() { done <- fn() }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	openPeer := func(link *agent.Link) (*blob.Store, *cache.Cache) {
		t.Helper()
		peerTLS, err := link.PeerTLS()
		if err != nil {
			t.Fatal(err)
		}
		blobs, err := blob.Open(ctx, blob.Options{Tiers: []config.Tier{{Path: t.TempDir(), Kind: "ssd"}}, Log: log,
			Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil }})
		if err != nil {
			t.Fatal(err)
		}
		return blobs, cache.New(cache.Options{Blobs: blobs, Server: link, Peer: peerTLS, Log: log})
	}

	one := s.imagesAgent("one", "qemu", imagesLinux)
	oneBlobs, oneCache := openPeer(one.link)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	start("serve peers", func() error { return oneCache.ServePeers(ctx, ln) })

	// Trailing slash verifies normalization does not produce a double slash.
	baseURL := "https://" + ln.Addr().String()
	one.facts.PeerURL = baseURL + "/"
	one.settings()

	two := s.imagesAgent("two", "qemu", imagesLinux)
	twoBlobs, twoCache := openPeer(two.link)
	mgr := image.New(image.Options{Dir: t.TempDir(), Blobs: twoBlobs, Bring: twoCache.Bring, Server: two.link, Log: log})
	start("image manager", func() error { return mgr.Run(ctx) })

	payload := []byte("runherd-image-peer-transfer-payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	w, err := oneBlobs.Create(int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		w.Abort()
		t.Fatal(err)
	} else if _, err := w.Commit(int64(len(payload))); err != nil {
		t.Fatal(err)
	}

	man := imagesManifest("linux-x64", imagesLinux, "a")
	man.Digest, man.Size = digest, int64(len(payload))
	order := one.spec("linux-x64").Build
	if order == nil {
		t.Fatal("expected build order on machine one")
	}
	if _, err := one.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
		t.Fatal(err)
	}
	one.has("linux-x64", digest)

	wantURL := baseURL + api.PeerBlobPath + digest
	syncResp := two.settings()
	if i := slices.IndexFunc(syncResp.Settings.Images, func(img api.ImageSpec) bool { return img.Name == "linux-x64" }); i < 0 ||
		len(syncResp.Settings.Images[i].Sources) != 1 || syncResp.Settings.Images[i].Sources[0].URL != wantURL {
		t.Fatalf("images = %+v, want source URL %q", syncResp.Settings.Images, wantURL)
	}

	mgr.Want(syncResp.Settings)
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		states := mgr.States()
		if j := slices.IndexFunc(states, func(st api.ImageState) bool { return st.Name == "linux-x64" }); j >= 0 && states[j].Phase == "ready" && states[j].Digest == digest {
			break
		} else if j >= 0 && states[j].Phase == "failed" {
			t.Fatalf("image transfer failed: %s", states[j].Message)
		}
		select {
		case <-mgr.Changed():
		case <-timer.C:
			t.Fatalf("timed out waiting for image; states=%+v", states)
		}
	}
	path, release, err := mgr.File("linux-x64")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, err := os.ReadFile(path); err != nil || string(got) != string(payload) {
		t.Fatalf("fetched image = %q, %v; want %q", got, err, payload)
	}

	// Empty or slash-only PeerURL omits the source URL while keeping the online holder.
	for _, peerURL := range []string{"", "/"} {
		one.facts.PeerURL = peerURL
		one.settings()
		if got := two.spec("linux-x64"); len(got.Sources) != 0 {
			t.Errorf("peerURL=%q: sources = %+v, want none", peerURL, got.Sources)
		}
		s.images.mu.Lock()
		lost := s.images.lost["linux-x64"]
		s.images.mu.Unlock()
		if !lost.IsZero() {
			t.Errorf("peerURL=%q: image marked lost at %v despite online holder", peerURL, lost)
		}
	}
}

func TestImagesPeerOrigin(t *testing.T) {
	for _, s := range []string{"https://peer#", "https://[abc:def]", "https://[::zzz]", "https://[192.0.2.1]", "https://[a:b:c]", "https://::1"} {
		if imagesHasPeerURL(s) {
			t.Errorf("accepted %q", s)
		}
	}
	if got := peerBlobURL("https://[2001:db8::1]:7471/", "sha256:abc"); got != "https://[2001:db8::1]:7471"+api.PeerBlobPath+"sha256:abc" {
		t.Errorf("peer URL = %q", got)
	}
}

func TestPruneKeepsLatestImageImport(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		s := &Server{db: db}
		at := time.Now().UTC().Truncate(time.Millisecond)
		for _, tc := range []struct {
			name     string
			delta    time.Duration
			reloaded bool
		}{
			{"same-time", 0, false},
			{"clock-went-back", -time.Hour, false},
			{"restart-within-millisecond", time.Microsecond, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				old := &store.Image{Name: tc.name, ID: tc.name + "-old", CreatedAt: at}
				next := &store.Image{Name: tc.name, ID: tc.name + "-new", CreatedAt: at.Add(tc.delta)}
				active := &store.Image{Name: tc.name, ID: tc.name + "-active", Active: true, CreatedAt: at}
				// Force the old row to appear first, as either database
				// can do when the created_at millisecond is the same.
				p := imagesPart{all: []*store.Image{old, next, active}, work: make(map[string]*imagesWork)}
				for _, b := range p.all {
					if err := db.PutImage(ctx, b); err != nil {
						t.Fatal(err)
					}
				}
				recordedID := next.ID
				if tc.reloaded {
					recordedID = ""
				}
				if err := p.prune(ctx, s, tc.name, recordedID); err != nil {
					t.Fatal(err)
				}
				if p.build(next.ID) == nil || p.build(old.ID) != nil || p.build(active.ID) == nil {
					t.Fatalf("retained builds: active=%t, previous import=%t, new import=%t", p.build(active.ID) != nil, p.build(old.ID) != nil, p.build(next.ID) != nil)
				}
			})
		}
	})
}

func TestImagesSourceDigest(t *testing.T) {
	s := startServer(t)
	one := s.imagesAgent("one", "qemu", imagesLinux)
	sha512Sum := "sha512:" + strings.Repeat("ab", 64)
	sha256Sum := "sha256:" + strings.Repeat("cd", 32)
	for i, tc := range []struct {
		name, digest string
		wantErr      bool
	}{
		{"sha512", sha512Sum, false},
		{"sha256", sha256Sum, false},
		{"empty", "", false},
		{"truncated", "sha512:" + strings.Repeat("ab", 40), true},
		{"unknown-alg", "md5:" + strings.Repeat("ab", 16), true},
		{"uppercase", "sha512:" + strings.Repeat("AB", 64), true},
	} {
		man := imagesManifest("linux-x64", imagesLinux, string('0'+byte(i)))
		man.SourceDigest = tc.digest
		got, err := one.report(api.ImageBuiltRequest{Manifest: man})
		if tc.wantErr {
			if !httpjson.IsCode(err, api.CodeBadRequest) {
				t.Errorf("%s: got err=%v, want BadRequest", tc.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		s.images.mu.Lock()
		rec := s.images.build(got.ID)
		s.images.mu.Unlock()
		if rec == nil {
			t.Fatalf("%s: recorded image %s not found", tc.name, got.ID)
		}
		var saved api.ImageManifest
		if err := json.Unmarshal([]byte(rec.Manifest), &saved); err != nil {
			t.Fatalf("%s: unmarshal manifest: %v", tc.name, err)
		}
		if saved.SourceDigest != tc.digest {
			t.Errorf("%s: saved SourceDigest = %q (len %d), want %q (len %d)", tc.name, saved.SourceDigest, len(saved.SourceDigest), tc.digest, len(tc.digest))
		}
	}
}

func TestImagesMacCA(t *testing.T) {
	s := startServer(t)
	mac := s.imagesAgent("mac", "tart", imagesMac)
	const testCA = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	s.images.mu.Lock()
	s.images.ca = testCA
	s.images.mu.Unlock()

	build := s.images.instructions(s.Server, s.cfg.Images["macos-arm64"])
	if build.CA != testCA {
		t.Fatalf("macOS ImageBuild.CA = %q, want %q", build.CA, testCA)
	}
	baseBuild := build
	baseBuild.CA = ""
	if imagesRecipe(build) == imagesRecipe(baseBuild) {
		t.Errorf("macOS recipe did not change when CA changed")
	}
	// Verify server propagates the CA into the agent's ImageSpec on sync.
	s.step()
	if got := mac.spec("macos-arm64").Build; got == nil || got.CA != testCA {
		t.Fatalf("macOS agent received Build=%+v, want CA=%q", got, testCA)
	}
}

func TestImagesPlanStableAcrossLoadChanges(t *testing.T) {
	s := startServer(t)
	room := api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 100}
	holdA := s.imagesAgent("hold-a", "qemu", imagesLinux)
	holdB := s.imagesAgent("hold-b", "qemu", imagesLinux)
	lackA := s.imagesAgent("lack-a", "qemu", imagesLinux)
	lackB := s.imagesAgent("lack-b", "qemu", imagesLinux)
	for _, m := range []*imagesAgent{holdA, holdB, lackA, lackB} {
		m.state.Room = room
		m.state.Mode = "dedicated"
		m.sync()
	}

	b, _ := imagesBuilder(t, holdA, holdB, lackA, lackB)
	order := b.spec("linux-x64").Build
	man := imagesManifest("linux-x64", imagesLinux, "a")
	man.Size = 2 << 20 // >= minSwarmBlobSize so plan.lacking and ring neighbors are included
	if _, err := b.report(api.ImageBuiltRequest{Build: order.ID, Manifest: man}); err != nil {
		t.Fatal(err)
	}
	b.has("linux-x64", man.Digest)
	for _, m := range []*imagesAgent{holdA, holdB} {
		m.has("linux-x64", man.Digest)
	}
	s.step()

	beforeView := s.images.view.Load()
	beforePlan := beforeView.plans["linux-x64"]
	if len(beforePlan.sources) != 2 || len(beforePlan.lacking) != 2 {
		t.Fatalf("unexpected initial plan: sources=%+v lacking=%+v", beforePlan.sources, beforePlan.lacking)
	}
	for _, src := range slices.Concat(beforePlan.sources, beforePlan.lacking) {
		if src.LoadPct != 0 {
			t.Fatalf("expected LoadPct=0 in imagesView plan, got %+v", src)
		}
	}
	beforeSpec := lackA.spec("linux-x64")
	for _, src := range beforeSpec.Sources {
		if src.LoadPct != 0 {
			t.Fatalf("expected LoadPct=0 in ImageSpec.Sources, got %+v", beforeSpec.Sources)
		}
	}

	// Change CPU load and Building state on a holder and a lacking peer.
	if _, err := s.fleet.Launch(t.Context(), fleet.Launch{
		Purpose:    api.PurposeGitHub,
		Size:       "runherd-linux",
		ScaleSetID: "ss-1",
		Prefer:     []string{holdA.id()},
	}); err != nil {
		t.Fatal(err)
	}
	holdA.state.Building = api.Resources{CPU: 2}
	lackA.state.Building = api.Resources{CPU: 2}
	holdA.sync()
	lackA.sync()
	s.step()

	afterView := s.images.view.Load()
	if afterView != beforeView {
		t.Fatalf("imagesView churned on CPU load change:\nbefore=%+v\nafter=%+v", beforeView.plans["linux-x64"], afterView.plans["linux-x64"])
	}
	afterSpec := lackA.spec("linux-x64")
	if !slices.Equal(afterSpec.Sources, beforeSpec.Sources) {
		t.Fatalf("ImageSpec.Sources changed on CPU load change:\nbefore=%+v\nafter=%+v", beforeSpec.Sources, afterSpec.Sources)
	}
}
