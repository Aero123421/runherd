package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/scheduler"
)

func ratio(a, b int64) string { return fmt.Sprintf("%d/%d", a, b) }

func cores(milli int) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(float64(milli)/1000, 'f', 3, 64), "0"), ".")
}

func countCores(milli int) string {
	if milli == 1000 {
		return "1 core"
	}
	return cores(milli) + " cores"
}

func hasCustomReserve(m api.Machine) bool {
	if m.Used.CPUReserveMilli <= 0 || m.Used.CPU <= 0 {
		return false
	}
	legacy := scheduler.ReserveMilli(api.Resources{CPU: m.Used.CPU}, m.State.CPURatio)
	return m.Used.CPUReserveMilli != legacy
}

func seg(s string) string { return url.PathEscape(s) }

// --- machines

func (c *cli) machineCommand() *cobra.Command {
	list := command("list", "List all machines", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "machines", c.machines)
	})
	details := command("show NAME", "Show one machine", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return show(ctx, c, "machines/"+seg(args[0]), c.machine)
	})
	var why string
	drain := command("drain NAME", "Let a machine finish its jobs and give it no new ones", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return c.updateMachine(ctx, args[0], api.UpdateMachineRequest{Drained: new(true), Reason: why}, "gets no new jobs")
	})
	drain.Flags().StringVar(&why, "reason", "", "shown to others and kept in the audit log")
	resume := command("resume NAME", "Give a drained machine jobs again", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return c.updateMachine(ctx, args[0], api.UpdateMachineRequest{Drained: new(false)}, "gets jobs again")
	})
	label := command("label NAME KEY=VALUE... KEY-...", "Set labels, or remove them with a dash at the end", cobra.MinimumNArgs(2), c.labelMachine)
	remove := command("remove NAME", "Remove a machine; its certificate stops working at once", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		if err := c.call(ctx, http.MethodDelete, "machines/"+seg(args[0]), nil, nil); err != nil {
			return err
		}
		return c.print(struct {
			Name    string `json:"name"`
			Removed bool   `json:"removed"`
		}{args[0], true}, func() {
			c.line("%s is removed. Run `runherd service remove agent` on it to clean up there.", args[0])
		})
	})
	return group("machine", "The machines that run jobs", list, details, c.addMachineCommand(), drain, resume, label, remove)
}

func (c *cli) updateMachine(ctx context.Context, name string, req api.UpdateMachineRequest, done string) error {
	var m api.Machine
	if err := c.call(ctx, http.MethodPatch, "machines/"+seg(name), req, &m); err != nil {
		return err
	}
	return c.print(m, func() { c.line("%s %s.", m.Name, done) })
}

func (c *cli) labelMachine(ctx context.Context, args []string) error {
	changes := make(map[string]*string, len(args)-1)
	for _, a := range args[1:] {
		if k, ok := strings.CutSuffix(a, "-"); ok && !strings.Contains(a, "=") {
			if k == "" {
				return fmt.Errorf("%q is neither KEY=VALUE nor KEY-", a)
			}
			changes[k] = nil
			continue
		}
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return fmt.Errorf("%q is neither KEY=VALUE nor KEY-", a)
		}
		changes[k] = new(v)
	}
	var m api.Machine
	if err := c.call(ctx, http.MethodPatch, "machines/"+seg(args[0]), api.UpdateMachineRequest{LabelChanges: changes}, &m); err != nil {
		return err
	}
	return c.print(m, func() { c.line("%s has the labels: %s.", m.Name, cmp.Or(labels(m.Labels), "none")) })
}

