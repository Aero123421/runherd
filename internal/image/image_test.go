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
	t.Cleanup(func() { <-x.blobs.Done() })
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

func (x *machine) initManager() {
	x.Manager = New(Options{
		Dir: x.dir, Blobs: x.blobs, Bring: x.fetchFrom, Server: x, HTTP: x.web.Client(), Log: slog.New(slog.DiscardHandler),
	})
}

// start runs a new agent until the returned function is called.
func (x *machine) start(b vm.Builder) (stop func()) {
	x.initManager()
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
		"full disk":      {builder: works, change: func(x *machine, _ *api.ImageBuild) { x.free.Store(30 << 30) }, want: []string{"this takes 36GiB, and 10GiB are left"}},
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

func TestConcurrentImport(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancel", false: "complete"}[cancelFirst], func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "linux")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, w := io.Pipe()
			defer w.Close()
			done := make(chan error, 1)
			go func() {
				err := publishImport(ctx, dst, r)
				r.CloseWithError(err)
				done <- err
			}()
			// Wait until the first writer has opened its own staging file.
			if _, err := io.WriteString(w, "first"); err != nil {
				t.Fatal(err)
			}
			if err := publishImport(t.Context(), dst, strings.NewReader("second image")); err != nil {
				t.Fatal(err)
			}
			assertImage := func(want string) {
				t.Helper()
				if got, err := os.ReadFile(dst); err != nil || string(got) != want {
					t.Fatalf("published %q, %v, want %q", got, err, want)
				}
			}
			assertImage("second image")
			if cancelFirst {
				cancel()
			} else if _, err := io.WriteString(w, " image"); err != nil {
				t.Fatal(err)
			}
			w.Close()
			err := <-done
			if cancelFirst {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				assertImage("second image")
			} else {
				if err != nil {
					t.Fatal(err)
				}
				assertImage("first image")
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatalf("unexpected files after import: %v, %v", entries, err)
			}
		})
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

func TestRestoreProtectsReadyAndResultsFromGC(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	fast, slow, imgDir := t.TempDir(), t.TempDir(), t.TempDir()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	space := func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil }
	openBlobs := func(ctx context.Context) *blob.Store {
		t.Helper()
		b, err := blob.Open(ctx, blob.Options{
			Tiers: []config.Tier{
				{Path: fast, Kind: "ssd", Max: 10 * mib},
				{Path: slow, Kind: "hdd", Max: 100 * mib},
			},
			DemoteAfter: time.Hour,
			Log:         slog.New(slog.DiscardHandler),
			Space:       space,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	writeRawBlob := func(tier string, data []byte) api.BlobState {
		t.Helper()
		sum := sha256.Sum256(data)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		h := strings.TrimPrefix(digest, "sha256:")
		p := filepath.Join(tier, "blobs", h[:2], h)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-24 * time.Hour)
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		return api.BlobState{Digest: digest, Size: int64(len(data))}
	}
	blobFile := func(tier, digest string) string {
		h := strings.TrimPrefix(digest, "sha256:")
		return filepath.Join(tier, "blobs", h[:2], h)
	}

	// Place readyData (6 MiB) on HDD and resultData (6 MiB) on SSD (only copy).
	// SSD limit is 10 MiB, so promoting readyData before holding resultData would
	// evict resultData. Backdating both files ensures blobs.Run's initial tidy would
	// demote/evict them if Restore had not pinned them first.
	readyData := bytes.Repeat([]byte("R"), 6*mib)
	resultData := bytes.Repeat([]byte("B"), 6*mib)
	readyState := writeRawBlob(slow, readyData)
	resultState := writeRawBlob(fast, resultData)
	resultSSD := blobFile(fast, resultState.Digest)

	readyDoc, err := json.Marshal(api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size, DiskGiB: 64})
	if err != nil {
		t.Fatal(err)
	}
	readySpec := api.ImageSpec{
		Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size,
		Manifest: string(readyDoc), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, readyDoc)),
	}
	rec := record{
		Ready: map[string]api.ImageSpec{"linux": readySpec},
		Results: []*result{{
			Name:   "linux",
			ID:     "img-rollback",
			While:  readyState.Digest,
			Used:   true,
			Report: api.ImageBuiltRequest{Build: "b-old", Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: resultState.Digest, Size: resultState.Size}},
		}},
	}
	rawRec, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, recordFile), rawRec, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	b2 := openBlobs(ctx2)
	mgr := New(Options{Dir: imgDir, Blobs: b2, Log: slog.New(slog.DiscardHandler)})

	// Canceled Restore must not clear persisted Ready/Results.
	canceled, stopCanceled := context.WithCancel(ctx2)
	stopCanceled()
	mgr.Restore(canceled)
	mgr.mu.Lock()
	if len(mgr.kept.Ready) != 1 || len(mgr.kept.Results) != 1 || mgr.restored {
		t.Fatalf("canceled Restore mutated state: ready=%v results=%v restored=%v", mgr.kept.Ready, mgr.kept.Results, mgr.restored)
	}
	mgr.mu.Unlock()

	// Restore pins both ready and rollback result before blobs.Run starts.
	mgr.Restore(ctx2)
	if got := b2.Idle(fast) + b2.Idle(slow); got != 0 {
		t.Errorf("Idle after Restore = %d, want 0", got)
	}
	// Starting blobs.Run and cache GC Delete must not drop or demote either pinned blob.
	blobsDone := make(chan error, 1)
	go func() { blobsDone <- b2.Run(ctx2) }()
	b2.Delete(readyState.Digest, resultState.Digest)
	if _, err := os.Stat(resultSSD); err != nil {
		t.Fatalf("rollback result on SSD was lost during Restore/GC: %v", err)
	}
	path, releaseReady, err := mgr.File("linux")
	if err != nil {
		t.Fatalf("ready image missing after Restore: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, readyData) {
		t.Fatalf("ready image content wrong: %d bytes, %v", len(got), err)
	}
	releaseReady()

	// Calling Restore again or Run after Restore must not double-pin; releasing
	// both pins lets Delete remove them.
	mgr.Restore(ctx2)
	runCtx, stopRun := context.WithCancel(ctx2)
	runDone := make(chan error, 1)
	go func() { runDone <- mgr.Run(runCtx) }()
	stopRun()
	if err := <-runDone; err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	mgr.use("linux", nil, api.ImageSpec{})
	mgr.forget(func(*result) bool { return true })
	mgr.mu.Unlock()
	if f, err := b2.Open(readyState.Digest); err == nil {
		_ = f.Close()
		t.Error("ready blob remained after single release (possible double pin)")
	}
	if f, err := b2.Open(resultState.Digest); err == nil {
		_ = f.Close()
		t.Error("result blob remained after single release (possible double pin)")
	}
	cancel2()
	if err := <-blobsDone; err != nil {
		t.Fatal(err)
	}
}

