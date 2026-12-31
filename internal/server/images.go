package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// imagesBuildTime is how long a machine may take for one build.
	imagesBuildTime = time.Hour
	// imagesAwayTime is how long a machine that builds may be silent. An agent
	// that restarts begins the same build again.
	imagesAwayTime = 5 * time.Minute
	// imagesShowTime is how long a machine may take to show that it has the
	// build it reported.
	imagesShowTime = 10 * time.Minute
	// imagesLostTime is how long machines wait for one that has the build they
	// need before a new one is made.
	imagesLostTime = 15 * time.Minute
	imagesMaxPause = 6 * time.Hour
	// imagesOld is when it is high time for a new image. GitHub Enterprise Server
	// gives no jobs to runners for which there has been a newer version for 30 days;
	// github.com waits for 63.
	imagesOld = 25 * 24 * time.Hour
	// imagesSources bounds the machines that others copy from at the same time.
	imagesSources = 8

	imagesKey = "images"
)

// imagesPart decides which build of an image is in use and who makes the next.
//
// A Linux image is built by one machine. That machine finds the order in its
// settings and reports the result. Once it evidently has the blob, the build
// becomes the active one, and all other machines copy it. What goes on is kept in
// the database, so that a restart of the server interrupts nothing. Mac images
// are made by every Mac for itself, and Windows images by people.
type imagesPart struct {
	// view is all that specs and digests read. They must not wait for mu: the
	// fleet calls specs with its lock held, and mu is held while calling the
	// fleet.
	view atomic.Pointer[imagesView]
	ca   string // the certificates in ca_file

	mu    sync.Mutex
	all   []*store.Image         // the table, by name and newest first
	work  map[string]*imagesWork // by image name
	saved []byte                 // work as it is in the database
	lost  map[string]time.Time   // since when nobody online has the active build
	bad   map[string]api.Problem // what is wrong now
}

// imagesView never changes; update puts another one in its place.
type imagesView struct {
	plans   map[string]imagesPlan // by image name
	digests []string
}

// imagesPlan is what machines need to know of one image.
type imagesPlan struct {
	active  *store.Image
	sources []api.BlobSource // machines that have active
	build   *api.ImageBuild
	builder string       // ID of the machine that makes build; empty for macOS images
	built   *store.Image // what builder reported. Only builder hears of it so far
}

// imagesWork is the way to the next build of one image.
type imagesWork struct {
	// ID is that of the attempt, and of the build that comes out of it. Empty
	// while there is nothing to do. For macOS images it stays until all Macs
	// should make a new one.
	ID      string
	Recipe  string // see imagesRecipe
	Machine string // ID
	Started time.Time
	Asked   bool // by an administrator

	// Failures in a row.
	Failures int
	Since    time.Time // of the first
	FailedAt time.Time // of the last
	FailedOn string    // machine ID
	Error    string
}

func (w *imagesWork) fail(now time.Time, message string) {
	w.Failures++
	w.FailedAt, w.FailedOn, w.Error = now, w.Machine, message
	if w.Since.IsZero() {
		w.Since = now
	}
	w.ID, w.Machine = "", ""
}

// next is when the next attempt may start.
func (w *imagesWork) next() time.Time {
	if w.Failures == 0 {
		return time.Time{}
	}
	return w.FailedAt.Add(min(time.Minute<<min(w.Failures-1, 10), imagesMaxPause))
}

func (p *imagesPart) open(ctx context.Context, s *Server) error {
	p.work, p.lost = map[string]*imagesWork{}, map[string]time.Time{}
	if s.cfg.CAFile != "" {
		pem, err := os.ReadFile(s.cfg.CAFile)
		if err != nil {
			return err
		}
		p.ca = string(pem)
	}
	b, err := s.db.Get(ctx, imagesKey)
	if err == nil {
		p.saved, err = b, json.Unmarshal(b, &p.work)
	} else if errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	if err != nil {
		return err
	}
	maps.DeleteFunc(p.work, func(name string, _ *imagesWork) bool { _, ok := s.cfg.Images[name]; return !ok })
	if err := p.load(ctx, s); err != nil {
		return err
	}
	for _, b := range p.all {
		if img, ok := s.cfg.Images[b.Name]; !ok || b.Platform != imagesPlatform(img) {
			s.log.Info("dropping an image that is no longer configured", "image", b.Name, "id", b.ID)
			if err := s.db.DeleteImage(ctx, b.ID); err != nil {
				return err
			}
		}
	}
	if err := p.load(ctx, s); err != nil {
		return err
	}
	return p.step(ctx, s)
}