func (c *cli) addMachineCommand() *cobra.Command {
	var set map[string]string
	var valid string
	var uses int
	cmd := command("add", "Print the command that adds a machine", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		ttlSeconds, err := parseValidSeconds(valid)
		if err != nil {
			return err
		}
		if uses < 1 || uses > 10000 {
			return errors.New("--uses: a number from 1 to 10000, please")
		}
		var j api.CreateJoinResponse
		if err := c.call(ctx, http.MethodPost, "join", api.CreateJoinRequest{Labels: set, TTLSeconds: ttlSeconds, Uses: uses}, &j); err != nil {
			return err
		}
		return c.print(j, func() {
			token := j.Join.Reveal()
			c.line("Install Runherd on the new machine and run this there:\n")
			c.line("  Linux      sudo runherd join -")
			c.line("  Mac        runherd join -")
			c.line("  Windows    runherd join -")
			c.line("             (in a terminal opened with \"Run as administrator\")\n")
			c.line("Then paste this join token and press Enter (so it does not appear in process lists):\n")
			c.line("  %s\n", token)
			c.line("Add --shared on a PC that somebody works on: it then only takes jobs while nobody uses it.")
			c.line("The command works for %s until %s.", count(uses, "machine", "machines"), j.ExpiresAt.Local().Format("Mon 2 Jan 15:04"))
		})
	})
	cmd.Flags().StringToStringVar(&set, "label", nil, "labels for the machine, KEY=VALUE")
	cmd.Flags().StringVar(&valid, "valid", "1h", "how long the command works (at least 1s)")
	cmd.Flags().IntVar(&uses, "uses", 1, "how many machines may use it (1 to 10000)")
	return cmd
}

func (c *cli) machine(m api.Machine) {
	f, s := m.Facts, m.State
	c.line("%s: %s", m.Name, machineStatus(m))
	c.line("  %s, %s, agent %s, %d CPUs, %s of memory", f.Platform, cmp.Or(f.OSVersion, "unknown version"), f.AgentVersion, f.CPUs, api.GiB(f.MemoryMiB))
	shared := ""
	if s.CPURatio > 1 {
		shared = fmt.Sprintf(" (shared up to %s times)", strconv.FormatFloat(s.CPURatio, 'g', 3, 64))
	}
	c.line("  For jobs: %d CPUs%s, %s of memory, %d GiB of disk", s.Room.CPU, shared, api.GiB(s.Room.MemoryMiB), s.Room.DiskGiB)
	busy := count(m.Instances, "VM", "VMs")
	if s.Building.CPU > 0 {
		busy += " and an image build"
	}
	if hasCustomReserve(m) {
		c.line("  In use: %s with %s of %d cores reserved (%s) and %s", busy, cores(m.Used.CPUReserveMilli), s.Room.CPU, count(m.Used.CPU, "vCPU", "vCPUs"), api.GiB(m.Used.MemoryMiB))
	} else {
		c.line("  In use: %s with %d CPUs and %s", busy, m.Used.CPU, api.GiB(m.Used.MemoryMiB))
	}
	for _, b := range f.Backends {
		guests := make([]string, 0, len(b.Guests))
		for _, g := range b.Guests {
			guests = append(guests, g.String())
		}
		c.line("  Runs %s with %s", strings.Join(guests, " and "), b.Name)
	}
	if len(m.Labels) > 0 {
		c.line("  Labels: %s", labels(m.Labels))
	}
	if len(s.Images) > 0 {
		c.line("")
		rows := make([][]string, 0, len(s.Images))
		for _, i := range s.Images {
			rows = append(rows, []string{i.Name, i.Phase, i.Message})
		}
		c.table("IMAGE STATE DETAILS", rows)
	}
	if len(s.Tiers) > 0 {
		c.line("")
		rows := make([][]string, 0, len(s.Tiers))
		for _, t := range s.Tiers {
			rows = append(rows, []string{t.Path, t.Kind, size(t.Used) + " of " + size(t.Capacity), strconv.Itoa(t.Blobs)})
		}
		c.table("CACHE KIND USED FILES", rows)
	}
}

// --- jobs

func (c *cli) jobCommand() *cobra.Command {
	var state, repo, why string
	var limit int
	list := command("list", "List jobs, newest first", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		q := url.Values{"limit": {strconv.Itoa(limit)}}
		if state != "" {
			q.Set("state", state)
		}
		if repo != "" {
			q.Set("repo", repo)
		}
		return show(ctx, c, "jobs?"+q.Encode(), c.jobs)
	})
	list.Flags().StringVar(&state, "state", "", "only queued, assigned, running or completed jobs")
	list.Flags().StringVar(&repo, "repo", "", "only this repository, OWNER/NAME")
	list.Flags().IntVar(&limit, "limit", 30, "how many")
	details := command("show ID", "Show one job, and why it waits", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return show(ctx, c, "jobs/"+seg(args[0]), c.job)
	})
	stop := command("stop ID", "Stop a job by turning off its VM", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return c.act(ctx, "jobs/"+seg(args[0])+"/stop", why, "The job's VM is turned off. GitHub shows the job as failed after some minutes.")
	})
	stop.Flags().StringVar(&why, "reason", "", "kept in the audit log")
	return group("job", "Jobs that wait, run or ran here", list, details, stop)
}