func TestRestorePartialDoesNotDoublePin(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	fast, slow, imgDir := t.TempDir(), t.TempDir(), t.TempDir()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var blockSpace atomic.Bool
	promoting := make(chan struct{}, 1)
	unblock := make(chan struct{})
	space := func(string) (hostinfo.Disk, error) {
		if blockSpace.Load() {
			select {
			case promoting <- struct{}{}:
			default:
			}
			<-unblock
		}
		return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil
	}
	writeRawBlob := func(tier string, data []byte) api.BlobState {
		t.Helper()
		sum := sha256.Sum256(data)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		h := strings.TrimPrefix(digest, "sha256:")
		p := filepath.Join(tier, "blobs", h[:2], h)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return api.BlobState{Digest: digest, Size: int64(len(data))}
	}

	readyData := bytes.Repeat([]byte("R"), 2*mib)
	r1Data := bytes.Repeat([]byte("1"), 2*mib)
	r2Data := bytes.Repeat([]byte("2"), 2*mib)
	readyState := writeRawBlob(slow, readyData)
	r1State := writeRawBlob(fast, r1Data)
	r2State := writeRawBlob(fast, r2Data)

	readyDoc, err := json.Marshal(api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size, DiskGiB: 64})
	if err != nil {
		t.Fatal(err)
	}
	readySpec := api.ImageSpec{
		Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size,
		Manifest: string(readyDoc), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, readyDoc)),
	}
	r1 := &result{
		Name: "linux", ID: "img-r1", While: readyState.Digest, Used: true,
		Report: api.ImageBuiltRequest{Build: "b-1", Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: r1State.Digest, Size: r1State.Size}},
	}
	r2 := &result{
		Name: "linux", ID: "img-r2", While: readyState.Digest, Used: true,
		Report: api.ImageBuiltRequest{Build: "b-2", Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: r2State.Digest, Size: r2State.Size}},
	}
	rawRec, err := json.Marshal(record{
		Ready:   map[string]api.ImageSpec{"linux": readySpec},
		Results: []*result{r1, r2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, recordFile), rawRec, 0o600); err != nil {
		t.Fatal(err)
	}

	bCtx, bCancel := context.WithCancel(t.Context())
	defer bCancel()
	b, err := blob.Open(bCtx, blob.Options{
		Tiers: []config.Tier{
			{Path: fast, Kind: "ssd", Max: 100 * mib},
			{Path: slow, Kind: "hdd", Max: 100 * mib},
		},
		Log:   slog.New(slog.DiscardHandler),
		Space: space,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := New(Options{Dir: imgDir, Blobs: b, Log: slog.New(slog.DiscardHandler)})

	// Part 1: cancel Restore while ready promotion is blocked in Space; holds on
	// results must be released and restored must remain false.
	idleBefore := b.Idle(fast)
	blockSpace.Store(true)
	ctx1, cancel1 := context.WithCancel(bCtx)
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		mgr.Restore(ctx1)
	}()
	<-promoting
	cancel1()
	<-done1
	if got := b.Idle(fast); got != idleBefore {
		close(unblock)
		t.Fatalf("Idle(fast) after canceled Restore = %d, want %d (leaked hold)", got, idleBefore)
	}
	close(unblock)
	blockSpace.Store(false)

	mgr.mu.Lock()
	if mgr.restored {
		mgr.mu.Unlock()
		t.Fatal("canceled Restore marked restored=true")
	}
	if len(mgr.kept.Ready) != 1 || len(mgr.kept.Results) != 2 {
		mgr.mu.Unlock()
		t.Fatalf("canceled Restore dropped state: ready=%d results=%d", len(mgr.kept.Ready), len(mgr.kept.Results))
	}
	mgr.mu.Unlock()

	// Part 2: simulate a partial restore that already pinned Results[0] and the
	// ready image before cancellation, then run Restore again to completion.
	mgr.mu.Lock()
	mgr.kept.Results[0].release = b.Hold(r1State.Digest)
	if mgr.kept.Results[0].release == nil {
		mgr.mu.Unlock()
		t.Fatal("expected Hold(r1) to succeed")
	}
	readyPath, readyRelease, err := b.Pin(bCtx, readyState.Digest)
	if err != nil {
		mgr.mu.Unlock()
		t.Fatal(err)
	}
	mgr.state("linux").ready = &local{digest: readyState.Digest, path: readyPath, users: 1, release: readyRelease}
	mgr.mu.Unlock()

	mgr.Restore(bCtx)
	b.Delete(readyState.Digest, r1State.Digest, r2State.Digest)
	for name, d := range map[string]string{"ready": readyState.Digest, "r1": r1State.Digest, "r2": r2State.Digest} {
		f, err := b.Open(d)
		if err != nil {
			t.Fatalf("%s was lost before release: %v", name, err)
		}
		_ = f.Close()
	}

	// Releasing each image once must delete every blob (no double pin).
	mgr.mu.Lock()
	mgr.use("linux", nil, api.ImageSpec{})
	mgr.forget(func(*result) bool { return true })
	mgr.mu.Unlock()
	for name, d := range map[string]string{"ready": readyState.Digest, "r1": r1State.Digest, "r2": r2State.Digest} {
		if f, err := b.Open(d); err == nil {
			_ = f.Close()
			t.Errorf("%s remained after single release (double pin)", name)
		}
	}
}

func TestImportKeepsSourceOnSaveFailure(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.cloud("")
	// Drive the first report ourselves so a second scan cannot claim the source.
	x.initManager()
	x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
	if err := os.MkdirAll(filepath.Join(x.dir, importDir), 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(x.dir, importDir, "linux")
	if err := os.WriteFile(dst, x.files["/noble/cloud.img"], 0o600); err != nil {
		t.Fatal(err)
	}
	// Block saving images.json by placing a directory at images.json.new.
	blocker := filepath.Join(x.dir, recordFile+".new")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}

	x.take(t.Context(), "linux")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("import source was removed after failed save: %v", err)
	}

	// Once saving works again, reporting the result persists images.json and
	// cleans up the retained import source file.
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if len(x.kept.Results) != 1 {
		t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
	}
	x.tell(t.Context(), x.kept.Results[0])
	x.eventually("the imported image report", func() bool {
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		got, err := load(x.dir)
		return err == nil && len(got.Results) == 1 && got.Results[0].ID == "img-imported"
	})
}

func TestRestoreResultsWaitForVerificationAndPreserveHDD(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	fast, slow, imgDir := t.TempDir(), t.TempDir(), t.TempDir()
	space := func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil }
	writeRawBlob := func(tier, digest string, synced bool, data []byte) string {
		t.Helper()
		h := strings.TrimPrefix(digest, "sha256:")
		if !synced {
			h += ".new"
		}
		p := filepath.Join(tier, "blobs", h[:2], h)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	digestOf := func(data []byte) string {
		sum := sha256.Sum256(data)
		return "sha256:" + hex.EncodeToString(sum[:])
	}

	validNewData := bytes.Repeat([]byte("V"), 2*mib)
	corruptNewData := bytes.Repeat([]byte("C"), mib)
	hddData := bytes.Repeat([]byte("H"), mib)
	missingData := bytes.Repeat([]byte("M"), mib)
	dValidNew := digestOf(validNewData)
	dCorruptNew := digestOf(corruptNewData)
	dHDD := digestOf(hddData)
	dMissing := digestOf(missingData)

	corruptBytes := bytes.Clone(corruptNewData)
	corruptBytes[0] ^= 0xff
	writeRawBlob(slow, dValidNew, false, validNewData)
	writeRawBlob(fast, dCorruptNew, false, corruptBytes)
	writeRawBlob(slow, dHDD, true, hddData)

	rec := record{
		Results: []*result{
			{Name: "valid-new", Report: api.ImageBuiltRequest{Build: "b-1", Manifest: &api.ImageManifest{Name: "valid-new", Platform: linuxX64, Digest: dValidNew, Size: int64(len(validNewData))}}},
			{Name: "corrupt-new", Report: api.ImageBuiltRequest{Build: "b-2", Manifest: &api.ImageManifest{Name: "corrupt-new", Platform: linuxX64, Digest: dCorruptNew, Size: int64(len(corruptNewData))}}},
			{Name: "demoted-hdd", Report: api.ImageBuiltRequest{Build: "b-3", Manifest: &api.ImageManifest{Name: "demoted-hdd", Platform: linuxX64, Digest: dHDD, Size: int64(len(hddData))}}},
			{Name: "missing", Report: api.ImageBuiltRequest{Build: "b-4", Manifest: &api.ImageManifest{Name: "missing", Platform: linuxX64, Digest: dMissing, Size: int64(len(missingData))}}},
		},
	}
	rawRec, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, recordFile), rawRec, 0o600); err != nil {
		t.Fatal(err)
	}

	bCtx, bCancel := context.WithCancel(t.Context())
	defer bCancel()
	b, err := blob.Open(bCtx, blob.Options{
		Tiers: []config.Tier{
			{Path: fast, Kind: "ssd", Max: 100 * mib},
			{Path: slow, Kind: "hdd", Max: 100 * mib},
		},
		Log:   slog.New(slog.DiscardHandler),
		Space: space,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := New(Options{Dir: imgDir, Blobs: b, Log: slog.New(slog.DiscardHandler)})
	finish := mgr.Hold()
	finish(bCtx)

	mgr.mu.Lock()
	kept := make(map[string]*result, len(mgr.kept.Results))
	for _, r := range mgr.kept.Results {
		kept[r.Name] = r
	}
	mgr.mu.Unlock()

	if kept["corrupt-new"] != nil {
		t.Error("corrupt .new result was kept instead of forgotten")
	}
	if kept["missing"] != nil {
		t.Error("missing result was kept instead of forgotten")
	}
	if kept["valid-new"] == nil || kept["valid-new"].release == nil {
		t.Fatalf("valid .new result was not pinned: %+v", kept["valid-new"])
	}
	if kept["demoted-hdd"] == nil || kept["demoted-hdd"].release == nil {
		t.Fatalf("demoted HDD result was not pinned: %+v", kept["demoted-hdd"])
	}

	// Neither HDD result should have been promoted to SSD.
	for name, d := range map[string]string{"valid-new": dValidNew, "demoted-hdd": dHDD} {
		h := strings.TrimPrefix(d, "sha256:")
		for _, suffix := range []string{"", ".new"} {
			if _, err := os.Stat(filepath.Join(fast, "blobs", h[:2], h+suffix)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s was promoted to SSD: err=%v", name, err)
			}
		}
	}

	// Committing valid bytes for the previously corrupt .new digest must not
	// inherit a leaked pendingPin.
	w, err := b.Create(int64(len(corruptNewData)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(corruptNewData); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(int64(len(corruptNewData))); err != nil {
		t.Fatal(err)
	}
	if got := b.Idle(fast); got != int64(len(corruptNewData)) {
		t.Errorf("Idle(fast) after re-adding corrupt digest = %d, want %d (leaked pendingPin)", got, len(corruptNewData))
	}

	// Releasing each retained result once lets Delete remove both blobs (no double-pin).
	b.Delete(dValidNew, dHDD)
	mgr.mu.Lock()
	mgr.forget(func(*result) bool { return true })
	mgr.mu.Unlock()
	for name, d := range map[string]string{"valid-new": dValidNew, "demoted-hdd": dHDD} {
		if f, err := b.OpenDirect(d); err == nil {
			_ = f.Close()
			t.Errorf("%s remained after single release (possible double pin)", name)
		}
	}
}

func TestHoldProtectsBeforeFinishRestore(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	fast, imgDir := t.TempDir(), t.TempDir()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	space := func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil }
	writeRawBlob := func(tier string, data []byte) api.BlobState {
		t.Helper()
		sum := sha256.Sum256(data)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		h := strings.TrimPrefix(digest, "sha256:")
		p := filepath.Join(tier, "blobs", h[:2], h)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return api.BlobState{Digest: digest, Size: int64(len(data))}
	}

	readyData := bytes.Repeat([]byte("R"), 4*mib)
	resultData := bytes.Repeat([]byte("B"), 4*mib)
	otherData := bytes.Repeat([]byte("O"), 2*mib)
	readyState := writeRawBlob(fast, readyData)
	resultState := writeRawBlob(fast, resultData)

	readyDoc, err := json.Marshal(api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size, DiskGiB: 64})
	if err != nil {
		t.Fatal(err)
	}
	readySpec := api.ImageSpec{
		Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size,
		Manifest: string(readyDoc), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, readyDoc)),
	}
	rec := record{
		Ready: map[string]api.ImageSpec{"linux": readySpec},
		Results: []*result{{
			Name:   "linux",
			ID:     "img-old",
			While:  readyState.Digest,
			Used:   true,
			Report: api.ImageBuiltRequest{Build: "b-1", Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: resultState.Digest, Size: resultState.Size}},
		}},
	}
	rawRec, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, recordFile), rawRec, 0o600); err != nil {
		t.Fatal(err)
	}

	bCtx, bCancel := context.WithCancel(t.Context())
	defer bCancel()
	b, err := blob.Open(bCtx, blob.Options{
		Tiers: []config.Tier{{Path: fast, Kind: "ssd", Max: 10 * mib}},
		Log:   slog.New(slog.DiscardHandler),
		Space: space,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := New(Options{Dir: imgDir, Blobs: b, Log: slog.New(slog.DiscardHandler)})

	// Acquire nonblocking holds before finish runs (mirrors host.Run before a.Run).
	finish := mgr.Hold()
	if got := b.Idle(fast); got != 0 {
		t.Fatalf("Idle(fast) after Hold = %d, want 0", got)
	}
	// A concurrent write filling the remaining 2 MiB must not evict held blobs.
	w, err := b.Create(int64(len(otherData)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(otherData); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(int64(len(otherData))); err != nil {
		t.Fatal(err)
	}
	// Writing more than available must fail with ErrFull rather than evicting held blobs.
	if _, err := b.Create(4 * mib); !errors.Is(err, blob.ErrFull) {
		t.Fatalf("Create while held = %v, want ErrFull", err)
	}

	// Canceling finish releases all holds and keeps restored=false.
	canceled, stop := context.WithCancel(bCtx)
	stop()
	finish(canceled)
	if got := b.Idle(fast); got != 10*mib {
		t.Fatalf("Idle(fast) after canceled finish = %d, want %d", got, 10*mib)
	}
	mgr.mu.Lock()
	if mgr.restored {
		mgr.mu.Unlock()
		t.Fatal("canceled finish marked restored=true")
	}
	mgr.mu.Unlock()

	// Completing a fresh Hold+finish pins both once.
	finish2 := mgr.Hold()
	finish2(bCtx)
	b.Delete(readyState.Digest, resultState.Digest)
	mgr.mu.Lock()
	mgr.use("linux", nil, api.ImageSpec{})
	mgr.forget(func(*result) bool { return true })
	mgr.mu.Unlock()
	for name, d := range map[string]string{"ready": readyState.Digest, "result": resultState.Digest} {
		if f, err := b.OpenDirect(d); err == nil {
			_ = f.Close()
			t.Errorf("%s remained after single release (double pin)", name)
		}
	}
}

func TestImportDelayedCleanupPreservesReplacement(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.cloud("")
	// Drive the first report ourselves so a second scan cannot claim the source.
	x.initManager()
	x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
	if err := os.MkdirAll(filepath.Join(x.dir, importDir), 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(x.dir, importDir, "linux")
	if err := os.WriteFile(dst, x.files["/noble/cloud.img"], 0o600); err != nil {
		t.Fatal(err)
	}
	// Block saving images.json so cleanup is deferred until reporting succeeds.
	blocker := filepath.Join(x.dir, recordFile+".new")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}

	x.take(t.Context(), "linux")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("import source was removed after failed save: %v", err)
	}

	// Atomically replace dst with a newer import file (new inode and bytes).
	newer := []byte("newer replacement image")
	tmp := dst + ".replacement"
	if err := os.WriteFile(tmp, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if len(x.kept.Results) != 1 {
		t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
	}
	x.tell(t.Context(), x.kept.Results[0])
	x.eventually("the imported image report", func() bool {
		got, err := load(x.dir)
		return err == nil && len(got.Results) == 1 && got.Results[0].ID == "img-imported"
	})
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("delayed cleanup deleted replacement import file: %v", err)
	}
	if !bytes.Equal(got, newer) {
		t.Fatalf("replacement content changed: got %q, want %q", got, newer)
	}

	// Direct identity checks: changed mtime/size and symlink are preserved; exact match is removed.
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok := stampFile(dst, info)
	if !ok {
		t.Fatal("missing import identity")
	}
	future := info.ModTime().Add(time.Minute)
	if err := os.Chtimes(dst, future, future); err != nil {
		t.Fatal(err)
	}
	x.Manager.removeImport(dst, stamp)
	if _, err := os.Lstat(dst); err != nil {
		t.Fatalf("removeImport deleted file with changed mtime: %v", err)
	}
	link := filepath.Join(x.dir, importDir, "link")
	if err := os.Symlink(dst, link); err != nil {
		t.Fatal(err)
	}
	x.Manager.removeImport(link, stamp)
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("removeImport deleted symlink: %v", err)
	}
	cur, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok = stampFile(dst, cur)
	if !ok {
		t.Fatal("missing updated import identity")
	}
	x.Manager.removeImport(dst, stamp)
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removeImport did not delete matching file: %v", err)
	}
}