// load reads the table of images again. Every step does, so a request that was
// cancelled between two changes leaves nothing out of step for long.
func (p *imagesPart) load(ctx context.Context, s *Server) (err error) {
	p.all, err = s.db.Images(ctx)
	return err
}

// builds returns the builds of one image, newest first.
func (p *imagesPart) builds(name string) []*store.Image {
	return slices.DeleteFunc(slices.Clone(p.all), func(b *store.Image) bool { return b.Name != name })
}

// active returns the build that new VMs start from, or nil.
func (p *imagesPart) active(name string) *store.Image {
	if i := slices.IndexFunc(p.all, func(b *store.Image) bool { return b.Name == name && b.Active }); i >= 0 {
		return p.all[i]
	}
	return nil
}

// task returns the work on one image.
func (p *imagesPart) task(name string) *imagesWork {
	if p.work[name] == nil {
		p.work[name] = &imagesWork{}
	}
	return p.work[name]
}

// build returns one build, or nil.
func (p *imagesPart) build(id string) *store.Image {
	if i := slices.IndexFunc(p.all, func(b *store.Image) bool { return b.ID == id }); i >= 0 {
		return p.all[i]
	}
	return nil
}

// run looks after everything regularly: the fleet does not tell when the state of
// an image on a machine has changed.
func (p *imagesPart) run(ctx context.Context, s *Server) error {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		if err := p.step(ctx, s); err != nil && ctx.Err() == nil {
			s.log.Error("could not look after the images", "error", err)
		}
	}
}

// digests lists the blobs that belong to images. The cache must not clean them up.
func (p *imagesPart) digests() []string {
	if v := p.view.Load(); v != nil {
		return v.digests
	}
	return nil
}

// specs lists the images a machine should have. The fleet calls it with its lock
// held and hashes the result, so it must be quick, always in the same order, and
// must not call the fleet or the database.
func (p *imagesPart) specs(s *Server, a *store.Agent) []api.ImageSpec {
	var out []api.ImageSpec
	var plans map[string]imagesPlan
	if v := p.view.Load(); v != nil {
		plans = v.plans
	}
	for _, name := range imagesUsed(s.cfg.Sizes) {
		platform := imagesPlatform(s.cfg.Images[name])
		if !imagesOffers(a.Facts.Backends, platform) {
			continue
		}
		plan := plans[name]
		spec := api.ImageSpec{Name: name, Platform: platform}
		use := plan.active
		if plan.build != nil && (plan.builder == a.ID || plan.builder == "") {
			spec.Build = plan.build
		}
		if plan.built != nil && plan.builder == a.ID {
			use, spec.Build = plan.built, nil
		}
		if use != nil {
			spec.Digest, spec.Size, spec.Manifest, spec.Signature = use.Digest, use.Size, use.Manifest, use.Signature
		}
		// Who has the build needs no sources, and is not told when they change.
		if use != nil && use == plan.active && imagesState(a.State, name).Digest != use.Digest {
			spec.Sources = imagesNearest(plan.sources, a.ID)
		}
		out = append(out, spec)
	}
	return out
}

// imagesNearest picks a few sources for a machine. Each machine gets its own few,
// so that the load is spread, and keeps them when others come or go.
func imagesNearest(sources []api.BlobSource, machine string) []api.BlobSource {
	rank := func(b api.BlobSource) uint64 {
		h := fnv.New64a()
		h.Write([]byte(machine + "\n" + b.Agent))
		return h.Sum64()
	}
	out := slices.DeleteFunc(slices.Clone(sources), func(b api.BlobSource) bool { return b.Agent == machine })
	slices.SortFunc(out, func(a, b api.BlobSource) int { return cmp.Compare(rank(a), rank(b)) })
	return out[:min(len(out), 3)]
}

// step looks at everything once: which builds are finished, which have failed,
// which have to begin, and where machines find what they need.
func (p *imagesPart) step(ctx context.Context, s *Server) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.update(ctx, s)
}

