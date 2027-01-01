package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/store"
)

// adminView is the part of the installation that one caller may see. Everything
// that belongs to a target is looked up through it.
type adminView struct {
	who     auth.Identity
	targets map[string]*store.Target     // by ID
	all     map[string]*store.Target     // the same with those that are hidden
	sets    map[string][]*store.ScaleSet // by target ID, of all targets
}

func (a adminAPI) view(ctx context.Context, who auth.Identity) (*adminView, error) {
	targets, err := a.db.Targets(ctx)
	if err != nil {
		return nil, err
	}
	sets, err := a.db.ScaleSets(ctx)
	if err != nil {
		return nil, err
	}
	v := &adminView{who: who, targets: map[string]*store.Target{}, all: map[string]*store.Target{}, sets: map[string][]*store.ScaleSet{}}
	for _, t := range targets {
		v.all[t.ID] = t
		if who.Sees(t.Name) {
			v.targets[t.ID] = t
		}
	}
	for _, set := range sets {
		v.sets[set.TargetID] = append(v.sets[set.TargetID], set)
	}
	return v, nil
}

// app returns the App that serves a target.
func (v *adminView) app(target string) string {
	if t := v.all[target]; t != nil {
		return t.App
	}
	return ""
}

// everything reports whether nothing is hidden from the caller.
func (v *adminView) everything() bool { return len(v.who.Targets) == 0 }

// seesJob goes by the repository as well: the target may be the organization that
// the caller's only repository belongs to.
func (v *adminView) seesJob(j *store.Job) bool {
	return v.everything() || v.targets[j.TargetID] != nil || v.who.Sees(j.Repo)
}

// seesVM covers the VMs of GitLab too, whose group stands for the target. VMs
// that belong to nobody yet concern the whole installation.
func (v *adminView) seesVM(i *store.Instance) bool {
	return v.everything() || v.targets[i.TargetID] != nil || i.Group != "" && v.who.Sees(i.Group) ||
		i.Report != nil && v.who.Sees(i.Report.Repository)
}

// Targets.

// targetList describes the targets of a view.
func (a adminAPI) targetList(ctx context.Context, v *adminView) ([]api.Target, error) {
	counts, err := a.db.CountJobs(ctx)
	if err != nil {
		return nil, err
	}
	running := map[string]int{}
	for _, i := range a.fleet.Instances(nil) {
		if i.JobID != "" && i.State == api.InstanceRunning && !i.RunnerDone {
			running[i.TargetID]++
		}
	}
	out := []api.Target{}
	for _, t := range v.targets {
		if t.Gone {
			continue
		}
		target := api.Target{ID: t.ID, Kind: t.Kind, Name: t.Name, URL: t.URL, Paused: t.Paused, Labels: []string{}, Running: running[t.ID], Error: t.Error, ErrorAt: t.ErrorAt}
		for _, set := range v.sets[t.ID] {
			n := counts[set.ID]
			target.Queued += n[api.JobQueued] + n[api.JobAssigned]
			target.Labels = append(target.Labels, set.Label)
			if target.Error == "" && set.Error != "" {
				target.Error, target.ErrorAt = set.Label+": "+set.Error, set.ErrorAt
			}
		}
		out = append(out, target)
	}
	slices.SortFunc(out, func(a, b api.Target) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

func (a adminAPI) listTargets(r *http.Request, who auth.Identity) (any, error) {
	v, err := a.view(r.Context(), who)
	if err != nil {
		return nil, err
	}
	return a.targetList(r.Context(), v)
}

func (a adminAPI) updateTarget(r *http.Request, who auth.Identity) (any, error) {
	ctx := r.Context()
	var in api.UpdateTargetRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	find := func() (api.Target, error) {
		v, err := a.view(ctx, who)
		if err != nil {
			return api.Target{}, err
		}
		all, err := a.targetList(ctx, v)
		if err != nil {
			return api.Target{}, err
		}
		return adminFind("target", r.PathValue("target"), all, func(t api.Target) (string, string) { return t.ID, t.Name })
	}
	t, err := find()
	if err != nil {
		return nil, err
	}
	if in.Paused == nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "nothing to change; set paused")
	}
	reason, err := adminText("reason", in.Reason, 500)
	if err != nil {
		return nil, err
	}
	detail := explainAction(map[string]any{"id": t.ID, "paused": *in.Paused}, reason)
	if err := a.audit(ctx, who, "target.update", t.Name, detail); err != nil {
		return nil, err
	}
	if _, err := a.db.UpdateTarget(ctx, t.ID, func(row *store.Target) error { row.Paused = *in.Paused; return nil }); err != nil {
		return nil, err
	}
	a.github.Refresh()
	return find()
}

// Jobs.

var adminJobStates = []api.JobState{api.JobQueued, api.JobAssigned, api.JobRunning, api.JobCompleted}

