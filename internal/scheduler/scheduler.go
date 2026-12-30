// Package scheduler decides which machine runs a VM. It only computes; it keeps
// no state and calls nothing.
package scheduler

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"runherd/internal/api"
)

// Machine is what the scheduler needs to know about an agent.
type Machine struct {
	ID     string
	Name   string
	Labels map[string]string
	// Accepting is false when the machine is offline, drained or busy with its
	// owner. Reason says which.
	Accepting bool
	Reason    string
	// RestUntil keeps VMs away from a machine where they recently failed.
	RestUntil time.Time
	Guests    []Guest
	Room      api.Resources // all that guests may use together
	CPURatio  float64
	MaxVMs    int            // 0: no limit
	Used      api.Resources  // by VMs that are there or on their way
	Count     map[api.OS]int // VMs by OS
	Images    []string       // images that are ready
}

// Guest is a platform a machine can run.
type Guest struct {
	Platform api.Platform
	Max      int // 0: no limit of its own
}

// Request is the VM to place.
type Request struct {
	Platform  api.Platform
	Resources api.Resources
	Image     string
	Labels    map[string]string // the machine must have all of them
}

// Verdict explains why a machine cannot take a VM.
type Verdict struct {
	Machine string
	Reason  string
	// Never is set when the machine could not run it even if it were idle.
	Never bool
}

func judge(now time.Time, m *Machine, r Request) (Verdict, bool) {
	no := func(never bool, format string, args ...any) (Verdict, bool) {
		return Verdict{Machine: m.Name, Reason: fmt.Sprintf(format, args...), Never: never}, false
	}
	for k, v := range r.Labels {
		if m.Labels[k] != v {
			return no(true, "label %s is not %q", k, v)
		}
	}
	i := slices.IndexFunc(m.Guests, func(g Guest) bool { return g.Platform == r.Platform })
	if i < 0 {
		return no(true, "cannot run %s", r.Platform)
	}
	cpus := int(float64(m.Room.CPU) * max(m.CPURatio, 1))
	// A guest never gets more CPUs than the machine has: its threads would only
	// wait for each other.
	if r.Resources.CPU > m.Room.CPU {
		return no(true, "has %d CPUs, %d needed", m.Room.CPU, r.Resources.CPU)
	}
	if r.Resources.MemoryMiB > m.Room.MemoryMiB {
		return no(true, "has %s of memory for jobs, %s needed", gib(m.Room.MemoryMiB), gib(r.Resources.MemoryMiB))
	}
	if r.Resources.DiskGiB > m.Room.DiskGiB {
		return no(true, "has %d GiB of disk for jobs, %d needed", m.Room.DiskGiB, r.Resources.DiskGiB)
	}
	switch {
	case !m.Accepting:
		return no(false, "%s", m.Reason)
	case now.Before(m.RestUntil):
		return no(false, "rests after a failed start")
	case m.Guests[i].Max > 0 && m.Count[r.Platform.OS] >= m.Guests[i].Max:
		return no(false, "already runs %d %s VMs", m.Count[r.Platform.OS], r.Platform.OS)
	case m.MaxVMs > 0 && m.vms() >= m.MaxVMs:
		return no(false, "already runs %d VMs", m.vms())
	case m.Used.CPU+r.Resources.CPU > cpus, m.Used.MemoryMiB+r.Resources.MemoryMiB > m.Room.MemoryMiB, m.Used.DiskGiB+r.Resources.DiskGiB > m.Room.DiskGiB:
		return no(false, "is full")
	case r.Image != "" && !slices.Contains(m.Images, r.Image):
		return no(false, "does not have the image %s yet", r.Image)
	}
	return Verdict{}, true
}

func (m *Machine) vms() (n int) {
	for _, c := range m.Count {
		n += c
	}
	return n
}

func gib(mib int64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(mib)/1024), ".0") + " GiB"
}

// Pick returns the machine for a VM, or why there is none. It spreads VMs over
// the machines with the most free CPU, because that is what makes jobs fast.
// prefer lists machines that are better for other reasons, such as having the
// repository's cache; it only decides between machines that are about equal.
func Pick(now time.Time, machines []*Machine, r Request, prefer ...string) (*Machine, []Verdict) {
	var fit []*Machine
	var verdicts []Verdict
	for _, m := range machines {
		if v, ok := judge(now, m, r); ok {
			fit = append(fit, m)
		} else {
			verdicts = append(verdicts, v)
		}
	}
	if len(fit) == 0 {
		return nil, verdicts
	}
	// Quarters are coarse on purpose: a tenth more load matters less than a
	// warm cache.
	load := func(m *Machine) int {
		return (m.Used.CPU + r.Resources.CPU) * 4 / max(m.Room.CPU, 1)
	}
	return slices.MinFunc(fit, func(a, b *Machine) int {
		return cmp.Or(
			cmp.Compare(load(a), load(b)),
			-compareBool(slices.Contains(prefer, a.ID), slices.Contains(prefer, b.ID)),
			cmp.Compare(a.Used.CPU*b.Room.CPU, b.Used.CPU*a.Room.CPU),
			cmp.Compare(a.ID, b.ID),
		)
	}), nil
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// Reserve books a VM on a machine in the caller's copy.
func (m *Machine) Reserve(r Request) {
	m.Used = m.Used.Add(r.Resources)
	if m.Count == nil {
		m.Count = map[api.OS]int{}
	}
	m.Count[r.Platform.OS]++
}

// Clone copies a machine so that plans can be tried on it.
func (m *Machine) Clone() *Machine {
	c := *m
	c.Count = make(map[api.OS]int, len(m.Count))
	for k, v := range m.Count {
		c.Count[k] = v
	}
	return &c
}

// Fit returns how many VMs like r could start right now, at most limit.
func Fit(now time.Time, machines []*Machine, r Request, limit int) int {
	plan := make([]*Machine, len(machines))
	for i, m := range machines {
		plan[i] = m.Clone()
	}
	for n := range limit {
		m, _ := Pick(now, plan, r)
		if m == nil {
			return n
		}
		m.Reserve(r)
	}
	return limit
}

// Impossible reports whether no machine could run r even if all were idle, and
// says why for each.
func Impossible(now time.Time, machines []*Machine, r Request) (bool, []Verdict) {
	var verdicts []Verdict
	for _, m := range machines {
		v, ok := judge(now, m, r)
		if ok || !v.Never {
			return false, nil
		}
		verdicts = append(verdicts, v)
	}
	return true, verdicts
}