// update is step for callers who hold the lock.
func (p *imagesPart) update(ctx context.Context, s *Server) error {
	if err := p.load(ctx, s); err != nil {
		return err
	}
	now, machines := time.Now().UTC(), s.fleet.Machines()
	bad := map[string]api.Problem{}
	report := func(key string, q api.Problem) {
		if old, ok := p.bad[key]; ok && q.Since.IsZero() {
			q.Since = old.Since
		}
		if q.Since.IsZero() {
			q.Since = now
		}
		bad[key] = q
	}
	view := &imagesView{plans: map[string]imagesPlan{}}
	for _, name := range imagesUsed(s.cfg.Sizes) {
		img, w := s.cfg.Images[name], p.task(name)
		able := slices.DeleteFunc(slices.Clone(machines), func(m api.Machine) bool { return !imagesOffers(m.Facts.Backends, imagesPlatform(img)) })
		if len(able) == 0 {
			if w.Machine != "" { // it was removed while it built the image
				w.ID, w.Machine = "", ""
			}
			// A machine deletes what it has when it hears of no build, so one that
			// comes back must not have to wait for the next step.
			plan := imagesPlan{active: p.active(name)}
			if w.ID != "" {
				build := p.instructions(s, img)
				build.ID = w.ID
				plan.build = &build
			}
			view.plans[name] = plan
			continue
		}
		build := p.instructions(s, img)
		recipe := imagesRecipe(build)
		plan := imagesPlan{}
		if w.Recipe != recipe && (w.Failures > 0 || w.Machine != "" && p.build(w.ID) == nil) {
			// Nobody wants the result any more, and what failed may work now.
			*w = imagesWork{Asked: w.Asked}
		}
		switch {
		case img.OS == api.MacOS:
			if w.ID == "" || w.Asked || w.Recipe != recipe || now.Sub(w.Started) > img.Rebuild.D() {
				*w = imagesWork{ID: id.New("img"), Recipe: recipe, Started: now}
			}
		case w.ID != "":
			if err := p.follow(ctx, s, name, able, now); err != nil {
				return err
			}
		}
		builds := p.builds(name)
		if plan.active = p.active(name); plan.active != nil {
			var err error
			if plan.sources, err = p.sources(ctx, s, plan.active, able, now); err != nil {
				return err
			}
		}
		if w.ID == "" && imagesBuilds(img) {
			if reason := p.reason(name, img, recipe, builds, now); reason != "" && !now.Before(w.next()) {
				if m := p.choose(able, img, w.FailedOn, now); m != nil {
					w.ID, w.Recipe, w.Machine, w.Started = id.New("img"), recipe, m.ID, now
					s.log.Info("a machine builds an image", "image", name, "machine", m.Name, "because", reason)
				}
			}
		}
		if w.ID != "" {
			build.ID = w.ID
			plan.build, plan.builder, plan.built = &build, w.Machine, p.build(w.ID)
		}
		view.plans[name] = plan
		p.judge(report, name, img, builds, able, now)
	}
	p.bad = bad
	for _, b := range p.all {
		view.digests = append(view.digests, b.Digest)
	}
	slices.Sort(view.digests)
	view.digests = slices.Compact(view.digests)
	if doc, err := json.Marshal(p.work); err != nil {
		return err
	} else if !bytes.Equal(doc, p.saved) {
		if err := s.db.Set(ctx, imagesKey, doc); err != nil {
			return err
		}
		p.saved = doc
	}
	if old := p.view.Load(); old == nil || !reflect.DeepEqual(old, view) {
		p.view.Store(view)
		s.fleet.Refresh()
	}
	return nil
}