func newMachineWithSpace(t *testing.T, beforeSpace func(string)) *machine {
	t.Helper()
	x := &machine{t: t, dir: t.TempDir(), remote: map[string][]byte{}, files: map[string][]byte{}, room: api.Resources{CPU: 16, MemoryMiB: 64 << 10}}
	x.free.Store(1 << 40)
	var err error
	if _, x.key, err = ed25519.GenerateKey(nil); err != nil {
		t.Fatal(err)
	}
	space := func(dir string) (hostinfo.Disk, error) {
		if beforeSpace != nil {
			beforeSpace(dir)
		}
		return hostinfo.Disk{Total: 1 << 40, Free: x.free.Load()}, nil
	}
	x.blobs, err = blob.Open(t.Context(), blob.Options{
		Tiers: []config.Tier{{Path: t.TempDir()}}, Log: slog.New(slog.DiscardHandler),
		Space: space,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { <-x.blobs.Done() })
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

func prepareImportDirs(t *testing.T, dir string) {
	t.Helper()
	for _, d := range []string{workDir, importDir} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func findStagedImports(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, importDir))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), importClaimPrefix) {
			out = append(out, filepath.Join(dir, importDir, e.Name()))
		}
	}
	return out
}

func TestImportPreservesSourceOnFailuresAndRetriesAfterRestart(t *testing.T) {
	t.Parallel()
	rawFrom := func(t *testing.T, x *machine) []byte {
		t.Helper()
		qcow := filepath.Join(t.TempDir(), "src.qcow2")
		raw := filepath.Join(t.TempDir(), "src.raw")
		if err := errors.Join(os.WriteFile(qcow, x.files["/noble/cloud.img"], 0o600), disk.Convert(t.Context(), raw, disk.Raw, qcow)); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(raw)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	assertRetainedNoLoop := func(t *testing.T, x *machine, name, path string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("source was lost: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("source content changed: got %d bytes, want %d bytes", len(got), len(want))
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 0 {
			t.Fatalf("unexpected staging files left behind: %v", staged)
		}
		x.Manager.mu.Lock()
		next := x.Manager.nextImport(time.Now().Add(time.Minute))
		x.Manager.mu.Unlock()
		if next == name {
			t.Fatalf("nextImport looped on failed %q within the same process", name)
		}
	}

	t.Run("capacity full and restart retry", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.free.Store(0)
		// Drive the failed take ourselves so Run init and background scans cannot race it.
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		data := x.files["/noble/cloud.img"]
		past := time.Now().Add(-time.Minute)
		if err := errors.Join(os.WriteFile(src, data, 0o600), os.Chtimes(src, past, past)); err != nil {
			t.Fatal(err)
		}
		x.take(t.Context(), "linux")
		if s := x.state("linux"); s.Phase != "failed" {
			t.Fatalf("state = %+v, want failed", s)
		}
		assertRetainedNoLoop(t, x, "linux", src, data)

		// After restart with free space restored, the retained file is retried and imported.
		x.free.Store(1 << 40)
		x.start(nil)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		x.eventually("retry import after restart", func() bool {
			if len(x.reported()) != 1 || x.reported()[0].Manifest == nil {
				return false
			}
			_, err := os.Stat(src)
			return errors.Is(err, os.ErrNotExist) && len(findStagedImports(t, x.dir)) == 0
		})
	})

	t.Run("conversion failure overlay", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		base := filepath.Join(t.TempDir(), "base.qcow2")
		src := filepath.Join(x.dir, importDir, "linux")
		if err := errors.Join(os.WriteFile(base, x.files["/noble/cloud.img"], 0o600), disk.CreateOverlay(src, base, 1<<30)); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		x.take(t.Context(), "linux")
		if s := x.state("linux"); s.Phase != "failed" {
			t.Fatalf("state = %+v, want failed", s)
		}
		assertRetainedNoLoop(t, x, "linux", src, data)
	})

	t.Run("store failure on raw conversion space check", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "windows", Platform: windowsX64})
		data := rawFrom(t, x)
		src := filepath.Join(x.dir, importDir, "windows")
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}
		x.free.Store(0)
		x.take(t.Context(), "windows")
		if s := x.state("windows"); s.Phase != "failed" {
			t.Fatalf("state = %+v, want failed", s)
		}
		assertRetainedNoLoop(t, x, "windows", src, data)
	})

	t.Run("context canceled restores source", func(t *testing.T) {
		t.Parallel()
		var armed atomic.Bool
		entered := make(chan struct{})
		proceed := make(chan struct{})
		var once sync.Once
		x := newMachineWithSpace(t, func(string) {
			if armed.Load() {
				once.Do(func() {
					close(entered)
					<-proceed
				})
			}
		})
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "windows", Platform: windowsX64})
		data := rawFrom(t, x)
		src := filepath.Join(x.dir, importDir, "windows")
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		armed.Store(true)
		go func() {
			defer close(done)
			x.take(ctx, "windows")
		}()
		<-entered
		cancel()
		close(proceed)
		<-done
		assertRetainedNoLoop(t, x, "windows", src, data)
	})

	t.Run("refused after save failure preserves source and retries on restart", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		blocker := filepath.Join(x.dir, recordFile+".new")
		if err := os.Mkdir(blocker, 0o700); err != nil {
			t.Fatal(err)
		}
		x.set(func() { x.answer = httpjson.Errorf(api.CodeForbidden, "denied") })
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		data := x.files["/noble/cloud.img"]
		past := time.Now().Add(-time.Minute)
		if err := errors.Join(os.WriteFile(src, data, 0o600), os.Chtimes(src, past, past)); err != nil {
			t.Fatal(err)
		}
		x.take(t.Context(), "linux")
		if len(x.kept.Results) != 1 {
			t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
		}
		x.tell(t.Context(), x.kept.Results[0])
		if s := x.state("linux"); s.Phase != "failed" || !strings.Contains(s.Message, "denied") {
			t.Fatalf("state = %+v, want failed with denied", s)
		}
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		assertRetainedNoLoop(t, x, "linux", src, data)

		// After restart with permission granted, the retained file is imported cleanly.
		x.set(func() { x.answer = nil })
		x.start(nil)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		x.eventually("import after restart", func() bool {
			return len(x.reported()) == 1 && x.reported()[0].Manifest != nil
		})
		if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected source removed after accepted import, got %v", err)
		}
	})
}

