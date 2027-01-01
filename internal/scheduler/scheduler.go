// Package scheduler decides which machine runs a VM. It only computes; it keeps
// no state and calls nothing.
package scheduler

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/Aero123421/runherd/internal/api"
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
	// MaxVCPUs bounds total guest vCPUs (including build VMs). Zero means no
	// extra ceiling beyond the CPURatio <= 1 guard.
	MaxVCPUs int
	MaxVMs   int           // 0: no limit
	Used     api.Resources // by VMs that are there or on their way
	// UsedExplicitReserveMilli sums CPUReserveMilli for VMs with an explicit
	// cpu_reserve (plus build VMs at 1000m per CPU).
	UsedExplicitReserveMilli int
	// UsedImplicitCPU sums vCPUs for legacy VMs (CPUReserveMilli == 0) so
	// ratio-based rounding is applied once to the aggregate instead of per VM.
	UsedImplicitCPU int
	Count           map[api.OS]int   // VMs by OS
	Images          []string         // images that are ready
	GPUs            map[string]int   // healthy pass-through GPU slots by class
	UsedGPUs        map[string]int   // reserved GPU slots by requested class
	UsedAnyGPU      int              // reserved GPU requests with an empty class
	ImageDiskGiB    map[string]int64 // optional per-image virtual disk floor on this machine
}

