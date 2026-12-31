package hostinfo

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func cpus() int {
	n := runtime.NumCPU()
	if limit, ok := cgroupV2CPULimit("/proc/self/cgroup", cgroupV2Root("/proc/self/mountinfo")); ok && limit < n {
		return limit
	}
	return n
}

func memory() (int64, error) {
	total, err := memTotal("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	if limit, ok := cgroupV2MemoryLimit("/proc/self/cgroup", cgroupV2Root("/proc/self/mountinfo")); ok && limit < total {
		return limit, nil
	}
	return total, nil
}

func memTotal(procMeminfo string) (int64, error) {
	f, err := os.Open(procMeminfo)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		var kib int64
		if n, _ := fmt.Sscanf(s.Text(), "MemTotal: %d kB", &kib); n == 1 {
			return kib << 10, nil
		}
	}
	return 0, errors.New("/proc/meminfo has no MemTotal")
}

var mountUnescape = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// cgroupV2Root finds where cgroup2 is mounted, falling back to /sys/fs/cgroup.
func cgroupV2Root(mountinfo string) string {
	b, err := os.ReadFile(mountinfo)
	if err != nil {
		return "/sys/fs/cgroup"
	}
	for line := range strings.Lines(string(b)) {
		before, after, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		post := strings.Fields(after)
		if len(post) < 1 || post[0] != "cgroup2" {
			continue
		}
		pre := strings.Fields(before)
		if len(pre) >= 5 {
			return mountUnescape.Replace(pre[4])
		}
	}
	return "/sys/fs/cgroup"
}

// cgroupV2Dir resolves this process's cgroup v2 directory beneath root.
func cgroupV2Dir(procCgroup, root string) (string, bool) {
	b, err := os.ReadFile(procCgroup)
	if err != nil {
		return "", false
	}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimRight(line, "\r\n")
		rel, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		clean := path.Clean("/" + rel)
		if clean == "/" {
			return filepath.Clean(root), true
		}
		return filepath.Join(filepath.Clean(root), filepath.FromSlash(clean[1:])), true
	}
	return "", false
}

// walkCgroupV2 visits dir and each ancestor up to and including root.
func walkCgroupV2(procCgroup, root string, fn func(dir string)) {
	root = filepath.Clean(root)
	dir, ok := cgroupV2Dir(procCgroup, root)
	if !ok {
		return
	}
	for {
		fn(dir)
		if dir == root {
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

func cgroupV2MemoryLimit(procCgroup, root string) (int64, bool) {
	var best int64
	found := false
	walkCgroupV2(procCgroup, root, func(dir string) {
		b, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			return
		}
		s := strings.TrimSpace(string(b))
		if s == "" || s == "max" {
			return
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			return
		}
		if !found || n < best {
			best, found = n, true
		}
	})
	return best, found
}

func cgroupV2CPULimit(procCgroup, root string) (int, bool) {
	var best int64
	found := false
	walkCgroupV2(procCgroup, root, func(dir string) {
		b, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if err != nil {
			return
		}
		fields := strings.Fields(string(b))
		if len(fields) != 2 || fields[0] == "max" {
			return
		}
		quota, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || quota <= 0 {
			return
		}
		period, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || period <= 0 {
			return
		}
		cpus := max(quota/period, 1)
		if !found || cpus < best {
			best, found = cpus, true
		}
	})
	if !found {
		return 0, false
	}
	if best > int64(math.MaxInt) {
		return math.MaxInt, true
	}
	return int(best), true
}

func space(dir string) (Disk, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Disk{}, &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	return Disk{Total: int64(st.Blocks) * st.Frsize, Free: int64(st.Bavail) * st.Frsize}, nil
}

func osVersion() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "Linux"
	}
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return "Linux"
}
