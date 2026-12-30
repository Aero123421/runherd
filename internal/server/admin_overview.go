package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"runherd/internal/api"
	"runherd/internal/auth"
	"runherd/internal/fleet"
	"runherd/internal/store"
	"runherd/internal/version"
)

func (a adminAPI) overview(r *http.Request, who auth.Identity) (any, error) {
	ctx := r.Context()
	v, err := a.view(ctx, who)
	if err != nil {
		return nil, err
	}
	out := api.Overview{Version: version.Version, Paused: a.fleet.Paused(), Machines: []api.Machine{}}
	if v.everything() {
		out.Machines = a.fleet.Machines()
	}
	if out.Targets, err = a.targetList(ctx, v); err != nil {
		return nil, err
	}
	for _, t := range out.Targets {
		out.Queued += t.Queued
		out.Running += t.Running
	}
	jobs, err := a.singleJobs(ctx, v, store.JobFilter{States: []api.JobState{api.JobQueued, api.JobAssigned, api.JobRunning}, Limit: 1000})
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.State == api.JobRunning {
			out.Running++
		} else {
			out.Queued++
		}
	}
	cache, err := a.cacheFor(ctx, who)
	if err != nil {
		return nil, err
	}
	out.Cache = *cache
	out.Cache.Repos = nil // there can be thousands, and GET cache has them
	out.Problems, err = a.problems(ctx, v, &out)
	return out, err
}

// problems collects what a person should look at. It lists what is certain and
// can be fixed; everything else would only teach people to ignore it.
func (a adminAPI) problems(ctx context.Context, v *adminView, o *api.Overview) ([]api.Problem, error) {
	var out []api.Problem
	for _, t := range o.Targets {
		if t.Error != "" {
			out = append(out, api.Problem{
				Subject: t.Name, Message: t.Error, Since: t.ErrorAt,
				Fix: "Check that the App is still installed on " + t.URL + " with all its permissions. Runherd keeps trying by itself.",
			})
		}
	}
	stuck, err := a.stuckJobs(ctx, v)
	if err != nil {
		return nil, err
	}
	out = append(out, stuck...)
	if !v.everything() {
		return out, nil
	}
	setup, err := a.setupProblems(ctx, o)
	if err != nil {
		return nil, err
	}
	out = append(out, setup...)
	tokens, err := a.tokenProblems(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, tokens...)
	out = append(out, a.images.problems(a.Server)...)
	out = append(out, a.admin.watch.problems(o.Machines)...)
	out = append(out, a.admin.audit.problems()...)
	out = append(out, a.admin.outside.problems()...)
	out = append(out, a.admin.listenerProblems()...)
	return out, nil
}

