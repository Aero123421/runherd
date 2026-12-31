package hostinfo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestCgroupV2Limits(t *testing.T) {
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("nested ancestor limits", func(t *testing.T) {
		root := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		write(proc, "0::/system.slice/app.service\n")
		write(filepath.Join(root, "memory.max"), "max\n")
		write(filepath.Join(root, "system.slice", "memory.max"), "4294967296\n") // 4 GiB
		write(filepath.Join(root, "system.slice", "app.service", "memory.max"), "max\n")
		write(filepath.Join(root, "system.slice", "cpu.max"), "400000 100000\n") // 4 CPUs
		write(filepath.Join(root, "system.slice", "app.service", "cpu.max"), "max 100000\n")

		mem, ok := cgroupV2MemoryLimit(proc, root)
		if !ok || mem != 4<<30 {
			t.Errorf("memory limit = %d, %v; want %d, true", mem, ok, int64(4<<30))
		}
		cpu, ok := cgroupV2CPULimit(proc, root)
		if !ok || cpu != 4 {
			t.Errorf("cpu limit = %d, %v; want 4, true", cpu, ok)
		}

		// A tighter child limit overrides a looser parent limit.
		write(filepath.Join(root, "system.slice", "app.service", "memory.max"), "2147483648\n") // 2 GiB
		write(filepath.Join(root, "system.slice", "app.service", "cpu.max"), "250000 100000\n") // 2.5 -> 2 CPUs
		mem, ok = cgroupV2MemoryLimit(proc, root)
		if !ok || mem != 2<<30 {
			t.Errorf("child memory limit = %d, %v; want %d, true", mem, ok, int64(2<<30))
		}
		cpu, ok = cgroupV2CPULimit(proc, root)
		if !ok || cpu != 2 {
			t.Errorf("child cpu limit = %d, %v; want 2, true", cpu, ok)
		}
	})

	t.Run("fractional cpu below one clamps to one", func(t *testing.T) {
		root := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		write(proc, "0::/\n")
		write(filepath.Join(root, "cpu.max"), "50000 100000\n")

		cpu, ok := cgroupV2CPULimit(proc, root)
		if !ok || cpu != 1 {
			t.Errorf("cpu limit = %d, %v; want 1, true", cpu, ok)
		}
	})

	t.Run("unlimited and invalid values ignored", func(t *testing.T) {
		root := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		write(proc, "0::/job\n")
		write(filepath.Join(root, "job", "memory.max"), "not-a-number\n")
		write(filepath.Join(root, "memory.max"), "0\n")
		write(filepath.Join(root, "job", "cpu.max"), "100000 0\n")
		write(filepath.Join(root, "cpu.max"), "max 100000\n")

		if mem, ok := cgroupV2MemoryLimit(proc, root); ok {
			t.Errorf("memory limit = %d, true; want false", mem)
		}
		if cpu, ok := cgroupV2CPULimit(proc, root); ok {
			t.Errorf("cpu limit = %d, true; want false", cpu)
		}
	})

	t.Run("v1-only cgroup and path traversal", func(t *testing.T) {
		root := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		write(proc, "1:name=systemd:/user.slice\n")
		if _, ok := cgroupV2Dir(proc, root); ok {
			t.Error("expected no cgroup v2 dir for v1-only file")
		}

		write(proc, "0::/../../escape\n")
		dir, ok := cgroupV2Dir(proc, root)
		want := filepath.Join(root, "escape")
		if !ok || dir != want {
			t.Errorf("dir = %q, %v; want %q, true", dir, ok, want)
		}
	})

	t.Run("hybrid mountinfo", func(t *testing.T) {
		mi := filepath.Join(t.TempDir(), "mountinfo")
		write(mi, "25 1 0:22 / /sys/fs/cgroup/systemd rw - cgroup cgroup rw\n"+
			"26 1 0:23 / /sys/fs/cgroup/unified\\040v2 rw - cgroup2 cgroup2 rw\n")
		if got := cgroupV2Root(mi); got != "/sys/fs/cgroup/unified v2" {
			t.Errorf("root = %q, want %q", got, "/sys/fs/cgroup/unified v2")
		}
	})

	t.Run("bind-mounted subtree uses mount root", func(t *testing.T) {
		mountPoint := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		mi := filepath.Join(t.TempDir(), "mountinfo")
		write(proc, "0::/system.slice/app.service\n")
		write(filepath.Join(mountPoint, "app.service", "memory.max"), "1073741824\n")
		write(filepath.Join(mountPoint, "cpu.max"), "300000 100000\n")
		write(mi, "26 1 0:23 /system.slice "+mountPoint+" rw - cgroup2 cgroup2 rw\n")

		mounts := cgroupV2Mounts(mi)
		mem, ok := cgroupV2MemoryLimitForMounts(proc, mounts)
		if !ok || mem != 1<<30 {
			t.Errorf("memory limit = %d, %v; want %d, true", mem, ok, int64(1<<30))
		}
		cpu, ok := cgroupV2CPULimitForMounts(proc, mounts)
		if !ok || cpu != 3 {
			t.Errorf("cpu limit = %d, %v; want 3, true", cpu, ok)
		}

		// Sibling prefix must not falsely match /system.slice.
		write(proc, "0::/system.slice2/app.service\n")
		if _, ok := cgroupV2MemoryLimitForMounts(proc, mounts); ok {
			t.Error("expected /system.slice2/app.service not to match /system.slice mount root")
		}
	})

	t.Run("multiple mounts skip unrelated and missing roots", func(t *testing.T) {
		unrelated := t.TempDir()
		missing := filepath.Join(t.TempDir(), "missing")
		full := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		mi := filepath.Join(t.TempDir(), "mountinfo")
		write(proc, "0::/system.slice/app.service\n")
		write(filepath.Join(full, "system.slice", "app.service", "memory.max"), "2147483648\n")
		write(filepath.Join(full, "system.slice", "cpu.max"), "200000 100000\n")
		// Trap file inside unrelated mount root must not be chosen over "/" match.
		write(filepath.Join(unrelated, "system.slice", "app.service", "memory.max"), "99999999999\n")
		write(mi,
			"25 1 0:23 /other "+unrelated+" rw - cgroup2 cgroup2 rw\n"+
				"26 1 0:23 /system.slice "+missing+" rw - cgroup2 cgroup2 rw\n"+
				"27 1 0:23 / "+full+" rw - cgroup2 cgroup2 rw\n")

		mounts := cgroupV2Mounts(mi)
		mem, ok := cgroupV2MemoryLimitForMounts(proc, mounts)
		if !ok || mem != 2<<30 {
			t.Errorf("memory limit = %d, %v; want %d, true", mem, ok, int64(2<<30))
		}
		cpu, ok := cgroupV2CPULimitForMounts(proc, mounts)
		if !ok || cpu != 2 {
			t.Errorf("cpu limit = %d, %v; want 2, true", cpu, ok)
		}
	})

	t.Run("private cgroup namespace fallback", func(t *testing.T) {
		nsMount := t.TempDir()
		proc := filepath.Join(t.TempDir(), "cgroup")
		mi := filepath.Join(t.TempDir(), "mountinfo")
		write(proc, "0::/worker\n")
		write(filepath.Join(nsMount, "worker", "memory.max"), "536870912\n")
		write(mi, "26 1 0:23 /docker/abc123 "+nsMount+" rw - cgroup2 cgroup2 rw\n")

		mem, ok := cgroupV2MemoryLimitForMounts(proc, cgroupV2Mounts(mi))
		if !ok || mem != 512<<20 {
			t.Errorf("memory limit = %d, %v; want %d, true", mem, ok, int64(512<<20))
		}
	})

	t.Run("room respects cgroup-capped info", func(t *testing.T) {
		capped := Info{CPUs: 2, MemoryMiB: 4 << 10}
		disk := Disk{Total: 500 * gib, Free: 125 * gib}
		got := Room(capped, config.Limits{CPU: 8, Memory: 16 * config.GiB}, disk)
		want := api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 192}
		if got != want {
			t.Errorf("Room = %+v, want %+v", got, want)
		}
	})
}
