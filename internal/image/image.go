// Package image keeps the images that VMs start from on this machine: it copies
// what other machines have built, builds new ones, and takes in what people import.
package image

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/vm"
)

// Options are the parts a Manager is made of.
type Options struct {
	Dir   string // work files; Dir/import is where people put images
	Blobs *blob.Store
	// Bring makes a blob local, from one of the sources.
	Bring  func(ctx context.Context, digest string, size int64, sources []api.BlobSource) error
	Server interface { // *agent.Link
		Do(ctx context.Context, method, path string, in, out any) (bool, error)
	}
	HTTP *http.Client // for downloads from the internet
	Log  *slog.Logger
}

// Manager implements vm.ImageFiles.
//
// One loop compares what the server wants with what is there and starts what is
// missing: at most one copy per image, one build, one import and one report at a
// time. Everything that has to survive a restart is in one small file.
type Manager struct {
	o       Options
	builder vm.Builder
	room    func() api.Resources
	wake    chan struct{} // capacity 1
	changed chan struct{} // capacity 1
	work    sync.WaitGroup

	mu        sync.Mutex
	kept      record
	heard     bool // the server has spoken since this process started
	restoreMu sync.Mutex
	restored  bool
	recovered bool
	images    map[string]*image

	building        string        // ID of the build that runs
	size            api.Resources // of its VM
	stopBuild       context.CancelFunc
	built           string               // ID of the last build that ended
	importing       bool                 // a file from Dir/import is being taken in
	imported        map[string]fileStamp // files that were dealt with, by name and identity
	pendingCleanups []importCleanup      // accepted import sources dropped before save succeeded
	reporting       bool
	unheard         int       // reports that failed in a row
	report          time.Time // when to try the next
	unsaved         bool      // kept changed, but the last save failed
	saveFails       int
	saveRetry       time.Time
}

// record is what a restarted agent goes on with, also when it cannot reach the
// server.
type record struct {
	Wanted     []api.ImageSpec          `json:"wanted"` // what the server said last
	SigningKey string                   `json:"signing_key"`
	Ready      map[string]api.ImageSpec `json:"ready"` // checked, and used by VMs
	Results    []*result                `json:"results"`
}

// result is an image that was built or imported here, or a build that failed.
type result struct {
	Name   string                `json:"name"`
	Report api.ImageBuiltRequest `json:"report"`
	// ID is what the server calls the image, once it has the report. The image is
	// kept beyond that, because there may be no other copy: until somebody activates
	// it, while it is in use, and after that, so that people can go back to it, until
	// yet another one is in use or a new one needs the room, see fit. While is the
	// build that the server wants all that time, and Used says that it once was this
	// one.
	ID     string        `json:"id,omitempty"`
	While  string        `json:"while,omitempty"`
	Used   bool          `json:"used,omitempty"`
	Staged *stagedImport `json:"staged,omitempty"`

	release      func()    // of the blob, if there is one
	importFile   string    // held until the server accepts or refuses the import
	importStamp  fileStamp // identity of importFile so cleanup skips replacements
	importStaged bool      // importFile is still at its private staging path
}

func (r *result) digest() string {
	if r.Report.Manifest == nil {
		return ""
	}
	return r.Report.Manifest.Digest
}

// image is the state of one wanted image.
type image struct {
	ready *local // what new VMs start from
	// phase and message say what goes on, or what went wrong.
	phase, message string

	stop  context.CancelFunc // of the copy that runs
	fails int
	retry time.Time
}

// local is a build that stays on this machine's SSD while somebody uses it.
type local struct {
	digest, path string
	users        int // VMs, and one while it is what new VMs start from
	release      func()
}

func (l *local) done() {
	if l.users--; l.users == 0 {
		l.release()
	}
}

// New prepares a manager. It goes on with what an earlier process knew.
func New(o Options) *Manager {
	m := &Manager{
		o: o, wake: make(chan struct{}, 1), changed: make(chan struct{}, 1),
		images: map[string]*image{}, imported: map[string]fileStamp{}, stopBuild: func() {},
	}
	kept, err := load(o.Dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		o.Log.Warn("cannot read which images this machine has, asking the server again", "error", err)
	}
	m.kept = kept
	if m.kept.Ready == nil {
		m.kept.Ready = map[string]api.ImageSpec{}
	}
	return m
}

