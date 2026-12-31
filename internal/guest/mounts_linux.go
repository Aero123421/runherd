package guest

import (
	"bufio"
	"errors"
	"fmt"
	"io"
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

// nsID uniquely identifies a Linux mount namespace.
type nsID struct{ dev, ino uint64 }

var unescapeMount = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func readMounts(pid string) (mounts, error) {
	f, err := os.Open("/proc/" + pid + "/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseMounts(f)
}

func parseMounts(r io.Reader) (mounts, error) {
	var ms mounts
	lines := bufio.NewScanner(r)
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

func closeNamespaces(all []namespace) {
	for _, o := range all {
		if o.file != nil {
			_ = o.file.Close()
		}
	}
}

func statNS(fd int) (nsID, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nsID{}, err
	}
	return nsID{dev: st.Dev, ino: st.Ino}, nil
}

func otherNamespaces() ([]namespace, error) {
	ownFD, err := unix.Open("/proc/self/ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	own, err := statNS(ownFD)
	_ = unix.Close(ownFD)
	if err != nil {
		return nil, err
	}
	return otherNamespacesIn("/proc", own)
}

func otherNamespacesIn(procDir string, own nsID) ([]namespace, error) {
	processes, err := os.ReadDir(procDir)
	if err != nil {
		return nil, err
	}
	seen := map[nsID]bool{own: true}
	var all []namespace
	for _, p := range processes {
		pid, err := strconv.Atoi(p.Name())
		if err != nil || pid <= 0 {
			continue
		}
		id, ns, ok := openProcessNamespace(procDir, p.Name(), pid, seen)
		if !ok {
			continue
		}
		seen[id] = true
		all = append(all, ns)
	}
	return all, nil
}

// openProcessNamespace pins a process directory and pidfd so ns/mnt and
// mountinfo are read from the same mount namespace without PID-reuse TOCTOU.
func openProcessNamespace(procDir, pidName string, pid int, seen map[nsID]bool) (nsID, namespace, bool) {
	procFD, err := unix.Open(filepath.Join(procDir, pidName), unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nsID{}, namespace{}, false
	}
	defer unix.Close(procFD)

	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		if !errors.Is(err, unix.ENOSYS) {
			return nsID{}, namespace{}, false
		}
		pidfd = -1
	} else {
		defer unix.Close(pidfd)
	}

	nsFD, err := unix.Openat(procFD, "ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nsID{}, namespace{}, false
	}
	keepNS := false
	defer func() {
		if !keepNS {
			_ = unix.Close(nsFD)
		}
	}()
	id, err := statNS(nsFD)
	if err != nil || seen[id] {
		return nsID{}, namespace{}, false
	}

	miFD, err := unix.Openat(procFD, "mountinfo", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nsID{}, namespace{}, false
	}
	miFile := os.NewFile(uintptr(miFD), filepath.Join(procDir, pidName, "mountinfo"))
	ms, err := parseMounts(miFile)
	_ = miFile.Close()
	if err != nil || len(ms) == 0 {
		return nsID{}, namespace{}, false
	}

	// Re-check ns/mnt identity via the same pinned procFD and confirm the pidfd
	// still refers to a live process.
	nsFD2, err := unix.Openat(procFD, "ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nsID{}, namespace{}, false
	}
	id2, err2 := statNS(nsFD2)
	_ = unix.Close(nsFD2)
	if err2 != nil || id2 != id {
		return nsID{}, namespace{}, false
	}
	if pidfd >= 0 {
		if err := unix.PidfdSendSignal(pidfd, 0, nil, 0); err != nil && !errors.Is(err, unix.EPERM) {
			return nsID{}, namespace{}, false
		}
	}

	keepNS = true
	return id, namespace{file: os.NewFile(uintptr(nsFD), filepath.Join(procDir, pidName, "ns/mnt")), mounts: ms}, true
}

// inNamespace runs fn on a dedicated OS thread that has entered to.
// The thread is tainted by setns(CLONE_NEWNS) and ends with its goroutine.
func inNamespace(to namespace, fn func() error) error {
	result := make(chan error, 1)
	go func() {
		// This thread is not fit for anything else afterwards. It ends together with
		// the goroutine that stays locked to it.
		runtime.LockOSThread()
		if unix.Gettid() == os.Getpid() {
			// The main thread never ends, and /proc/self would show the container from now
			// on. While this goroutine keeps it, another one has to run on another thread.
			err := inNamespace(to, fn)
			runtime.UnlockOSThread()
			result <- err
			return
		}
		defer runtime.KeepAlive(to.file)
		// Threads share their root and working directory, and those that do cannot leave.
		if err := unix.Unshare(unix.CLONE_FS); err != nil {
			result <- fmt.Errorf("leave the other threads: %w", err)
			return
		}
		if err := unix.Setns(int(to.file.Fd()), unix.CLONE_NEWNS); err != nil {
			result <- fmt.Errorf("enter the container: %w", err)
			return
		}
		result <- fn()
	}()
	return <-result
}

// showMount makes what is mounted at source here appear at target in another
// namespace. Containers have copies of the mounts that existed when they were
// started, and do not learn of later ones by themselves.
func showMount(source string, to namespace, target string) error {
	tree, err := unix.OpenTree(unix.AT_FDCWD, source, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("copy the mount: %w", err)
	}
	return moveTreeToNamespace(tree, to, target)
}

// showMountFD makes the mount pinned by sourceFD appear at target in another
// namespace without re-resolving source by path.
func showMountFD(sourceFD int, to namespace, target string) error {
	tree, err := unix.OpenTree(sourceFD, "", unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_EMPTY_PATH)
	if err != nil {
		return fmt.Errorf("copy the mount: %w", err)
	}
	return moveTreeToNamespace(tree, to, target)
}

func moveTreeToNamespace(tree int, to namespace, target string) error {
	defer unix.Close(tree)
	return inNamespace(to, func() error {
		targetFD, err := unix.Openat2(unix.AT_FDCWD, target, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
		})
		if err != nil {
			return fmt.Errorf("open target: %w", err)
		}
		defer unix.Close(targetFD)
		if err := unix.MoveMount(tree, "", targetFD, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
			return fmt.Errorf("mount: %w", err)
		}
		return nil
	})
}

func unshowMount(to namespace, target string) error {
	return inNamespace(to, func() error {
		return unix.Unmount(target, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
	})
}

type mountedInNamespace struct {
	ns     namespace
	target string
}

// propagateMounts shows a mount at every matching path across others. If any
// mount fails, previously mounted entries are rolled back in reverse order.
// Callers must keep all namespace files open until propagateMounts returns.
func propagateMounts(others []namespace, covered place, show func(namespace, string) error, unshow func(namespace, string) error) error {
	var done []mountedInNamespace
	for _, o := range others {
		for _, inside := range o.mounts.paths(covered) {
			if err := show(o, inside); err != nil {
				err = fmt.Errorf("show the volume in a container: %w", err)
				for i := len(done) - 1; i >= 0; i-- {
					if undoErr := unshow(done[i].ns, done[i].target); undoErr != nil {
						err = errors.Join(err, fmt.Errorf("undo the volume in a container: %w", undoErr))
					}
				}
				return err
			}
			done = append(done, mountedInNamespace{ns: o, target: inside})
		}
	}
	return nil
}