// follow looks after a build that goes on.
func (p *imagesPart) follow(ctx context.Context, s *Server, name string, able []api.Machine, now time.Time) error {
	w := p.task(name)
	built := p.build(w.ID)
	var m *api.Machine
	if i := slices.IndexFunc(able, func(m api.Machine) bool { return m.ID == w.Machine }); i >= 0 {
		m = &able[i]
	}
	if built != nil && m != nil {
		// Nobody else is sent to a machine for a build that it only claims to have.
		holders, err := p.holders(ctx, s, built.Digest, name, []api.Machine{*m}, true)
		if err != nil {
			return err
		}
		if len(holders) > 0 {
			s.log.Info("an image has a new build", "image", name, "id", built.ID, "machine", m.Name)
			*w = imagesWork{}
			return p.use(ctx, s, built)
		}
	}
	problem := ""
	switch {
	case m == nil:
		problem = "the machine that built it was removed"
	case !m.Online && now.Sub(m.LastSeen) > imagesAwayTime:
		problem = "the machine went offline during the build"
	case built != nil && now.Sub(built.CreatedAt) > imagesShowTime:
		problem = "the machine reported the build but does not have it"
	case built == nil && now.Sub(w.Started) > imagesBuildTime:
		problem = "the build took longer than an hour"
	default:
		return nil
	}
	s.log.Warn("building an image failed", "image", name, "machine", imagesMachine(able, w.Machine), "error", problem)
	w.fail(now, problem)
	return p.prune(ctx, s, name)
}

// use makes a build the one that new VMs start from.
func (p *imagesPart) use(ctx context.Context, s *Server, b *store.Image) error {
	if _, err := s.db.ActivateImage(ctx, b.ID); err != nil {
		return err
	}
	if err := p.load(ctx, s); err != nil {
		return err
	}
	return p.prune(ctx, s, b.Name)
}

// prune keeps what somebody may still want: the active build, the one before it
// for a rollback, the last one that was imported and waits for its activation, and
// one that has just been reported.
func (p *imagesPart) prune(ctx context.Context, s *Server, name string) error {
	builds := p.builds(name)
	var before, imported *store.Image
	for _, b := range builds {
		switch {
		case !b.RetiredAt.IsZero() && (before == nil || b.RetiredAt.After(before.RetiredAt)):
			before = b
		case b.RetiredAt.IsZero() && !b.Active && b.Recipe == "" && imported == nil:
			imported = b
		}
	}
	for _, b := range builds {
		if b.Active || b == before || b == imported || b.ID == p.task(name).ID {
			continue
		}
		if err := s.db.DeleteImage(ctx, b.ID); err != nil {
			return err
		}
	}
	return p.load(ctx, s)
}

// holders returns the online ones of the machines that have a blob as an image, by
// what they say about their images and, if asked, by their inventory.
func (p *imagesPart) holders(ctx context.Context, s *Server, digest, name string, machines []api.Machine, inventory bool) ([]api.BlobSource, error) {
	tiers := map[string]string{}
	if inventory {
		rows, err := s.db.BlobHolders(ctx, digest)
		if err != nil {
			return nil, err
		}
		for _, h := range rows {
			if tiers[h.Agent] == "" { // SSD first
				tiers[h.Agent] = h.Tier
			}
		}
	}
	var out []api.BlobSource
	for _, m := range machines {
		if st := imagesState(m.State, name); st.Phase == "ready" && st.Digest == digest {
			tiers[m.ID] = "ssd" // VMs start from it
		}
		if m.Online && tiers[m.ID] != "" {
			out = append(out, api.BlobSource{Agent: m.ID, URL: m.Facts.PeerURL, Tier: tiers[m.ID]})
		}
	}
	return out, nil
}

