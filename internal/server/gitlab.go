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

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/gitlab"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// gitlabSilence is how long a plugin may be silent before its VMs end.
	gitlabSilence = 10 * time.Minute
	// gitlabReadyTimeout bounds how long a ready or assigned GitLab VM may go
	// without starting to listen on SSH, independent of plugin heartbeats.
	gitlabReadyTimeout = 2 * time.Minute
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

	launchMu   sync.Mutex // serializes launch/takeover conflict checks without holding mu over I/O
	mu         sync.Mutex
	heard      map[string]time.Time // when a group's plugin last gave a sign of life
	heardGen   map[string]uint64    // monotonic generation of each group's last heartbeat
	heardSeq   uint64               // monotonic counter for heardGen
	readySeen  map[string]time.Time // when an unassigned ready VM was first seen by this server
	conns      map[string]int       // open SSH connections by VM
	groupConns map[string]int       // open or dialing SSH connections by group
}

func (p *gitlabPart) open(ctx context.Context, s *Server) error {
	p.s, p.started = s, time.Now()
	p.heard, p.heardGen = map[string]time.Time{}, map[string]uint64{}
	p.readySeen = map[string]time.Time{}
	p.conns, p.groupConns = map[string]int{}, map[string]int{}
	return nil
}

func (p *gitlabPart) routes(s *Server, mux *http.ServeMux) {
	mux.Handle("GET /api/v1/gitlab/instances", s.allowLimited(api.RoleGitLab, p.list))
	mux.Handle("POST /api/v1/gitlab/instances", s.allowLimited(api.RoleGitLab, p.launch))
	mux.Handle("DELETE /api/v1/gitlab/instances/{id}", s.allowLimited(api.RoleGitLab, p.end))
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

type upkeepActionKind uint8

const (
	actSilence upkeepActionKind = iota + 1
	actNotListening
	actPaused
	actAssign
)

type upkeepAction struct {
	kind upkeepActionKind
	inst store.Instance
}

// upkeep lets the plugin into VMs that have become ready, and ends those that
// nobody can use. It never holds p.mu across fleet calls or database I/O.
func (p *gitlabPart) upkeep(ctx context.Context, now time.Time) error {
	snapshotAt := time.Now()
	vms := p.vms("")
	paused := p.s.fleet.Paused() != nil
	actions := p.planUpkeep(vms, paused, now, snapshotAt)
	return p.applyUpkeep(ctx, actions, now)
}

func (p *gitlabPart) planUpkeep(vms []store.Instance, paused bool, now, snapshotAt time.Time) []upkeepAction {
	p.mu.Lock()
	defer p.mu.Unlock()
	groups := map[string]bool{}
	waitingReady := map[string]bool{}
	for _, i := range vms {
		groups[i.Group] = true
		if p.conns[i.ID] > 0 {
			p.touchHeardLocked(i.Group, now)
		}
		if !i.Listening && (i.State == api.InstanceReady || i.State == api.InstanceAssigned && i.AssignedAt.IsZero()) {
			waitingReady[i.ID] = true
		}
	}
	maps.DeleteFunc(p.heard, func(group string, t time.Time) bool {
		drop := !groups[group] && t.Before(snapshotAt)
		if drop {
			delete(p.heardGen, group)
		}
		return drop
	})
	maps.DeleteFunc(p.readySeen, func(id string, t time.Time) bool { return !waitingReady[id] && t.Before(snapshotAt) })
	var actions []upkeepAction
	for _, i := range vms {
		heard := p.heard[i.Group]
		if heard.Before(p.started) {
			heard = p.started
		}
		switch {
		case i.State == api.InstanceEnding:
		case now.Sub(heard) > gitlabSilence:
			actions = append(actions, upkeepAction{kind: actSilence, inst: i})
		case p.notListeningLong(i, now):
			actions = append(actions, upkeepAction{kind: actNotListening, inst: i})
		case i.StartedAt.IsZero() && p.conns[i.ID] == 0 && paused:
			actions = append(actions, upkeepAction{kind: actPaused, inst: i})
		case i.State == api.InstanceReady:
			actions = append(actions, upkeepAction{kind: actAssign, inst: i})
		}
	}
	return actions
}

func (p *gitlabPart) applyUpkeep(ctx context.Context, actions []upkeepAction, now time.Time) error {
	return p.applyUpkeepWith(ctx, actions, now, nil)
}

// beforeEnd lets tests deterministically resume a runner between a tentative
// decision and the recheck under the fleet lock.
func (p *gitlabPart) applyUpkeepWith(ctx context.Context, actions []upkeepAction, now time.Time, beforeEnd func()) error {
	var errs []error
	for _, a := range actions {
		i := a.inst
		var err error
		switch a.kind {
		case actSilence:
			silent, gen := p.silenceState(i.ID, i.Group, now)
			if !silent {
				continue
			}
			if beforeEnd != nil {
				beforeEnd()
			}
			// EndIf's predicate must not block, so use TryLock to recheck silence
			// and heartbeat generation under the fleet lock without risking lock
			// inversion. Contention defers the end to the next upkeep pass.
			err = p.s.fleet.EndIf(ctx, i.ID, "its gitlab-runner has not been heard of for "+gitlabSilence.String(), func(live *store.Instance) bool {
				if live.Purpose != api.PurposeGitLab || live.Group != i.Group || live.State == api.InstanceEnding {
					return false
				}
				if !p.mu.TryLock() {
					return false
				}
				defer p.mu.Unlock()
				return p.heardGen[live.Group] == gen && p.isSilentLocked(live.ID, live.Group, now)
			})
		case actNotListening:
			err = p.s.fleet.EndIf(ctx, i.ID, "the SSH server of the VM did not become ready within "+gitlabReadyTimeout.String(), func(live *store.Instance) bool {
				return live.Purpose == api.PurposeGitLab && live.Group == i.Group &&
					live.State == i.State && (live.State == api.InstanceReady || live.State == api.InstanceAssigned) &&
					live.AssignedAt.Equal(i.AssignedAt) && !live.Listening && live.StartedAt.IsZero()
			})
			if err == nil {
				p.s.log.Warn("ending GitLab VM that did not become ready for SSH", "instance", i.ID, "group", i.Group, "state", i.State, "timeout", gitlabReadyTimeout)
			}
		case actPaused:
			if p.hasConn(i.ID) {
				continue
			}
			if beforeEnd != nil {
				beforeEnd()
			}
			err = p.s.fleet.EndIfPaused(ctx, i.ID, "new work is paused", func(live *store.Instance) bool {
				if live.Purpose != api.PurposeGitLab || live.Group != i.Group ||
					live.State == api.InstanceEnding || !live.StartedAt.IsZero() {
					return false
				}
				if !p.mu.TryLock() {
					return false
				}
				defer p.mu.Unlock()
				return p.conns[live.ID] == 0
			})
		case actAssign:
			err = p.s.fleet.Assign(ctx, i.ID, api.Assignment{GitLab: &api.GitLabAssignment{AuthorizedKey: i.SSHKey}})
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, fleet.ErrState) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *gitlabPart) touchHeardLocked(group string, at time.Time) {
	if p.heard == nil {
		p.heard = map[string]time.Time{}
	}
	if p.heardGen == nil {
		p.heardGen = map[string]uint64{}
	}
	p.heard[group] = at
	p.heardSeq++
	p.heardGen[group] = p.heardSeq
}

func (p *gitlabPart) silenceState(id, group string, now time.Time) (bool, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.isSilentLocked(id, group, now) {
		return false, 0
	}
	return true, p.heardGen[group]
}

func (p *gitlabPart) isSilentLocked(id, group string, now time.Time) bool {
	if p.conns[id] > 0 || p.groupConns[group] > 0 {
		return false
	}
	heard := p.heard[group]
	if heard.Before(p.started) {
		heard = p.started
	}
	return now.Sub(heard) > gitlabSilence
}

func (p *gitlabPart) hasConn(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns[id] > 0
}

// notListeningLong reports whether a ready or assigned GitLab VM has failed to
// start listening on SSH within gitlabReadyTimeout. It ignores group heartbeats
// and never interrupts listening or busy VMs. Caller holds p.mu.
func (p *gitlabPart) notListeningLong(i store.Instance, now time.Time) bool {
	if i.Listening || !i.StartedAt.IsZero() || p.conns[i.ID] > 0 {
		return false
	}
	var since time.Time
	switch i.State {
	case api.InstanceReady:
		// Warm VMs keep their original ReadyAt when claimed, so track readiness
		// from when this server first saw the VM awaiting GitLab assignment.
		var ok bool
		if since, ok = p.readySeen[i.ID]; !ok {
			p.readySeen[i.ID] = now
			return false
		}
	case api.InstanceAssigned:
		since = i.AssignedAt
		if since.IsZero() {
			var ok bool
			if since, ok = p.readySeen[i.ID]; !ok {
				p.readySeen[i.ID] = now
				return false
			}
		}
	default:
		return false
	}
	if since.After(now) || since.Before(p.started) {
		since = p.started
	}
	return now.Sub(since) > gitlabReadyTimeout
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
	return api.GitLabInstance{ID: i.ID, State: i.State, Platform: i.Platform, Usable: i.Listening && i.State != api.InstanceEnding}
}

func (p *gitlabPart) list(r *http.Request, who auth.Identity) (any, error) {
	group := r.FormValue("group")
	if err := gitlabMay(who, group); err != nil {
		return nil, err
	}
	// Renew before taking the snapshot. A concurrent silence check must
	// either see this heartbeat or finish ending the VM before we list it.
	p.mu.Lock()
	p.touchHeardLocked(group, time.Now())
	gen := p.heardGen[group]
	p.mu.Unlock()
	out := []api.GitLabInstance{}
	for _, i := range p.vms(group) {
		out = append(out, gitlabView(&i))
	}
	if len(out) == 0 {
		p.mu.Lock()
		if p.heardGen[group] == gen {
			delete(p.heard, group)
			delete(p.heardGen, group)
		}
		p.mu.Unlock()
	}
	return out, nil
}

// gitlabSees reports whether who may access the exact GitLab group name.
// Unlike Identity.Sees (which uses GitHub account/repository and case-folding
// semantics), non-empty Targets restrict GitLab tokens by exact group name.
func gitlabSees(who auth.Identity, group string) bool {
	return len(who.Targets) == 0 || slices.Contains(who.Targets, group)
}

func gitlabMay(who auth.Identity, group string) error {
	if !gitlabGroup.MatchString(group) {
		return httpjson.Errorf(api.CodeBadRequest, "a group needs a name of up to 100 letters, digits, dots, dashes, underscores and slashes")
	}
	if !gitlabSees(who, group) {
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

	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	vms := p.vms("")
	used := 0
	var strange []string // VMs of the group that are not the caller's
	p.mu.Lock()
	for _, i := range vms {
		if i.State == api.InstanceEnding {
			continue
		}
		if i.Placed() {
			used++
		}
		if i.Group == in.Group && i.SSHKey != authorized {
			if in.Count > 0 || p.conns[i.ID] > 0 {
				p.mu.Unlock()
				return nil, httpjson.Errorf(api.CodeConflict, "the group %s is in use by another gitlab-runner. Every [[runners]] section needs a group of its own in plugin_config. If the other one has crashed, this passes within minutes", in.Group)
			}
			strange = append(strange, i.ID)
		}
	}
	if in.Count > 0 {
		p.touchHeardLocked(in.Group, time.Now())
	}
	p.mu.Unlock()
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
	// VMs for jobs are daily work, not changes, so the audit log has none of them.
	s.log.Info("GitLab asks for VMs", "group", in.Group, "size", in.Size, "count", n, "by", who.Name)
	out := []api.GitLabInstance{}
	for range n {
		i, err := s.fleet.Launch(r.Context(), fleet.Launch{
			Purpose: api.PurposeGitLab, Size: in.Size, Group: in.Group, SSHKey: authorized,
			Machines: s.cfg.GitLab.Machines, Max: s.cfg.GitLab.MaxVMs,
		})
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
		err := p.s.fleet.EndIf(ctx, id, "its gitlab-runner has started anew", func(live *store.Instance) bool {
			if live.Purpose != api.PurposeGitLab || live.Group != group || !p.mu.TryLock() {
				return false
			}
			defer p.mu.Unlock()
			return p.conns[live.ID] == 0
		})
		if errors.Is(err, fleet.ErrState) {
			return httpjson.Errorf(api.CodeConflict, "the group %s is busy, retry the takeover later", group)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// vm returns the VM a request is about, if the caller may use it.
func (p *gitlabPart) vm(r *http.Request, who auth.Identity) (store.Instance, error) {
	i, ok := p.s.fleet.Instance(r.PathValue("id"))
	if !ok || i.Purpose != api.PurposeGitLab || !gitlabSees(who, i.Group) {
		return store.Instance{}, httpjson.Errorf(api.CodeNotFound, "GitLab has no such VM")
	}
	return i, nil
}

func (p *gitlabPart) end(r *http.Request, who auth.Identity) (any, error) {
	i, err := p.vm(r, who)
	if err != nil || i.State == api.InstanceEnding {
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
	defer p.hangUp(i.ID, i.Group)
	if i.StartedAt.IsZero() {
		// From now on the VM works for a job, and nothing may replace it.
		// Record this before sending 101 so a failure returns an HTTP error.
		if err := p.s.fleet.Started(r.Context(), i.ID, ""); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				err = httpjson.Errorf(api.CodeNotFound, "GitLab has no such VM")
			}
			httpjson.WriteError(p.s.log, w, r, err)
			return
		}
	}
	caller, hijacked, err := hijack(w, r)
	if err != nil {
		if !hijacked {
			httpjson.WriteError(p.s.log, w, r, err)
		}
		return
	}
	defer caller.Close()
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
	if r.ProtoMajor != 1 || !r.ProtoAtLeast(1, 1) {
		return none, nil, httpjson.Errorf(api.CodeBadRequest, "tunnels need HTTP/1.1")
	}
	if r.Header.Get("Upgrade") != api.TunnelProtocol {
		return none, nil, httpjson.Errorf(api.CodeBadRequest, "this address needs an upgrade to %s", api.TunnelProtocol)
	}
	if !i.Listening || i.State == api.InstanceEnding {
		return none, nil, httpjson.Errorf(api.CodeConflict, "the VM is %s and does not accept SSH connections", i.State)
	}
	p.mu.Lock()
	if p.conns[i.ID] >= gitlabConns {
		p.mu.Unlock()
		return none, nil, httpjson.Errorf(api.CodeUnavailable, "the VM has %d SSH connections already", gitlabConns)
	}
	p.conns[i.ID]++
	p.groupConns[i.Group]++
	p.mu.Unlock()
	guest, err := p.s.fleet.Dial(r.Context(), i.ID, gitlabPort)
	if err != nil {
		p.hangUp(i.ID, i.Group)
		if errors.Is(err, store.ErrCommitUncertain) || errors.Is(err, store.ErrNotLeader) {
			return none, nil, err
		}
		return none, nil, httpjson.Errorf(api.CodeUnavailable, "the VM cannot be reached: %v", err)
	}
	p.mu.Lock()
	p.touchHeardLocked(i.Group, time.Now())
	p.mu.Unlock()
	return i, guest, nil
}

func (p *gitlabPart) hangUp(id, group string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[id]--; p.conns[id] <= 0 {
		delete(p.conns, id)
	}
	if p.groupConns[group]--; p.groupConns[group] <= 0 {
		delete(p.groupConns, group)
	}
}
