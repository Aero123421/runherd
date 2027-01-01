package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

func (p *imagesPart) routes(s *Server, mux *http.ServeMux) {
	mux.Handle("POST /agent/v1/images/built", s.forLeadAgents(func(r *http.Request, a *store.Agent) (any, error) {
		var in api.ImageBuiltRequest
		if err := httpjson.Read(r, &in); err != nil {
			return nil, err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if in.Build == "" {
			return p.imported(r.Context(), s, a, in.Manifest)
		}
		return p.reported(r.Context(), s, a, in)
	}))
	mux.Handle("GET /api/v1/images", s.allow(api.RoleViewer, func(r *http.Request, _ auth.Identity) (any, error) {
		return p.list(r.Context(), s)
	}))
	mux.Handle("POST /api/v1/images/{name}/build", s.allow(api.RoleAdmin, func(r *http.Request, who auth.Identity) (any, error) {
		reason, err := adminReason(r)
		if err != nil {
			return nil, err
		}
		return nil, p.ask(r.Context(), s, who, r.PathValue("name"), reason)
	}))
	mux.Handle("POST /api/v1/images/{id}/activate", s.allow(api.RoleAdmin, func(r *http.Request, who auth.Identity) (any, error) {
		reason, err := adminReason(r)
		if err != nil {
			return nil, err
		}
		return p.activate(r.Context(), s, who, r.PathValue("id"), reason)
	}))
}

// reported takes the result of a build. The answer to an earlier report may have
// been lost, so the same one may come again.
func (p *imagesPart) reported(ctx context.Context, s *Server, a *store.Agent, in api.ImageBuiltRequest) (any, error) {
	if b := p.build(in.Build); b != nil && b.BuiltOn == a.Name {
		return imagesDescribe(b), nil
	}
	name := ""
	for n, w := range p.work {
		if w.ID == in.Build && w.Machine == a.ID {
			name = n
		}
	}
	if name == "" {
		return nil, httpjson.Errorf(api.CodeConflict, "nobody waits for this build any more")
	}
	w := p.task(name)
	if in.Error != "" {
		w.fail(time.Now().UTC(), imagesCut(in.Error, 4000))
		s.log.Warn("building an image failed", "image", name, "machine", a.Name, "error", w.Error)
		return nil, p.update(ctx, s)
	}
	b, err := p.record(ctx, s, a, name, w.ID, w.Recipe, in.Manifest)
	if err != nil {
		return nil, err
	}
	httpjson.Applied(ctx)
	return imagesDescribe(b), p.update(ctx, s)
}

// imported takes an image that a person has put on a machine. It is not used
// before an administrator says so: whoever controls one machine must not be able to
// hand an image to all others.
func (p *imagesPart) imported(ctx context.Context, s *Server, a *store.Agent, m *api.ImageManifest) (any, error) {
	if m == nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "an import needs a manifest")
	}
	img := s.cfg.Images[m.Name]
	switch {
	case !slices.Contains(imagesUsed(s.cfg.Sizes), m.Name):
		return nil, httpjson.Errorf(api.CodeNotFound, "no size in server.yaml uses an image named %s", imagesCut(m.Name, 100))
	case img.OS == api.MacOS:
		return nil, httpjson.Errorf(api.CodeBadRequest, "every Mac prepares %s by itself; set images.%s.source instead", m.Name, m.Name)
	case !imagesLabels(a.Labels, img.Builders):
		return nil, httpjson.Errorf(api.CodeForbidden, "machine %s may not import %s: that takes the labels %s", a.Name, m.Name, imagesShow(img.Builders))
	}
	for _, b := range p.builds(m.Name) {
		if b.Digest == m.Digest {
			return imagesDescribe(b), nil
		}
	}
	if err := s.audit(ctx, auth.Identity{Name: "machine:" + a.Name}, "image.import", m.Name, map[string]any{"digest": imagesCut(m.Digest, 100)}); err != nil {
		return nil, err
	}
	b, err := p.record(ctx, s, a, m.Name, id.New("img"), "", m)
	if err != nil {
		return nil, err
	}
	s.log.Info("an image was imported and waits for its activation", "image", b.Name, "id", b.ID, "machine", a.Name)
	return imagesDescribe(b), p.update(ctx, s)
}

