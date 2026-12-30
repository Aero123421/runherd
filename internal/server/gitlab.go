package server

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"runherd/internal/api"
	"runherd/internal/auth"
	"runherd/internal/fleet"
	"runherd/internal/gitlab"
	"runherd/internal/httpjson"
	"runherd/internal/store"
)

const (
	// gitlabSilence is how long a plugin may be silent before its VMs end.
	gitlabSilence = 10 * time.Minute
	// gitlabAtOnce bounds how many VMs one request makes. The plugin asks again.
	gitlabAtOnce = 100
	// gitlabConns bounds the SSH connections to one VM. gitlab-runner needs one or
	// two.
	gitlabConns = 32
)

// gitlabPort is where SSH listens in a guest. Tests have no root there.
var gitlabPort = 22

var gitlabGroup = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)

// gitlabPart serves the GitLab plugin: it makes VMs, gives them the plugin's SSH
// key, and carries SSH connections to them, because VMs have no address in the
// LAN.
//
// Every VM belongs to a group, and every group to one plugin. As long as
// gitlab-runner lives, its plugin asks for the list of its VMs about once a
// minute. When nobody has asked for gitlabSilence and no SSH connection to the
// group is open either, the plugin is gone, and with it the only copy of the key.
// Nobody can use these VMs any more, so they end. While this server was down
// nobody could ask, so the time counts from its start at the earliest.
type gitlabPart struct {
	s       *Server
	started time.Time

	mu    sync.Mutex
	heard map[string]time.Time // when a group's plugin last gave a sign of life
	conns map[string]int       // open SSH connections by VM
}

func (p *gitlabPart) open(ctx context.Context, s *Server) error {
	p.s, p.started = s, time.Now()
	p.heard, p.conns = map[string]time.Time{}, map[string]int{}
	return nil
}

func (p *gitlabPart) routes(s *Server, mux *http.ServeMux) {
	mux.Handle("GET /api/v1/gitlab/instances", s.allow(api.RoleGitLab, p.list))
	mux.Handle("POST /api/v1/gitlab/instances", s.allow(api.RoleGitLab, p.launch))
	mux.Handle("DELETE /api/v1/gitlab/instances/{id}", s.allow(api.RoleGitLab, p.end))
	mux.HandleFunc("GET /api/v1/gitlab/instances/{id}/ssh", p.ssh)
}

