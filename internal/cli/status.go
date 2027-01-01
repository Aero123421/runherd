package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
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