func TestImportClaimProtectsConcurrentReplacement(t *testing.T) {
	t.Parallel()
	makeRaw := func(t *testing.T, x *machine) []byte {
		t.Helper()
		qcow := filepath.Join(t.TempDir(), "src.qcow2")
		raw := filepath.Join(t.TempDir(), "src.raw")
		if err := errors.Join(os.WriteFile(qcow, x.files["/noble/cloud.img"], 0o600), disk.Convert(t.Context(), raw, disk.Raw, qcow)); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(raw)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	runPaused := func(t *testing.T, setup func(x *machine, src string, orig []byte), whilePaused func(x *machine, src string, staged string, newer []byte)) (*machine, string, []byte) {
		t.Helper()
		var armed atomic.Bool
		entered := make(chan struct{})
		proceed := make(chan struct{})
		var once sync.Once
		x := newMachineWithSpace(t, func(string) {
			if armed.Load() {
				once.Do(func() {
					close(entered)
					<-proceed
				})
			}
		})
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "windows", Platform: windowsX64})
		orig := makeRaw(t, x)
		src := filepath.Join(x.dir, importDir, "windows")
		if err := os.WriteFile(src, orig, 0o600); err != nil {
			t.Fatal(err)
		}
		if setup != nil {
			setup(x, src, orig)
		}
		done := make(chan struct{})
		armed.Store(true)
		go func() {
			defer close(done)
			x.take(t.Context(), "windows")
		}()
		<-entered
		if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
			close(proceed)
			<-done
			t.Fatalf("expected %s to be claimed into private staging name, got err=%v", src, err)
		}
		staged := findStagedImports(t, x.dir)
		if len(staged) != 1 {
			close(proceed)
			<-done
			t.Fatalf("expected 1 staged import file, got %v", staged)
		}
		newer := []byte("brand new replacement import")
		tmp := src + ".tmp"
		if err := errors.Join(os.WriteFile(tmp, newer, 0o600), os.Rename(tmp, src)); err != nil {
			close(proceed)
			<-done
			t.Fatal(err)
		}
		if whilePaused != nil {
			whilePaused(x, src, staged[0], newer)
		}
		close(proceed)
		<-done
		return x, src, newer
	}

	t.Run("success removes only staged file", func(t *testing.T) {
		t.Parallel()
		x, src, newer := runPaused(t, nil, nil)
		got, err := os.ReadFile(src)
		if err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement corrupted or deleted: err=%v got=%q want=%q", err, got, newer)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("staged file should remain until server accepts: %v", staged)
		}
		if len(x.kept.Results) != 1 {
			t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
		}
		x.tell(t.Context(), x.kept.Results[0])
		if staged := findStagedImports(t, x.dir); len(staged) != 0 {
			t.Fatalf("staged file was not removed after server accepted: %v", staged)
		}
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement corrupted or deleted after server accepted: err=%v got=%q want=%q", err, got, newer)
		}
		if r := x.reported(); len(r) != 1 || r[0].Manifest == nil {
			t.Fatalf("expected report for original import, got %+v", r)
		}
	})

	t.Run("failure does not overwrite replacement", func(t *testing.T) {
		t.Parallel()
		var origCopy []byte
		x, src, newer := runPaused(t, func(_ *machine, _ string, orig []byte) {
			origCopy = orig
		}, func(x *machine, _ string, _ string, _ []byte) {
			x.free.Store(0)
		})
		got, err := os.ReadFile(src)
		if err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement overwritten or deleted: err=%v got=%q want=%q", err, got, newer)
		}
		staged := findStagedImports(t, x.dir)
		if len(staged) != 1 {
			t.Fatalf("expected failed original to be kept at staging path, got %v", staged)
		}
		if gotOrig, err := os.ReadFile(staged[0]); err != nil || !bytes.Equal(gotOrig, origCopy) {
			t.Fatalf("staged original lost or changed: err=%v got=%d want=%d", err, len(gotOrig), len(origCopy))
		}
		if s := x.state("windows"); s.Phase != "failed" {
			t.Fatalf("state = %+v, want failed", s)
		}
	})

	t.Run("delayed save accepted removes only staged file", func(t *testing.T) {
		t.Parallel()
		var blocker string
		x, src, newer := runPaused(t, func(x *machine, _ string, _ []byte) {
			blocker = filepath.Join(x.dir, recordFile+".new")
			if err := os.Mkdir(blocker, 0o700); err != nil {
				t.Fatal(err)
			}
		}, nil)
		got, err := os.ReadFile(src)
		if err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement changed after save failure: err=%v got=%q want=%q", err, got, newer)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("expected original kept at staging path during delayed save, got %v", staged)
		}
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		if len(x.kept.Results) != 1 {
			t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
		}
		x.tell(t.Context(), x.kept.Results[0])
		rec, err := load(x.dir)
		if err != nil || len(rec.Results) != 1 || rec.Results[0].ID != "img-imported" || len(findStagedImports(t, x.dir)) != 0 {
			t.Fatalf("expected accepted report and staged cleanup: err=%v rec=%+v staged=%v", err, rec, findStagedImports(t, x.dir))
		}
		got, err = os.ReadFile(src)
		if err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement changed after delayed cleanup: err=%v got=%q want=%q", err, got, newer)
		}
	})

	t.Run("delayed save refused preserves both replacement and staged original", func(t *testing.T) {
		t.Parallel()
		var blocker string
		x, src, newer := runPaused(t, func(x *machine, _ string, _ []byte) {
			blocker = filepath.Join(x.dir, recordFile+".new")
			if err := os.Mkdir(blocker, 0o700); err != nil {
				t.Fatal(err)
			}
			x.set(func() { x.answer = httpjson.Errorf(api.CodeForbidden, "nope") })
		}, nil)
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		if len(x.kept.Results) != 1 {
			t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
		}
		x.tell(t.Context(), x.kept.Results[0])
		if s := x.state("windows"); s.Phase != "failed" || !strings.Contains(s.Message, "nope") {
			t.Fatalf("state = %+v, want failed with nope", s)
		}
		got, err := os.ReadFile(src)
		if err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement changed after refusal: err=%v got=%q want=%q", err, got, newer)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("expected refused staged original to remain preserved, got %v", staged)
		}
	})
}

func TestImportPreservesSourceUntilServerAccepts(t *testing.T) {
	t.Parallel()

	t.Run("permanent refusal restores source without looping", func(t *testing.T) {
		t.Parallel()
		for _, code := range []string{api.CodeNotFound, api.CodeForbidden, api.CodeBadRequest, api.CodeConflict} {
			t.Run(code, func(t *testing.T) {
				t.Parallel()
				x := newMachine(t)
				x.cloud("")
				x.initManager()
				prepareImportDirs(t, x.dir)
				x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
				src := filepath.Join(x.dir, importDir, "linux")
				data := x.files["/noble/cloud.img"]
				past := time.Now().Add(-time.Minute)
				if err := errors.Join(os.WriteFile(src, data, 0o600), os.Chtimes(src, past, past)); err != nil {
					t.Fatal(err)
				}
				x.set(func() { x.answer = httpjson.Errorf(code, "refused %s", code) })

				x.take(t.Context(), "linux")
				if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected original path moved to staging until tell: %v", err)
				}
				if staged := findStagedImports(t, x.dir); len(staged) != 1 {
					t.Fatalf("expected staged import retained before tell, got %v", staged)
				}
				if len(x.kept.Results) != 1 {
					t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
				}

				x.tell(t.Context(), x.kept.Results[0])
				if s := x.state("linux"); s.Phase != "failed" || !strings.Contains(s.Message, "refused "+code) {
					t.Fatalf("state = %+v, want failed with refused %s", s, code)
				}
				if staged := findStagedImports(t, x.dir); len(staged) != 0 {
					t.Fatalf("expected staged file restored on refusal, left %v", staged)
				}
				got, err := os.ReadFile(src)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("refused import source not restored intact: err=%v got=%d want=%d", err, len(got), len(data))
				}
				x.Manager.mu.Lock()
				next := x.Manager.nextImport(time.Now().Add(time.Minute))
				x.Manager.mu.Unlock()
				if next == "linux" {
					t.Fatalf("nextImport looped on refused import")
				}
			})
		}
	})

	t.Run("transient failure retains staged source until accepted", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		data := x.files["/noble/cloud.img"]
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}
		x.set(func() { x.answer = errors.New("temporary outage") })

		x.take(t.Context(), "linux")
		if len(x.kept.Results) != 1 {
			t.Fatalf("expected one pending import, got %d", len(x.kept.Results))
		}
		x.tell(t.Context(), x.kept.Results[0])
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("expected staged file kept after transient error, got %v", staged)
		}

		x.set(func() { x.answer = nil })
		x.tell(t.Context(), x.kept.Results[0])
		if staged := findStagedImports(t, x.dir); len(staged) != 0 {
			t.Fatalf("expected staged file removed after acceptance, got %v", staged)
		}
		if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected original path gone after acceptance, got %v", err)
		}
		rec, err := load(x.dir)
		if err != nil || len(rec.Results) != 1 || rec.Results[0].ID != "img-imported" {
			t.Fatalf("expected accepted import persisted, err=%v rec=%+v", err, rec)
		}
	})
}

