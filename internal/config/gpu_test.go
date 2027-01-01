package config

import (
	"runtime"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestServerGPUValidation(t *testing.T) {
	base := func(s Size) Server {
		return Server{
			DataDir: t.TempDir(),
			Sizes: map[string]Size{
				"gpu-box": s,
			},
		}
	}

	validCases := []Size{
		{OS: api.Linux, Arch: api.X64, CPU: 8, Memory: 16 * GiB, Disk: 64 * GiB, GPU: GPUSize{Count: 1, Class: "rtx-4090"}},
		{OS: api.Linux, Arch: api.X64, CPU: 8, Memory: 16 * GiB, Disk: 64 * GiB, GPU: GPUSize{Count: 1}},
		{OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 64 * GiB},
	}
	for _, s := range validCases {
		cfg := base(s)
		if err := cfg.Finish(); err != nil {
			t.Errorf("expected valid size %+v, got %v", s, err)
		}
	}

	invalidCases := []struct {
		name string
		cfg  Server
		want string
	}{
		{
			name: "negative count",
			cfg:  base(Size{OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 64 * GiB, GPU: GPUSize{Count: -1}}),
			want: "must not be negative",
		},
		{
			name: "count greater than 1",
			cfg:  base(Size{OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 64 * GiB, GPU: GPUSize{Count: 2}}),
			want: "only 0 or 1 GPU per VM is supported",
		},
		{
			name: "class without count",
			cfg:  base(Size{OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 64 * GiB, GPU: GPUSize{Class: "rtx-4090"}}),
			want: "requires gpu.count",
		},
		{
			name: "invalid class",
			cfg:  base(Size{OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 64 * GiB, GPU: GPUSize{Count: 1, Class: "RTX 4090"}}),
			want: "lower case letters",
		},
		{
			name: "non-linux gpu size",
			cfg:  base(Size{OS: api.Windows, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 100 * GiB, GPU: GPUSize{Count: 1}}),
			want: "only supported for Linux VMs",
		},
		{
			name: "warm gpu size",
			cfg: Server{
				DataDir: t.TempDir(),
				Sizes: map[string]Size{
					"gpu-box": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * GiB, Disk: 64 * GiB, GPU: GPUSize{Count: 1, Class: "rtx-4090"}},
				},
				Warm: map[string]Warm{"gpu-box": {Count: 1}},
			},
			want: "GPU sizes cannot be kept warm",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Finish()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestAgentGPUValidation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("GPU passthrough validation expects Linux")
	}
	base := func(gpus ...GPU) Agent {
		return Agent{
			Name:    "gpu-host",
			DataDir: t.TempDir(),
			Mode:    "dedicated",
			GPUs:    gpus,
		}
	}

	ok := base(GPU{
		Class:        "rtx-4090",
		Devices:      []string{"0000:01:00.0", "0000:01:00.1"},
		VendorDevice: "10de:2684",
	})
	if err := ok.Finish(); err != nil {
		t.Fatalf("expected valid GPU config, got %v", err)
	}
	if ok.GPUs[0].ID != "0000-01-00.0" {
		t.Fatalf("default GPU ID = %q, want %q", ok.GPUs[0].ID, "0000-01-00.0")
	}

	eight := base(GPU{
		Class: "rtx-4090",
		Devices: []string{
			"0000:01:00.0", "0000:01:00.1", "0000:01:00.2", "0000:01:00.3",
			"0000:01:00.4", "0000:01:00.5", "0000:01:00.6", "0000:01:00.7",
		},
	})
	if err := eight.Finish(); err != nil {
		t.Fatalf("expected 8 PCI devices to be valid, got %v", err)
	}

	invalid := []struct {
		name string
		cfg  Agent
		want string
	}{
		{
			name: "shared mode rejected",
			cfg: Agent{
				Name: "gpu-host", DataDir: t.TempDir(), Mode: "shared",
				GPUs: []GPU{{Class: "rtx-4090", Devices: []string{"0000:01:00.0"}}},
			},
			want: "requires mode: dedicated",
		},
		{
			name: "multiple gpu groups rejected",
			cfg: base(
				GPU{Class: "rtx-4090", Devices: []string{"0000:01:00.0"}},
				GPU{Class: "rtx-4090", Devices: []string{"0000:02:00.0"}},
			),
			want: "only one dedicated GPU group per host is supported",
		},
		{
			name: "missing class",
			cfg:  base(GPU{Devices: []string{"0000:01:00.0"}}),
			want: "gpus[0].class",
		},
		{
			name: "invalid id",
			cfg:  base(GPU{ID: "GPU 0", Class: "rtx-4090", Devices: []string{"0000:01:00.0"}}),
			want: "gpus[0].id",
		},
		{
			name: "empty devices",
			cfg:  base(GPU{Class: "rtx-4090"}),
			want: "list at least one PCI BDF",
		},
		{
			name: "more than 8 devices",
			cfg: base(GPU{
				Class: "rtx-4090",
				Devices: []string{
					"0000:01:00.0", "0000:01:00.1", "0000:01:00.2", "0000:01:00.3",
					"0000:01:00.4", "0000:01:00.5", "0000:01:00.6", "0000:01:00.7",
					"0000:01:01.0",
				},
			}),
			want: "at most 8 PCI functions",
		},
		{
			name: "uppercase bdf",
			cfg:  base(GPU{Class: "rtx-4090", Devices: []string{"0000:0A:00.0"}}),
			want: "lower case PCI BDF",
		},
		{
			name: "duplicate bdf",
			cfg:  base(GPU{Class: "rtx-4090", Devices: []string{"0000:01:00.0", "0000:01:00.0"}}),
			want: "is listed twice",
		},
		{
			name: "bad vendor_device",
			cfg:  base(GPU{Class: "rtx-4090", Devices: []string{"0000:01:00.0"}, VendorDevice: "10DE:2684"}),
			want: "vendor_device",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Finish()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}
