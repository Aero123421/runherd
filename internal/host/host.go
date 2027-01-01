// Package host puts the agent of this machine together from its parts.
package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/cache"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/guestbin"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/image"
	"github.com/Aero123421/runherd/internal/presence"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/version"
	"github.com/Aero123421/runherd/internal/vm"
)

// backend is the hypervisor of this system.
type backend interface {
	vm.Backend
	vm.Builder
}

// spaceFunc says how full the disk of a directory is.
type spaceFunc = func(dir string) (hostinfo.Disk, error)

// preparer is a backend that makes macOS images by itself.
type preparer interface {
	Run(ctx context.Context, room func() api.Resources) error
	Changed() <-chan struct{}
	Building() api.Resources
}

// ImageDir is where the image manager of an agent works.
func ImageDir(cfg config.Agent) string { return filepath.Join(cfg.DataDir, "images") }

// Run is the agent of this machine. It returns nil only when parent ended.
func Run(parent context.Context, cfg config.Agent, log *slog.Logger) error {
	link, err := agent.OpenLink(cfg.DataDir)
	if err != nil {
		return err
	}
	if err := private.Own(cfg.DataDir); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" { // Time Machine would copy the disks of VMs and the cache again and again
		go exec.CommandContext(parent, "/usr/bin/tmutil", "addexclusion", cfg.DataDir).Run()
	}
	peerTLS, err := link.PeerTLS()
	if err != nil {
		return err
	}
	internet, err := outbound(cfg)
	if err != nil {
		return err
	}
	disks, err := tiers(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	g, ctx := errgroup.WithContext(ctx)
	blobs, err := blob.Open(ctx, blob.Options{Tiers: disks, DemoteAfter: cfg.Cache.DemoteAfter.D(), Log: log})
	if err != nil {
		cancel()
		return err
	}
	restored := make(chan struct{})
	g.Go(func() error { return runBlobUpkeep(ctx, blobs, restored) })
	// Startup can fail before the normal shutdown path is reached.
	wait := sync.OnceValue(g.Wait)
	var backendToClose backend
	defer func() {
		cancel()
		_ = wait()
		closeBackend(backendToClose, log)
	}()
	store := cache.New(cache.Options{Blobs: blobs, Server: link, Peer: peerTLS, Log: log})
	images := image.New(image.Options{Dir: ImageDir(cfg), Blobs: blobs, Bring: store.Bring, Server: link, HTTP: internet, Log: log})
	b, err := openBackend(cfg, images, blobs.Space, log) // the cache makes room when an image needs it
	if err != nil {
		return err
	}
	backendToClose = b
	info, err := hostinfo.Read()
	if err != nil {
		return err
	}
	m := &machine{
		cfg: cfg, info: info, backend: b, link: link, log: log, wake: make(chan struct{}, 1), stayAwake: presence.KeepAwake,
		idle:  new(presence.Watcher).Idle,
		space: func() (hostinfo.Disk, error) { return blobs.Space(cfg.VMDir) }, // the cache makes room when VMs need it
	}
	own, _ := b.(preparer)
	builds := newBuildCoordinator(buildOptions{
		backend:          b,
		own:              own,
		state:            m.currentState,
		vmDir:            cfg.VMDir,
		vmSpace:          m.space,
		imagesBuilding:   images.Building,
		poke:             m.poke,
		log:              log,
		buildDiskInVMDir: runtime.GOOS == "darwin" || runtime.GOOS == "windows",
	})
	images.SetBuilder(builds, builds.linuxRoom)
	m.onTick = builds.reap
	if cfg.Mode == "shared" {
		m.idle = presence.Watch(ctx, log).Idle
	}
	var peerListener net.Listener
	if cfg.Peer.Listen != "off" {
		l, err := net.Listen("tcp", cfg.Peer.Listen)
		if err != nil {
			// Others fetch from elsewhere or do without.
			log.Error("other machines cannot copy cached data from this one", "error", err)
		} else {
			peerListener = l
		}
	}
	defer func() {
		if peerListener != nil {
			_ = peerListener.Close()
		}
	}()
	end := func() error {
		if err := wait(); parent.Err() == nil {
			return err
		}
		return nil
	}
	m.session, err = link.BeginSync()
	if err != nil {
		return err
	}
	if m.await(ctx) != nil {
		return end()
	}
	a, err := agent.New(ctx, agent.Options{
		Link: link, Session: m.session, VMDir: cfg.VMDir, Backend: b, Cache: store, Log: log,
		GuestBinary: func(p api.Platform) (string, error) { return guestbin.Extract(filepath.Join(cfg.DataDir, "guest"), p) },
		Facts:       m.currentFacts, Wake: m.wake, Space: m.space,
		State: func() api.AgentState {
			s := m.currentState()
			var ownBuilding api.Resources
			if own != nil {
				ownBuilding = own.Building()
			}
			s.Building = builds.reported(images.Building(), ownBuilding)
			return s
		},
	})
	if err != nil {
		return err
	}
	builds.setUsage(a.Usage)
	// Acquire nonblocking holds for persisted images before starting guest
	// uploads (a.Run), serving peers, blob upkeep, or cache GC, without blocking
	// startup on slow verification or HDD-to-SSD promotion.
	var finishRestore func(context.Context)
	if ctx.Err() == nil {
		finishRestore = images.Hold()
	}
	g.Go(func() error {
		if finishRestore != nil {
			finishRestore(ctx)
		}
		close(restored)
		if ctx.Err() != nil {
			return nil
		}
		return images.Run(ctx)
	})
	if peerListener != nil {
		l := peerListener
		peerListener = nil
		g.Go(func() error { return m.servePeers(ctx, restored, l, store.ServePeers) })
	}
	g.Go(func() error {
		select {
		case <-restored:
			if ctx.Err() != nil {
				return nil
			}
			return store.Run(ctx)
		case <-ctx.Done():
			return nil
		}
	})
	g.Go(func() error { m.pass(ctx, images.Changed()); return nil })
	if own != nil {
		g.Go(func() error { return builds.runPreparer(ctx) })
		g.Go(func() error { m.probeOnChange(ctx, own.Changed()); return nil })
	}
	g.Go(func() error {
		defer builds.waitReap()
		m.watch(ctx, func() int {
			if n := a.VMs(); n > 0 {
				return n
			}
			if builds.isBuilding() {
				return 1
			}
			return 0
		})
		return nil
	})
	g.Go(func() error { return a.Run(ctx) })
	log.Info("ready", "machine", cfg.Name)
	return end()
}