func TestImportRecoverOnRestart(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"linux",
		"linux.part",
		importClaimPrefix + "short-linux",
		importClaimPrefix + "0123456789abcdef-",
		importClaimPrefix + "0123456789abcdef-../evil",
		importClaimPrefix + "0123456789abcdef-.",
		importClaimPrefix + "0123456789abcdef-..",
		importClaimPrefix + "0123456789abcdef-foo.part",
		importClaimPrefix + "0123456789ABCDEF-linux",
	} {
		if name, ok := parseClaimName(bad); ok {
			t.Errorf("parseClaimName(%q) = (%q, true), want false", bad, name)
		}
	}
	if name, ok := parseClaimName(importClaimPrefix + "0123456789abcdef-my-img-24.04"); !ok || name != "my-img-24.04" {
		t.Fatalf("parseClaimName valid = (%q, %v)", name, ok)
	}

	x := newMachine(t)
	x.cloud("")
	dir := filepath.Join(x.dir, importDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	claim, err := newClaimName("linux")
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, claim)
	orig := filepath.Join(dir, "linux")
	data := x.files["/noble/cloud.img"]
	past := time.Now().Add(-time.Minute)
	if err := errors.Join(os.WriteFile(staged, data, 0o600), os.Chtimes(staged, past, past)); err != nil {
		t.Fatal(err)
	}

	// Case 1: orphan staged file is restored and imported on startup.
	stop := x.start(nil)
	x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
	x.eventually("recovered import report", func() bool {
		return len(x.reported()) == 1 && x.reported()[0].Manifest != nil && len(findStagedImports(t, x.dir)) == 0
	})
	stop()

	// Case 2: orphan staged file does not overwrite a newer file at orig.
	claim2, err := newClaimName("linux")
	if err != nil {
		t.Fatal(err)
	}
	staged2 := filepath.Join(dir, claim2)
	oldBytes := []byte("older orphan")
	newBytes := []byte("newer file")
	if err := errors.Join(os.WriteFile(staged2, oldBytes, 0o600), os.WriteFile(orig, newBytes, 0o600)); err != nil {
		t.Fatal(err)
	}
	x.initManager()
	x.Manager.recoverImportsLocked()
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, newBytes) {
		t.Fatalf("recoverImports overwrote orig: err=%v got=%q", err, got)
	}
	if got, err := os.ReadFile(staged2); err != nil || !bytes.Equal(got, oldBytes) {
		t.Fatalf("recoverImports lost orphan staged file: err=%v got=%q", err, got)
	}
	if err := os.Remove(staged2); err != nil {
		t.Fatal(err)
	}

	// Case 3: crash between Link and Remove (same inode at staged and orig) removes only staged link.
	claim3, err := newClaimName("linux")
	if err != nil {
		t.Fatal(err)
	}
	staged3 := filepath.Join(dir, claim3)
	if err := os.Link(orig, staged3); err != nil {
		t.Fatal(err)
	}
	x.initManager()
	x.Manager.recoverImportsLocked()
	if _, err := os.Lstat(staged3); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected duplicate staged link to be removed, got %v", err)
	}
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, newBytes) {
		t.Fatalf("orig was damaged during duplicate link cleanup: err=%v got=%q", err, got)
	}
}

func TestHoldFinishConcurrentNoDoubleRelease(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	fast, imgDir := t.TempDir(), t.TempDir()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	space := func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil }
	writeRawBlob := func(tier string, data []byte) api.BlobState {
		t.Helper()
		sum := sha256.Sum256(data)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		h := strings.TrimPrefix(digest, "sha256:")
		p := filepath.Join(tier, "blobs", h[:2], h)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return api.BlobState{Digest: digest, Size: int64(len(data))}
	}

	readyData := bytes.Repeat([]byte("R"), 2*mib)
	resultData := bytes.Repeat([]byte("B"), 2*mib)
	readyState := writeRawBlob(fast, readyData)
	resultState := writeRawBlob(fast, resultData)

	readyDoc, err := json.Marshal(api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size, DiskGiB: 64})
	if err != nil {
		t.Fatal(err)
	}
	readySpec := api.ImageSpec{
		Name: "linux", Platform: linuxX64, Digest: readyState.Digest, Size: readyState.Size,
		Manifest: string(readyDoc), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, readyDoc)),
	}
	rec := record{
		Ready: map[string]api.ImageSpec{"linux": readySpec},
		Results: []*result{{
			Name: "linux", ID: "img-old", While: readyState.Digest, Used: true,
			Report: api.ImageBuiltRequest{Build: "b-1", Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: resultState.Digest, Size: resultState.Size}},
		}},
	}
	rawRec, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, recordFile), rawRec, 0o600); err != nil {
		t.Fatal(err)
	}

	b, err := blob.Open(t.Context(), blob.Options{
		Tiers: []config.Tier{{Path: fast, Kind: "ssd", Max: 10 * mib}},
		Log:   slog.New(slog.DiscardHandler),
		Space: space,
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	runConcurrent := func(finish func(context.Context), ctx context.Context) {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				finish(ctx)
			}()
		}
		close(start)
		wg.Wait()
	}

	// Case 1: Restore completes before concurrent finish calls run while finish's
	// pendingRestore still has populated hold maps.
	mgr1 := New(Options{Dir: imgDir, Blobs: b, Log: slog.New(slog.DiscardHandler)})
	finish1 := mgr1.Hold()
	mgr1.Restore(t.Context())
	runConcurrent(finish1, t.Context())
	if got := b.Idle(fast); got != 0 {
		t.Fatalf("Idle(fast) after Restore + concurrent finish = %d, want 0", got)
	}
	mgr1.mu.Lock()
	mgr1.use("linux", nil, api.ImageSpec{})
	mgr1.forget(func(*result) bool { return true })
	mgr1.mu.Unlock()
	if got := b.Idle(fast); got != 4*mib {
		t.Fatalf("Idle(fast) after releasing pins = %d, want %d", got, 4*mib)
	}

	// Case 2: concurrent finish calls when restored is initially false.
	mgr2 := New(Options{Dir: imgDir, Blobs: b, Log: slog.New(slog.DiscardHandler)})
	finish2 := mgr2.Hold()
	runConcurrent(finish2, t.Context())
	if got := b.Idle(fast); got != 0 {
		t.Fatalf("Idle(fast) after concurrent finish = %d, want 0", got)
	}
	b.Delete(readyState.Digest, resultState.Digest)
	mgr2.mu.Lock()
	mgr2.use("linux", nil, api.ImageSpec{})
	mgr2.forget(func(*result) bool { return true })
	mgr2.mu.Unlock()
	for name, d := range map[string]string{"ready": readyState.Digest, "result": resultState.Digest} {
		if f, err := b.OpenDirect(d); err == nil {
			_ = f.Close()
			t.Errorf("%s remained after single release (possible double pin)", name)
		}
	}
}

func TestImportDetectsNewInodeWithSameMtime(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.cloud("")
	x.free.Store(0)
	x.initManager()
	prepareImportDirs(t, x.dir)
	x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})

	src := filepath.Join(x.dir, importDir, "linux")
	data := x.files["/noble/cloud.img"]
	past := time.Now().Add(-time.Minute).Truncate(time.Second)
	if err := errors.Join(os.WriteFile(src, data, 0o644), os.Chtimes(src, past, past)); err != nil {
		t.Fatal(err)
	}
	x.take(t.Context(), "linux")
	if s := x.state("linux"); s.Phase != "failed" {
		t.Fatalf("state = %+v, want failed", s)
	}
	x.Manager.mu.Lock()
	if got := x.Manager.nextImport(past.Add(time.Minute)); got != "" {
		x.Manager.mu.Unlock()
		t.Fatalf("nextImport looped on unchanged file: %q", got)
	}
	x.Manager.mu.Unlock()

	// Replace with a brand-new inode that has the exact same mtime and byte size.
	tmp := src + ".new"
	if err := errors.Join(os.WriteFile(tmp, data, 0o644), os.Chtimes(tmp, past, past), os.Rename(tmp, src)); err != nil {
		t.Fatal(err)
	}
	x.Manager.mu.Lock()
	got := x.Manager.nextImport(past.Add(time.Minute))
	x.Manager.mu.Unlock()
	if got != "linux" {
		t.Fatalf("nextImport did not detect new inode with identical mtime and size: got %q, want %q", got, "linux")
	}

	x.free.Store(1 << 40)
	x.take(t.Context(), got)
	if len(x.kept.Results) != 1 {
		t.Fatalf("expected one pending import after replacement, got %d", len(x.kept.Results))
	}
	x.tell(t.Context(), x.kept.Results[0])
	if r := x.reported(); len(r) != 1 || r[0].Manifest == nil {
		t.Fatalf("expected report for replacement image, got %+v", r)
	}
}

