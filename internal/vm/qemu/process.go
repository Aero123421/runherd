//go:build linux

package qemu

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// userBase is added to a VM's number to get the user and the group of its QEMU.
// Distributions, systemd and directory services stay far below.
const userBase = 2_100_000_000

// owner returns the number of the VM that a process belongs to, or 0. The largest
// private network has room for 1<<24 guests.
func owner(pid int) int {
	text, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	_, after, _ := strings.Cut(string(text), "\nUid:\t")
	uid, _, _ := strings.Cut(after, "\t")
	n, _ := strconv.Atoi(uid)
	if n -= userBase; n < 0 || n >= 1<<24 {
		return 0
	}
	return n
}

// survivors finds the QEMU processes on this machine by the numbers of their VMs.
func survivors() (map[int]*os.Process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	found := map[int]*os.Process{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if n := owner(pid); n > 0 {
			// Whoever has the ID now is checked again. From then on, the handle in
			// p stands for this process and no later one with the same ID.
			if p, err := os.FindProcess(pid); err == nil && owner(pid) == n {
				found[n] = p
			}
		}
	}
	return found, nil
}

// ended reports whether a process has ended.
func ended(p *os.Process) bool {
	n := 0
	err := p.WithHandle(func(pidfd uintptr) {
		n, _ = unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
	})
	return err != nil || n > 0
}

// prioritize gives all threads of the processes the lowest priority for CPU and
// disk, or the normal one. Threads that they start later inherit it.
func prioritize(pids []int, low bool) error {
	policy, io := unix.SCHED_NORMAL, 0
	if low {
		policy, io = unix.SCHED_IDLE, 3<<13 // see ioprio_set(2)
	}
	var problems []error
	set := func(thread int) {
		err := unix.SchedSetAttr(thread, &unix.SchedAttr{Policy: uint32(policy)}, 0)
		if err == nil {
			if _, _, e := unix.Syscall(unix.SYS_IOPRIO_SET, 1, uintptr(thread), uintptr(io)); e != 0 {
				err = e
			}
		}
		if err != nil && !errors.Is(err, unix.ESRCH) { // it has ended
			problems = append(problems, fmt.Errorf("cannot change the priority of thread %d: %w", thread, err))
		}
	}
	// Linux before 6.4 has separate processes for the network of VMs, which are
	// named after the ID of the owner.
	network := map[string]bool{}
	for _, pid := range pids {
		network["vhost-"+strconv.Itoa(pid)] = true
		for range 2 { // again for threads that have started meanwhile
			threads, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
			for _, t := range threads {
				if thread, err := strconv.Atoi(t.Name()); err == nil {
					set(thread)
				}
			}
		}
	}
	names, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, file := range names {
		name, _ := os.ReadFile(file)
		if network[strings.TrimSpace(string(name))] {
			if thread, err := strconv.Atoi(filepath.Base(filepath.Dir(file))); err == nil {
				set(thread)
			}
		}
	}
	return errors.Join(problems...)
}

// trim removes the beginning of a file that others append to, once it is large.
func trim(path string) error {
	const most, keep = 4 << 20, 1 << 20
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil || st.Blocks*512 <= most {
		return err
	}
	block := int64(st.Blksize) // its type depends on the architecture
	cut := (st.Size - keep) / block * block
	if cut <= 0 || unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_COLLAPSE_RANGE, 0, cut) == nil {
		return nil
	}
	// Not every file system can do that. A hole takes up no space either.
	return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, cut)
}

// tail returns the last lines of a file for a message.
func tail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return err.Error()
	}
	defer f.Close()
	const most = 1000
	if st, err := f.Stat(); err == nil && st.Size() > most {
		_, _ = f.Seek(-most, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, most))
	return strings.TrimSpace(string(b))
}
