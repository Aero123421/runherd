package scheduler

import (
	"testing"
	"time"

	"runherd/internal/api"
)

var (
	linux = api.Platform{OS: api.Linux, Arch: api.X64}
	mac   = api.Platform{OS: api.MacOS, Arch: api.ARM64}
	now   = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

func machine(id string, cpu int, memGiB int64, edit ...func(*Machine)) *Machine {
	m := &Machine{
		ID: id, Name: id, Accepting: true, CPURatio: 2,
		Guests: []Guest{{Platform: linux}},
		Room:   api.Resources{CPU: cpu, MemoryMiB: memGiB * 1024, DiskGiB: 1000},
		Images: []string{"linux-x64"},
	}
	for _, e := range edit {
		e(m)
	}
	return m
}

func vm(cpu int, memGiB int64) Request {
	return Request{Platform: linux, Resources: api.Resources{CPU: cpu, MemoryMiB: memGiB * 1024, DiskGiB: 64}, Image: "linux-x64"}
}

func TestPick(t *testing.T) {
	busy := func(cpu int) func(*Machine) { return func(m *Machine) { m.Used.CPU = cpu } }
	tests := []struct {
		name     string
		machines []*Machine
		req      Request
		prefer   []string
		want     string
	}{
		{"least loaded", []*Machine{machine("a", 8, 64, busy(6)), machine("b", 8, 64)}, vm(4, 8), nil, "b"},
		{"relative load", []*Machine{machine("a", 8, 64), machine("b", 32, 64, busy(4))}, vm(4, 8), nil, "b"},
		{"cache decides between equals", []*Machine{machine("a", 8, 64), machine("b", 8, 64)}, vm(4, 8), []string{"b"}, "b"},
		{"cache does not beat a free machine", []*Machine{machine("a", 8, 64), machine("b", 8, 64, busy(8))}, vm(4, 8), []string{"b"}, "a"},
		{"cpus are shared", []*Machine{machine("a", 4, 64, busy(4))}, vm(4, 8), nil, "a"},
		{"but not without end", []*Machine{machine("a", 4, 64, busy(8))}, vm(4, 8), nil, ""},
		{"memory is not shared", []*Machine{machine("a", 64, 15, func(m *Machine) { m.Used.MemoryMiB = 8 * 1024 })}, vm(4, 8), nil, ""},
		{"wrong platform", []*Machine{machine("a", 8, 64)}, Request{Platform: mac}, nil, ""},
		{"owner is busy", []*Machine{machine("a", 8, 64, func(m *Machine) { m.Accepting = false })}, vm(4, 8), nil, ""},
		{"resting", []*Machine{machine("a", 8, 64, func(m *Machine) { m.RestUntil = now.Add(time.Second) })}, vm(4, 8), nil, ""},
		{"image is missing", []*Machine{machine("a", 8, 64, func(m *Machine) { m.Images = nil })}, vm(4, 8), nil, ""},
		{"one VM only", []*Machine{machine("a", 8, 64, func(m *Machine) { m.MaxVMs, m.Count = 1, map[api.OS]int{api.MacOS: 1} })}, vm(4, 8), nil, ""},
		{"none", nil, vm(4, 8), nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, verdicts := Pick(now, tt.machines, tt.req, tt.prefer...)
			got := ""
			if m != nil {
				got = m.ID
			}
			if got != tt.want {
				t.Errorf("Pick = %q, want %q (%v)", got, tt.want, verdicts)
			}
			if m == nil && len(verdicts) != len(tt.machines) {
				t.Errorf("%d verdicts for %d machines", len(verdicts), len(tt.machines))
			}
		})
	}
}

func TestLabels(t *testing.T) {
	r := vm(1, 1)
	r.Labels = map[string]string{"team": "web"}
	a := machine("a", 8, 64)
	b := machine("b", 8, 64, func(m *Machine) { m.Labels = map[string]string{"team": "web", "x": "y"} })
	if m, _ := Pick(now, []*Machine{a, b}, r); m != b {
		t.Errorf("Pick = %v", m)
	}
}

func TestFit(t *testing.T) {
	a := machine("a", 8, 32) // 16 shared CPUs, 32 GiB
	if n := Fit(now, []*Machine{a}, vm(4, 8), 10); n != 4 {
		t.Errorf("Fit = %d, want 4", n)
	}
	if n := Fit(now, []*Machine{a, a.Clone()}, vm(4, 8), 5); n != 5 {
		t.Errorf("Fit = %d, want the limit", n)
	}
	m := machine("m", 8, 64, func(m *Machine) { m.Guests = []Guest{{Platform: mac, Max: 2}} })
	if n := Fit(now, []*Machine{m}, Request{Platform: mac, Resources: api.Resources{CPU: 1}}, 10); n != 2 {
		t.Errorf("macOS: Fit = %d, want 2", n)
	}
	if a.Used.CPU != 0 || m.Count[api.MacOS] != 0 {
		t.Error("Fit changed its input")
	}
}

func TestHold(t *testing.T) {
	used := func(cpu int, memGiB int64) func(*Machine) {
		return func(m *Machine) { m.CPURatio, m.Used = 1, api.Resources{CPU: cpu, MemoryMiB: memGiB * 1024} }
	}
	tests := []struct {
		name     string
		machines []*Machine
		want     string
	}{
		{"least is missing", []*Machine{machine("a", 16, 64, used(14, 8)), machine("b", 16, 64, used(10, 8))}, "b"},
		{"memory counts too", []*Machine{machine("a", 16, 64, used(8, 63)), machine("b", 16, 64, used(12, 8))}, "b"},
		{"always the same one", []*Machine{machine("b", 16, 64, used(12, 8)), machine("a", 16, 64, used(12, 8))}, "a"},
		{"one that is too small", []*Machine{machine("a", 4, 64, used(1, 8)), machine("b", 16, 64, used(16, 64))}, "b"},
		{"one that takes no jobs", []*Machine{machine("a", 16, 64, used(12, 8), func(m *Machine) { m.Accepting = false })}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ""
			if m := Hold(now, tt.machines, vm(8, 16)); m != nil {
				got = m.ID
			}
			if got != tt.want {
				t.Errorf("Hold = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImpossible(t *testing.T) {
	small := machine("small", 4, 8)
	if bad, why := Impossible(now, []*Machine{small}, vm(8, 32)); !bad || why[0].Reason != "has 4 CPUs, 8 needed" {
		t.Errorf("too big: %v, %v", bad, why)
	}
	small.Used.CPU = 8
	if bad, _ := Impossible(now, []*Machine{small}, vm(4, 8)); bad {
		t.Error("a full machine is not a reason to give up")
	}
	if bad, _ := Impossible(now, nil, vm(1, 1)); !bad {
		t.Error("without machines nothing is possible")
	}
}