// sources returns where to copy the active build from. The list stays as it is
// while it serves its purpose, because every change makes all machines that wait
// ask again.
func (p *imagesPart) sources(ctx context.Context, s *Server, active *store.Image, able []api.Machine, now time.Time) ([]api.BlobSource, error) {
	lacking := slices.ContainsFunc(able, func(m api.Machine) bool {
		return m.Online && imagesState(m.State, active.Name).Digest != active.Digest
	})
	holders, err := p.holders(ctx, s, active.Digest, active.Name, able, lacking)
	if err != nil {
		return nil, err
	}
	if !lacking || len(holders) > 0 {
		delete(p.lost, active.Name)
	} else if p.lost[active.Name].IsZero() {
		p.lost[active.Name] = now
	}
	holders = slices.DeleteFunc(holders, func(b api.BlobSource) bool { return b.URL == "" })
	var out []api.BlobSource
	if v := p.view.Load(); v != nil && v.plans[active.Name].active != nil && v.plans[active.Name].active.ID == active.ID {
		for _, old := range v.plans[active.Name].sources {
			if slices.Contains(holders, old) {
				out = append(out, old)
			}
		}
	}
	for _, h := range holders {
		if len(out) < imagesSources && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out, nil
}

// reason says why an image needs a new build, or returns nothing.
func (p *imagesPart) reason(name string, img config.Image, recipe string, builds []*store.Image, now time.Time) string {
	var active, newest *store.Image
	for _, b := range builds {
		if b.Active {
			active = b
		}
		if newest == nil && b.Recipe != "" {
			newest = b
		}
	}
	lost := p.lost[name]
	switch {
	case p.task(name).Asked:
		return "an administrator asked for it"
	case active == nil:
		return "there is none"
	case active.Recipe == "":
		return "" // a person chose this one, so a person replaces it
	case !lost.IsZero() && now.Sub(lost) > imagesLostTime:
		return "no machine that has the last one is online"
	case newest.Recipe != recipe:
		return "its source or provisioning has changed"
	case now.Sub(newest.CreatedAt) > img.Rebuild.D():
		// The newest and not the active one counts: after a rollback the next
		// build would otherwise follow at once, and be as bad as the last.
		return "the last one is old"
	}
	return ""
}

// choose picks the machine for a build, or returns nil when none can do it now.
func (p *imagesPart) choose(able []api.Machine, img config.Image, failed string, now time.Time) *api.Machine {
	rank := func(m *api.Machine) (n int) {
		// The worst first: it is too small and can only say so, it failed last,
		// jobs run on it, others cannot copy from it, or its backend has to convert
		// the disk there and back.
		for _, bad := range []bool{
			!api.CanBuild(m.State.Room),
			m.ID == failed || now.Before(m.RestingUntil),
			m.Instances > 0,
			m.Facts.PeerURL == "",
			!slices.ContainsFunc(m.Facts.Backends, func(b api.BackendFacts) bool {
				return b.Name == "qemu" && slices.Contains(b.Guests, imagesPlatform(img))
			}),
		} {
			n *= 2
			if bad {
				n++
			}
		}
		return n
	}
	var best *api.Machine
	for i := range able {
		m := &able[i]
		busy := false
		for _, w := range p.work {
			busy = busy || w.ID != "" && w.Machine == m.ID
		}
		if busy || !m.Online || m.Drained || !m.State.Accepting || !imagesLabels(m.Labels, img.Builders) {
			continue
		}
		if best == nil || rank(m) < rank(best) {
			best = m
		}
	}
	return best
}

// imagesUsed returns the names of the images that a size uses, sorted. Machines
// need no others, and a Mac that only runs Linux should not prepare 60 GB of macOS.
func imagesUsed(sizes map[string]config.Size) []string {
	var out []string
	for _, size := range sizes {
		out = append(out, size.Image)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func imagesPlatform(img config.Image) api.Platform { return api.Platform{OS: img.OS, Arch: img.Arch} }

// imagesBuilds reports whether a machine can build an image without a person.
func imagesBuilds(img config.Image) bool { return img.OS == api.Linux && img.Source != "" }

// instructions says how to make an image. Whatever changes in them leads to a new
// build.
func (p *imagesPart) instructions(s *Server, img config.Image) api.ImageBuild {
	b := api.ImageBuild{Source: img.Source, Provision: img.Provision, Proxy: s.cfg.Network.GuestProxy()}
	if img.OS == api.Linux {
		b.CA = p.ca
	}
	return b
}

// imagesRecipe identifies what an image is made from.
func imagesRecipe(b api.ImageBuild) string {
	doc, _ := json.Marshal(b) // cannot fail
	sum := sha256.Sum256(doc)
	return hex.EncodeToString(sum[:8])
}

func imagesOffers(backends []api.BackendFacts, p api.Platform) bool {
	return slices.ContainsFunc(backends, func(b api.BackendFacts) bool { return slices.Contains(b.Guests, p) })
}

func imagesLabels(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// imagesState is what a machine says about an image; empty when it says nothing.
func imagesState(st api.AgentState, name string) api.ImageState {
	for _, i := range st.Images {
		if i.Name == name {
			return i
		}
	}
	return api.ImageState{}
}