func TestCleanupRecognizesRestoredImportAfterRename(t *testing.T) {
	dir := t.TempDir()
	m := New(Options{Dir: dir, Log: slog.New(slog.DiscardHandler)})
	checkDir := filepath.Join(dir, importDir)
	if err := os.Mkdir(checkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(checkDir, "disk")
	if err := os.WriteFile(path, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	staged, stamp, ok := m.claimImport("disk", path)
	if !ok {
		t.Fatal("claim failed")
	}
	if restored, err := m.restoreImport(staged, path); !restored || err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	m.removeImport(path, stamp)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accepted file still present: %v", err)
	}
}

func TestImportRestartRecoversPendingStagedWithoutDuplicate(t *testing.T) {
	t.Parallel()

	t.Run("pending staged import accepted after restart", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		data := x.files["/noble/cloud.img"]
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}

		x.take(t.Context(), "linux")
		staged := findStagedImports(t, x.dir)
		if len(staged) != 1 {
			t.Fatalf("expected 1 staged import before restart, got %v", staged)
		}
		recBefore, err := load(x.dir)
		if err != nil || len(recBefore.Results) != 1 || recBefore.Results[0].Staged == nil {
			t.Fatalf("expected persisted staged metadata, err=%v rec=%+v", err, recBefore)
		}
		origDigest := recBefore.Results[0].digest()

		// Simulate restart with a new Manager sharing the same state dir and blobs.
		x.initManager()
		x.Manager.recoverImportsLocked()
		if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recoverImports moved pending staged file back to orig: %v", err)
		}
		if gotStaged := findStagedImports(t, x.dir); len(gotStaged) != 1 || gotStaged[0] != staged[0] {
			t.Fatalf("staged imports after recovery = %v, want [%s]", gotStaged, staged[0])
		}
		if len(x.kept.Results) != 1 || !x.kept.Results[0].importStaged || x.kept.Results[0].importFile != staged[0] {
			t.Fatalf("pending import association not restored: %+v", x.kept.Results)
		}

		stop := x.start(nil)
		defer stop()
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		x.eventually("accepted recovered import", func() bool {
			rec, err := load(x.dir)
			return err == nil && len(rec.Results) == 1 && rec.Results[0].ID == "img-imported" && rec.Results[0].Staged == nil && len(findStagedImports(t, x.dir)) == 0
		})
		if r := x.reported(); len(r) != 1 || r[0].Manifest == nil || r[0].Manifest.Digest != origDigest {
			t.Fatalf("expected single report with original digest %s, got %+v", origDigest, r)
		}
	})

	t.Run("pending staged import keeps replacement at orig untouched", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		data := x.files["/noble/cloud.img"]
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}

		x.take(t.Context(), "linux")
		staged := findStagedImports(t, x.dir)
		if len(staged) != 1 {
			t.Fatalf("expected 1 staged import, got %v", staged)
		}
		newer := []byte("unrelated replacement image")
		if err := os.WriteFile(src, newer, 0o600); err != nil {
			t.Fatal(err)
		}

		x.initManager()
		x.Manager.recoverImportsLocked()
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement at orig changed on recovery: err=%v got=%q", err, got)
		}
		if len(x.kept.Results) != 1 || x.kept.Results[0].importFile != staged[0] || !x.kept.Results[0].importStaged {
			t.Fatalf("pending association not restored: %+v", x.kept.Results)
		}

		x.tell(t.Context(), x.kept.Results[0])
		if left := findStagedImports(t, x.dir); len(left) != 0 {
			t.Fatalf("staged file left after acceptance: %v", left)
		}
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement at orig damaged after acceptance: err=%v got=%q", err, got)
		}
		rec, err := load(x.dir)
		if err != nil || len(rec.Results) != 1 || rec.Results[0].ID != "img-imported" || rec.Results[0].Staged != nil {
			t.Fatalf("unexpected persisted record: err=%v rec=%+v", err, rec)
		}
	})

	t.Run("pending staged import refused after restart restores without looping", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		data := x.files["/noble/cloud.img"]
		past := time.Now().Add(-time.Minute)
		if err := errors.Join(os.WriteFile(src, data, 0o600), os.Chtimes(src, past, past)); err != nil {
			t.Fatal(err)
		}

		x.take(t.Context(), "linux")
		x.set(func() { x.answer = httpjson.Errorf(api.CodeForbidden, "denied after restart") })
		x.initManager()
		x.Manager.recoverImportsLocked()
		if len(x.kept.Results) != 1 || !x.kept.Results[0].importStaged {
			t.Fatalf("expected restored pending staged import, got %+v", x.kept.Results)
		}
		x.tell(t.Context(), x.kept.Results[0])
		if left := findStagedImports(t, x.dir); len(left) != 0 {
			t.Fatalf("expected staged file restored on refusal, left %v", left)
		}
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("refused import source not restored intact: err=%v got=%d want=%d", err, len(got), len(data))
		}
		x.Manager.mu.Lock()
		next := x.Manager.nextImport(time.Now().Add(time.Minute))
		x.Manager.mu.Unlock()
		if next == "linux" {
			t.Fatalf("nextImport looped on refused import after restart")
		}
	})

	t.Run("accepted leftover staged import cleaned on restart", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		if err := os.WriteFile(src, x.files["/noble/cloud.img"], 0o600); err != nil {
			t.Fatal(err)
		}

		x.take(t.Context(), "linux")
		// Simulate crash right after durable acceptance save but before file removal.
		x.Manager.mu.Lock()
		x.kept.Results[0].ID = "img-already-accepted"
		if err := x.Manager.writeRecord(); err != nil {
			x.Manager.mu.Unlock()
			t.Fatal(err)
		}
		x.Manager.mu.Unlock()
		if left := findStagedImports(t, x.dir); len(left) != 1 {
			t.Fatalf("expected leftover staged file before restart, got %v", left)
		}

		x.initManager()
		x.Manager.recoverImportsLocked()
		if left := findStagedImports(t, x.dir); len(left) != 0 {
			t.Fatalf("accepted leftover staged file not removed on recovery: %v", left)
		}
		if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("accepted leftover should not have been restored to orig: %v", err)
		}
		rec, err := load(x.dir)
		if err != nil || len(rec.Results) != 1 || rec.Results[0].ID != "img-already-accepted" || rec.Results[0].Staged != nil {
			t.Fatalf("expected accepted record with cleared staged metadata, err=%v rec=%+v", err, rec)
		}
	})

	t.Run("invalid or tampered staged metadata and replacements are safe", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		prepareImportDirs(t, x.dir)
		impDir := filepath.Join(x.dir, importDir)
		canary := filepath.Join(x.dir, "canary")
		if err := os.WriteFile(canary, []byte("do not touch"), 0o600); err != nil {
			t.Fatal(err)
		}
		otherClaim, err := newClaimName("other")
		if err != nil {
			t.Fatal(err)
		}
		otherPath := filepath.Join(impDir, otherClaim)
		if err := os.WriteFile(otherPath, []byte("other staged"), 0o600); err != nil {
			t.Fatal(err)
		}
		replacedClaim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		replacedPath := filepath.Join(impDir, replacedClaim)
		if err := os.WriteFile(replacedPath, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldInfo, err := os.Lstat(replacedPath)
		if err != nil {
			t.Fatal(err)
		}
		oldStamp, ok := stampFile(replacedPath, oldInfo)
		if !ok {
			t.Fatal("missing stamp")
		}
		if err := os.WriteFile(replacedPath+".new", []byte("replacement"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacedPath+".new", replacedPath); err != nil {
			t.Fatal(err)
		}
		symClaim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		symPath := filepath.Join(impDir, symClaim)
		if err := os.Symlink(canary, symPath); err != nil {
			t.Fatal(err)
		}
		sharedClaim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		sharedPath := filepath.Join(impDir, sharedClaim)
		if err := os.WriteFile(sharedPath, []byte("shared pending"), 0o600); err != nil {
			t.Fatal(err)
		}
		sharedInfo, err := os.Lstat(sharedPath)
		if err != nil {
			t.Fatal(err)
		}
		sharedStamp, ok := stampFile(sharedPath, sharedInfo)
		if !ok {
			t.Fatal("missing shared stamp")
		}

		man := &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: "sha256:00", Size: 1}
		rec := record{
			Results: []*result{
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: "../canary", ID: json.RawMessage(`{"dev":1,"ino":2}`), ModTime: time.Now(), Size: 12}},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: canary, ID: json.RawMessage(`{"dev":1,"ino":2}`), ModTime: time.Now(), Size: 12}},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: otherClaim, ID: json.RawMessage(`{"dev":1,"ino":2}`), ModTime: time.Now(), Size: 12}},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: replacedClaim, ID: json.RawMessage(`{}`), ModTime: time.Now(), Size: 3}},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: replacedClaim, ID: json.RawMessage(`{"vol":1,"idx_hi":2,"idx_lo":3}`), ModTime: time.Now(), Size: 3}},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: replacedClaim, ID: json.RawMessage(`{"dev":1,"ino":2}`), Size: 3}},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: &stagedImport{File: replacedClaim, ID: json.RawMessage(`{"dev":1,"ino":2}`), ModTime: time.Now(), Size: -1}},
				{Name: "linux", ID: "img-wrong-stamp", Report: api.ImageBuiltRequest{Manifest: man}, Staged: newStagedImport(replacedClaim, oldStamp)},
				{Name: "linux", ID: "img-symlink", Report: api.ImageBuiltRequest{Manifest: man}, Staged: newStagedImport(symClaim, oldStamp)},
				{Name: "linux", Report: api.ImageBuiltRequest{Build: "b-1", Manifest: man}, Staged: newStagedImport(sharedClaim, sharedStamp)},
				{Name: "linux", ID: "img-shared-accepted", Report: api.ImageBuiltRequest{Manifest: man}, Staged: newStagedImport(sharedClaim, sharedStamp)},
				{Name: "linux", Report: api.ImageBuiltRequest{Manifest: man}, Staged: newStagedImport(sharedClaim, sharedStamp)},
			},
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(x.dir, recordFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		x.initManager()
		x.Manager.recoverImportsLocked()

		if got, err := os.ReadFile(canary); err != nil || string(got) != "do not touch" {
			t.Fatalf("canary damaged: err=%v got=%q", err, got)
		}
		if got, err := os.ReadFile(replacedPath); err != nil || string(got) != "replacement" {
			t.Fatalf("replacement at staged path damaged: err=%v got=%q", err, got)
		}
		if fi, err := os.Lstat(symPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink damaged: fi=%v err=%v", fi, err)
		}
		if got, err := os.ReadFile(sharedPath); err != nil || string(got) != "shared pending" {
			t.Fatalf("shared pending file was deleted or damaged: err=%v got=%q", err, got)
		}
		loaded, err := load(x.dir)
		if err != nil {
			t.Fatalf("images.json failed to load after recovery: %v", err)
		}
		if len(loaded.Results) != len(rec.Results) {
			t.Fatalf("loaded results len = %d, want %d", len(loaded.Results), len(rec.Results))
		}
		for i, r := range loaded.Results {
			wantSet := i == len(loaded.Results)-1
			if (r.Staged != nil) != wantSet {
				t.Errorf("result[%d] Staged present = %v, want %v", i, r.Staged != nil, wantSet)
			}
		}
	})

	t.Run("older images.json without staged field stays safe", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		prepareImportDirs(t, x.dir)
		impDir := filepath.Join(x.dir, importDir)
		raw := `{"wanted":[],"signing_key":"","ready":{},"results":[{"name":"linux","report":{"manifest":{"name":"linux","platform":{"os":"linux","arch":"amd64"},"digest":"sha256:aa","size":1}}}]}`
		if err := os.WriteFile(filepath.Join(x.dir, recordFile), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		orphanClaim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		orphanPath := filepath.Join(impDir, orphanClaim)
		origPath := filepath.Join(impDir, "linux")
		if err := errors.Join(os.WriteFile(orphanPath, []byte("old orphan"), 0o600), os.WriteFile(origPath, []byte("new file"), 0o600)); err != nil {
			t.Fatal(err)
		}
		x.initManager()
		x.Manager.recoverImportsLocked()
		if got, err := os.ReadFile(origPath); err != nil || string(got) != "new file" {
			t.Fatalf("orig damaged: err=%v got=%q", err, got)
		}
		if got, err := os.ReadFile(orphanPath); err != nil || string(got) != "old orphan" {
			t.Fatalf("orphan lost: err=%v got=%q", err, got)
		}
	})
}