func (p *gitlabPart) run(ctx context.Context, s *Server) error {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		changed := s.fleet.Changed("")
		if err := p.upkeep(ctx, time.Now()); err != nil && ctx.Err() == nil {
			s.log.Error("could not look after the VMs for GitLab", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-changed: // often one of many
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}

// upkeep lets the plugin into VMs that have become ready, and ends those that
// nobody can use.
func (p *gitlabPart) upkeep(ctx context.Context, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	vms := p.vms("")
	groups := map[string]bool{}
	for _, i := range vms {
		groups[i.Group] = true
		if p.conns[i.ID] > 0 {
			p.heard[i.Group] = now
		}
	}
	maps.DeleteFunc(p.heard, func(group string, _ time.Time) bool { return !groups[group] })
	var errs []error
	for _, i := range vms {
		heard := p.heard[i.Group]
		if heard.Before(p.started) {
			heard = p.started
		}
		var err error
		switch {
		case i.State == api.InstanceEnding:
		case now.Sub(heard) > gitlabSilence:
			err = p.s.fleet.End(ctx, i.ID, "its gitlab-runner has not been heard of for "+gitlabSilence.String())
		case i.SSHKey == "": // launch is about to store it, unless the server stopped there
			if now.Sub(i.CreatedAt) > time.Minute {
				err = p.s.fleet.End(ctx, i.ID, "the server stopped while it made the VM")
			}
		case i.State == api.InstanceReady:
			err = p.s.fleet.Assign(ctx, i.ID, api.Assignment{GitLab: &api.GitLabAssignment{AuthorizedKey: i.SSHKey}})
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, fleet.ErrState) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// vms returns the VMs of a group, or all that GitLab has, oldest first.
func (p *gitlabPart) vms(group string) []store.Instance {
	out := p.s.fleet.Instances(func(i *store.Instance) bool {
		return i.Purpose == api.PurposeGitLab && (group == "" || i.Group == group)
	})
	slices.SortFunc(out, func(a, b store.Instance) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func gitlabView(i *store.Instance) api.GitLabInstance {
	return api.GitLabInstance{ID: i.ID, State: i.State, Platform: i.Platform, Usable: i.SSHReady && i.State != api.InstanceEnding}
}

func (p *gitlabPart) list(r *http.Request, who auth.Identity) (any, error) {
	group := r.FormValue("group")
	if err := gitlabMay(who, group); err != nil {
		return nil, err
	}
	out := []api.GitLabInstance{}
	for _, i := range p.vms(group) {
		out = append(out, gitlabView(&i))
	}
	if len(out) > 0 {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.heard[group] = time.Now()
	}
	return out, nil
}

func gitlabMay(who auth.Identity, group string) error {
	if !gitlabGroup.MatchString(group) {
		return httpjson.Errorf(api.CodeBadRequest, "a group needs a name of up to 100 letters, digits, dots, dashes, underscores and slashes")
	}
	if !who.Sees(group) {
		return httpjson.Errorf(api.CodeForbidden, "this token may not use the group %s", group)
	}
	return nil
}

// launch makes as many of the VMs as it may, and returns those it made. A plugin
// that starts asks for none first: that ends what its predecessor left behind.
func (p *gitlabPart) launch(r *http.Request, who auth.Identity) (any, error) {
	var in api.GitLabInstancesRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if err := gitlabMay(who, in.Group); err != nil {
		return nil, err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(in.AuthorizedKey))
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "authorized_key: this is not an SSH public key")
	}
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) // without options
	s := p.s
	if _, ok := s.fleet.Size(in.Size); !ok {
		return nil, httpjson.Errorf(api.CodeBadRequest, "there is no size %q, only %s", in.Size, strings.Join(slices.Sorted(maps.Keys(s.cfg.Sizes)), ", "))
	}
	if in.Count < 0 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "count: must not be negative")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	used := 0
	var strange []string // VMs of the group that are not the caller's
	for _, i := range p.vms("") {
		if i.State == api.InstanceEnding {
			continue
		}
		used++
		if i.Group == in.Group && i.SSHKey != "" && i.SSHKey != authorized {
			if in.Count > 0 || p.conns[i.ID] > 0 {
				return nil, httpjson.Errorf(api.CodeConflict, "the group %s is in use by another gitlab-runner. Every [[runners]] section needs a group of its own in plugin_config. If the other one has crashed, this passes within minutes", in.Group)
			}
			strange = append(strange, i.ID)
		}
	}
	if in.Count == 0 {
		return []api.GitLabInstance{}, p.takeOver(r.Context(), who, in.Group, strange)
	}
	if s.fleet.Paused() != nil {
		return nil, httpjson.Errorf(api.CodeUnavailable, "new work is paused on this server")
	}
	if !s.fleet.Offered(in.Size, s.cfg.GitLab.Machines) {
		return nil, httpjson.Errorf(api.CodeUnavailable, "no machine that GitLab may use can run the size %s", in.Size)
	}
	n := min(in.Count, gitlabAtOnce)
	if most := s.cfg.GitLab.MaxVMs; most > 0 {
		if n = min(n, most-used); n <= 0 {
			return nil, httpjson.Errorf(api.CodeUnavailable, "gitlab.max_vms allows %d VMs, and all of them are there", most)
		}
	}
	if err := s.audit(r.Context(), who, "gitlab.launch", in.Group, map[string]any{"size": in.Size, "count": n}); err != nil {
		return nil, err
	}
	p.heard[in.Group] = time.Now()
	out := []api.GitLabInstance{}
	for range n {
		i, err := s.fleet.Launch(r.Context(), fleet.Launch{Purpose: api.PurposeGitLab, Size: in.Size, Group: in.Group, Machines: s.cfg.GitLab.Machines})
		if err == nil {
			err = s.fleet.Update(r.Context(), i.ID, func(i *store.Instance) { i.SSHKey = authorized })
		}
		if err != nil {
			if len(out) == 0 {
				return nil, err
			}
			s.log.Error("could not make all VMs for GitLab", "group", in.Group, "error", err)
			break
		}
		out = append(out, gitlabView(&i))
	}
	return out, nil
}

func (p *gitlabPart) takeOver(ctx context.Context, who auth.Identity, group string, vms []string) error {
	if len(vms) == 0 {
		return nil
	}
	if err := p.s.audit(ctx, who, "gitlab.takeover", group, map[string]any{"vms": vms}); err != nil {
		return err
	}
	for _, id := range vms {
		if err := p.s.fleet.End(ctx, id, "its gitlab-runner has started anew"); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// vm returns the VM a request is about, if the caller may use it.
func (p *gitlabPart) vm(r *http.Request, who auth.Identity) (store.Instance, error) {
	i, ok := p.s.fleet.Instance(r.PathValue("id"))
	if !ok || i.Purpose != api.PurposeGitLab || !who.Sees(i.Group) {
		return store.Instance{}, httpjson.Errorf(api.CodeNotFound, "GitLab has no such VM")
	}
	return i, nil
}

func (p *gitlabPart) end(r *http.Request, who auth.Identity) (any, error) {
	i, err := p.vm(r, who)
	if err != nil || i.State == api.InstanceEnding {
		return nil, err
	}
	if err := p.s.audit(r.Context(), who, "gitlab.end", i.ID, map[string]any{"group": i.Group}); err != nil {
		return nil, err
	}
	if err := p.s.fleet.End(r.Context(), i.ID, "gitlab-runner no longer needs it"); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return nil, nil
}

// ssh joins the caller to the SSH server of a VM, byte by byte.
func (p *gitlabPart) ssh(w http.ResponseWriter, r *http.Request) {
	i, guest, err := p.dial(r)
	if err != nil {
		httpjson.WriteError(p.s.log, w, r, err)
		return
	}
	defer guest.Close()
	defer p.hangUp(i.ID)
	caller, err := hijack(w, r)
	if err != nil {
		httpjson.WriteError(p.s.log, w, r, err)
		return
	}
	defer caller.Close()
	if i.StartedAt.IsZero() {
		// From now on the VM works for a job, and nothing may replace it.
		if err := p.s.fleet.Started(r.Context(), i.ID, ""); err != nil {
			p.s.log.Error("could not record that a VM is in use", "instance", i.ID, "error", err)
			return
		}
	}
	gitlab.Join(r.Context(), caller, guest)
}

// dial connects to a VM. Unless it fails, hangUp has to follow.
func (p *gitlabPart) dial(r *http.Request) (store.Instance, io.ReadWriteCloser, error) {
	none := store.Instance{}
	who, err := p.s.identify(r)
	if err != nil {
		return none, nil, err
	}
	if !who.Role.Allows(api.RoleGitLab) {
		return none, nil, httpjson.Errorf(api.CodeForbidden, "this needs the role %s, you have %s", api.RoleGitLab, who.Role)
	}
	i, err := p.vm(r, who)
	if err != nil {
		return none, nil, err
	}
	if !i.SSHReady || i.State == api.InstanceEnding {
		return none, nil, httpjson.Errorf(api.CodeConflict, "the VM is %s and does not accept SSH connections", i.State)
	}
	p.mu.Lock()
	if p.conns[i.ID] >= gitlabConns {
		p.mu.Unlock()
		return none, nil, httpjson.Errorf(api.CodeUnavailable, "the VM has %d SSH connections already", gitlabConns)
	}
	p.conns[i.ID]++
	p.mu.Unlock()
	guest, err := p.s.fleet.Dial(r.Context(), i.ID, gitlabPort)
	if err != nil {
		p.hangUp(i.ID)
		return none, nil, httpjson.Errorf(api.CodeUnavailable, "the VM cannot be reached: %v", err)
	}
	return i, guest, nil
}

func (p *gitlabPart) hangUp(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[id]--; p.conns[id] <= 0 {
		delete(p.conns, id)
	}
}