var (
	imagesDigest       = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	imagesSourceDigest = regexp.MustCompile(`^(?:sha256:[0-9a-f]{64}|sha512:[0-9a-f]{128})$`)
)

const maxImageDiskGiB = 64 << 10 // 64 TiB format limit matching disk.maxSize and hyperv.maxVHDXBytes

// record signs what a machine says about a build and keeps it.
func (p *imagesPart) record(ctx context.Context, s *Server, a *store.Agent, name, id, recipe string, m *api.ImageManifest) (*store.Image, error) {
	platform := imagesPlatform(s.cfg.Images[name])
	if m == nil || m.Name != name || m.Platform != platform || !imagesDigest.MatchString(m.Digest) || m.Size <= 0 || m.DiskGiB <= 0 || m.DiskGiB > maxImageDiskGiB {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the manifest does not describe a build of %s for %s", name, platform)
	}
	if m.SourceDigest != "" && !imagesSourceDigest.MatchString(m.SourceDigest) {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the manifest does not describe a valid source digest for %s", name)
	}
	b := &store.Image{
		ID: id, Name: name, Platform: platform, Digest: m.Digest, Size: m.Size, Recipe: recipe,
		BuiltOn: a.Name, CreatedAt: time.Now().UTC(),
	}
	doc, err := json.Marshal(api.ImageManifest{
		Name: name, Platform: platform, Digest: m.Digest, Size: m.Size, DiskGiB: m.DiskGiB,
		RunnerVersion: imagesCut(m.RunnerVersion, 100), Source: imagesCut(m.Source, 1000), SourceDigest: m.SourceDigest,
		BuiltAt: b.CreatedAt, // the machine's clock may be off
	})
	if err != nil {
		return nil, err
	}
	b.Manifest, b.Signature = string(doc), s.ca.Sign(doc)
	if err := s.db.PutImage(ctx, b); err != nil {
		return nil, err
	}
	if err := p.load(ctx, s); err != nil {
		return nil, err
	}
	return b, p.prune(ctx, s, name, b.ID)
}

