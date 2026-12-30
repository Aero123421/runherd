package guest

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// mount is a line of a mountinfo file, see proc_pid_mountinfo(5).
type mount struct {
	dev  string // major:minor of the file system
	root string // the directory of the file system that is mounted
	dir  string // where
	kind string // ext4, overlay, …
}

// mounts are all mounts of a process, later ones on top of earlier ones.
type mounts []mount

// place names a directory independently of where its file system is mounted.
type place struct{ dev, path string }

var unescapeMount = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func readMounts(pid string) (mounts, error) {
	f, err := os.Open("/proc/" + pid + "/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ms mounts
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		left, right, _ := strings.Cut(lines.Text(), " - ")
		l, r := strings.Fields(left), strings.Fields(right)
		if len(l) < 6 || len(r) < 1 {
			return nil, fmt.Errorf("cannot understand the mount %q", lines.Text())
		}
		ms = append(ms, mount{dev: l[2], root: unescapeMount.Replace(l[3]), dir: unescapeMount.Replace(l[4]), kind: r[0]})
	}
	return ms, lines.Err()
}

// below returns what follows dir in path, and whether path is dir or in it.
func below(dir, path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, strings.TrimSuffix(dir, "/"))
	return rest, ok && (rest == "" || rest[0] == '/')
}

// at finds the place that is visible at path.
func (ms mounts) at(path string) (place, bool) {
	for i := len(ms) - 1; i >= 0; i-- {
		if rest, ok := below(ms[i].dir, path); ok {
			return place{ms[i].dev, filepath.Join(ms[i].root, rest)}, true
		}
	}
	return place{}, false
}

// has reports whether something is mounted exactly at dir.
func (ms mounts) has(dir string) bool {
	return slices.ContainsFunc(ms, func(m mount) bool { return m.dir == dir })
}

// paths returns every path at which a place is visible.
func (ms mounts) paths(p place) []string {
	var found []string
	for _, m := range ms {
		if rest, ok := below(m.root, p.path); ok && m.dev == p.dev {
			path := filepath.Join(m.dir, rest)
			if seen, _ := ms.at(path); seen == p {
				found = append(found, path)
			}
		}
	}
	return found
}

// namespace is another set of mounts than ours. Containers have one each, and so
// have some services of the system.
type namespace struct {
	file   *os.File // exists for as long as it is open, whichever processes end
	mounts mounts
}

func otherNamespaces() ([]namespace, error) {
	own, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		return nil, err
	}
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{own: true}
	var all []namespace
	for _, p := range processes {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		path := "/proc/" + p.Name() + "/ns/mnt"
		id, err := os.Readlink(path)
		if err != nil || seen[id] {
			continue
		}
		// A process may end at any time. Then another one of the same namespace will do.
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		ms, err := readMounts(p.Name())
		if err != nil || len(ms) == 0 {
			f.Close()
			continue
		}
		seen[id] = true
		all = append(all, namespace{f, ms})
	}
	return all, nil
}

// showMount makes what is mounted at source here appear at target in another
// namespace. Containers have copies of the mounts that existed when they were
// started, and do not learn of later ones by themselves.
func showMount(source string, to namespace, target string) error {
	result := make(chan error)
	go func() {
		// This thread is not fit for anything else afterwards. It ends together with
		// the goroutine that stays locked to it.
		runtime.LockOSThread()
		if unix.Gettid() == os.Getpid() {
			// The main thread never ends, and /proc/self would show the container from now
			// on. While this goroutine keeps it, another one has to run on another thread.
			err := showMount(source, to, target)
			runtime.UnlockOSThread()
			result <- err
			return
		}
		result <- func() error {
			tree, err := unix.OpenTree(unix.AT_FDCWD, source, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
			if err != nil {
				return fmt.Errorf("copy the mount: %w", err)
			}
			defer unix.Close(tree)
			// Threads share their root and working directory, and those that do cannot leave.
			if err := unix.Unshare(unix.CLONE_FS); err != nil {
				return fmt.Errorf("leave the other threads: %w", err)
			}
			if err := unix.Setns(int(to.file.Fd()), unix.CLONE_NEWNS); err != nil {
				return fmt.Errorf("enter the container: %w", err)
			}
			if err := unix.MoveMount(tree, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
				return fmt.Errorf("mount: %w", err)
			}
			return nil
		}()
	}()
	return <-result
}