// setupProblems is about what a new installation lacks, and Apps that serve nobody.
func (a adminAPI) setupProblems(ctx context.Context, o *api.Overview) (out []api.Problem, err error) {
	if len(o.Machines) == 0 {
		out = append(out, api.Problem{
			Subject: "machines", Message: "There is no machine yet, so nothing can run.", Since: a.admin.started,
			Fix: "Add one: `runherd machine add` prints the command to run there.",
		})
	}
	var apps []string
	for _, g := range a.cfg.GitHub {
		if g.ClientID != "" {
			apps = append(apps, g.Name)
		}
	}
	stored, err := a.db.Apps(ctx)
	if err != nil {
		return nil, err
	}
	for _, app := range stored {
		if app.Removed.IsZero() {
			apps = append(apps, app.Name)
		}
	}
	targets, err := a.db.Targets(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range apps {
		if slices.ContainsFunc(targets, func(t *store.Target) bool { return t.App == name && !t.Gone }) {
			continue // whatever is wrong is a problem of these targets
		}
		known, trouble := a.github.Status(name)
		switch {
		case trouble != "":
			out = append(out, api.Problem{
				Subject: name, Message: trouble, Since: a.admin.started,
				Fix: "Runherd keeps trying by itself. If the App or its key is gone, connect a new one with `runherd github connect`.",
			})
		case known:
			out = append(out, api.Problem{
				Subject: name, Message: "The GitHub App serves nobody.", Since: a.admin.started,
				Fix: "Install it at GitHub on an organization, or on repositories that have workflows.",
			})
		}
	}
	if len(o.Targets) > 0 {
		return out, nil
	}
	tokens, err := a.db.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	if len(apps) == 0 && !slices.ContainsFunc(tokens, func(t *store.Token) bool { return t.Role == api.RoleGitLab }) {
		out = append(out, api.Problem{
			Subject: "targets", Message: "Nothing sends jobs here yet.", Since: a.admin.started,
			Fix: "Connect GitHub with `runherd github connect`, or make a token with the role gitlab for gitlab-runner.",
		})
	}
	return out, nil
}

// tokenProblems is about the access tokens of gitlab-runner. They lie in a file
// that nobody looks at for a year, and without them no GitLab job starts.
func (a adminAPI) tokenProblems(ctx context.Context) (out []api.Problem, err error) {
	const soon = 30 * 24 * time.Hour
	tokens, err := a.db.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for _, t := range tokens {
		last := t.ExpiresAt // when it could be used
		if now.Before(last) {
			last = now
		}
		if t.Role != api.RoleGitLab || t.ExpiresAt.IsZero() || t.ExpiresAt.Sub(now) > soon || last.Sub(t.UsedAt) > 2*24*time.Hour {
			continue
		}
		verb := "ends"
		if last.Equal(t.ExpiresAt) {
			verb = "has ended"
		}
		out = append(out, api.Problem{
			Subject: t.Name, Since: t.ExpiresAt.Add(-soon),
			Message: fmt.Sprintf("The access token of gitlab-runner %s on %s. Without it, no job of GitLab starts here.", verb, t.ExpiresAt.Format(time.DateOnly)),
			Fix:     "Run `runherd gitlab config` again, put the new access token into gitlab-runner's config.toml, restart gitlab-runner, and run `runherd token delete " + t.ID + "`.",
		})
	}
	return out, nil
}

// stuckJobs finds jobs that no machine could run even if all were idle.
func (a adminAPI) stuckJobs(ctx context.Context, v *adminView) ([]api.Problem, error) {
	if len(a.fleet.Machines()) == 0 {
		return nil, nil // that is a problem of its own
	}
	counts, err := a.db.CountJobs(ctx)
	if err != nil {
		return nil, err
	}
	var out []api.Problem
	for id := range v.targets {
		for _, set := range v.sets[id] {
			n := counts[set.ID][api.JobQueued] + counts[set.ID][api.JobAssigned]
			if n == 0 {
				continue
			}
			verdicts, never := a.fleet.Blocked(set.Label, a.policy(v.app(id)).Machines)
			if !never {
				continue
			}
			oldest, err := a.db.Jobs(ctx, store.JobFilter{ScaleSetID: set.ID, States: []api.JobState{api.JobQueued, api.JobAssigned}, Oldest: true, Limit: 1})
			if err != nil {
				return nil, err
			}
			if len(oldest) == 0 {
				continue // it just started or was canceled
			}
			p := api.Problem{Subject: v.targets[id].Name, Since: oldest[0].QueuedAt}
			p.Message = adminCount(n, "job waits", "jobs wait") + " for " + set.Label + ", which no machine can run"
			p.Fix = "Add a machine that can, or change the size " + set.Label + " in the configuration."
			if why := adminVerdicts(verdicts, v.who); len(why) > 0 {
				p.Message += ": " + adminFew(why)
			} else {
				p.Message = adminCount(n, "job waits", "jobs wait") + " for " + set.Label + ", which is not in the configuration any more"
				p.Fix = "Add the size again, or change runs-on in the workflow."
			}
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b api.Problem) int { return a.Since.Compare(b.Since) })
	return out, nil
}

// adminFew joins some lines and counts the rest.
func adminFew(lines []string) string {
	const most = 5
	if n := len(lines) - most; n > 0 {
		lines = append(slices.Clone(lines[:most]), fmt.Sprintf("and %d more", n))
	}
	return strings.Join(lines, "; ")
}

// adminWatch follows the VMs of this server and remembers what is gone from the
// fleet by the time somebody asks.
type adminWatch struct {
	mu     sync.Mutex
	failed map[string]adminFailure // the last one, by machine ID
}

type adminFailure struct {
	reason string
	at     time.Time
}

// run looks at all VMs whenever something has changed. VMs from before this
// server started do not count.
func (w *adminWatch) run(ctx context.Context, s *Server) {
	seen := map[string]store.Instance{}
	for first := true; ; first = false {
		changed := s.fleet.Changed("")
		live := map[string]store.Instance{}
		for _, i := range s.fleet.Instances(nil) {
			live[i.ID] = i
			if !first {
				w.compare(ctx, s, seen[i.ID], i)
			}
		}
		seen = live
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
		// Changes come in bursts. An ended VM stays with the fleet until its
		// machine confirms, so nothing is missed.
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// compare takes note of what has happened to a VM. was is empty for a new one.
func (w *adminWatch) compare(ctx context.Context, s *Server, was, is store.Instance) {
	if is.Failed && !was.Failed && is.AgentID != "" {
		w.mu.Lock()
		w.failed[is.AgentID] = adminFailure{is.Reason, time.Now().UTC()}
		w.mu.Unlock()
	}
	if was.ReadyAt.IsZero() && !is.ReadyAt.IsZero() {
		s.admin.metrics.boot.WithLabelValues(is.Size).Observe(fleet.BootTime(&is).Seconds())
	}
	if was.StartedAt.IsZero() && !is.StartedAt.IsZero() && is.JobID != "" {
		j, err := s.db.Job(ctx, is.JobID)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("could not find out how long a job has waited", "job", is.JobID, "error", err)
			}
			return
		}
		// The queue is on GitHub's clock.
		s.admin.metrics.wait.WithLabelValues(is.Size).Observe(max(0, is.StartedAt.Sub(j.QueuedAt).Seconds()))
	}
}

// problems tells which machines need help. Machines that people work on come and
// go, so only dedicated ones are missed.
func (w *adminWatch) problems(machines []api.Machine) []api.Problem {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []api.Problem
	for _, m := range machines {
		switch {
		case m.Drained:
		case !m.Online && m.State.Mode == "dedicated":
			out = append(out, api.Problem{
				Subject: m.Name, Message: "The machine is offline.", Since: m.LastSeen,
				Fix: "Check that it runs, that its `runherd agent` service is started, and that it reaches this server. If it is gone for good, remove it with `runherd machine remove " + m.Name + "`.",
			})
		case !m.RestingUntil.IsZero():
			p := api.Problem{Subject: m.Name, Message: "VMs do not start there", Since: m.LastSeen}
			if f, ok := w.failed[m.ID]; ok {
				p.Message, p.Since = p.Message+": "+f.reason, f.at
			}
			p.Fix = "The agent's log on " + m.Name + " says more. The machine is tried again by itself."
			out = append(out, p)
		}
	}
	return out
}
