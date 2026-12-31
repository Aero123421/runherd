package image

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/vm"
)

var (
	linuxX64   = api.Platform{OS: api.Linux, Arch: api.X64}
	windowsX64 = api.Platform{OS: api.Windows, Arch: api.X64}
)

// machine is one computer. What is on its disk outlives the agent.
type machine struct {
	t     *testing.T
	dir   string
	blobs *blob.Store
	key   ed25519.PrivateKey // the server's
	web   *httptest.Server
	files map[string][]byte // on web

	free atomic.Int64  // on the disk
	room api.Resources // for VMs

	mu      sync.Mutex
	remote  map[string][]byte // blobs of other machines
	bring   error
	answer  error // of the server
	reports []api.ImageBuiltRequest

	*Manager
}

func init() {
	diskSpace = func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 30, Free: 1 << 30}, nil }
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	x := &machine{t: t, dir: t.TempDir(), remote: map[string][]byte{}, files: map[string][]byte{}, room: api.Resources{CPU: 16, MemoryMiB: 64 << 10}}
	x.free.Store(1 << 40)
	var err error
	if _, x.key, err = ed25519.GenerateKey(nil); err != nil {
		t.Fatal(err)
	}
	x.blobs, err = blob.Open(t.Context(), blob.Options{
		Tiers: []config.Tier{{Path: t.TempDir()}}, Log: slog.New(slog.DiscardHandler),
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: x.free.Load()}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	x.web = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := x.files[r.URL.Path]; ok {
			_, _ = w.Write(b)
		} else {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(x.web.Close)
	return x
}

// start runs a new agent until the returned function is called.
func (x *machine) start(b vm.Builder) (stop func()) {
	x.Manager = New(Options{
		Dir: x.dir, Blobs: x.blobs, Bring: x.fetchFrom, Server: x, HTTP: x.web.Client(), Log: slog.New(slog.DiscardHandler),
	})
	if b != nil {
		x.SetBuilder(b, func() api.Resources { return x.room })
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- x.Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			x.t.Error(err)
		}
	})
	x.t.Cleanup(stop)
	return stop
}

func (x *machine) fetchFrom(_ context.Context, digest string, size int64, sources []api.BlobSource) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	b, ok := x.remote[digest]
	switch {
	case x.bring != nil:
		return x.bring
	case !ok || len(sources) == 0 || int64(len(b)) != size:
		return errors.New("nobody has it")
	}
	w, err := x.blobs.Create(size)
	if err != nil {
		return err
	}
	defer w.Abort()
	if _, err := w.Write(b); err != nil {
		return err
	}
	_, err = w.Commit(size)
	return err
}

// Do is the server.
func (x *machine) Do(_ context.Context, method, path string, in, out any) (bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if method != http.MethodPost || path != "/agent/v1/images/built" {
		return false, fmt.Errorf("unexpected request: %s %s", method, path)
	}
	if x.answer != nil {
		return false, x.answer
	}
	r := in.(api.ImageBuiltRequest)
	x.reports = append(x.reports, r)
	*out.(*api.Image) = api.Image{ID: r.Build}
	if r.Build == "" {
		out.(*api.Image).ID = "img-imported"
	}
	return false, nil
}

func (x *machine) set(change func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	change()
}

func (x *machine) reported() []api.ImageBuiltRequest {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.reports
}

// want tells the machine what the server wants.
func (x *machine) want(specs ...api.ImageSpec) {
	x.Want(api.AgentSettings{Images: specs, SigningKey: base64.StdEncoding.EncodeToString(x.key.Public().(ed25519.PublicKey))})
}

// signed describes a build as the server does.
func (x *machine) signed(name string, p api.Platform, digest string, size int64) api.ImageSpec {
	doc, err := json.Marshal(api.ImageManifest{Name: name, Platform: p, Digest: digest, Size: size, DiskGiB: 64})
	if err != nil {
		x.t.Fatal(err)
	}
	return api.ImageSpec{
		Name: name, Platform: p, Digest: digest, Size: size, Manifest: string(doc),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(x.key, doc)),
		Sources:   []api.BlobSource{{Agent: "other", URL: "https://other:7471", Tier: "ssd"}},
	}
}

// elsewhere is a build that another machine has.
func (x *machine) elsewhere(name, content string) api.ImageSpec {
	sum := sha256.Sum256([]byte(content))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	x.set(func() { x.remote[digest] = []byte(content) })
	return x.signed(name, linuxX64, digest, int64(len(content)))
}