func TestImportAcceptedCleanupAfterSaveFailureAndForget(t *testing.T) {
	t.Parallel()

	t.Run("forgotten by tidy during tell while save fails", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		if err := os.WriteFile(src, x.files["/noble/cloud.img"], 0o600); err != nil {
			t.Fatal(err)
		}
		x.take(t.Context(), "linux")
		newer := []byte("replacement at orig")
		if err := os.WriteFile(src, newer, 0o600); err != nil {
			t.Fatal(err)
		}
		// Drop the image from Wanted so tell's tidy forgets r immediately.
		x.want()
		blocker := filepath.Join(x.dir, recordFile+".new")
		if err := os.Mkdir(blocker, 0o700); err != nil {
			t.Fatal(err)
		}

		x.tell(t.Context(), x.kept.Results[0])
		if len(x.kept.Results) != 0 {
			t.Fatalf("expected result forgotten by tidy, got %+v", x.kept.Results)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("expected staged file retained while save fails, got %v", staged)
		}

		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		x.Manager.mu.Lock()
		err := x.Manager.save()
		x.Manager.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 0 {
			t.Fatalf("accepted staged file was not cleaned after delayed save: %v", staged)
		}
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement at orig damaged: err=%v got=%q", err, got)
		}
	})

	t.Run("accepted save fails then Want drops result while save still failing", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		src := filepath.Join(x.dir, importDir, "linux")
		if err := os.WriteFile(src, x.files["/noble/cloud.img"], 0o600); err != nil {
			t.Fatal(err)
		}
		x.take(t.Context(), "linux")
		newer := []byte("replacement at orig")
		if err := os.WriteFile(src, newer, 0o600); err != nil {
			t.Fatal(err)
		}
		blocker := filepath.Join(x.dir, recordFile+".new")
		if err := os.Mkdir(blocker, 0o700); err != nil {
			t.Fatal(err)
		}

		x.tell(t.Context(), x.kept.Results[0])
		if len(x.kept.Results) != 1 || x.kept.Results[0].ID == "" {
			t.Fatalf("expected accepted result kept until save succeeds, got %+v", x.kept.Results)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("expected staged file retained while save fails, got %v", staged)
		}
		// Want drops the accepted result while saving is still blocked.
		x.want()
		if len(x.kept.Results) != 0 {
			t.Fatalf("expected result forgotten by Want/tidy, got %+v", x.kept.Results)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 1 {
			t.Fatalf("expected staged file retained while save is still blocked, got %v", staged)
		}

		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		x.Manager.mu.Lock()
		err := x.Manager.save()
		x.Manager.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if staged := findStagedImports(t, x.dir); len(staged) != 0 {
			t.Fatalf("accepted staged file leaked after forget + delayed save: %v", staged)
		}
		if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, newer) {
			t.Fatalf("replacement at orig damaged: err=%v got=%q", err, got)
		}
	})

	t.Run("restored orig forgotten after save failure cleans matching and preserves replacement", func(t *testing.T) {
		t.Parallel()
		for _, replace := range []bool{false, true} {
			name := "matching removed"
			if replace {
				name = "replacement preserved"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				x := newMachine(t)
				x.cloud("")
				x.initManager()
				prepareImportDirs(t, x.dir)
				x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
				src := filepath.Join(x.dir, importDir, "linux")
				if err := os.WriteFile(src, x.files["/noble/cloud.img"], 0o600); err != nil {
					t.Fatal(err)
				}
				blocker := filepath.Join(x.dir, recordFile+".new")
				if err := os.Mkdir(blocker, 0o700); err != nil {
					t.Fatal(err)
				}
				x.take(t.Context(), "linux")
				if len(x.kept.Results) != 1 || x.kept.Results[0].importStaged {
					t.Fatalf("expected restored orig result after save failure, got %+v", x.kept.Results)
				}
				x.want()
				x.tell(t.Context(), x.kept.Results[0])
				if len(x.kept.Results) != 0 {
					t.Fatalf("expected result forgotten, got %+v", x.kept.Results)
				}
				newer := []byte("newer replacement")
				if replace {
					tmp := src + ".new"
					if err := errors.Join(os.WriteFile(tmp, newer, 0o600), os.Rename(tmp, src)); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Remove(blocker); err != nil {
					t.Fatal(err)
				}
				x.Manager.mu.Lock()
				err := x.Manager.save()
				x.Manager.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				if replace {
					if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, newer) {
						t.Fatalf("replacement damaged: err=%v got=%q", err, got)
					}
				} else {
					if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("matching orig was not removed after forget + save: %v", err)
					}
				}
			})
		}
	})
}

func TestImportConcurrentTellWantSaveCleanupRace(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.cloud("")
	prepareImportDirs(t, x.dir)
	src := filepath.Join(x.dir, importDir, "linux")
	if err := os.WriteFile(src, x.files["/noble/cloud.img"], 0o600); err != nil {
		t.Fatal(err)
	}
	// Claim the import before withdrawing the request. Otherwise the
	// scanner can legitimately skip a file that nobody asked for.
	x.initManager()
	spec := api.ImageSpec{Name: "linux", Platform: linuxX64}
	x.want(spec)
	x.take(t.Context(), spec.Name)
	if len(x.kept.Results) != 1 || !x.kept.Results[0].importStaged {
		t.Fatal("expected one staged import awaiting acknowledgement")
	}
	r := x.kept.Results[0]
	var wg sync.WaitGroup
	wg.Go(func() { x.tell(t.Context(), r) })
	for range 5 {
		x.want()
		x.want(spec)
	}
	wg.Wait()
	if len(x.reported()) != 1 || len(findStagedImports(t, x.dir)) != 0 {
		t.Fatal("import must be reported once and its staged file cleaned up")
	}
}