const (
	recordFile = "images.json"
	workDir    = "work"
	importDir  = "import"
)

func load(dir string) (record, error) {
	var r record
	b, err := os.ReadFile(filepath.Join(dir, recordFile))
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return record{}, fmt.Errorf("%s: %w", recordFile, err)
	}
	return r, nil
}

// writeRecord writes the record so that a crash leaves either the old or the new one.
func (m *Manager) writeRecord() error {
	b, err := json.Marshal(m.kept)
	if err != nil {
		return err
	}
	tmp := filepath.Join(m.o.Dir, recordFile+".new")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(m.o.Dir, recordFile))
}

// save writes the record so that a crash leaves either the old or the new one.
// Accepted import sources are removed only after the record is durably saved.
func (m *Manager) save() error {
	if err := m.writeRecord(); err != nil {
		m.unsaved = true
		m.saveFails++
		delay := time.Second
		if m.saveFails > 1 {
			delay = pause(m.saveFails-1, time.Minute)
		}
		m.saveRetry = time.Now().Add(delay)
		m.o.Log.Warn("cannot write down which images this machine has; after a restart it asks the server again", "error", err)
		return err
	}
	m.unsaved = false
	m.saveFails = 0
	m.saveRetry = time.Time{}
	if m.cleanAcceptedImportsLocked() {
		if err := m.writeRecord(); err != nil {
			m.unsaved = true
			m.saveFails++
			m.saveRetry = time.Now().Add(time.Second)
			m.o.Log.Warn("cannot clear cleaned import record; retrying later", "error", err)
		}
	}
	return nil
}

func (m *Manager) cleanAcceptedImportsLocked() bool {
	var changed bool
	for _, r := range m.kept.Results {
		if r.ID == "" || r.importFile == "" {
			continue
		}
		if m.removeImportFile(r.importFile, r.importStamp, r.importStaged) {
			if r.Staged != nil {
				changed = true
			}
			r.importFile, r.importStamp, r.importStaged, r.Staged = "", fileStamp{}, false, nil
		}
	}
	if len(m.pendingCleanups) > 0 {
		m.pendingCleanups = slices.DeleteFunc(m.pendingCleanups, func(c importCleanup) bool {
			return m.removeImportFile(c.path, c.stamp, c.staged)
		})
	}
	return changed
}

// SetBuilder says who can run the VM that prepares an image, and what VMs may use
// on this machine. Call it before Run; without it this machine cannot build.
func (m *Manager) SetBuilder(b vm.Builder, room func() api.Resources) { m.builder, m.room = b, room }

// Building is what the build of an image takes on this machine now.
func (m *Manager) Building() api.Resources {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.size
}

// Changed is signalled when States has changed.
func (m *Manager) Changed() <-chan struct{} { return m.changed }

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// state returns the state of an image, which may be new.
func (m *Manager) state(name string) *image {
	if m.images[name] == nil {
		m.images[name] = &image{}
	}
	return m.images[name]
}

// wanted returns what the server wants of an image, or nil.
func (m *Manager) wanted(name string) *api.ImageSpec {
	if i := slices.IndexFunc(m.kept.Wanted, func(s api.ImageSpec) bool { return s.Name == name }); i >= 0 {
		return &m.kept.Wanted[i]
	}
	return nil
}

func compareBlobSource(a, b api.BlobSource) int {
	boolInt := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(a.Agent, b.Agent),
		cmp.Compare(a.URL, b.URL),
		cmp.Compare(a.Tier, b.Tier),
		cmp.Compare(a.Mode, b.Mode),
		cmp.Compare(boolInt(a.SameSubnet), boolInt(b.SameSubnet)),
		cmp.Compare(boolInt(a.Partial), boolInt(b.Partial)),
	)
}

// sameBlobSources reports whether a and b contain the same sources, ignoring
// volatile LoadPct hints and slice ordering.
func sameBlobSources(a, b []api.BlobSource) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	norm := func(in []api.BlobSource) []api.BlobSource {
		out := slices.Clone(in)
		for i := range out {
			out[i].LoadPct = 0
		}
		slices.SortFunc(out, compareBlobSource)
		return out
	}
	return slices.Equal(norm(a), norm(b))
}