func (a adminAPI) listJobs(r *http.Request, who auth.Identity) (any, error) {
	ctx, q := r.Context(), r.URL.Query()
	limit, err := adminLimit(q)
	if err != nil {
		return nil, err
	}
	f := store.JobFilter{Repo: q.Get("repo"), Limit: limit}
	hostFilter, err := parseHostFilter(q.Get("host"))
	if err != nil {
		return nil, err
	}
	if q.Get("state") != "" {
		for _, s := range strings.Split(q.Get("state"), ",") {
			if !slices.Contains(adminJobStates, api.JobState(s)) {
				return nil, httpjson.Errorf(api.CodeBadRequest, "state: queued, assigned, running or completed, several with commas")
			}
			f.States = append(f.States, api.JobState(s))
		}
	}
	v, err := a.view(ctx, who)
	if err != nil {
		return nil, err
	}
	if hostFilter != "" {
		targetIDs, includeEmpty := hostTargets(v, hostFilter)
		if len(targetIDs) == 0 && !includeEmpty {
			return []api.Job{}, nil
		}
		f.TargetIDs = targetIDs
		f.IncludeEmptyTarget = includeEmpty
	}
	rows, err := a.jobsFor(ctx, v, f)
	if err != nil {
		return nil, err
	}
	machines := a.machineNames()
	out := make([]api.Job, len(rows))
	for i, j := range rows {
		var vm *store.Instance
		if j.InstanceID != "" {
			if vm, err = a.instance(ctx, j.InstanceID); err != nil {
				return nil, err
			}
		}
		out[i] = adminJob(j, v, vm, machines)
	}
	return out, nil
}

// jobsFor returns the jobs that a view covers using each job's persistent
// TargetID and the caller's allowed repositories/accounts, matching seesJob so
// completed history stays visible after scale sets are removed.
func (a adminAPI) jobsFor(ctx context.Context, v *adminView, f store.JobFilter) ([]*store.Job, error) {
	if v.everything() {
		return a.db.Jobs(ctx, f)
	}
	targetIDs := make([]string, 0, len(v.targets))
	for id := range v.targets {
		targetIDs = append(targetIDs, id)
	}
	var repos, accounts []string
	for _, name := range v.who.Targets {
		if strings.Contains(name, "/") {
			repos = append(repos, name)
		} else if name != "" {
			accounts = append(accounts, name)
		}
	}
	rows, err := a.db.JobsFor(ctx, f, targetIDs, repos, accounts)
	if err != nil || rows != nil {
		return rows, err
	}
	return []*store.Job{}, nil
}