func (x *machine) state(name string) api.ImageState {
	x.t.Helper()
	for _, s := range x.States() {
		if s.Name == name {
			return s
		}
	}
	x.t.Fatalf("the machine says nothing about %s", name)
	return api.ImageState{}
}

// ready waits until new VMs start from a build.
func (x *machine) ready(spec api.ImageSpec) {
	x.t.Helper()
	x.eventually("the image to be ready", func() bool {
		s := x.state(spec.Name)
		return s.Phase == "ready" && s.Digest == spec.Digest && s.Message == ""
	})
}

func (x *machine) eventually(what string, cond func() bool) {
	x.t.Helper()
	for end := time.Now().Add(20 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			x.t.Fatalf("waited in vain for %s; states %+v, reports %+v", what, x.States(), x.reported())
		}
	}
}

func (x *machine) content(name string) string {
	x.t.Helper()
	path, release, err := x.File(name)
	if err != nil {
		return err.Error()
	}
	defer release()
	b, err := os.ReadFile(path)
	if err != nil {
		x.t.Fatal(err)
	}
	return string(b)
}

func TestCopy(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.start(nil)
	a, b := x.elsewhere("linux", "build A"), x.elsewhere("linux", "build B")
	x.want(a)
	x.ready(a)
	if got := x.content("linux"); got != "build A" {
		t.Errorf("content = %q", got)
	}

	// The old build stays in use until the new one is there.
	_, release, err := x.File("linux") // a VM
	_, another, err2 := x.File("linux")
	if err := errors.Join(err, err2); err != nil {
		t.Fatal(err)
	}
	dropped := false
	x.Manager.mu.Lock()
	x.images["linux"].ready.release = func() { dropped = true }
	x.Manager.mu.Unlock()
	x.set(func() { x.bring = errors.New("the cable is out") })
	x.want(b)
	x.eventually("the failure", func() bool { return strings.Contains(x.state("linux").Message, "the cable is out") })
	if s := x.state("linux"); s.Phase != "ready" || s.Digest != a.Digest || x.content("linux") != "build A" {
		t.Errorf("the old build should still be in use: %+v, %q", s, x.content("linux"))
	}
	x.set(func() { x.bring = nil })
	x.Manager.mu.Lock()
	x.images["linux"].retry = time.Time{} // some time later
	x.Manager.mu.Unlock()
	x.want(b)
	x.ready(b)
	if got := x.content("linux"); got != "build B" {
		t.Errorf("content = %q", got)
	}
	release()
	release() // counts once
	x.Manager.mu.Lock()
	early := dropped
	x.Manager.mu.Unlock()
	another()
	if early || !dropped {
		t.Errorf("a build that a VM uses should stay exactly as long as the VM (%v, %v)", early, dropped)
	}

	x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
	if s := x.state("linux"); s.Phase != "missing" || !strings.Contains(s.Message, "no build yet") {
		t.Errorf("the server took the build back, but the machine says %+v", s)
	}
	if got := x.content("linux"); !strings.Contains(got, "not ready") {
		t.Errorf("content = %q", got)
	}
}

func TestSignature(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.start(nil)
	good := x.elsewhere("linux", "good")
	bad := x.elsewhere("linux", "bad")
	for name, change := range map[string]func(*api.ImageSpec){
		"no signature":     func(s *api.ImageSpec) { s.Signature = "" },
		"other manifest":   func(s *api.ImageSpec) { s.Manifest = bad.Manifest },
		"other digest":     func(s *api.ImageSpec) { s.Digest, s.Size = bad.Digest, bad.Size },
		"other size":       func(s *api.ImageSpec) { s.Size++ },
		"other image":      func(s *api.ImageSpec) { s.Name = "windows" },
		"other platform":   func(s *api.ImageSpec) { s.Platform = windowsX64 },
		"other key signed": func(s *api.ImageSpec) { *s = newMachine(t).elsewhere("linux", "good") },
	} {
		spec := good
		change(&spec)
		x.want(spec)
		x.eventually(name+" to be refused", func() bool {
			s := x.state(spec.Name)
			return s.Phase == "failed" && strings.Contains(s.Message, "is not used")
		})
		if _, err := x.blobs.Open(spec.Digest); err == nil {
			t.Errorf("%s: the blob was copied", name)
		}
		x.want()
	}
	x.want(good)
	x.ready(good)

	// Another server, whose word counts from now on.
	other := newMachine(t)
	x.key = other.key
	x.want(good)
	x.eventually("the build of the old server to be refused", func() bool { return x.state("linux").Phase == "failed" })
	mine := x.signed("linux", linuxX64, good.Digest, good.Size)
	x.want(mine)
	x.ready(mine)
}