func sameImageSpecs(a, b []api.ImageSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if !sameBlobSources(x.Sources, y.Sources) {
			return false
		}
		x.Sources, y.Sources = nil, nil
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

// Want implements vm.Images.
func (m *Manager) Want(s api.AgentSettings) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recoverImportsLocked()
	m.heard = true
	defer poke(m.wake)
	if s.SigningKey == m.kept.SigningKey && sameImageSpecs(s.Images, m.kept.Wanted) {
		return
	}
	defer poke(m.changed)
	old := m.kept
	m.kept.Wanted, m.kept.SigningKey = slices.Clone(s.Images), s.SigningKey
	for name := range m.kept.Ready {
		m.state(name) // Run may not have got to it yet
	}
	moved := s.SigningKey != old.SigningKey // to another server
	for name, i := range m.images {
		spec, before := m.wanted(name), api.ImageSpec{}
		if n := slices.IndexFunc(old.Wanted, func(s api.ImageSpec) bool { return s.Name == name }); n >= 0 {
			before = old.Wanted[n]
		}
		// The build that is ready stays in use until there is a newer one, but not
		// if the server has none at all.
		if spec == nil || spec.Digest == "" || moved {
			m.use(name, nil, api.ImageSpec{})
		}
		if i.stop != nil && (spec == nil || spec.Digest != before.Digest || moved) {
			i.stop()
		}
		if spec == nil {
			delete(m.images, name)
		} else if spec.Digest != before.Digest || spec.Signature != before.Signature || !sameBlobSources(spec.Sources, before.Sources) {
			i.fails, i.retry = 0, time.Time{} // what failed may work now
			if i.phase != "building" {
				i.phase, i.message = "", ""
			}
		}
	}
	if !slices.ContainsFunc(m.kept.Wanted, func(s api.ImageSpec) bool { return s.Build != nil && s.Build.ID == m.building }) {
		m.stopBuild() // somebody else does it, or nobody wants it
	}
	for _, r := range m.kept.Results {
		if spec := m.wanted(r.Name); spec != nil && !moved && (spec.Digest == r.digest() || r.While == r.digest()) {
			r.While, r.Used = spec.Digest, true // it is in use now, or was until now
		}
	}
	m.tidy()
	m.save()
}

// tidy lets go of images that were made here once they are out of date.
func (m *Manager) tidy() {
	m.forget(func(r *result) bool {
		spec := m.wanted(r.Name)
		return r.ID != "" && (spec == nil || spec.Digest != r.While)
	})
}

// forget drops the results that match. Accepted results with pending import
// source cleanup keep their cleanup queued until save succeeds.
func (m *Manager) forget(match func(*result) bool) {
	m.kept.Results = slices.DeleteFunc(m.kept.Results, func(r *result) bool {
		if !match(r) {
			return false
		}
		if r.release != nil {
			r.release()
		}
		if r.ID != "" && r.importFile != "" {
			m.pendingCleanups = append(m.pendingCleanups, importCleanup{
				path:   r.importFile,
				stamp:  r.importStamp,
				staged: r.importStaged,
			})
			r.importFile, r.importStamp, r.importStaged, r.Staged = "", fileStamp{}, false, nil
		}
		return true
	})
}

// fit repeats fn while that finds no room for an image and older ones can give way:
// those that are only here so that people can go back to them, the oldest first.
func (m *Manager) fit(fn func() error) error {
	err := fn()
	for errors.Is(err, blob.ErrFull) && m.giveWay() {
		err = fn()
	}
	return err
}

func (m *Manager) giveWay() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.kept.Results, func(r *result) bool { return r.ID != "" && r.Used && r.While != r.digest() })
	if i < 0 {
		return false
	}
	old := m.kept.Results[i]
	m.o.Log.Info("an older image gives way, because there is no room for a new one", "image", old.Name, "id", old.ID)
	m.forget(func(r *result) bool { return r == old })
	m.save()
	return true
}

// use makes l the build that new VMs start from. It takes over the reference.
func (m *Manager) use(name string, l *local, spec api.ImageSpec) {
	i := m.state(name)
	if i.ready != nil {
		i.ready.done()
	}
	i.ready = l
	delete(m.kept.Ready, name)
	if l != nil {
		m.kept.Ready[name] = spec
	}
}