// instance returns a VM, living or gone, or nil when nobody remembers it.
func (a adminAPI) instance(ctx context.Context, id string) (*store.Instance, error) {
	if i, ok := a.fleet.Instance(id); ok {
		return &i, nil
	}
	i, err := a.db.Instance(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return i, err
}

func (a adminAPI) machineNames() map[string]string {
	names := map[string]string{}
	for _, m := range a.fleet.Machines() {
		names[m.ID] = m.Name
	}
	return names
}

// hostTargets returns every GitHub target ID (including retired targets) on
// the normalized origin host. When host is the installation's only GitHub
// origin, includeEmpty is true so legacy jobs without TargetID stay included.
func hostTargets(v *adminView, host string) (ids []string, includeEmpty bool) {
	hostSet := map[string]bool{}
	for _, t := range v.all {
		if t.Kind != "github" && t.Kind != "" {
			continue
		}
		h := targetOriginHost(t.URL)
		if h == "" {
			continue
		}
		hostSet[h] = true
		if h == host {
			ids = append(ids, t.ID)
		}
	}
	if len(hostSet) == 1 && hostSet[host] {
		includeEmpty = true
	}
	return ids, includeEmpty
}

func adminJob(j *store.Job, v *adminView, vm *store.Instance, machines map[string]string) api.Job {
	out := api.Job{
		ID: j.ID, Repo: j.Repo, Name: j.Name, Workflow: j.Workflow, Event: j.Event, Label: j.Label,
		State: j.State, Instance: j.InstanceID,
		QueuedAt: j.QueuedAt, AssignedAt: j.AssignedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
	}
	// Older servers could leave the previous attempt's result on a live job.
	if j.State == api.JobCompleted {
		out.Result = j.Result
	}
	if t := v.all[j.TargetID]; t != nil {
		out.Target = t.Name
		out.Host = targetOriginHost(t.URL)
		if u, err := url.Parse(t.URL); err == nil && j.RunID != 0 {
			out.URL = u.Scheme + "://" + u.Host + "/" + j.Repo + "/actions/runs/" + strconv.FormatInt(j.RunID, 10)
		}
	}
	if vm != nil {
		out.Machine = cmp.Or(machines[vm.AgentID], vm.AgentID)
		if j.State == api.JobRunning && vm.State != api.InstanceRunning {
			out.State = api.JobEnding
		}
	}
	return out
}

// job finds a job that the caller may see.
func (a adminAPI) job(ctx context.Context, id string, v *adminView) (*store.Job, error) {
	j, err := a.db.Job(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !v.seesJob(j) {
		return nil, httpjson.Errorf(api.CodeNotFound, "there is no job %q", id)
	}
	return j, err
}

func (a adminAPI) showJob(r *http.Request, who auth.Identity) (any, error) {
	ctx := r.Context()
	v, err := a.view(ctx, who)
	if err != nil {
		return nil, err
	}
	j, err := a.job(ctx, r.PathValue("job"), v)
	if err != nil {
		return nil, err
	}
	var vm *store.Instance
	if j.InstanceID != "" {
		if vm, err = a.instance(ctx, j.InstanceID); err != nil {
			return nil, err
		}
	}
	machines := a.machineNames()
	out := api.JobDetail{Job: adminJob(j, v, vm, machines)}
	if vm != nil {
		i := adminInstance(vm, machines)
		out.VM, out.Report, out.Outcome = &i, vm.Report, vm.Result
	}
	if j.State == api.JobQueued || j.State == api.JobAssigned {
		out.Waiting = a.waiting(j, v)
	}
	return out, nil
}

// policy is what the configuration says about a GitHub App.
func (a adminAPI) policy(app string) config.Policy {
	for _, g := range a.cfg.GitHub {
		if g.Name == app {
			return g.Policy
		}
	}
	return config.Policy{}
}

// waiting explains why a job has not started, the most important reason first.
func (a adminAPI) waiting(j *store.Job, v *adminView) []string {
	if _, ok := a.fleet.Size(j.Label); !ok {
		return []string{fmt.Sprintf("There is no size %s in the configuration any more.", j.Label)}
	}
	var out []string
	if p := a.fleet.Paused(); p != nil {
		out = append(out, strings.TrimSuffix(fmt.Sprintf("%s has paused everything: %s", p.By, p.Reason), ": "))
	}
	t := v.all[j.TargetID]
	if t != nil && t.Paused {
		out = append(out, t.Name+" is paused")
	}
	if t != nil && t.Error != "" {
		out = append(out, "GitHub: "+t.Error)
	}
	for _, set := range v.sets[j.TargetID] {
		if set.ID == j.ScaleSetID && set.Error != "" {
			out = append(out, "GitHub: "+set.Error)
		}
	}
	// GitHub gives a job to any free runner with the right label, so VMs are
	// started for the label, not for the job.
	starting := a.fleet.Instances(func(i *store.Instance) bool {
		return i.ScaleSetID == j.ScaleSetID && (i.State == api.InstanceBooting || i.State == api.InstanceReady || i.State == api.InstanceAssigned)
	})
	if n := len(starting); n > 0 {
		out = append(out, adminCount(n, "VM is", "VMs are")+" starting for "+j.Label+" right now")
	}
	app := v.app(j.TargetID)
	policy := a.policy(app)
	if most := policy.MaxJobs; most > 0 {
		used := a.fleet.Instances(func(i *store.Instance) bool { return i.App == app && i.Placed() })
		if len(used) >= most {
			out = append(out, fmt.Sprintf("the App %s has %d VMs, and max_jobs allows no more", app, len(used)))
		}
	}
	verdicts, never := a.fleet.Blocked(j.Label, policy.Machines)
	if never {
		out = append(out, "no machine can run "+j.Label+", so waiting will not help")
	}
	out = append(out, adminVerdicts(verdicts, v.who)...)
	if len(out) == 0 {
		out = append(out, "a machine has room, so it should start in a moment")
	}
	return out
}

func adminCount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// adminVerdicts puts the scheduler's reasons into words. Machines have no names
// for people who may not see them.
func adminVerdicts(verdicts []scheduler.Verdict, who auth.Identity) []string {
	lines := map[string]bool{}
	for _, v := range verdicts {
		if v.Machine == "" {
			lines[v.Reason] = true
			continue
		}
		if len(who.Targets) > 0 {
			v.Machine = "a machine"
		}
		lines[v.Machine+" "+v.Reason] = true
	}
	return slices.Sorted(maps.Keys(lines))
}

func (a adminAPI) stopJob(r *http.Request, who auth.Identity) (any, error) {
	ctx := r.Context()
	reason, err := adminReason(r)
	if err != nil {
		return nil, err
	}
	v, err := a.view(ctx, who)
	if err != nil {
		return nil, err
	}
	j, err := a.job(ctx, r.PathValue("job"), v)
	if err != nil {
		return nil, err
	}
	if j.State == api.JobCompleted {
		return nil, httpjson.Errorf(api.CodeConflict, "the job has already finished")
	}
	if j.InstanceID == "" {
		return nil, httpjson.Errorf(api.CodeConflict, "the job has not started, so there is nothing to stop; cancel its workflow run at GitHub instead")
	}
	detail := map[string]any{"repo": j.Repo, "name": j.Name, "vm": j.InstanceID}
	return nil, a.stop(ctx, who, "job.stop", j.ID, j.InstanceID, reason, detail)
}

// stop ends a VM on behalf of a person.
func (a adminAPI) stop(ctx context.Context, who auth.Identity, action, object, vm, reason string, detail map[string]any) error {
	if reason != "" {
		detail["reason"] = reason
	}
	if err := a.audit(ctx, who, action, object, detail); err != nil {
		return err
	}
	err := a.fleet.End(ctx, vm, strings.TrimSuffix("stopped by "+who.Name+": "+reason, ": "))
	if errors.Is(err, store.ErrNotFound) {
		return httpjson.Errorf(api.CodeConflict, "the VM has already ended")
	}
	return err
}

// VMs.

func adminInstance(i *store.Instance, machines map[string]string) api.Instance {
	return api.Instance{
		ID: i.ID, Purpose: i.Purpose, Size: i.Size, Platform: i.Platform, Resources: i.Resources, GPU: i.GPU,
		Machine: cmp.Or(machines[i.AgentID], i.AgentID), State: i.State, Reason: i.Reason, Job: i.JobID,
		CreatedAt: i.CreatedAt.UTC(), ReadyAt: i.ReadyAt.UTC(), StartedAt: i.StartedAt.UTC(), FinishedAt: i.FinishedAt.UTC(),
	}
}

func (a adminAPI) listVMs(r *http.Request, who auth.Identity) (any, error) {
	v, err := a.view(r.Context(), who)
	if err != nil {
		return nil, err
	}
	machines := a.machineNames()
	out := []api.Instance{}
	for _, i := range a.fleet.Instances(v.seesVM) {
		out = append(out, adminInstance(&i, machines))
	}
	return out, nil
}

func (a adminAPI) stopVM(r *http.Request, who auth.Identity) (any, error) {
	ctx, id := r.Context(), r.PathValue("vm")
	reason, err := adminReason(r)
	if err != nil {
		return nil, err
	}
	v, err := a.view(ctx, who)
	if err != nil {
		return nil, err
	}
	i, ok := a.fleet.Instance(id)
	if !ok || !v.seesVM(&i) {
		return nil, httpjson.Errorf(api.CodeNotFound, "there is no running VM %q", id)
	}
	return nil, a.stop(ctx, who, "vm.stop", i.ID, i.ID, reason, map[string]any{"purpose": i.Purpose, "size": i.Size, "job": i.JobID})
}

// Sizes.

// adminAble reports whether a machine could run a size if it were idle.
func adminAble(m api.Machine, size config.Size) bool {
	guests := []scheduler.Guest{}
	for _, b := range m.Facts.Backends {
		for _, p := range b.Guests {
			guests = append(guests, scheduler.Guest{Platform: p})
		}
	}
	never, _ := scheduler.Impossible(m.LastSeen, []*scheduler.Machine{{
		GPUs: m.State.GPUs, Labels: m.Labels, Guests: guests, Room: m.State.Room,
		CPURatio: m.State.CPURatio, MaxVCPUs: m.State.MaxVCPUs,
	}}, scheduler.Request{Platform: size.Platform(), Resources: size.Resources(), GPU: size.GPURequest(), Labels: size.Machines})
	return !never
}

func (a adminAPI) listSizes(r *http.Request, who auth.Identity) (any, error) {
	machines := a.fleet.Machines()
	out := []api.Size{}
	for _, name := range slices.Sorted(maps.Keys(a.cfg.Sizes)) {
		size := a.cfg.Sizes[name]
		s := api.Size{Name: name, Platform: size.Platform(), Resources: a.fleet.EffectiveResources(size), GPU: size.GPURequest(), Image: size.Image}
		for _, m := range machines {
			if adminAble(m, size) {
				s.Machines++
			}
		}
		// A machine that is only busy is no problem: jobs wait for their turn.
		verdicts, never := a.fleet.Blocked(name, nil)
		busy := slices.ContainsFunc(verdicts, func(v scheduler.Verdict) bool {
			return v.Reason == "is full" || strings.HasPrefix(v.Reason, "already ")
		})
		switch {
		case len(machines) == 0:
			s.Problem = "there is no machine yet"
		case never || len(verdicts) > 0 && !busy:
			s.Problem = strings.Join(adminVerdicts(verdicts, who), "; ")
		}
		out = append(out, s)
	}
	return out, nil
}
