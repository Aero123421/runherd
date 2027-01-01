package cli

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const standsBy = "This server stands by: another one leads, and this one takes over when that one ends."

func (c *cli) statusCommand() *cobra.Command {
	return command("status", "Show what is going on and what needs attention", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		cl, err := c.open()
		if err != nil {
			return err
		}
		var o api.Overview
		err = cl.Do(ctx, http.MethodGet, "overview", nil, &o)
		if errors.Is(err, client.ErrStandby) {
			if cl.IsLocal() {
				if !c.json {
					c.line(standsBy)
					c.printStandbyLeaderHint(ctx, cl)
					return c.writeErr
				}
				return err
			}
			return errors.New("no configured server leads right now: every server answered that it stands by")
		}
		if err != nil {
			return err
		}
		return c.print(o, func() { c.overview(o) })
	})
}

func (c *cli) leaderCommand() *cobra.Command {
	return command("leader", "Show whether this server leads and where the active leader is", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		cl, err := c.open()
		if err != nil {
			return err
		}
		var st api.LeaderStatus
		err = cl.Do(ctx, http.MethodGet, "leader", nil, &st)
		if errors.Is(err, client.ErrStandby) && !cl.IsLocal() {
			return errors.New("no configured server leads right now: every server answered that it stands by")
		}
		switch {
		case err == nil:
			return c.print(st, func() { c.printLeaderStatus(st) })
		case errors.Is(err, client.ErrStandby) && !c.json:
			c.line(standsBy)
			c.line("This standby server did not report leader details (it may be an older release). Check configured urls or use `runherd login` to reach the leader.")
			return c.writeErr
		case httpjson.IsCode(err, api.CodeNotFound) && !c.json:
			c.line("This server does not expose leader status yet (it may be an older release).")
			return c.writeErr
		default:
			return err
		}
	})
}

func (c *cli) printStandbyLeaderHint(ctx context.Context, cl *client.Client) {
	checkCtx, cancel := withCheckTimeout(ctx)
	defer cancel()
	var st api.LeaderStatus
	if err := cl.Do(checkCtx, http.MethodGet, "leader", nil, &st); err != nil {
		return
	}
	c.printLeaderDetails(st)
}

func (c *cli) printLeaderStatus(st api.LeaderStatus) {
	if st.Role == "leader" {
		c.line("This server leads.")
	} else {
		c.line("This server stands by: another one leads.")
	}
	c.printLeaderDetails(st)
}

func (c *cli) printLeaderDetails(st api.LeaderStatus) {
	if l := st.Leader; l != nil {
		label := "Leader"
		if l.Stale {
			label = "Last recorded leader (stale)"
		}
		parts := []string{}
		if l.Hostname != "" {
			parts = append(parts, l.Hostname)
		}
		if l.Mode != "" && l.Mode != "normal" {
			parts = append(parts, l.Mode+" mode")
		}
		if len(parts) > 0 {
			c.line("%s: %s", label, strings.Join(parts, " "))
		} else {
			c.line("%s: unknown host", label)
		}
		if !l.Since.IsZero() {
			c.line("  Since: %s", l.Since.UTC().Format(time.RFC3339))
		}
		if l.APIURL != "" {
			c.line("  API:   %s", l.APIURL)
		}
		if l.UIURL != "" && l.Mode != "recovery" {
			c.line("  UI:    %s", l.UIURL)
		}
	}
	if st.ProbeFallback != "" {
		c.line("Note: %s", st.ProbeFallback)
	}
	if st.Role == "standby" {
		c.line("For location-independent CLI access across failover, use `runherd login` (or RUNHERD_ACCESS) with a token from the leader.")
	}
}