func runBlobUpkeep(ctx context.Context, blobs *blob.Store, restored <-chan struct{}) error {
	select {
	case <-restored:
	case <-ctx.Done():
	}
	// Even on cancellation, Run waits for verification to release the tier locks.
	return blobs.Run(ctx)
}

// Check finds out whether this machine can run VMs. It describes the machine and
// returns the most that VMs may use of it.
func Check(ctx context.Context, cfg config.Agent) (f api.Facts, most api.Resources, err error) {
	log := slog.New(slog.DiscardHandler)
	info, err := hostinfo.Read()
	if err != nil {
		return f, most, err
	}
	b, err := openBackend(cfg, image.New(image.Options{Dir: ImageDir(cfg), Log: log}), hostinfo.Space, log)
	if err != nil {
		return f, most, err
	}
	defer closeBackend(b, log)
	found, err := b.Probe(ctx)
	if err != nil {
		return f, most, err
	}
	disk, err := hostinfo.Space(cfg.VMDir)
	if err != nil {
		return f, most, err
	}
	m := &machine{cfg: cfg, info: info}
	return m.describe(found), room(cfg, info, disk), nil
}

// Clean destroys the VMs on this machine, because without an agent nobody would ever
// end them, and returns how many ran. Once the agent is gone for good, it also takes
// back what they needed.
func Clean(ctx context.Context, cfg config.Agent, forGood bool) (ran int, err error) {
	log := slog.New(slog.DiscardHandler)
	b, err := openBackend(cfg, image.New(image.Options{Dir: ImageDir(cfg), Log: log}), hostinfo.Space, log)
	if err != nil {
		return 0, err
	}
	defer closeBackend(b, log)
	if ran, err = end(ctx, b); err != nil {
		return ran, fmt.Errorf("virtual machines may still run: %w", err)
	}
	if own, ok := b.(interface{ Leave(context.Context) error }); ok && forGood {
		if err := own.Leave(ctx); err != nil {
			return ran, fmt.Errorf("the network for virtual machines is still set up: %w", err)
		}
	}
	return ran, nil
}

