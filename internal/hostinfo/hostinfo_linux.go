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
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func cpus() int {
	n := runtime.NumCPU()
	if limit, ok := cgroupV2CPULimitForMounts("/proc/self/cgroup", cgroupV2Mounts("/proc/self/mountinfo")); ok && limit < n {
		return limit
	}
	return n
}

func memory() (int64, error) {
	total, err := memTotal("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	if limit, ok := cgroupV2MemoryLimitForMounts("/proc/self/cgroup", cgroupV2Mounts("/proc/self/mountinfo")); ok && limit < total {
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

type cgroupV2Mount struct {
	root  string // mount root field (pre[3]), cleaned POSIX path starting with "/"
	point string // unescaped mount point field (pre[4])
}

type cgroupV2Candidate struct {
	dir  string
	root string
}

// cgroupV2Mounts lists all cgroup2 mounts from mountinfo, preserving mount root.
func cgroupV2Mounts(mountinfo string) []cgroupV2Mount {
	b, err := os.ReadFile(mountinfo)
	if err != nil {
		return []cgroupV2Mount{{root: "/", point: "/sys/fs/cgroup"}}
	}
	var out []cgroupV2Mount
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
			out = append(out, cgroupV2Mount{
				root:  path.Clean("/" + mountUnescape.Replace(pre[3])),
				point: filepath.Clean(mountUnescape.Replace(pre[4])),
			})
		}
	}
	if len(out) == 0 {
		return []cgroupV2Mount{{root: "/", point: "/sys/fs/cgroup"}}
	}
	return out
}

// cgroupV2Root finds where cgroup2 is mounted, falling back to /sys/fs/cgroup.
func cgroupV2Root(mountinfo string) string {
	return cgroupV2Mounts(mountinfo)[0].point
}

func joinCgroupV2(root, rel string) string {
	clean := path.Clean("/" + rel)
	if clean == "/" {
		return filepath.Clean(root)
	}
	return filepath.Join(filepath.Clean(root), filepath.FromSlash(clean[1:]))
}

func cgroupV2Path(procCgroup string) (string, bool) {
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
		return path.Clean("/" + rel), true
	}
	return "", false
}

// cgroupV2Dir resolves this process's cgroup v2 directory beneath root.
func cgroupV2Dir(procCgroup, root string) (string, bool) {
	cgPath, ok := cgroupV2Path(procCgroup)
	if !ok {
		return "", false
	}
	return joinCgroupV2(root, cgPath), true
}

func cgroupV2Candidates(procCgroup string, mounts []cgroupV2Mount) []cgroupV2Candidate {
	cgPath, ok := cgroupV2Path(procCgroup)
	if !ok {
		return nil
	}
	type ranked struct {
		cand    cgroupV2Candidate
		rootLen int
	}
	var matched, fallback []ranked
	for _, m := range mounts {
		mRoot := path.Clean("/" + m.root)
		point := filepath.Clean(m.point)
		switch {
		case mRoot == "/":
			matched = append(matched, ranked{
				cand:    cgroupV2Candidate{dir: joinCgroupV2(point, cgPath), root: point},
				rootLen: 1,
			})
		case cgPath == mRoot || strings.HasPrefix(cgPath, mRoot+"/"):
			sub := strings.TrimPrefix(cgPath, mRoot)
			matched = append(matched, ranked{
				cand:    cgroupV2Candidate{dir: joinCgroupV2(point, sub), root: point},
				rootLen: len(mRoot),
			})
		default:
			// Private cgroup namespaces report /proc/self/cgroup relative to the
			// namespace root while mountinfo shows the host-side mount root.
			fallback = append(fallback, ranked{
				cand:    cgroupV2Candidate{dir: joinCgroupV2(point, cgPath), root: point},
				rootLen: len(mRoot),
			})
		}
	}
	// Prefer mounts covering more ancestors (e.g. "/" over a subtree bind mount).
	slices.SortStableFunc(matched, func(a, b ranked) int {
		return a.rootLen - b.rootLen
	})
	out := make([]cgroupV2Candidate, 0, len(matched)+len(fallback))
	for _, r := range matched {
		out = append(out, r.cand)
	}
	for _, r := range fallback {
		out = append(out, r.cand)
	}
	return out
}

func resolveCgroupV2(procCgroup string, mounts []cgroupV2Mount) (dir, root string, ok bool) {
	for _, c := range cgroupV2Candidates(procCgroup, mounts) {
		if st, err := os.Stat(c.dir); err == nil && st.IsDir() {
			return c.dir, c.root, true
		}
	}
	return "", "", false
}

// walkCgroupV2Dir visits dir and each ancestor up to and including root.
func walkCgroupV2Dir(dir, root string, fn func(dir string)) {
	root = filepath.Clean(root)
	dir = filepath.Clean(dir)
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

func cgroupV2MemoryLimitForMounts(procCgroup string, mounts []cgroupV2Mount) (int64, bool) {
	dir, root, ok := resolveCgroupV2(procCgroup, mounts)
	if !ok {
		return 0, false
	}
	return memoryLimitIn(dir, root)
}

func cgroupV2MemoryLimit(procCgroup, root string) (int64, bool) {
	dir, ok := cgroupV2Dir(procCgroup, root)
	if !ok {
		return 0, false
	}
	return memoryLimitIn(dir, root)
}

func memoryLimitIn(dir, root string) (int64, bool) {
	var best int64
	found := false
	walkCgroupV2Dir(dir, root, func(dir string) {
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

func cgroupV2CPULimitForMounts(procCgroup string, mounts []cgroupV2Mount) (int, bool) {
	dir, root, ok := resolveCgroupV2(procCgroup, mounts)
	if !ok {
		return 0, false
	}
	return cpuLimitIn(dir, root)
}

func cgroupV2CPULimit(procCgroup, root string) (int, bool) {
	dir, ok := cgroupV2Dir(procCgroup, root)
	if !ok {
		return 0, false
	}
	return cpuLimitIn(dir, root)
}

func cpuLimitIn(dir, root string) (int, bool) {
	var best int64
	found := false
	walkCgroupV2Dir(dir, root, func(dir string) {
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