// States implements vm.Images. An image counts as ready while there is a build
// that VMs can start from, even when a newer one is on its way; Digest says which.
func (m *Manager) States() []api.ImageState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.ImageState, 0, len(m.kept.Wanted))
	for _, spec := range m.kept.Wanted {
		s := api.ImageState{Name: spec.Name, Phase: "missing"}
		if i := m.images[spec.Name]; i != nil {
			s.Message = i.message
			if i.phase != "" {
				s.Phase = i.phase
			}
			if i.ready != nil {
				s.Phase, s.Digest = "ready", i.ready.digest
			}
		}
		if s.Phase == "missing" && s.Message == "" {
			s.Message = m.hint(spec)
		}
		out = append(out, s)
	}
	return out
}

// hint says what has to happen for an image that is not here.
func (m *Manager) hint(spec api.ImageSpec) string {
	for _, r := range m.kept.Results {
		if r.Name == spec.Name && r.ID != "" && r.Report.Build == "" && !r.Used {
			return fmt.Sprintf("The image that was imported here waits for an administrator: `runherd image activate %s`", r.ID)
		}
	}
	switch {
	case spec.Digest != "" || spec.Build != nil:
		return "" // it is about to begin
	case spec.Platform.OS == api.Windows:
		return fmt.Sprintf("Nobody has made this image yet. Make it with images/windows/build.ps1, then run `runherd image import %s <file>` here.", spec.Name)
	}
	return "There is no build yet. One machine makes it, and the others copy it."
}

// say records what goes on with an image.
func (m *Manager) say(name, phase, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sayLocked(name, phase, message)
}

func (m *Manager) sayLocked(name, phase, message string) {
	if i := m.state(name); i.phase != phase || i.message != message {
		i.phase, i.message = phase, message
		poke(m.changed)
	}
}

// File implements vm.ImageFiles.
func (m *Manager) File(name string) (path string, release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.images[name]
	if i == nil || i.ready == nil {
		return "", nil, fmt.Errorf("the image %s is not ready on this machine", name)
	}
	l := i.ready
	l.users++
	return l.path, sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		l.done()
	}), nil
}

type pendingRestore struct {
	held        bool
	ready       map[string]api.ImageSpec
	results     []*result
	readyHolds  map[string]func()
	resultHolds map[*result]func()
}

func (p *pendingRestore) release() {
	for _, hold := range p.readyHolds {
		hold()
	}
	for _, hold := range p.resultHolds {
		hold()
	}
	p.held = false
	p.readyHolds = nil
	p.resultHolds = nil
}

// Hold acquires nonblocking holds on every already-loaded or verifying blob
// referenced by persisted state, without blocking on verification or promotion.
// Call the returned function to finish restoring pins and release the holds.
func (m *Manager) Hold() func(context.Context) {
	p := m.holdPersisted()
	return func(ctx context.Context) {
		m.restoreWith(ctx, &p)
	}
}

// Restore pins images that an earlier process kept so blob upkeep and cache GC
// cannot drop or evict them. It is safe to call before Run; Run skips restoring
// if Restore has already completed.
func (m *Manager) Restore(ctx context.Context) {
	m.restoreWith(ctx, nil)
}

func (m *Manager) restoreWith(ctx context.Context, pre *pendingRestore) {
	m.restoreMu.Lock()
	defer m.restoreMu.Unlock()
	if pre != nil {
		defer pre.release()
	}
	m.mu.Lock()
	done := m.restored
	m.mu.Unlock()
	if done {
		return
	}
	var p pendingRestore
	if pre != nil && pre.held {
		p = *pre
		*pre = pendingRestore{}
	} else {
		p = m.holdPersisted()
	}
	if m.restore(ctx, p) {
		m.mu.Lock()
		m.restored = true
		m.mu.Unlock()
	}
}

// Run works until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	if err := os.RemoveAll(filepath.Join(m.o.Dir, workDir)); err != nil { // what was interrupted starts anew
		return err
	}
	for _, d := range []string{workDir, importDir} {
		if err := os.MkdirAll(filepath.Join(m.o.Dir, d), 0o700); err != nil {
			return err
		}
	}
	m.Restore(ctx)
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		m.look(ctx)
		select {
		case <-ctx.Done():
			m.work.Wait()
			return nil
		case <-m.wake:
		case <-t.C: // for imports and for what waits for its next attempt
		}
	}
}