func (c *cli) act(ctx context.Context, path, reason, done string) error {
	if err := c.call(ctx, http.MethodPost, path, api.ReasonRequest{Reason: reason}, nil); err != nil {
		return err
	}
	return c.print(struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}{true, done}, func() { c.line("%s", done) })
}

// Older servers may retain a previous attempt's result during a retry.
func jobState(j api.Job) string {
	if j.State == api.JobCompleted && j.Result != "" {
		return j.Result
	}
	return string(j.State)
}

// jobTime says how long a job has been in its state, or how long it took.
func jobTime(j api.Job) string {
	switch {
	case !j.FinishedAt.IsZero() && !j.StartedAt.IsZero():
		return span(j.FinishedAt.Sub(j.StartedAt)) + ", " + ago(j.FinishedAt)
	case !j.FinishedAt.IsZero():
		return ago(j.FinishedAt)
	case !j.StartedAt.IsZero():
		return "for " + span(time.Since(j.StartedAt))
	}
	return "for " + span(time.Since(j.QueuedAt))
}

func (c *cli) jobs(list []api.Job) {
	rows := make([][]string, 0, len(list))
	for _, j := range list {
		rows = append(rows, []string{j.ID, jobState(j), jobTime(j), j.Repo, j.Name, j.Label, j.Machine})
	}
	c.table("ID STATE TIME REPOSITORY JOB SIZE MACHINE", rows)
}

func (c *cli) job(j api.JobDetail) {
	c.line("%s in %s: %s, %s", j.Name, j.Repo, jobState(j.Job), jobTime(j.Job))
	if j.URL != "" {
		c.line("  %s", j.URL)
	}
	c.line("  Asked for %s, waited %s", j.Label, span(waited(j.Job)))
	if j.Machine != "" {
		c.line("  On %s in VM %s", j.Machine, j.Instance)
	}
	if j.VM != nil && j.VM.Reason != "" {
		c.line("  The VM: %s", j.VM.Reason)
	}
	if o := j.Outcome; o != nil {
		if o.AvgCPUMilli > 0 {
			c.line("  Average CPU usage: %s", countCores(o.AvgCPUMilli))
		}
		c.line("  Used up to %s of memory; %d cache hits, %d misses", api.GiB(o.PeakMemoryMiB), o.CacheHits, o.CacheMisses)
	}
	if len(j.Waiting) > 0 {
		c.line("\nWhy it waits:")
		for _, w := range j.Waiting {
			c.line("  %s", w)
		}
	}
}

func waited(j api.Job) time.Duration {
	switch {
	case !j.StartedAt.IsZero():
		return j.StartedAt.Sub(j.QueuedAt)
	case !j.FinishedAt.IsZero():
		return j.FinishedAt.Sub(j.QueuedAt)
	}
	return time.Since(j.QueuedAt)
}

// --- VMs, targets, sizes

func (c *cli) vmCommand() *cobra.Command {
	list := command("list", "List all VMs", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "vms", func(list []api.Instance) {
			rows := make([][]string, 0, len(list))
			for _, v := range list {
				rows = append(rows, []string{v.ID, string(v.State), ago(v.CreatedAt), v.Size, v.Machine, v.Job, v.Reason})
			}
			c.table("ID STATE CREATED SIZE MACHINE JOB DETAILS", rows)
		})
	})
	var why string
	stop := command("stop ID", "Turn off a VM; a job in it fails", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return c.act(ctx, "vms/"+seg(args[0])+"/stop", why, "The VM is turned off.")
	})
	stop.Flags().StringVar(&why, "reason", "", "kept in the audit log")
	return group("vm", "The virtual machines", list, stop)
}

func (c *cli) targetCommand() *cobra.Command {
	set := func(use, short string, paused bool, done string) *cobra.Command {
		return command(use, short, cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
			var t api.Target
			if err := c.call(ctx, http.MethodPatch, "targets/"+seg(args[0]), api.UpdateTargetRequest{Paused: &paused}, &t); err != nil {
				return err
			}
			return c.print(t, func() { c.line("%s %s", t.Name, done) })
		})
	}
	return group("target", "The repositories and organizations that send jobs",
		command("list", "List them", cobra.NoArgs, func(ctx context.Context, _ []string) error {
			return show(ctx, c, "targets", c.targets)
		}),
		set("pause NAME", "Start no more jobs of one; running jobs go on", true, "is paused. Running jobs go on, and the others wait at GitHub for up to a day."),
		set("resume NAME", "Take jobs again", false, "sends jobs again."))
}