func TestImportStartupOrderRecovery(t *testing.T) {
	t.Parallel()

	writeAcceptedStaged := func(t *testing.T, x *machine) (src, staged string) {
		t.Helper()
		x.cloud("")
		x.initManager()
		prepareImportDirs(t, x.dir)
		spec := api.ImageSpec{Name: "linux", Platform: linuxX64, Digest: "sha256:old"}
		x.want(spec)
		src = filepath.Join(x.dir, importDir, "linux")
		past := time.Now().Add(-time.Minute)
		if err := errors.Join(os.WriteFile(src, x.files["/noble/cloud.img"], 0o600), os.Chtimes(src, past, past)); err != nil {
			t.Fatal(err)
		}
		x.take(t.Context(), "linux")
		left := findStagedImports(t, x.dir)
		if len(left) != 1 {
			t.Fatalf("expected 1 staged import before restart, got %v", left)
		}
		x.Manager.mu.Lock()
		r := x.kept.Results[0]
		r.ID = "img-accepted"
		r.While = spec.Digest
		if err := x.Manager.writeRecord(); err != nil {
			x.Manager.mu.Unlock()
			t.Fatal(err)
		}
		x.Manager.mu.Unlock()
		return src, left[0]
	}

	startRun := func(t *testing.T, m *Manager) func() {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()
		stop := sync.OnceFunc(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(stop)
		return stop
	}

	for _, first := range []string{"Hold", "Want"} {
		t.Run(first+" before Run drops accepted image", func(t *testing.T) {
			t.Parallel()
			x := newMachine(t)
			src, _ := writeAcceptedStaged(t, x)
			x.initManager()
			if first == "Want" {
				x.want()
			}
			finish := x.Manager.Hold()
			if first == "Hold" {
				x.want()
			}
			finish(t.Context())
			if left := findStagedImports(t, x.dir); len(left) != 0 {
				t.Fatalf("accepted staged file not cleaned before Run: %v", left)
			}
			if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("accepted file was restored for reimport: %v", err)
			}
			rec, err := load(x.dir)
			if err != nil || len(rec.Results) != 0 {
				t.Fatalf("expected accepted result to be forgotten: err=%v rec=%+v", err, rec)
			}
		})
	}

	t.Run("missing blob with changed staged file before Run", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		prepareImportDirs(t, x.dir)
		impDir := filepath.Join(x.dir, importDir)
		claim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		staged := filepath.Join(impDir, claim)
		orig := filepath.Join(impDir, "linux")
		if err := os.WriteFile(staged, []byte("original staged"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldInfo, err := os.Lstat(staged)
		if err != nil {
			t.Fatal(err)
		}
		oldStamp, ok := stampFile(staged, oldInfo)
		if !ok {
			t.Fatal("missing stamp for original staged file")
		}
		replacement := []byte("replaced staged content")
		if err := errors.Join(
			os.WriteFile(staged+".new", replacement, 0o600),
			os.Rename(staged+".new", staged),
		); err != nil {
			t.Fatal(err)
		}
		missingDigest := "sha256:" + strings.Repeat("b", 64)
		rec := record{
			Wanted: []api.ImageSpec{{Name: "linux", Platform: linuxX64}},
			Ready:  map[string]api.ImageSpec{},
			Results: []*result{{
				Name:   "linux",
				Report: api.ImageBuiltRequest{Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: missingDigest, Size: 1}},
				Staged: newStagedImport(claim, oldStamp),
			}},
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(x.dir, recordFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		// Production startup order: New -> Hold -> finishRestore (missing blob) -> Run.
		x.initManager()
		finish := x.Manager.Hold()
		finish(t.Context())

		if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, replacement) {
			t.Fatalf("changed staged file modified or lost after Hold/restore: err=%v got=%q", err, got)
		}
		if _, err := os.Lstat(orig); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("changed staged file was restored to orig on restore: %v", err)
		}
		loaded, err := load(x.dir)
		if err != nil || len(loaded.Results) != 1 || loaded.Results[0].Staged != nil {
			t.Fatalf("expected staged metadata cleared after failed validation: err=%v rec=%+v", err, loaded)
		}

		// Run must not do a second orphan scan that moves the replaced staged file back to orig.
		stop := startRun(t, x.Manager)
		stop()
		if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, replacement) {
			t.Fatalf("changed staged file modified or lost after Run: err=%v got=%q", err, got)
		}
		if _, err := os.Lstat(orig); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("changed staged file was treated as orphan by Run: %v", err)
		}
	})

	t.Run("missing blob with unchanged staged file restores before Run", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.cloud("")
		prepareImportDirs(t, x.dir)
		impDir := filepath.Join(x.dir, importDir)
		claim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		staged := filepath.Join(impDir, claim)
		orig := filepath.Join(impDir, "linux")
		data := x.files["/noble/cloud.img"]
		past := time.Now().Add(-time.Minute)
		if err := errors.Join(os.WriteFile(staged, data, 0o600), os.Chtimes(staged, past, past)); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(staged)
		if err != nil {
			t.Fatal(err)
		}
		stamp, ok := stampFile(staged, info)
		if !ok {
			t.Fatal("missing stamp")
		}
		missingDigest := "sha256:" + strings.Repeat("c", 64)
		rec := record{
			Wanted: []api.ImageSpec{{Name: "linux", Platform: linuxX64}},
			Ready:  map[string]api.ImageSpec{},
			Results: []*result{{
				Name:   "linux",
				Report: api.ImageBuiltRequest{Manifest: &api.ImageManifest{Name: "linux", Platform: linuxX64, Digest: missingDigest, Size: 1}},
				Staged: newStagedImport(claim, stamp),
			}},
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(x.dir, recordFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		x.initManager()
		finish := x.Manager.Hold()
		finish(t.Context())
		if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("unchanged pending staged file not restored on missing blob: err=%v len=%d", err, len(got))
		}
		if left := findStagedImports(t, x.dir); len(left) != 0 {
			t.Fatalf("expected no staged file left after restore: %v", left)
		}
		stop := startRun(t, x.Manager)
		defer stop()
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		x.eventually("reimported pending staged image", func() bool {
			return len(x.reported()) == 1 && x.reported()[0].Manifest != nil
		})
	})

	t.Run("Run does not rescan orphans after Hold", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.initManager()
		prepareImportDirs(t, x.dir)
		finish := x.Manager.Hold()
		finish(t.Context())

		claim, err := newClaimName("linux")
		if err != nil {
			t.Fatal(err)
		}
		impDir := filepath.Join(x.dir, importDir)
		staged := filepath.Join(impDir, claim)
		orig := filepath.Join(impDir, "linux")
		if err := os.WriteFile(staged, []byte("late orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
		stop := startRun(t, x.Manager)
		stop()
		if _, err := os.Lstat(staged); err != nil {
			t.Fatalf("Run unexpectedly moved staged file after Hold already recovered: %v", err)
		}
		if _, err := os.Lstat(orig); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Run unexpectedly restored staged file to orig: %v", err)
		}
	})

	t.Run("missing directory is safe before Run", func(t *testing.T) {
		t.Parallel()
		x := newMachine(t)
		x.dir = filepath.Join(t.TempDir(), "does-not-exist")
		x.initManager()
		x.want(api.ImageSpec{Name: "linux", Platform: linuxX64})
		finish := x.Manager.Hold()
		finish(t.Context())
		if _, err := os.Lstat(x.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected missing directory to stay untouched before Run, got %v", err)
		}
	})
}

func TestWantIgnoresSourceLoadPctAndOrder(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.initManager()

	srcA := api.BlobSource{Agent: "a", URL: "https://10.0.1.1:7444/peer/v1/blobs/d", Tier: "ssd", Mode: "dedicated", SameSubnet: true, LoadPct: 5}
	srcB := api.BlobSource{Agent: "b", URL: "https://10.0.1.2:7444/peer/v1/blobs/d", Tier: "ssd", Mode: "dedicated", SameSubnet: true, LoadPct: 10}
	spec := api.ImageSpec{
		Name:     "linux",
		Platform: linuxX64,
		Digest:   "sha256:" + strings.Repeat("a", 64),
		Size:     100,
		Sources:  []api.BlobSource{srcA, srcB},
	}
	x.Manager.Want(api.AgentSettings{SigningKey: "k1", Images: []api.ImageSpec{spec}})

	// Seed active retry backoff and drain changed notification.
	retryAt := time.Now().Add(5 * time.Minute)
	x.Manager.mu.Lock()
	img := x.Manager.state("linux")
	img.fails = 3
	img.retry = retryAt
	img.phase = "failed"
	img.message = "temporary failure"
	x.Manager.mu.Unlock()
	select {
	case <-x.Manager.Changed():
	default:
	}

	// Same sources with changed LoadPct and reversed order must not churn or reset backoff.
	srcAChanged, srcBChanged := srcA, srcB
	srcAChanged.LoadPct = 85
	srcBChanged.LoadPct = 2
	reordered := spec
	reordered.Sources = []api.BlobSource{srcBChanged, srcAChanged}
	x.Manager.Want(api.AgentSettings{SigningKey: "k1", Images: []api.ImageSpec{reordered}})

	x.Manager.mu.Lock()
	gotFails, gotRetry, gotPhase := img.fails, img.retry, img.phase
	x.Manager.mu.Unlock()
	if gotFails != 3 || !gotRetry.Equal(retryAt) || gotPhase != "failed" {
		t.Fatalf("backoff reset on LoadPct/order change: fails=%d retry=%v phase=%q", gotFails, gotRetry, gotPhase)
	}
	select {
	case <-x.Manager.Changed():
		t.Fatal("Changed signaled on LoadPct/order-only source update")
	default:
	}

	// Real source change must still reset backoff and signal Changed.
	changed := spec
	srcBReal := srcB
	srcBReal.Tier = "hdd"
	changed.Sources = []api.BlobSource{srcA, srcBReal}
	x.Manager.Want(api.AgentSettings{SigningKey: "k1", Images: []api.ImageSpec{changed}})

	x.Manager.mu.Lock()
	gotFails, gotRetry, gotPhase = img.fails, img.retry, img.phase
	x.Manager.mu.Unlock()
	if gotFails != 0 || !gotRetry.IsZero() || gotPhase != "" {
		t.Fatalf("expected backoff reset on real source change: fails=%d retry=%v phase=%q", gotFails, gotRetry, gotPhase)
	}
	select {
	case <-x.Manager.Changed():
	default:
		t.Fatal("Changed not signaled on real source change")
	}
}