func TestNobodyHasIt(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.start(nil)
	spec := x.elsewhere("linux", "build")
	alone := spec
	alone.Sources = nil
	x.want(alone)
	x.eventually("a message", func() bool {
		s := x.state("linux")
		return s.Phase == "missing" && strings.Contains(s.Message, "No machine")
	})
	now := time.Now()
	x.want(spec)
	x.ready(spec)
	if d := time.Since(now); d > 3*time.Second {
		t.Errorf("the copy began %s after somebody had the build", d)
	}
}

// TestRestart starts the agent again while the server cannot be reached.
func TestRestart(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	stop := x.start(nil)
	spec := x.elsewhere("linux", "build")
	x.want(spec)
	x.ready(spec)
	stop()

	stop = x.start(nil)
	x.ready(spec)
	if got := x.content("linux"); got != "build" {
		t.Errorf("content = %q", got)
	}
	stop()

	// The blob is gone, for example because somebody cleaned up the disk.
	x.blobs.Delete(spec.Digest)
	stop = x.start(nil)
	x.ready(spec)
	stop()

	// A damaged record costs time, but nothing else.
	if err := os.WriteFile(filepath.Join(x.dir, recordFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.start(nil)
	if s := x.States(); len(s) != 0 {
		t.Errorf("states = %+v", s)
	}
	x.want(spec)
	x.ready(spec)
}

// TestRollback goes from build to build on the machine that makes them, and back.
// Besides the one in use the cache must not drop the one before it.
func TestRollback(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	fails := builder(func(context.Context, vm.Build) error { return errors.New("KVM is busy") })
	stop := x.start(fails)
	use := func(spec api.ImageSpec, idle int64) {
		t.Helper()
		x.want(spec)
		x.ready(spec)
		x.eventually(fmt.Sprint(idle, " bytes that the cache may drop"), func() bool { return x.blobs.Idle(x.dir) == idle })
	}
	made := func(id string, size int) api.ImageSpec {
		t.Helper()
		file := filepath.Join(t.TempDir(), id)
		if err := os.WriteFile(file, bytes.Repeat([]byte(id), size), 0o600); err != nil {
			t.Fatal(err)
		}
		b, release, err := x.store(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		reports := len(x.reported())
		man := &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: b.Digest, Size: b.Size}
		x.finish(&result{Name: "linux", Report: api.ImageBuiltRequest{Build: id, Manifest: man}, release: release})
		poke(x.wake)
		x.eventually("the report", func() bool { return len(x.reported()) > reports })
		spec := x.signed("linux", linuxX64, b.Digest, b.Size)
		spec.Sources = nil
		return spec
	}
	use(x.elsewhere("linux", ""), 0)
	a := made("a", 1)
	use(a, 0)
	b := made("b", 10)
	use(b, 0)

	stop()
	x.images["linux"].ready.done() // like all others, this one ends with the process
	for _, r := range x.kept.Results {
		r.release()
	}
	x.start(fails)
	use(b, 0)
	use(a, 0)

	c := made("c", 100)
	use(c, 10)
	use(x.elsewhere("linux", "made by another machine"), 11)

	// When there is no room left, the old one is not worth more than a new one.
	x.free.Store(2 * hostinfo.DiskReserve(1<<40))
	d := made("d", 100)
	use(d, 23)
	e := made("e", 20)
	use(e, 0)
	other := x.elsewhere("other", "an image that needs the room of d")
	x.want(e, other)
	x.ready(other)
	if _, _, err := x.store(t.Context(), filepath.Join(x.dir, recordFile)); !errors.Is(err, blob.ErrFull) {
		t.Errorf("only images in use are left, and they stay: %v", err)
	}

	// A build needs room to work in.
	x.free.Store(1 << 40)
	use(made("f", 20), other.Size)
	x.free.Store(hostinfo.DiskReserve(1<<40) + workSpace - other.Size - 1)
	if _, _, err := x.make(t.Context(), x.cloud("img")); err == nil || !strings.Contains(err.Error(), "KVM is busy") {
		t.Errorf("the build failed: %v", err)
	}
}

// builder is a hypervisor.
type builder func(ctx context.Context, b vm.Build) error

func (f builder) Build(ctx context.Context, b vm.Build) error { return f(ctx, b) }

// cloud puts a disk image and its checksum on the web and returns an order for a
// build from it.
func (x *machine) cloud(id string) api.ImageSpec {
	x.t.Helper()
	file := filepath.Join(x.t.TempDir(), "cloud.img")
	raw := bytes.Repeat([]byte("cloud"), 200_000)
	raw = raw[:len(raw)/512*512]
	copy(raw[510:], []byte{0x55, 0xaa})
	if err := errors.Join(os.WriteFile(file+".raw", raw, 0o600), disk.Convert(x.t.Context(), file, disk.QCOW2, file+".raw")); err != nil {
		x.t.Fatal(err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		x.t.Fatal(err)
	}
	x.files["/noble/cloud.img"] = b
	x.files["/noble/SHA256SUMS"] = fmt.Appendf(nil, "%064d *other.img\n%x *cloud.img\n", 0, sha256.Sum256(b))
	return api.ImageSpec{Name: "linux", Platform: linuxX64, Build: &api.ImageBuild{ID: id, Source: x.web.URL + "/noble/cloud.img", Provision: "echo the owner's part"}}
}

// installs is a builder that does its work: it writes into the disk.
func installs(b vm.Build) error {
	raw := b.Disk + ".raw"
	if err := disk.Convert(context.Background(), raw, disk.Raw, b.Disk); err != nil {
		return err
	}
	f, err := os.OpenFile(raw, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteAt([]byte("installed"), 1<<20)
	if err = errors.Join(err, f.Close(), os.Remove(b.Disk)); err != nil {
		return err
	}
	if err := disk.Convert(context.Background(), b.Disk, disk.QCOW2, raw); err != nil {
		return err
	}
	return os.WriteFile(b.Console, []byte("boot\x1b[0m messages\r\nrunherd-image "+b.ID+" ok runner=2.330.0 docker=29 done=1\r\n[  9.9] Power down\r\n"), 0o600)
}

func TestBuild(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.room.CPU = 3 // less than the 4 that a build would like
	order := x.cloud("img-1")
	builds := 0
	b := builder(func(_ context.Context, b vm.Build) error {
		builds++
		info, err := disk.Stat(b.Disk)
		if err != nil || info.Format != disk.QCOW2 || info.Size != diskGiB<<30 || b.Resources != (api.Resources{CPU: 3, MemoryMiB: 4 << 10, DiskGiB: diskGiB}) || b.Platform != linuxX64 {
			t.Errorf("build = %+v, disk = %+v, %v", b, info, err)
		}
		seed, err := os.ReadFile(b.Seed)
		if err != nil || !bytes.Contains(seed, []byte("#cloud-config")) || !bytes.Contains(seed, []byte("echo the owner's part")) || !bytes.Contains(seed, []byte("img-1")) {
			t.Errorf("the seed is not complete: %v", err)
		}
		if s := x.state("linux"); s.Phase != "building" || s.Message == "" || x.Building() != b.Resources {
			t.Errorf("state = %+v, building = %+v", s, x.Building())
		}
		return installs(b)
	})
	x.set(func() { x.answer = errors.New("no route to host") })
	stop := x.start(b)
	x.want(order)
	x.eventually("the build", func() bool {
		x.Manager.mu.Lock()
		defer x.Manager.mu.Unlock()
		return x.unheard > 0
	})
	if got := x.Building(); got != (api.Resources{}) {
		t.Errorf("after the build it still takes %+v", got)
	}
	stop()

	// The report survives the restart, and nothing is built twice.
	x.set(func() { x.answer = nil })
	x.start(b)
	x.want(order)
	x.eventually("the report", func() bool { return len(x.reported()) == 1 })
	r := x.reported()[0]
	if r.Build != "img-1" || r.Error != "" || r.Manifest == nil {
		t.Fatalf("report = %+v", r)
	}
	man := *r.Manifest
	if man.Name != "linux" || man.Platform != linuxX64 || man.DiskGiB != diskGiB || man.RunnerVersion != "2.330.0" || man.Source != order.Build.Source ||
		man.SourceDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(x.files["/noble/cloud.img"])) || time.Since(man.BuiltAt) > time.Minute {
		t.Errorf("manifest = %+v", man)
	}
	spec := x.signed("linux", linuxX64, man.Digest, man.Size)
	spec.Sources = nil
	x.want(spec)
	x.ready(spec)
	if builds != 1 {
		t.Errorf("%d builds", builds)
	}

	path, release, err := x.File("linux")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	raw := filepath.Join(t.TempDir(), "raw")
	if err := disk.Convert(t.Context(), raw, disk.Raw, path); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := make([]byte, 1<<20+9)
	if _, err := io.ReadFull(f, got); err != nil || string(got[:5]) != "cloud" || string(got[1<<20:]) != "installed" {
		t.Errorf("the disk has the wrong content: %v", err)
	}
	if left, _ := os.ReadDir(filepath.Join(x.dir, workDir)); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestBuildFails(t *testing.T) {
	console := func(text string) builder {
		return func(_ context.Context, b vm.Build) error { return os.WriteFile(b.Console, []byte(text), 0o600) }
	}
	works := builder(func(_ context.Context, b vm.Build) error { return installs(b) })
	for name, c := range map[string]struct {
		change  func(x *machine, b *api.ImageBuild)
		builder vm.Builder
		want    []string
	}{
		"no hypervisor":  {want: []string{"no hypervisor"}},
		"small machine":  {builder: works, change: func(x *machine, _ *api.ImageBuild) { x.room.MemoryMiB = 1536 }, want: []string{"at least 2 CPUs and 2GiB", "only use 16 and 1.5GiB"}},
		"full disk":      {builder: works, change: func(x *machine, _ *api.ImageBuild) { x.free.Store(30 << 30) }, want: []string{"this takes 20GiB, and 10GiB are left"}},
		"VM":             {builder: builder(func(context.Context, vm.Build) error { return errors.New("KVM is busy") }), want: []string{"KVM is busy", "shows nothing"}},
		"script":         {builder: console("starting\nrunherd-image img-1 failed at \"Updating\", line 7\nbye"), want: []string{`the installation failed at "Updating", line 7`, "starting", "bye"}},
		"crash":          {builder: console(strings.Repeat("noise\n", 20_000) + "kernel panic"), want: []string{"before everything was installed", "kernel panic"}},
		"another build":  {builder: console("runherd-image img-0 ok runner=1 done=1"), want: []string{"before everything was installed"}},
		"wrong checksum": {builder: works, change: func(x *machine, _ *api.ImageBuild) { x.files["/noble/cloud.img"][5000]++ }, want: []string{"its checksum is"}},
		"no checksum":    {builder: works, change: func(x *machine, _ *api.ImageBuild) { delete(x.files, "/noble/SHA256SUMS") }, want: []string{"no checksum", "SHA512SUMS"}},
		"not https":      {builder: works, change: func(_ *machine, b *api.ImageBuild) { b.Source = strings.Replace(b.Source, "https", "http", 1) }, want: []string{"must be an address that starts with https://"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newMachine(t)
			order := x.cloud("img-1")
			if c.change != nil {
				c.change(x, order.Build)
			}
			x.start(c.builder)
			x.want(order)
			x.eventually("the report", func() bool { return len(x.reported()) > 0 })
			r := x.reported()[0]
			if r.Build != "img-1" || r.Manifest != nil || len(r.Error) > 4000 {
				t.Errorf("report = %+v", r)
			}
			for _, w := range c.want {
				if !strings.Contains(r.Error, w) {
					t.Errorf("%q should be in %q", w, r.Error)
				}
			}
			x.want(order) // until the server has decided what comes next
			time.Sleep(50 * time.Millisecond)
			if n := len(x.reported()); n != 1 {
				t.Errorf("%d reports", n)
			}
		})
	}
}

// TestBuildStops ends the agent, and later the server's wish, during a build.
func TestBuildStops(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	order := x.cloud("img-1")
	started, ended := make(chan struct{}, 9), make(chan struct{}, 9)
	hangs := builder(func(ctx context.Context, b vm.Build) error {
		started <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		return ctx.Err()
	})
	stop := x.start(hangs)
	x.want(order)
	<-started
	stop()
	<-ended

	stop = x.start(hangs)
	time.Sleep(50 * time.Millisecond)
	if len(started) > 0 {
		t.Error("the order may be old, so the agent should wait for the server")
	}
	x.want(order)
	<-started
	x.want(api.ImageSpec{Name: "linux", Platform: linuxX64}) // somebody else does it
	<-ended
	x.eventually("the end of the build", func() bool { return x.state("linux").Phase == "missing" })
	stop()
	if r := x.reported(); len(r) > 0 {
		t.Errorf("reports = %+v", r)
	}
}

func TestImport(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.cloud("")
	dir := t.TempDir()
	qcow2, raw, thin, text := filepath.Join(dir, "a.qcow2"), filepath.Join(dir, "a.raw"), filepath.Join(dir, "thin.qcow2"), filepath.Join(dir, "a.txt")
	for _, err := range []error{
		os.WriteFile(qcow2, x.files["/noble/cloud.img"], 0o600),
		disk.Convert(t.Context(), raw, disk.Raw, qcow2),
		disk.CreateOverlay(thin, qcow2, 1<<30),
		os.WriteFile(text, bytes.Repeat([]byte("not a disk "), 1000), 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(name, file, want string) {
		t.Helper()
		if err := Import(t.Context(), x.dir, name, file); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	refused("windows", raw, "has not talked to its server yet")

	x.start(nil)
	windows, linux := api.ImageSpec{Name: "windows", Platform: windowsX64}, x.elsewhere("linux", "a build")
	x.want(windows, linux)
	x.ready(linux)
	if s := x.state("windows"); s.Phase != "missing" || !strings.Contains(s.Message, "runherd image import windows <file>") {
		t.Errorf("the machine should say how to import: %+v", s)
	}
	refused("macos", raw, "it can take windows, linux")
	refused("windows", text, "not a disk image")
	refused("windows", thin, "only the difference")
	refused("windows", filepath.Join(dir, "nothing"), "nothing")
	huge := filepath.Join(dir, "huge.raw")
	if err := errors.Join(os.WriteFile(huge, append(make([]byte, 510), 0x55, 0xaa), 0o600), os.Truncate(huge, 1<<30)); err != nil {
		t.Fatal(err)
	}
	refused("windows", huge, "this takes 1GiB, and 972.8MiB are left")
	x.free.Store(20<<30 + 1000)
	if _, _, err := x.convert(t.Context(), windows, raw); err == nil || !strings.Contains(err.Error(), "and 1000B are left") {
		t.Errorf("a copy that does not fit: %v", err)
	}
	x.free.Store(1 << 40)

	if err := Import(t.Context(), x.dir, "windows", raw); err != nil {
		t.Fatal(err)
	}
	x.eventually("the import", func() bool {
		return strings.Contains(x.state("windows").Message, "runherd image activate img-imported")
	})
	if left, _ := os.ReadDir(filepath.Join(x.dir, importDir)); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	r := x.reported()
	if len(r) != 1 || r[0].Build != "" || r[0].Manifest.Name != "windows" || r[0].Manifest.Platform != windowsX64 || r[0].Manifest.DiskGiB != 1 {
		t.Fatalf("reports = %+v", r)
	}
	man := r[0].Manifest
	path, release, err := x.blobs.Pin(t.Context(), man.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := disk.Stat(path); err != nil || info.Format != disk.VHDX {
		t.Errorf("Windows starts from VHDX, not %+v, %v", info, err)
	}
	release()
	spec := x.signed("windows", windowsX64, man.Digest, man.Size)
	spec.Sources = nil
	x.want(spec, linux)
	x.ready(spec)

	// The server says no.
	x.set(func() { x.answer = httpjson.Errorf(api.CodeForbidden, "machine a may not import linux") })
	past := time.Now().Add(-time.Minute) // a file that is still growing is left alone
	if err := errors.Join(Import(t.Context(), x.dir, "linux", qcow2), os.Chtimes(filepath.Join(x.dir, importDir, "linux"), past, past)); err != nil {
		t.Fatal(err)
	}
	poke(x.wake)
	x.eventually("the refusal", func() bool { return strings.Contains(x.state("linux").Message, "may not import linux") })
	if s := x.state("linux"); s.Phase != "ready" || s.Digest != linux.Digest {
		t.Errorf("the image in use should stay: %+v", s)
	}
}
