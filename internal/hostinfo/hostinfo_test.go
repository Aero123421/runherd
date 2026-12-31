package hostinfo

import (
	"path/filepath"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestRead(t *testing.T) {
	i, err := Read()
	if err != nil || i.Hostname == "" || i.OSVersion == "" || i.CPUs < 1 || i.MemoryMiB < 256 {
		t.Errorf("got %+v, %v", i, err)
	}
	d, err := Space(filepath.Join(t.TempDir(), "not", "there", "yet"))
	if err != nil || d.Total <= 0 || d.Free <= 0 || d.Free > d.Total {
		t.Errorf("disk: %+v, %v", d, err)
	}
}

func TestRoom(t *testing.T) {
	pc := Info{CPUs: 8, MemoryMiB: 16 << 10}
	disk := Disk{Total: 500 * gib, Free: 125 * gib}
	for name, tt := range map[string]struct {
		info   Info
		limits config.Limits
		disk   Disk
		want   api.Resources
	}{
		"a PC":           {pc, config.Limits{}, disk, api.Resources{CPU: 8, MemoryMiB: 13 << 10, DiskGiB: 192}},
		"a big server":   {Info{CPUs: 96, MemoryMiB: 512 << 10}, config.Limits{}, disk, api.Resources{CPU: 96, MemoryMiB: 496 << 10, DiskGiB: 192}},
		"limits":         {pc, config.Limits{CPU: 4, Memory: 8 * config.GiB, Disk: 100 * config.GiB}, disk, api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 100}},
		"too high":       {pc, config.Limits{CPU: 40, Memory: 800 * config.GiB}, disk, api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 192}},
		"a tiny machine": {Info{CPUs: 1, MemoryMiB: 1 << 10}, config.Limits{}, Disk{Total: 10 * gib}, api.Resources{CPU: 1}},
	} {
		if got := Room(tt.info, tt.limits, tt.disk); got != tt.want {
			t.Errorf("%s: %+v, want %+v", name, got, tt.want)
		}
	}
	if LowDisk(disk) || !LowDisk(Disk{Total: 500 * gib, Free: 24 * gib}) {
		t.Error("low disk space is judged wrongly")
	}
}