// ask starts a new build as soon as a machine can do it.
func (p *imagesPart) ask(ctx context.Context, s *Server, who auth.Identity, name, reason string) error {
	img := s.cfg.Images[name]
	switch {
	case !who.Can(api.RoleAdmin):
		return httpjson.Errorf(api.CodeForbidden, "images belong to all targets, and you may only change %s", strings.Join(who.Targets, ", "))
	case !slices.Contains(imagesUsed(s.cfg.Sizes), name):
		return httpjson.Errorf(api.CodeNotFound, "no size in server.yaml uses an image named %s", name)
	case !imagesBuilds(img) && img.OS != api.MacOS:
		return httpjson.Errorf(api.CodeBadRequest, "%s cannot be built, because it has no source; %s", name, imagesHow(name, img))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.task(name)
	if w.Machine != "" {
		return httpjson.Errorf(api.CodeConflict, "%s is being built since %s", name, w.Started.Format(time.RFC3339))
	}
	if err := s.audit(ctx, who, "image.build", name, adminBecause(reason)); err != nil {
		return err
	}
	*w = imagesWork{Asked: true, FailedOn: w.FailedOn}
	return p.update(ctx, s)
}

// activate makes a build the one that new VMs start from.
func (p *imagesPart) activate(ctx context.Context, s *Server, who auth.Identity, id, reason string) (any, error) {
	if !who.Can(api.RoleAdmin) {
		return nil, httpjson.Errorf(api.CodeForbidden, "images belong to all targets, and you may only change %s", strings.Join(who.Targets, ", "))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.build(id)
	switch {
	case b == nil:
		return nil, httpjson.Errorf(api.CodeNotFound, "there is no finished build %s; `runherd image list` shows what there is", id)
	case b.Active:
		return imagesDescribe(b), nil
	case p.task(b.Name).ID == id:
		return nil, httpjson.Errorf(api.CodeConflict, "this build is new and becomes active by itself in a moment")
	}
	holders, err := p.holders(ctx, s, b.Digest, b.Name, s.fleet.Machines(), true)
	if err != nil {
		return nil, err
	}
	if len(holders) == 0 {
		return nil, httpjson.Errorf(api.CodeConflict, "no machine that has this build is online, so nobody could use it")
	}
	detail := explainAction(map[string]any{"id": id, "digest": b.Digest}, reason)
	if err := s.audit(ctx, who, "image.activate", b.Name, detail); err != nil {
		return nil, err
	}
	if err := p.use(ctx, s, b, b.Recipe == ""); err != nil {
		return nil, err
	}
	return imagesDescribe(p.build(id)), p.update(ctx, s)
}

// list shows all builds, and as a row of its own the one that is being made.
func (p *imagesPart) list(ctx context.Context, s *Server) ([]api.Image, error) {
	machines := s.fleet.Machines()
	p.mu.Lock()
	defer p.mu.Unlock()
	names := imagesUsed(s.cfg.Sizes)
	for _, b := range p.all {
		names = append(names, b.Name)
	}
	slices.Sort(names)
	out := []api.Image{}
	for _, name := range slices.Compact(names) {
		img := s.cfg.Images[name]
		able := slices.DeleteFunc(slices.Clone(machines), func(m api.Machine) bool { return !imagesOffers(m.Facts.Backends, imagesPlatform(img)) })
		builds, w := p.builds(name), p.task(name)
		// The first row is about what does not exist yet.
		next := api.Image{Name: name, Platform: imagesPlatform(img)}
		switch {
		case w.Machine != "" && p.build(w.ID) == nil:
			next.ID, next.BuiltOn, next.CreatedAt = w.ID, imagesMachine(machines, w.Machine), w.Started
			next.Machines = []api.ImageMachine{{Machine: next.BuiltOn, Phase: "building", Message: imagesMessage(machines, w.Machine, name)}}
		case w.Failures > 0:
			next.BuiltOn, next.CreatedAt = imagesMachine(machines, w.FailedOn), w.FailedAt
			next.Machines = []api.ImageMachine{{Machine: next.BuiltOn, Phase: "failed", Message: w.Error + "\nThe next attempt starts after " + w.next().Format(time.RFC3339) + "."}}
		case img.OS == api.MacOS: // every Mac has its own
			next.ID, next.Active, next.CreatedAt = w.ID, w.ID != "", w.Started
		}
		active := slices.ContainsFunc(builds, func(b *store.Image) bool { return b.Active })
		for _, m := range able {
			if st := imagesState(m.State, name); !active && m.Name != next.BuiltOn {
				next.Machines = append(next.Machines, api.ImageMachine{Machine: m.Name, Phase: cmp.Or(st.Phase, "missing"), Message: st.Message})
			}
		}
		if len(next.Machines) > 0 { // otherwise nobody could use it, or nothing is on its way
			out = append(out, next)
		}
		for _, b := range builds {
			row := imagesDescribe(b)
			if !b.Active {
				holders, err := p.holders(ctx, s, b.Digest, name, machines, true) // as activate does
				if err != nil {
					return nil, err
				}
				for _, h := range holders {
					row.Machines = append(row.Machines, api.ImageMachine{Machine: imagesMachine(machines, h.Agent), Phase: "ready"})
				}
				row.Usable = len(holders) > 0 && b.ID != w.ID
				out = append(out, row)
				continue
			}
			for _, m := range able {
				st := imagesState(m.State, name)
				if st.Digest != b.Digest && st.Phase == "ready" {
					st.Phase, st.Message = "missing", strings.TrimSpace("still uses an older build. "+st.Message)
				}
				row.Machines = append(row.Machines, api.ImageMachine{Machine: m.Name, Phase: cmp.Or(st.Phase, "missing"), Message: st.Message})
			}
			out = append(out, row)
		}
	}
	return out, nil
}

// judge says what is wrong with an image, for people.
func (p *imagesPart) judge(report func(string, api.Problem), name string, img config.Image, builds []*store.Image, able []api.Machine, now time.Time) {
	w := p.task(name)
	var active, imported *store.Image
	for _, b := range builds {
		if b.Active {
			active = b
		} else if b.Recipe == "" && !b.Retired() {
			imported = b
		}
	}
	// Runherd makes no build for a system without a source, and none in place of
	// an image that a person has chosen.
	byHand := !imagesBuilds(img) || active != nil && active.Recipe == ""
	switch {
	case w.Failures > 0:
		report("failed/"+name, api.Problem{
			Subject: name, Since: w.Since,
			Message: fmt.Sprintf("Building the image failed (attempt %d, on %s): %s", w.Failures, imagesMachine(able, w.FailedOn), w.Error),
			Fix:     fmt.Sprintf("Runherd tries again after %s, on another machine if there is one. `runherd image build %s` tries now.", w.next().Format(time.RFC3339), name),
		})
	case active == nil && imagesBuilds(img) && w.ID == "":
		needs := ""
		if len(img.Builders) > 0 {
			needs = " and has the labels " + imagesShow(img.Builders)
		}
		report("builder/"+name, api.Problem{
			Subject: name, Message: "There is no image yet, and no machine can build one now.",
			Fix: fmt.Sprintf("It takes a machine that runs %s VMs, is online, accepts work, is not drained%s.", imagesPlatform(img), needs),
		})
	case active == nil && imported != nil:
		report("imported/"+name, api.Problem{
			Subject: name, Message: "An image was imported on " + imported.BuiltOn + ", but nothing uses it yet.",
			Fix: "Activate it: `runherd image activate " + imported.ID + "`.",
		})
	case active == nil && img.OS != api.MacOS && !imagesBuilds(img):
		report("missing/"+name, api.Problem{Subject: name, Message: "There is no image, so no VM can start from it.", Fix: imagesHow(name, img)})
	case active != nil && !p.lost[name].IsZero() && now.Sub(p.lost[name]) > imagesLostTime && byHand:
		fix := "Start " + active.BuiltOn + " or another machine that has it, or import the image again."
		if imagesBuilds(img) {
			fix += " To go back to the standard image, run `runherd image build " + name + "`."
		}
		report("lost/"+name, api.Problem{
			Subject: name, Since: p.lost[name], Message: "No machine that has the image is online, so others cannot get it.", Fix: fix,
		})
	case active != nil && now.Sub(active.CreatedAt) > imagesOld:
		fix := "Build a new one: `runherd image build " + name + "`."
		if byHand {
			fix = imagesHow(name, img)
		}
		report("old/"+name, api.Problem{
			Subject: name, Message: fmt.Sprintf("The image is %d days old. GitHub stops giving jobs to a runner some weeks after there is a newer one.", int(now.Sub(active.CreatedAt).Hours()/24)),
			Fix: fix,
		})
	}
	for _, m := range able {
		if st := imagesState(m.State, name); m.Online && st.Phase == "failed" {
			report("machine/"+name+"/"+m.ID, api.Problem{Subject: m.Name, Message: "Image " + name + ": " + st.Message})
		}
	}
}

// problems lists what is wrong with images, for the overview.
func (p *imagesPart) problems(s *Server) []api.Problem {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []api.Problem{}
	for _, key := range slices.Sorted(maps.Keys(p.bad)) {
		out = append(out, p.bad[key])
	}
	return out
}

// imagesHow says how to get an image that Runherd cannot build.
func imagesHow(name string, img config.Image) string {
	how := "Make one"
	if img.OS == api.Windows {
		how = "Make one with images/windows/build.ps1"
	}
	return fmt.Sprintf("%s, run `runherd image import %s <file>` on a machine that runs %s VMs, and then `runherd image list` and `runherd image activate <id>`.", how, name, imagesPlatform(img))
}

func imagesDescribe(b *store.Image) api.Image {
	out := api.Image{ID: b.ID, Name: b.Name, Platform: b.Platform, Active: b.Active, BuiltOn: b.BuiltOn, CreatedAt: b.CreatedAt}
	_ = json.Unmarshal([]byte(b.Manifest), &out.Manifest) // written by record
	return out
}

func imagesMachine(machines []api.Machine, id string) string {
	for _, m := range machines {
		if m.ID == id {
			return m.Name
		}
	}
	return "a machine that was removed"
}

func imagesMessage(machines []api.Machine, id, name string) string {
	for _, m := range machines {
		if m.ID == id {
			return imagesState(m.State, name).Message
		}
	}
	return ""
}

func imagesShow(labels map[string]string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		out = append(out, k+"="+labels[k])
	}
	return strings.Join(out, ", ")
}

// imagesCut bounds a text that a machine sent. The end is what matters in errors.
func imagesCut(s string, n int) string {
	s = strings.ToValidUTF8(s, "?")
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n:])
	}
	return s
}