func closeBackend(b any, log *slog.Logger) {
	c, ok := b.(io.Closer)
	if !ok || c == nil {
		return
	}
	if err := c.Close(); err != nil && log != nil {
		log.Warn("could not close the hypervisor backend", "error", err)
	}
}

func end(ctx context.Context, b vm.Backend) (ran int, err error) {
	vms, err := b.List(ctx)
	for _, v := range vms {
		if v.Running {
			ran++
		}
		err = errors.Join(err, b.Destroy(ctx, v.ID))
	}
	if cleaner, ok := b.(interface {
		Clean(context.Context) (int, error)
	}); ok {
		workRan, cleanErr := cleaner.Clean(ctx)
		ran += workRan
		err = errors.Join(err, cleanErr)
	}
	return ran, err
}

// outbound is the client for downloads from the internet.
func outbound(cfg config.Agent) (*http.Client, error) {
	proxy := http.ProxyFromEnvironment
	if cfg.Proxy != "" {
		u, err := url.Parse(cfg.Proxy)
		if err != nil {
			return nil, errors.New("proxy: not a valid address")
		}
		proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: &http.Transport{
		Proxy: proxy, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: time.Minute,
		DialContext: (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
	}}, nil
}

// room is what VMs may use. On a computer that is there for somebody's own work
// they leave half of the memory alone, because a job that still runs when its
// owner comes back keeps what it has.
func room(cfg config.Agent, info hostinfo.Info, disk hostinfo.Disk) api.Resources {
	r := hostinfo.Room(info, cfg.Limits, disk)
	if cfg.Mode == "shared" && cfg.Limits.Memory == 0 {
		r.MemoryMiB = min(r.MemoryMiB, max(info.MemoryMiB/2, 8<<10))
	}
	return r
}

// tiers prepares the directories of the cache. On other disks people create them,
// so that nothing lands on the wrong disk while the right one is not mounted. On a
// computer that is there for somebody's own work the cache stays small.
func tiers(cfg config.Agent) ([]config.Tier, error) {
	out := slices.Clone(cfg.Cache.Tiers)
	for i := range out {
		t := &out[i]
		if below, err := filepath.Rel(cfg.DataDir, t.Path); err == nil && filepath.IsLocal(below) {
			if err := private.Dir(t.Path); err != nil {
				return nil, err
			}
		}
		if t.Max == 0 && cfg.Mode == "shared" {
			if d, err := hostinfo.Space(t.Path); err == nil {
				t.Max = min(config.Bytes(d.Total/10), 50*config.GiB)
			}
		}
	}
	return out, nil
}

// machine knows the condition of this machine and tells the agent when it
// changes.
type machine struct {
	session agent.SyncSession
	cfg     config.Agent
	info    hostinfo.Info
	backend vm.Backend
	link    interface {
		Do(context.Context, string, string, any, any) (bool, error)
		LocalAddr() (netip.Addr, error)
	}
	log       *slog.Logger
	wake      chan struct{}
	idle      func() time.Duration          // since its owner has used it
	stayAwake func(context.Context) error   // until the context ends
	space     func() (hostinfo.Disk, error) // for the disks of VMs
	onTick    func(context.Context)         // optional periodic host work

	// Only look uses these.
	battery bool // as of powerAt
	powerAt time.Time
	up      time.Time // when it was switched on or woke up
	looked  time.Time
	free    peak

	probeMu sync.Mutex // serializes probe calls so slower probes cannot overwrite fresher facts
	mu      sync.Mutex
	peers   bool // ServePeers is running and other machines can copy blobs from this one
	facts   api.Facts
	problem string // why it cannot run VMs
	state   api.AgentState
}

func (m *machine) setPeers(on bool) {
	var peerURL string
	if on {
		peerURL = m.peerURL()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.peers = on
	if m.facts.PeerURL != peerURL {
		m.facts.PeerURL = peerURL
		m.poke()
	}
}

func (m *machine) servePeers(ctx context.Context, restored <-chan struct{}, l net.Listener, serve func(context.Context, net.Listener) error) error {
	select {
	case <-restored:
		if ctx.Err() != nil {
			_ = l.Close()
			return nil
		}
		m.setPeers(true)
		defer m.setPeers(false)
		return serve(ctx, l)
	case <-ctx.Done():
		_ = l.Close()
		return nil
	}
}

func (m *machine) currentFacts(context.Context) (api.Facts, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.facts, nil
}

func (m *machine) currentState() api.AgentState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *machine) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// probeOnChange refreshes backend facts (such as MaxPerOS after a macOS build
// slot reservation) and notifies the agent whenever c is signalled.
func (m *machine) probeOnChange(ctx context.Context, c <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-c:
			if !ok {
				return
			}
			m.probe(ctx)
			if ctx.Err() == nil {
				m.poke()
			}
		}
	}
}