// holdPersisted snapshots unrestored persisted images and acquires nonblocking
// holds on every already-loaded or verifying blob so promoting one ready image
// (or concurrent guest uploads) cannot evict another before its pin is restored.
func (m *Manager) holdPersisted() pendingRestore {
	m.mu.Lock()
	m.recoverImportsLocked()
	if m.restored {
		m.mu.Unlock()
		return pendingRestore{}
	}
	ready := make(map[string]api.ImageSpec, len(m.kept.Ready))
	for name, spec := range m.kept.Ready {
		if i := m.images[name]; i == nil || i.ready == nil {
			ready[name] = spec
		}
	}
	var results []*result
	for _, r := range m.kept.Results {
		if r.release == nil && r.digest() != "" {
			results = append(results, r)
		}
	}
	m.mu.Unlock()
	p := pendingRestore{
		held:        true,
		ready:       ready,
		results:     results,
		readyHolds:  make(map[string]func(), len(ready)),
		resultHolds: make(map[*result]func(), len(results)),
	}
	for name, spec := range ready {
		if hold := m.o.Blobs.Hold(spec.Digest); hold != nil {
			p.readyHolds[name] = hold
		}
	}
	for _, r := range results {
		if d := r.digest(); d != "" {
			if hold := m.o.Blobs.Hold(d); hold != nil {
				p.resultHolds[r] = hold
			}
		}
	}
	return p
}

// restore takes up what an earlier process had ready. It waits for pending
// verification of both ready images and results without promoting demoted HDD
// results. It returns false when interrupted by ctx.
func (m *Manager) restore(ctx context.Context, p pendingRestore) bool {
	defer p.release()
	for name, spec := range p.ready {
		path, release, err := m.o.Blobs.Pin(ctx, spec.Digest) // may take long, so not with the lock
		if hold := p.readyHolds[name]; hold != nil {
			delete(p.readyHolds, name)
			hold()
		}
		if ctx.Err() != nil {
			if release != nil {
				release()
			}
			return false
		}
		m.mu.Lock()
		switch {
		case err != nil:
			m.o.Log.Warn("an image is gone, getting it again", "image", name, "error", err)
			delete(m.kept.Ready, name)
		case m.kept.Ready[name].Digest != spec.Digest || m.state(name).ready != nil: // the server has changed its mind
			release()
		default:
			m.state(name).ready = &local{digest: spec.Digest, path: path, users: 1, release: release}
		}
		m.mu.Unlock()
	}
	for _, r := range p.results {
		d := r.digest()
		if d == "" {
			continue
		}
		release, err := m.o.Blobs.PinLocal(ctx, d)
		if hold := p.resultHolds[r]; hold != nil {
			delete(p.resultHolds, r)
			hold()
		}
		if ctx.Err() != nil {
			if release != nil {
				release()
			}
			return false
		}
		m.mu.Lock()
		switch {
		case errors.Is(err, blob.ErrNotFound):
			m.o.Log.Warn("an image that was made here is gone", "image", r.Name)
			if r.ID == "" && r.importStaged && r.importFile != "" {
				if m.restoreStagedImport(r, "blob missing") {
					if prev, ok := m.imported[r.Name]; ok && prev.same(r.importStamp) {
						delete(m.imported, r.Name)
					}
				}
				r.importFile, r.importStamp, r.importStaged, r.Staged = "", fileStamp{}, false, nil
			}
			m.forget(func(x *result) bool { return x == r })
		case err != nil:
			m.o.Log.Warn("cannot keep an image that was made here", "image", r.Name, "error", err)
		case slices.Contains(m.kept.Results, r) && r.release == nil:
			r.release = release
		default: // the server wants something else by now, or it is already pinned
			release()
		}
		m.mu.Unlock()
	}
	poke(m.changed)
	return true
}

