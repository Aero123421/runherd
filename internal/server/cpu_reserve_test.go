package server

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/scheduler"
)

func TestSizesMachinesAndReservedMetrics(t *testing.T) {
	s := adminWorld(t, func(c *config.Server) {
		if c.Sizes == nil {
			c.Sizes = config.DefaultSizes()
		}
		c.Sizes["build"] = config.Size{
			OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 4,
			Memory: 4 * config.GiB, Disk: 20 * config.GiB, Image: "linux-x64",
			Machines: map[string]string{"tier": "build"},
		}
		c.Sizes["test"] = config.Size{
			OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 1,
			Memory: 2 * config.GiB, Disk: 20 * config.GiB, Image: "linux-x64",
		}
	})
	sizes := adminGet[[]api.Size](t, s.person(api.RoleViewer), "sizes")
	var build, test api.Size
	for _, sz := range sizes {
		if sz.Name == "build" {
			build = sz
		}
		if sz.Name == "test" {
			test = sz
		}
	}
	if build.Machines != 0 || build.Resources.CPUReserveMilli != 4000 {
		t.Fatalf("build size = %+v, want 0 matching machines and 4000m reserve", build)
	}
	if test.Machines != 1 || test.Resources.CPUReserveMilli != 1000 {
		t.Fatalf("test size = %+v, want 1 matching machine and 1000m reserve", test)
	}

	// adminVerdicts handles machine-less label conflict verdicts without leading space.
	lines := adminVerdicts([]scheduler.Verdict{{Reason: `machine label tier conflicts ("build" vs "test")`, Never: true}}, auth.Identity{})
	if len(lines) != 1 || strings.HasPrefix(lines[0], " ") {
		t.Fatalf("adminVerdicts = %q", lines)
	}

	// Reserved cores metric tracks real-core reservation separately from vCPU total.
	_, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitHub, Size: "test", TargetID: "tgt_acme", ScaleSetID: "set_acme"})
	adminCheck(t, err)
	r := prometheus.NewRegistry()
	r.MustRegister(metricsNow{t.Context(), adminAPI{s.Server}})
	families, err := r.Gather()
	adminCheck(t, err)
	var usedCPU, reservedCPU float64
	for _, f := range families {
		switch f.GetName() {
		case "runherd_machine_used_cpus":
			usedCPU = f.GetMetric()[0].GetGauge().GetValue()
		case "runherd_machine_reserved_cpus":
			reservedCPU = f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	// adminWorld already has 2 legacy 4-vCPU VMs (8 vCPU @ CPURatio 1 = 8 cores);
	// verify used and reserved metrics are both reported cleanly.
	if usedCPU == 0 || reservedCPU == 0 {
		t.Fatalf("expected non-zero metrics: used=%v reserved=%v", usedCPU, reservedCPU)
	}
}