// pass makes the agent report whenever c is signalled.
func (m *machine) pass(ctx context.Context, c <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c:
			m.poke()
		}
	}
}

func (m *machine) describe(b ...api.BackendFacts) api.Facts {
	return api.Facts{
		Hostname: m.info.Hostname, Platform: api.HostPlatform(), OSVersion: m.info.OSVersion, AgentVersion: version.Version,
		CPUs: m.info.CPUs, MemoryMiB: m.info.MemoryMiB, Backends: b,
	}
}

// await returns once this machine can run VMs. After a start of the machine the
// hypervisor may need a moment. When it needs a person, the server shows why.
func (m *machine) await(ctx context.Context) error {
	for {
		m.probe(ctx)
		m.look()
		m.mu.Lock()
		facts, state := m.facts, m.state
		m.mu.Unlock()
		if len(facts.Backends) > 0 || ctx.Err() != nil {
			return ctx.Err()
		}
		req := api.SyncRequest{
			Facts: facts, State: state,
			Instances: []api.InstanceStatus{}, InventoryIncomplete: true,
		}
		m.session.Stamp(&req)
		if _, err := m.link.Do(ctx, http.MethodPost, "/agent/v1/sync", req, nil); err != nil && ctx.Err() == nil {
			m.log.Warn("cannot reach the server", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// probe finds out what this machine can run. People install or repair a
// hypervisor while the agent runs.
func (m *machine) probe(ctx context.Context) {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := m.backend.Probe(limited)
	if ctx.Err() != nil {
		return
	}
	if err != nil && limited.Err() != nil {
		m.mu.Lock()
		hasBackend := len(m.facts.Backends) > 0
		m.mu.Unlock()
		if hasBackend {
			return // it is only busy
		}
		err = errors.New("its hypervisor does not answer")
	}
	facts, problem := m.describe(b), ""
	if err != nil {
		facts, problem = m.describe(), "it cannot run VMs: "+err.Error()
	}
	m.mu.Lock()
	peers := m.peers
	m.mu.Unlock()
	var peerURL string
	if peers {
		peerURL = m.peerURL()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.peers {
		if !peers {
			// setPeers(true) ran while probe was resolving; keep its URL.
			peerURL = m.facts.PeerURL
		}
		facts.PeerURL = peerURL
	}
	if problem != m.problem {
		if problem != "" {
			m.log.Error("this machine cannot run VMs", "error", err)
		}
		m.problem = problem
	}
	if !reflect.DeepEqual(facts, m.facts) {
		m.facts = facts
		m.poke()
	}
}

// peerURL is where other machines reach this one's cache. It may change with the
// network.
func (m *machine) peerURL() string {
	if m.cfg.Peer.URL != "" {
		return strings.TrimRight(m.cfg.Peer.URL, "/")
	}
	host, port, err := net.SplitHostPort(m.cfg.Peer.Listen)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		a, err := m.link.LocalAddr()
		if err != nil || a.IsLoopback() {
			return ""
		}
		host = a.String()
	}
	return "https://" + net.JoinHostPort(host, port)
}

// peak is the most free space of the last half to one hour. What VMs have written
// is free again when they end, so the machine still has that room, only not now.
type peak struct {
	since    time.Time
	now, old int64
}

func (p *peak) add(t time.Time, free int64) int64 {
	if t.Sub(p.since) > 30*time.Minute {
		p.since, p.old, p.now = t, p.now, 0
	}
	p.now = max(p.now, free)
	return max(p.now, p.old)
}

// look brings the state up to date.
func (m *machine) look() {
	s := api.AgentState{Mode: m.cfg.Mode, CPURatio: m.cfg.CPURatio, MaxVMs: m.cfg.Limits.VMs}
	if m.cfg.Mode == "shared" && time.Since(m.powerAt) > 30*time.Second { // it starts a program on Macs
		m.battery, m.powerAt = presence.OnBattery(), time.Now()
	}
	// Whoever switches a computer on or wakes it up is there, even before the first
	// key press. Only the time of day goes on while it sleeps, hence Round.
	now := time.Now()
	if now.Round(0).Sub(m.looked) > time.Minute {
		m.up = now
	}
	m.looked = now.Round(0)
	s.Accepting, s.Reason = presence.Judge(&m.cfg, now, min(m.idle(), now.Sub(m.up)), m.battery)
	disk, err := m.space()
	if err != nil {
		s.Accepting, s.Reason = false, "its disk cannot be read: "+err.Error()
	} else if hostinfo.LowDisk(disk) {
		s.Accepting, s.Reason = false, fmt.Sprintf("its disk is almost full, %s are left", config.Bytes(disk.Free))
	}
	disk.Free = m.free.add(now, disk.Free)
	s.Room = room(m.cfg, m.info, disk)
	if m.cfg.Limits.CPU > 0 {
		s.MaxVCPUs = int(float64(s.Room.CPU) * max(m.cfg.CPURatio, 1))
	}
	if gb, ok := m.backend.(vm.GPUs); ok {
		if gpus := gb.GPUs(); len(gpus) > 0 {
			s.GPUs = gpus
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.problem != "" {
		s.Accepting, s.Reason = false, m.problem
		s.GPUs = nil
	} else if gp, ok := m.backend.(interface{ GPUProblem() string }); ok {
		if msg := gp.GPUProblem(); msg != "" && s.Accepting && len(s.GPUs) == 0 {
			s.Reason = msg
		}
	}
	if !reflect.DeepEqual(s, m.state) {
		m.state = s
		m.poke()
	}
}

// watch follows what changes on this machine: its owner comes and goes, the disk
// fills up, a hypervisor gets installed.
func (m *machine) watch(ctx context.Context, vms func() int) {
	var awake context.CancelFunc
	yields := false
	probed := time.Now()
	for t := time.NewTicker(3 * time.Second); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			if awake != nil {
				awake()
			}
			return
		case <-t.C:
		}
		if time.Since(probed) > time.Minute {
			m.probe(ctx)
			probed = time.Now()
		}
		m.look()
		if m.onTick != nil {
			m.onTick(ctx)
		}

		// Jobs that still run when the owner comes back or outside of hours go on, but
		// step aside.
		inUse := m.cfg.Mode == "shared" && m.idle() < m.cfg.Shared.IdleAfter.D()
		aside := inUse || m.cfg.Mode != "dedicated" && !m.cfg.Hours.Contains(time.Now())
		if aside != yields {
			if err := m.backend.Yield(ctx, aside); err != nil {
				m.log.Warn("could not change the priority of the VMs", "error", err)
			}
			yields = aside
		}
		// Nobody would wake it for the next job. The owner of a shared one decides that,
		// and may send it to sleep.
		switch working := vms() > 0 && !inUse || m.cfg.Mode != "shared" && !aside; {
		case working && awake == nil:
			var hold context.Context
			hold, awake = context.WithCancel(ctx)
			go func() {
				if err := m.stayAwake(hold); err != nil && hold.Err() == nil {
					m.log.Warn("this machine may fall asleep", "error", err)
				}
			}()
		case !working && awake != nil:
			awake()
			awake = nil
		}
	}
}