func standbyLeaderSummary(ctx context.Context) (string, bool) {
	checkCtx, cancel := withCheckTimeout(ctx)
	defer cancel()
	var st api.LeaderStatus
	if err := client.Local(filepath.Join(client.ServerDir(), client.SocketName)).Do(checkCtx, http.MethodGet, "leader", nil, &st); err != nil {
		return "", false
	}
	if st.Leader == nil {
		return "", false
	}
	if st.Leader.Stale {
		if st.Leader.Hostname != "" {
			return "last recorded leader hint for " + st.Leader.Hostname + " is stale", true
		}
		return "recorded leader hint is stale", true
	}
	if st.Leader.Hostname != "" {
		if st.Leader.Mode == "recovery" {
			return st.Leader.Hostname + " leads in recovery mode", true
		}
		return st.Leader.Hostname + " leads", true
	}
	if st.Leader.Mode == "recovery" {
		return "another server leads in recovery mode", true
	}
	return "", false
}

func (c *cli) overview(o api.Overview) {
	online := 0
	for _, m := range o.Machines {
		if m.Online {
			online++
		}
	}
	c.line("%d of %s online, %s running, %d waiting", online, count(len(o.Machines), "machine", "machines"),
		count(o.Running, "job", "jobs"), o.Queued)
	if o.Cache.Entries > 0 {
		c.line("The cache holds %s in %s.", size(o.Cache.Bytes), count(o.Cache.Entries, "entry", "entries"))
	}
	if p := o.Paused; p != nil {
		c.line("\nPaused by %s %s%s. Nothing new starts until `runherd resume`.", p.By, ago(p.At), reason(p.Reason))
	}
	if len(o.Problems) > 0 {
		c.line("\nThis needs attention:")
		for _, p := range o.Problems {
			c.line("  %s: %s", p.Subject, p.Message)
			if p.Fix != "" {
				c.line("    %s", p.Fix)
			}
		}
	}
	if len(o.Machines) > 0 {
		c.line("")
		c.machines(o.Machines)
	}
	if len(o.Targets) > 0 {
		c.line("")
		c.targets(o.Targets)
	}
}

func reason(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

func machineStatus(m api.Machine) string {
	switch {
	case !m.Online && m.LastSeen.IsZero():
		return "never seen"
	case !m.Online:
		return "offline for " + span(time.Since(m.LastSeen))
	case m.Drained:
		return "drained" + reason(m.DrainReason)
	case !m.State.Accepting:
		return "not now" + reason(m.State.Reason)
	case time.Now().Before(m.RestingUntil):
		return "resting for " + span(time.Until(m.RestingUntil)) + reason(m.RestReason)
	case !m.NoGitHubSince.IsZero():
		return "its VMs do not reach GitHub"
	}
	return "ready"
}

func (c *cli) machines(list []api.Machine) {
	if len(list) == 0 {
		c.line("There are no machines yet. `runherd machine add` shows how to add one.")
		return
	}
	rows := make([][]string, 0, len(list))
	for _, m := range list {
		room := m.State.Room
		cpus := int64(float64(room.CPU) * max(m.State.CPURatio, 1))
		cpuText := ratio(int64(m.Used.CPU), cpus) + " CPUs"
		if hasCustomReserve(m) {
			cpuText = cores(m.Used.CPUReserveMilli) + "/" + cores(room.CPU*1000) + " cores (" + count(m.Used.CPU, "vCPU", "vCPUs") + ")"
		}
		rows = append(rows, []string{
			m.Name, machineStatus(m), m.Facts.Platform.String(), count(m.Instances, "VM", "VMs"),
			cpuText,
			strings.TrimSuffix(api.GiB(m.Used.MemoryMiB), " GiB") + "/" + api.GiB(room.MemoryMiB), labels(m.Labels),
		})
	}
	c.table("MACHINE STATUS SYSTEM RUNNING CPU MEMORY LABELS", rows)
}

func (c *cli) targets(list []api.Target) {
	if len(list) == 0 {
		c.line("Nothing sends jobs yet. `runherd github connect` connects an account or an organization.")
		return
	}
	rows := make([][]string, 0, len(list))
	for _, t := range list {
		status := "ready"
		switch {
		case t.Paused:
			status = "paused"
		case t.Error != "":
			status = t.Error
		}
		rows = append(rows, []string{t.Name, count(t.Running, "job", "jobs"), count(t.Queued, "job", "jobs"), strings.Join(t.Labels, " "), status})
	}
	c.table("TARGET RUNNING WAITING RUNS-ON STATUS", rows)
}