func (m *Machine) need(r Request) api.Resources {
	res := r.Resources
	if r.Image != "" {
		if floor := m.ImageDiskGiB[r.Image]; floor > res.DiskGiB {
			res.DiskGiB = floor
		}
	}
	return res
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
	GPU       api.GPURequest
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

// ReserveMilli returns r's real-core reservation in millicores on a machine with
// cpuRatio: r.CPUReserveMilli when explicitly set, or ceil(r.CPU * 1000 / ratio).
func ReserveMilli(r api.Resources, cpuRatio float64) int {
	if r.CPUReserveMilli > 0 {
		return r.CPUReserveMilli
	}
	return implicitReserveMilli(r.CPU, cpuRatio)
}

func implicitReserveMilli(vcpu int, cpuRatio float64) int {
	if vcpu <= 0 {
		return 0
	}
	return int(math.Ceil(float64(vcpu)*1000/max(cpuRatio, 1) - 1e-9))
}

func combinedReserveMilli(explicitMilli, implicitCPU int, cpuRatio float64) int {
	return explicitMilli + implicitReserveMilli(implicitCPU, cpuRatio)
}

// MaxVCPUs returns the hard ceiling on total guest vCPUs (including build VMs),
// or 0 when only real-core reservations bound explicit workloads. An explicit
// maxVCPUs from the agent always applies (e.g. limits.cpu). When maxVCPUs is
// omitted (e.g. older agents), CPURatio <= 1 still caps total vCPUs at roomCPU
// so limits.cpu or cpu_ratio: 1 cannot be bypassed by cpu_reserve.
func MaxVCPUs(roomCPU int, cpuRatio float64, maxVCPUs int) int {
	if maxVCPUs > 0 {
		return maxVCPUs
	}
	if max(cpuRatio, 1) <= 1 {
		return roomCPU
	}
	return 0
}

func (m *Machine) cpuUsed() (explicitMilli, implicitCPU int) {
	explicitMilli, implicitCPU = m.UsedExplicitReserveMilli, m.UsedImplicitCPU
	// Direct callers may populate Used without calling Reserve (e.g., tests).
	if explicitMilli == 0 && implicitCPU == 0 && m.Used.CPU > 0 {
		if m.Used.CPUReserveMilli > 0 {
			explicitMilli = m.Used.CPUReserveMilli
		} else {
			implicitCPU = m.Used.CPU
		}
	}
	return explicitMilli, implicitCPU
}

// ReservedMilli returns the effective real-core reservation in millicores
// currently consumed on m.
func (m *Machine) ReservedMilli() int {
	exp, imp := m.cpuUsed()
	return combinedReserveMilli(exp, imp, m.CPURatio)
}

func (m *Machine) reserveAfter(r Request) (int, int) {
	exp, imp := m.cpuUsed()
	if r.Resources.CPUReserveMilli > 0 {
		exp += r.Resources.CPUReserveMilli
	} else {
		imp += r.Resources.CPU
	}
	return exp, imp
}

func (m *Machine) cpuFits(r Request) bool {
	if maxVCPUs := MaxVCPUs(m.Room.CPU, m.CPURatio, m.MaxVCPUs); maxVCPUs > 0 && m.Used.CPU+r.Resources.CPU > maxVCPUs {
		return false
	}
	exp, imp := m.cpuUsed()
	if exp == 0 && r.Resources.CPUReserveMilli <= 0 {
		return imp+r.Resources.CPU <= m.cpus()
	}
	exp, imp = m.reserveAfter(r)
	return combinedReserveMilli(exp, imp, m.CPURatio) <= m.Room.CPU*1000
}

func (m *Machine) validUsage() bool {
	return m.Used.MemoryMiB >= 0 && m.Used.DiskGiB >= 0 &&
		m.Used.CPU >= 0 && m.Used.CPU <= math.MaxInt32 &&
		m.Used.CPUReserveMilli >= 0 && m.Used.CPUReserveMilli <= math.MaxInt32 &&
		m.UsedExplicitReserveMilli >= 0 && m.UsedExplicitReserveMilli <= math.MaxInt32 &&
		m.UsedImplicitCPU >= 0 && m.UsedImplicitCPU <= math.MaxInt32
}

func judge(now time.Time, m *Machine, r Request) (Verdict, bool) {
	no := func(never bool, format string, args ...any) (Verdict, bool) {
		return Verdict{Machine: m.Name, Reason: fmt.Sprintf(format, args...), Never: never}, false
	}
	for k, v := range r.Labels {
		if got, ok := m.Labels[k]; !ok || got != v {
			return no(true, "label %s is not %q", k, v)
		}
	}
	i := slices.IndexFunc(m.Guests, func(g Guest) bool { return g.Platform == r.Platform })
	if i < 0 {
		return no(true, "cannot run %s", r.Platform)
	}
	need := m.need(r)
	// Keep physical capacity representable in signed 32-bit millicores.
	// Pick multiplies reservations by core counts in signed 64-bit arithmetic.
	if m.Room.CPU < 0 || m.Room.CPU > math.MaxInt32/1000 || m.MaxVCPUs < 0 ||
		m.CPURatio < 0 || m.CPURatio > 16 || math.IsNaN(m.CPURatio) {
		return no(false, "invalid CPU capacity")
	}
	if need.CPU < 0 || need.CPUReserveMilli < 0 || need.CPUReserveMilli > math.MaxInt32 ||
		need.MemoryMiB < 0 || need.DiskGiB < 0 {
		return no(true, "invalid resource request")
	}
	// A guest never gets more CPUs than the machine has: its threads would only
	// wait for each other.
	if need.CPU > m.Room.CPU {
		return no(true, "has %d CPUs, %d needed", m.Room.CPU, need.CPU)
	}
	if need.MemoryMiB > m.Room.MemoryMiB {
		return no(true, "has %s of memory for jobs, %s needed", api.GiB(m.Room.MemoryMiB), api.GiB(need.MemoryMiB))
	}
	if r.GPU.Count > 0 {
		if r.GPU.Count > 1 {
			return no(true, "only 1 GPU per VM is supported, %d needed", r.GPU.Count)
		}
		if have := m.totalGPUs(r.GPU.Class); have < r.GPU.Count {
			if r.GPU.Class == "" {
				return no(true, "has %d GPUs, %d needed", have, r.GPU.Count)
			}
			return no(true, "has %d %s GPUs, %d needed", have, r.GPU.Class, r.GPU.Count)
		}
	}
	// Report all permanent mismatches before temporary shortages. The size
	// list counts machines that could run this job once space is available.
	switch {
	case need.DiskGiB > m.Room.DiskGiB:
		return no(false, "has %d GiB of disk for jobs, %d needed", m.Room.DiskGiB, need.DiskGiB)
	case !m.Accepting:
		return no(false, "%s", m.Reason)
	case now.Before(m.RestUntil):
		return no(false, "rests after a failed start")
	case m.Guests[i].Max > 0 && m.Count[r.Platform.OS] >= m.Guests[i].Max:
		return no(false, "already runs %d %s VMs", m.Count[r.Platform.OS], r.Platform.OS)
	case m.MaxVMs > 0 && m.vms() >= m.MaxVMs:
		return no(false, "already runs %d VMs", m.vms())
	case r.GPU.Count > 0 && m.totalUsedGPUs() > 0:
		return no(false, "already uses a GPU")
	case r.GPU.Count > 0 && m.freeGPUs(r.GPU.Class) < r.GPU.Count:
		return no(false, "already uses a GPU")
	case !m.validUsage():
		return no(false, "invalid resource usage")
	case !m.cpuFits(r), m.Used.MemoryMiB > m.Room.MemoryMiB-need.MemoryMiB, m.Used.DiskGiB > m.Room.DiskGiB-need.DiskGiB:
		return no(false, "is full")
	case r.Image != "" && !slices.Contains(m.Images, r.Image):
		return no(false, "does not have the image %s yet", r.Image)
	}
	return Verdict{}, true
}

func (m *Machine) totalGPUs(class string) int {
	if class != "" {
		return max(m.GPUs[class], 0)
	}
	total := 0
	for _, n := range m.GPUs {
		if n > 0 {
			total += n
		}
	}
	return total
}

func (m *Machine) totalUsedGPUs() int {
	used := max(m.UsedAnyGPU, 0)
	for _, n := range m.UsedGPUs {
		if n > 0 {
			used += n
		}
	}
	return used
}

func (m *Machine) freeGPUs(class string) int {
	total := m.totalGPUs(class)
	if class == "" {
		return max(total-m.totalUsedGPUs(), 0)
	}
	return max(total-max(m.UsedGPUs[class], 0)-max(m.UsedAnyGPU, 0), 0)
}

func (m *Machine) hasFreeGPU() bool {
	return m.totalGPUs("") > 0 && m.totalUsedGPUs() == 0
}

func (m *Machine) vms() (n int) {
	for _, c := range m.Count {
		n += c
	}
	return n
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
	avoidGPU := func(m *Machine) bool { return r.GPU.Count == 0 && m.hasFreeGPU() }
	// Preserve exact legacy selection when neither the request nor any
	// candidate machine uses explicit cpu_reserve.
	useReserve := r.Resources.CPUReserveMilli > 0
	if !useReserve {
		for _, m := range fit {
			if exp, _ := m.cpuUsed(); exp > 0 {
				useReserve = true
				break
			}
		}
	}
	if !useReserve {
		load := func(m *Machine) int {
			return (m.Used.CPU + r.Resources.CPU) * 4 / max(m.Room.CPU, 1)
		}
		return slices.MinFunc(fit, func(a, b *Machine) int {
			return cmp.Or(
				compareBool(avoidGPU(a), avoidGPU(b)),
				cmp.Compare(load(a), load(b)),
				-compareBool(slices.Contains(prefer, a.ID), slices.Contains(prefer, b.ID)),
				cmp.Compare(a.Used.CPU*b.Room.CPU, b.Used.CPU*a.Room.CPU),
				cmp.Compare(a.ID, b.ID),
			)
		}), nil
	}
	// Quarters are coarse on purpose: a tenth more load matters less than a
	// warm cache. Using reserved millicores makes mixed workloads comparable.
	load := func(m *Machine) int64 {
		exp, imp := m.reserveAfter(r)
		after := int64(combinedReserveMilli(exp, imp, m.CPURatio))
		return after * 4 / max(int64(m.Room.CPU)*1000, 1)
	}
	return slices.MinFunc(fit, func(a, b *Machine) int {
		return cmp.Or(
			compareBool(avoidGPU(a), avoidGPU(b)),
			cmp.Compare(load(a), load(b)),
			-compareBool(slices.Contains(prefer, a.ID), slices.Contains(prefer, b.ID)),
			cmp.Compare(int64(a.ReservedMilli())*int64(b.Room.CPU), int64(b.ReservedMilli())*int64(a.Room.CPU)),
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
	if r.Resources.CPUReserveMilli > 0 {
		m.UsedExplicitReserveMilli += r.Resources.CPUReserveMilli
	} else {
		m.UsedImplicitCPU += r.Resources.CPU
	}
	if m.Count == nil {
		m.Count = map[api.OS]int{}
	}
	m.Count[r.Platform.OS]++
	if r.GPU.Count > 0 {
		if r.GPU.Class == "" {
			m.UsedAnyGPU += r.GPU.Count
		} else {
			if m.UsedGPUs == nil {
				m.UsedGPUs = map[string]int{}
			}
			m.UsedGPUs[r.GPU.Class] += r.GPU.Count
		}
	}
}

// ReserveBuild books an image build VM on a machine in the caller's copy. Build
// VMs are CPU-heavy, so they reserve 1.0 real core per CPU unless specified.
func (m *Machine) ReserveBuild(b api.Resources) {
	if b.CPU > 0 && b.CPUReserveMilli <= 0 {
		b.CPUReserveMilli = b.CPU * 1000
	}
	m.Reserve(Request{Resources: b})
}

// Release undoes Reserve.
func (m *Machine) Release(r Request) {
	m.Used.CPU -= r.Resources.CPU
	m.Used.MemoryMiB -= r.Resources.MemoryMiB
	m.Used.DiskGiB -= r.Resources.DiskGiB
	if r.Resources.CPUReserveMilli > 0 {
		m.Used.CPUReserveMilli -= r.Resources.CPUReserveMilli
		m.UsedExplicitReserveMilli -= r.Resources.CPUReserveMilli
	} else {
		m.UsedImplicitCPU -= r.Resources.CPU
	}
	m.Count[r.Platform.OS]--
	if r.GPU.Count > 0 {
		if r.GPU.Class == "" {
			m.UsedAnyGPU = max(m.UsedAnyGPU-r.GPU.Count, 0)
		} else if left := m.UsedGPUs[r.GPU.Class] - r.GPU.Count; left > 0 {
			m.UsedGPUs[r.GPU.Class] = left
		} else {
			delete(m.UsedGPUs, r.GPU.Class)
		}
	}
}

// Fits reports whether m can take r right now.
func (m *Machine) Fits(now time.Time, r Request) bool {
	_, ok := judge(now, m, r)
	return ok
}

// Could reports whether m would take r if it had nothing else to do.
func (m *Machine) Could(now time.Time, r Request) bool {
	idle := *m
	idle.Used, idle.Count, idle.UsedGPUs, idle.UsedAnyGPU = api.Resources{}, nil, nil, 0
	idle.UsedExplicitReserveMilli, idle.UsedImplicitCPU = 0, 0
	return idle.Fits(now, r)
}

// Hold returns the machine to keep free for a VM that fits nowhere at the moment:
// the one that lacks the least. Nothing new starts there from then on, so it lacks
// less and less, and only a machine that is even closer can take its place.
func Hold(now time.Time, machines []*Machine, r Request) *Machine {
	var best *Machine
	for _, m := range machines {
		if m.validUsage() && m.Could(now, r) && (best == nil || cmp.Or(cmp.Compare(m.lacks(r), best.lacks(r)), cmp.Compare(m.ID, best.ID)) < 0) {
			best = m
		}
	}
	return best
}

// lacks returns how much room is missing for r, as a share of what r needs.
func (m *Machine) lacks(r Request) float64 {
	need := m.need(r)
	share := func(used, need, room int64) float64 {
		return (float64(used-room) + float64(need)) / float64(max(need, 1))
	}
	var cpuMiss float64
	exp, imp := m.cpuUsed()
	if exp == 0 && r.Resources.CPUReserveMilli <= 0 {
		cpuMiss = share(int64(imp), int64(r.Resources.CPU), int64(m.cpus()))
	} else {
		afterExp, afterImp := m.reserveAfter(r)
		afterMilli := combinedReserveMilli(afterExp, afterImp, m.CPURatio)
		needMilli := ReserveMilli(r.Resources, m.CPURatio)
		cpuMiss = float64(afterMilli-m.Room.CPU*1000) / float64(max(needMilli, 1))
	}
	miss := max(0,
		cpuMiss,
		share(m.Used.MemoryMiB, need.MemoryMiB, m.Room.MemoryMiB),
		share(m.Used.DiskGiB, need.DiskGiB, m.Room.DiskGiB))
	if maxVCPUs := MaxVCPUs(m.Room.CPU, m.CPURatio, m.MaxVCPUs); maxVCPUs > 0 {
		miss = max(miss, share(int64(m.Used.CPU), int64(need.CPU), int64(maxVCPUs)))
	}
	if m.MaxVMs > 0 {
		miss = max(miss, share(int64(m.vms()), 1, int64(m.MaxVMs)))
	}
	if i := slices.IndexFunc(m.Guests, func(g Guest) bool { return g.Platform == r.Platform }); i >= 0 && m.Guests[i].Max > 0 {
		miss = max(miss, share(int64(m.Count[r.Platform.OS]), 1, int64(m.Guests[i].Max)))
	}
	if r.GPU.Count > 0 {
		miss = max(miss, share(int64(m.totalUsedGPUs()), int64(r.GPU.Count), int64(m.totalGPUs(r.GPU.Class))))
	}
	return miss
}

// cpus is how many CPUs all guests together may have.
func (m *Machine) cpus() int { return int(float64(m.Room.CPU) * max(m.CPURatio, 1)) }

// Clone copies a machine so that plans can be tried on it.
func (m *Machine) Clone() *Machine {
	c := *m
	c.Count = make(map[api.OS]int, len(m.Count))
	for k, v := range m.Count {
		c.Count[k] = v
	}
	c.ImageDiskGiB = maps.Clone(m.ImageDiskGiB)
	c.UsedGPUs = maps.Clone(m.UsedGPUs)
	return &c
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