// look starts whatever has to be done and does not run yet.
func (m *Manager) look(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	start := func(fn func()) {
		m.work.Go(func() { fn(); poke(m.wake) })
	}
	for _, spec := range m.kept.Wanted {
		i := m.state(spec.Name)
		if spec.Digest != "" && (i.ready == nil || i.ready.digest != spec.Digest) && i.stop == nil && !now.Before(i.retry) {
			ctx, stop := context.WithCancel(ctx)
			i.stop = stop
			key := m.kept.SigningKey
			start(func() { defer stop(); m.fetch(ctx, i, spec, key) })
		}
		// An order from an earlier process may be old, so it takes the server to
		// repeat it.
		if b := spec.Build; m.heard && b != nil && m.building == "" && m.built != b.ID &&
			!slices.ContainsFunc(m.kept.Results, func(r *result) bool { return r.Report.Build == b.ID }) {
			ctx, stop := context.WithCancel(ctx)
			m.building, m.stopBuild = b.ID, stop
			start(func() { defer stop(); m.build(ctx, spec) })
		}
	}
	if !m.importing {
		if name := m.nextImport(now); name != "" {
			m.importing = true
			start(func() { m.take(ctx, name) })
		}
	}
	if m.unsaved && !now.Before(m.saveRetry) {
		_ = m.save()
	}
	if i := slices.IndexFunc(m.kept.Results, func(r *result) bool { return r.ID == "" }); i >= 0 && !m.reporting && !now.Before(m.report) {
		m.reporting = true
		r := m.kept.Results[i]
		start(func() { m.tell(ctx, r) })
	}
}

// pause grows with each failure in a row.
func pause(fails int, most time.Duration) time.Duration {
	return min(5*time.Second<<min(fails-1, 20), most)
}

// fetch gets a build that the server wants and makes it the one in use.
func (m *Manager) fetch(ctx context.Context, i *image, spec api.ImageSpec, key string) {
	l, err := m.bring(ctx, spec, key)
	m.mu.Lock()
	defer m.mu.Unlock()
	i.stop = nil
	if ctx.Err() != nil { // the server wants something else by now, or we stop
		if l != nil {
			l.done()
		}
		if i.phase == "fetching" {
			i.phase, i.message = "", ""
			poke(m.changed)
		}
		return
	}
	if err != nil {
		i.fails++
		i.retry = time.Now().Add(pause(i.fails, 10*time.Minute))
		if errors.Is(err, errNobody) {
			m.sayLocked(spec.Name, "missing", "No machine that has this build is online. It is copied once there is one.")
			return
		}
		m.o.Log.Warn("cannot get an image", "image", spec.Name, "error", err, "retry_at", i.retry)
		m.sayLocked(spec.Name, "failed", err.Error())
		return
	}
	i.fails = 0
	m.use(spec.Name, l, spec)
	m.save()
	i.phase, i.message = "", ""
	poke(m.changed)
	m.o.Log.Info("image is ready", "image", spec.Name, "digest", spec.Digest)
}

var errNobody = errors.New("no machine has the image")

// bring checks a build and brings it onto the SSD.
func (m *Manager) bring(ctx context.Context, spec api.ImageSpec, key string) (*local, error) {
	if err := check(spec, key); err != nil {
		return nil, err
	}
	path, release, err := m.o.Blobs.Pin(ctx, spec.Digest)
	if errors.Is(err, blob.ErrNotFound) {
		if len(spec.Sources) == 0 {
			return nil, errNobody
		}
		m.say(spec.Name, "fetching", "Copying a build from another machine.")
		err = m.fit(func() error { return m.o.Bring(ctx, spec.Digest, spec.Size, spec.Sources) })
		if err == nil {
			path, release, err = m.o.Blobs.Pin(ctx, spec.Digest)
		}
	}
	if err != nil {
		return nil, explain(err)
	}
	return &local{digest: spec.Digest, path: path, users: 1, release: release}, nil
}

// explain adds what to do to an error of the blob store.
func explain(err error) error {
	if errors.Is(err, blob.ErrFull) {
		return fmt.Errorf("%w; free some space, or let the cache use more with cache.tiers in agent.yaml", err)
	}
	return err
}