func (c *cli) sizeCommand() *cobra.Command {
	list := command("list", "List what can be written after runs-on", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "sizes", func(list []api.Size) {
			hasReserve := slices.ContainsFunc(list, func(s api.Size) bool { return s.Resources.CPUReserveMilli > 0 })
			rows := make([][]string, 0, len(list))
			for _, s := range list {
				status := count(s.Machines, "machine", "machines")
				if s.Problem != "" {
					status = s.Problem
				}
				if hasReserve {
					res := "auto"
					if s.Resources.CPUReserveMilli > 0 {
						res = cores(s.Resources.CPUReserveMilli)
					}
					rows = append(rows, []string{s.Name, s.Platform.String(), strconv.Itoa(s.Resources.CPU), res,
						api.GiB(s.Resources.MemoryMiB), fmt.Sprintf("%d GiB", s.Resources.DiskGiB), status})
					continue
				}
				rows = append(rows, []string{s.Name, s.Platform.String(), strconv.Itoa(s.Resources.CPU),
					api.GiB(s.Resources.MemoryMiB), fmt.Sprintf("%d GiB", s.Resources.DiskGiB), status})
			}
			if hasReserve {
				c.table("RUNS-ON SYSTEM CPUS RESERVE MEMORY DISK AVAILABLE", rows)
				return
			}
			c.table("RUNS-ON SYSTEM CPUS MEMORY DISK AVAILABLE", rows)
		})
	})
	return group("size", "The sizes of VMs that jobs can ask for", list)
}

func (c *cli) pauseCommand() *cobra.Command {
	var why string
	cmd := command("pause", "Start nothing new anywhere; running jobs go on", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return c.act(ctx, "pause", why, "Paused. Running jobs go on, and the others wait until `runherd resume`.")
	})
	cmd.Flags().StringVar(&why, "reason", "", "shown to others and kept in the audit log")
	return cmd
}

func (c *cli) resumeCommand() *cobra.Command {
	return command("resume", "End a pause", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return c.act(ctx, "resume", "", "Jobs start again.")
	})
}

// --- cache

func (c *cli) cacheCommand() *cobra.Command {
	summary := command("show", "Show how full it is and how much it helps", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "cache", func(s api.CacheSummary) {
			c.line("%s in %s", size(s.Bytes), count(s.Entries, "entry", "entries"))
			if all := s.Hits + s.Misses; all > 0 {
				c.line("%d of %d lookups were hits (%d %%)", s.Hits, all, s.Hits*100/all)
			}
			if len(s.Repos) > 0 {
				c.line("")
				rows := make([][]string, 0, len(s.Repos))
				for _, r := range s.Repos {
					rows = append(rows, []string{r.Repo, size(r.Bytes), strconv.Itoa(r.Entries), ago(r.UsedAt)})
				}
				c.table("REPOSITORY SIZE ENTRIES USED", rows)
			}
		})
	})
	var limit int
	var listPrefix string
	list := command("list REPOSITORY", "List what a repository has cached", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		if limit < 1 || limit > 1000 {
			return errors.New("--limit: a number from 1 to 1000, please")
		}
		q := url.Values{"repo": {args[0]}, "limit": {strconv.Itoa(limit)}}
		if listPrefix != "" {
			q.Set("prefix", listPrefix)
		}
		return show(ctx, c, "cache/entries?"+q.Encode(), func(list []api.CacheEntry) {
			rows := make([][]string, 0, len(list))
			for _, e := range list {
				rows = append(rows, []string{e.Key, size(e.Size), e.Scope, ago(e.CreatedAt), ago(e.UsedAt)})
			}
			c.table("KEY SIZE BRANCH SAVED USED", rows)
			if len(list) == limit {
				if limit < 1000 {
					c.line("\nShowing the first %d entries. Pass --limit N (up to 1000) to see more.", limit)
				} else {
					c.line("\nShowing the first %d entries (the maximum per request).", limit)
				}
			}
		})
	})
	list.Flags().IntVar(&limit, "limit", 100, "how many entries to show (1 to 1000)")
	list.Flags().StringVar(&listPrefix, "prefix", "", "only keys that start with this")
	var prefix string
	var all bool
	clear := command("clear [REPOSITORY]", "Delete cached data", cobra.MaximumNArgs(1), func(ctx context.Context, args []string) error {
		q := url.Values{}
		switch {
		case len(args) == 1 && !all:
			q.Set("repo", args[0])
		case len(args) == 1 || !all:
			return errors.New("name a repository, or use --all for the cache of all of them")
		default:
			q.Set("all", "true")
		}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		var r api.PurgeResponse
		if err := c.call(ctx, http.MethodDelete, "cache/entries?"+q.Encode(), nil, &r); err != nil {
			return err
		}
		return c.print(r, func() { c.line("%s deleted", count(int(r.Entries), "entry", "entries")) })
	})
	clear.Flags().StringVar(&prefix, "prefix", "", "only keys that start with this")
	clear.Flags().BoolVar(&all, "all", false, "of all repositories")
	return group("cache", "The cache of all jobs", summary, list, clear)
}

// --- usage

func (c *cli) usageCommand() *cobra.Command {
	var window, sortBy string
	var limit int
	cmd := command("usage", "Show repository duration, VM usage, and optional reference costs", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		if limit < 1 || limit > 200 {
			return errors.New("--limit: a number from 1 to 200, please")
		}
		q := url.Values{"window": {window}, "sort": {sortBy}, "limit": {strconv.Itoa(limit)}}
		return show(ctx, c, "usage?"+q.Encode(), c.usage)
	})
	cmd.Flags().StringVar(&window, "window", "7d", "rolling window: 24h, 7d or 30d")
	cmd.Flags().StringVar(&sortBy, "sort", "execution", "ranking order: execution, vm, jobs or cost")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum repositories to list (1 to 200)")
	return cmd
}

func usageDuration(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	switch {
	case seconds < 60:
		return fmt.Sprintf("%d s", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%d min", (seconds+30)/60)
	default:
		tenths := (seconds + 180) / 360
		if tenths%10 == 0 {
			return fmt.Sprintf("%d h", tenths/10)
		}
		return fmt.Sprintf("%d.%d h", tenths/10, tenths%10)
	}
}

func formatUsageCost(jobs, unpriced, excluded int, cost, currency string, missingRate bool) (billedOK bool, costStr string) {
	if missingRate && unpriced == 0 && excluded == 0 {
		unpriced = jobs
	}
	if jobs == 0 {
		return false, "-"
	}
	switch {
	case excluded >= jobs:
		return false, "excluded"
	case unpriced >= jobs:
		return false, "unpriced"
	case unpriced+excluded >= jobs:
		return false, fmt.Sprintf("%d unpriced, %d excluded", unpriced, excluded)
	case unpriced > 0 && excluded > 0:
		return true, fmt.Sprintf("%s %s (%d unpriced, %d excluded)", cost, currency, unpriced, excluded)
	case unpriced > 0:
		return true, fmt.Sprintf("%s %s (%d unpriced)", cost, currency, unpriced)
	case excluded > 0:
		return true, fmt.Sprintf("%s %s (%d excluded)", cost, currency, excluded)
	default:
		return true, cost + " " + currency
	}
}

func (c *cli) usage(u api.UsageResponse) {
	c.line("Window: %s (%s to %s)", u.Window, u.From.UTC().Format(time.RFC3339), u.To.UTC().Format(time.RFC3339))
	if u.Truncated {
		c.line("Note: scan cap reached; oldest covered time is %s.", u.CoveredFrom.UTC().Format(time.RFC3339))
	}
	summary := fmt.Sprintf("Total: %s across %s, %s execution, %s VM time",
		count(u.Total.Jobs, "job", "jobs"),
		count(u.Total.Repos, "repo", "repos"),
		usageDuration(u.Total.ExecutionSeconds),
		usageDuration(u.Total.VMSeconds))
	if u.Pricing != nil {
		summary += fmt.Sprintf(", %s billed, %s %s hosted equivalent (reference)",
			usageDuration(u.Total.BilledSeconds), u.Total.Cost, u.Pricing.Currency)
	}
	c.line("%s", summary)
	if u.Overhead != nil {
		c.line("Overhead: %s warm/idle, %s unassigned (%s)",
			usageDuration(u.Overhead.WarmIdleSeconds),
			usageDuration(u.Overhead.UnassignedVMSeconds),
			count(u.Overhead.UnassignedVMs, "VM", "VMs"))
	}
	if u.Pricing != nil {
		if u.Total.UnpricedJobs > 0 || u.Total.ExcludedJobs > 0 {
			c.line("Coverage note: %d unpriced jobs, %d excluded jobs.", u.Total.UnpricedJobs, u.Total.ExcludedJobs)
		}
	}

	multiHost := false
	firstHost := ""
	for _, r := range u.Repos {
		if r.Host == "" {
			continue
		}
		if firstHost == "" {
			firstHost = r.Host
		} else if r.Host != firstHost {
			multiHost = true
			break
		}
	}

	c.line("")
	header := "REPOSITORY JOBS VMS EXECUTION VM WAIT"
	if u.Pricing != nil {
		header += " BILLED REF-COST"
	}
	rows := make([][]string, 0, len(u.Repos)+1)
	for _, r := range u.Repos {
		name := r.Repo
		if multiHost && r.Host != "" {
			name = r.Repo + " (" + r.Host + ")"
		}
		row := []string{name, strconv.Itoa(r.Jobs), strconv.Itoa(r.VMs), usageDuration(r.ExecutionSeconds), usageDuration(r.VMSeconds), usageDuration(r.AvgWaitSeconds)}
		if u.Pricing != nil {
			billedStr, costStr := "-", "excluded"
			if !r.PricingExcluded {
				var billedOK bool
				billedOK, costStr = formatUsageCost(r.Jobs, r.UnpricedJobs, 0, r.Cost, u.Pricing.Currency, false)
				if billedOK {
					billedStr = usageDuration(r.BilledSeconds)
				}
			}
			row = append(row, billedStr, costStr)
		}
		rows = append(rows, row)
	}
	if u.OtherRepos != nil {
		row := []string{fmt.Sprintf("Other (%s)", count(u.OtherRepos.Repos, "repo", "repos")), strconv.Itoa(u.OtherRepos.Jobs), strconv.Itoa(u.OtherRepos.VMs), usageDuration(u.OtherRepos.ExecutionSeconds), usageDuration(u.OtherRepos.VMSeconds), "-"}
		if u.Pricing != nil {
			billedOK, costStr := formatUsageCost(u.OtherRepos.Jobs, u.OtherRepos.UnpricedJobs, u.OtherRepos.ExcludedJobs, u.OtherRepos.Cost, u.Pricing.Currency, false)
			billedStr := "-"
			if billedOK {
				billedStr = usageDuration(u.OtherRepos.BilledSeconds)
			}
			row = append(row, billedStr, costStr)
		}
		rows = append(rows, row)
	}
	c.table(header, rows)

	if len(u.Sizes) > 0 {
		c.line("")
		sHeader := "SIZE JOBS VMS EXECUTION VM"
		if u.Pricing != nil {
			sHeader += " RATE BILLED REF-COST"
		}
		sRows := make([][]string, 0, len(u.Sizes))
		for _, s := range u.Sizes {
			row := []string{s.Size, strconv.Itoa(s.Jobs), strconv.Itoa(s.VMs), usageDuration(s.ExecutionSeconds), usageDuration(s.VMSeconds)}
			if u.Pricing != nil {
				rateStr := "no rate"
				if s.Priced {
					rateStr = s.Rate + "/min"
				}
				billedOK, costStr := formatUsageCost(s.Jobs, s.UnpricedJobs, s.ExcludedJobs, s.Cost, u.Pricing.Currency, !s.Priced)
				billedStr := "-"
				if billedOK {
					billedStr = usageDuration(s.BilledSeconds)
				}
				row = append(row, rateStr, billedStr, costStr)
			}
			sRows = append(sRows, row)
		}
		c.table(sHeader, sRows)
	}

	if len(u.GitLab) > 0 {
		c.line("\nGitLab VMs (VM time only; jobs are not reported):")
		gRows := make([][]string, 0, len(u.GitLab))
		for _, g := range u.GitLab {
			gRows = append(gRows, []string{g.Group, g.Size, strconv.Itoa(g.VMs), usageDuration(g.VMSeconds)})
		}
		c.table("GROUP SIZE VMS VM", gRows)
	}
	if u.Pricing != nil {
		c.line("\nReference cost only: multiplies completed GitHub job durations by server.yaml rates and does not reflect free public repos, plan minutes, discounts, or host hardware/power costs.")
	}
}