// enough makes sure that there is space for work files of that size, and that the
// disk keeps its reserve.
func enough(space func(dir string) (hostinfo.Disk, error), dir string, size int64) error {
	d, err := space(dir)
	if err != nil {
		return err
	}
	reserve := hostinfo.DiskReserve(d.Total)
	if free := max(d.Free-reserve, 0); free < size {
		return fmt.Errorf("%w on the disk of %s: this takes %s, and %s are left besides a reserve of %s; delete something, or move data_dir to a larger disk",
			blob.ErrFull, dir, config.Bytes(size), config.Bytes(free), config.Bytes(reserve))
	}
	return nil
}

// check makes sure that the server vouches for exactly this build.
func check(spec api.ImageSpec, key string) error {
	if err := pki.Verify(key, []byte(spec.Manifest), spec.Signature); err != nil {
		return fmt.Errorf("the image is not used, because its signature is wrong (%w); build a new one with `runherd image build %s`", err, spec.Name)
	}
	var man api.ImageManifest
	if err := json.Unmarshal([]byte(spec.Manifest), &man); err != nil {
		return fmt.Errorf("the image is not used, because its manifest cannot be read: %w", err)
	}
	if man.Name != spec.Name || man.Platform != spec.Platform || man.Digest != spec.Digest || man.Size != spec.Size {
		return errors.New("the image is not used, because its signed manifest describes another one")
	}
	return nil
}

// finish keeps a result until the server has it.
func (m *Manager) finish(r *result) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kept.Results = append(m.kept.Results, r)
	m.report = time.Time{}
	m.sayLocked(r.Name, "", "")
	return m.save()
}

// finishImport retains the staged source until the server accepts the result.
// If saving the result fails, it restores the
// staged file back to orig under m.mu without overwriting a replacement so
// tell cannot race with restoration.
func (m *Manager) finishImport(r *result, orig string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kept.Results = append(m.kept.Results, r)
	m.report = time.Time{}
	m.sayLocked(r.Name, "", "")
	if err := m.save(); err != nil {
		if r.importStaged && r.importFile != "" {
			staged := r.importFile
			restored, rErr := m.restoreImport(staged, orig)
			if restored {
				r.importFile, r.importStaged, r.Staged = orig, false, nil
			} else if rErr != nil && !errors.Is(rErr, fs.ErrExist) {
				m.o.Log.Warn("keeping the imported file at staging path because it could not be restored", "image", r.Name, "staged", staged, "error", rErr)
			} else if errors.Is(rErr, fs.ErrExist) {
				m.o.Log.Warn("keeping the imported file at staging path because a replacement exists", "image", r.Name, "staged", staged)
			}
		}
		return err
	}
	return nil
}

// tell reports a result to the server.
func (m *Manager) tell(ctx context.Context, r *result) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var got api.Image
	_, err := m.o.Server.Do(ctx, http.MethodPost, "/agent/v1/images/built", r.Report, &got)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reporting = false
	refused := slices.ContainsFunc([]string{api.CodeBadRequest, api.CodeForbidden, api.CodeNotFound, api.CodeConflict}, func(code string) bool {
		return httpjson.IsCode(err, code)
	})
	if err != nil && !refused {
		m.unheard++
		m.report = time.Now().Add(pause(m.unheard, time.Minute))
		return // the agent says often enough that the server is away
	}
	m.unheard = 0
	if refused || r.Report.Error != "" {
		if refused { // for good, so asking again changes nothing
			m.o.Log.Warn("the server does not take an image from here", "image", r.Name, "error", err)
			if r.Report.Build == "" {
				m.sayLocked(r.Name, "failed", "The import failed: "+err.Error())
			}
		}
		if r.importFile != "" && r.importStaged {
			m.restoreStagedImport(r, "import refused")
		}
		r.importFile, r.importStamp, r.importStaged, r.Staged = "", fileStamp{}, false, nil
		m.forget(func(x *result) bool { return x == r })
	} else {
		// Of several that wait for their activation only the last is worth its space.
		m.forget(func(x *result) bool { return x != r && x.ID != "" && x.Name == r.Name && !x.Used })
		r.ID = got.ID
		if spec := m.wanted(r.Name); spec != nil {
			r.While = spec.Digest
		}
		m.o.Log.Info("the server has the new image", "image", r.Name, "id", r.ID, "active", got.Active)
		m.tidy()
		poke(m.changed)
	}
	_ = m.save()
}
