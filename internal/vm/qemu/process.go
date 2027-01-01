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
	"syscall"

	"golang.org/x/sys/unix"
)

// userBase is added to a VM's number to get the user and the group of its QEMU.
// Distributions, systemd and directory services stay far below.
const userBase = 2_100_000_000

// maxVMNumber is the highest VM number that recovery maps back to a VM UID.
// Every RFC 1918 network fits below this limit (10.0.0.0/8 allows 1<<24 - 3 guests).
const maxVMNumber = (1 << 24) - 1

type processState int

const (
	processRunning processState = iota
	processGone
	processUnknown
)

type procIdent struct {
	pid       int
	number    int
	startTime uint64
}

type survivor struct {
	ident  procIdent
	proc   *os.Process
	extras []*survivor
	files  []string
	fdErr  error
}

func (s *survivor) release() {
	if s == nil {
		return
	}
	if s.proc != nil {
		_ = s.proc.Release()
	}
	for _, extra := range s.extras {
		extra.release()
	}
}

func (s *survivor) extraProcs() []adoptedExtra {
	if len(s.extras) == 0 {
		return nil
	}
	out := make([]adoptedExtra, 0, len(s.extras))
	for _, extra := range s.extras {
		out = append(out, adoptedExtra{proc: extra.proc, ident: extra.ident})
	}
	return out
}

func (s *survivor) usesDir(dir string) bool {
	if s == nil || dir == "" {
		return false
	}
	prefix := filepath.Clean(dir) + string(os.PathSeparator)
	for _, f := range s.files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	for _, extra := range s.extras {
		if extra.usesDir(dir) {
			return true
		}
	}
	return false
}

func (s *survivor) hasUnknownFiles() bool {
	if s == nil {
		return false
	}
	if s.fdErr != nil {
		return true
	}
	for _, extra := range s.extras {
		if extra.hasUnknownFiles() {
			return true
		}
	}
	return false
}

func (s *survivor) vmDirID(vmDir string) string {
	if s == nil || vmDir == "" {
		return ""
	}
	prefix := filepath.Clean(vmDir) + string(os.PathSeparator)
	found := ""
	check := func(files []string) bool {
		for _, f := range files {
			if !strings.HasPrefix(f, prefix) {
				continue
			}
			rel := strings.TrimPrefix(f, prefix)
			id, _, ok := strings.Cut(rel, string(os.PathSeparator))
			if !ok || valid(id) != nil {
				continue
			}
			if found == "" {
				found = id
			} else if found != id {
				found = ""
				return false
			}
		}
		return true
	}
	if !check(s.files) {
		return ""
	}
	for _, extra := range s.extras {
		if !check(extra.files) {
			return ""
		}
	}
	return found
}

func releaseAll(found map[int]*survivor) {
	for _, s := range found {
		s.release()
	}
}

func isProcGoneErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// ownerFromProc returns the VM number that a process belongs to, or 0 for non-VM
// processes. I/O and parse errors are returned so recovery never skips a process
// it could not inspect.
func ownerFromProc(procDir string, pid int) (int, error) {
	text, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, err
	}
	_, after, ok := strings.Cut(string(text), "\nUid:\t")
	if !ok {
		return 0, fmt.Errorf("missing Uid field in status for process %d", pid)
	}
	uid, _, _ := strings.Cut(after, "\t")
	uid, _, _ = strings.Cut(uid, "\n")
	n, err := strconv.Atoi(uid)
	if err != nil {
		return 0, fmt.Errorf("invalid Uid %q for process %d: %w", uid, pid, err)
	}
	if n -= userBase; n <= 0 || n > maxVMNumber {
		return 0, nil
	}
	return n, nil
}

// procStat returns the single-character state and starttime field from /proc/<pid>/stat.
func procStat(procDir string, pid int) (byte, uint64, error) {
	text, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, err
	}
	s := string(text)
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+2 >= len(s) {
		return 0, 0, fmt.Errorf("invalid stat format for process %d", pid)
	}
	fields := strings.Fields(s[end+2:])
	if len(fields) <= 19 || len(fields[0]) == 0 {
		return 0, 0, fmt.Errorf("incomplete stat fields for process %d", pid)
	}
	startTime, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid starttime %q for process %d: %w", fields[19], pid, err)
	}
	return fields[0][0], startTime, nil
}

// procOpenFiles returns cleaned absolute paths currently open by pid.
func procOpenFiles(procDir string, pid int) ([]string, error) {
	fdDir := filepath.Join(procDir, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue // fd closed during scan
		}
		if err != nil {
			return nil, err
		}
		target = strings.TrimSuffix(target, " (deleted)")
		if strings.HasPrefix(target, "/") {
			files = append(files, filepath.Clean(target))
		}
	}
	return files, nil
}

// survivors finds the QEMU processes on this machine by the numbers of their VMs.
func survivors() (map[int]*survivor, error) {
	return survivorsFrom("/proc", os.FindProcess)
}

func survivorsFrom(procDir string, findProc func(int) (*os.Process, error)) (map[int]*survivor, error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, err
	}
	found := map[int]*survivor{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		n, err := ownerFromProc(procDir, pid)
		if isProcGoneErr(err) {
			continue
		}
		if err != nil {
			releaseAll(found)
			return nil, fmt.Errorf("cannot inspect process %d: %w", pid, err)
		}
		if n == 0 {
			continue
		}
		state, startTime, err := procStat(procDir, pid)
		if isProcGoneErr(err) {
			continue
		}
		if err != nil {
			releaseAll(found)
			return nil, fmt.Errorf("cannot inspect process %d stat: %w", pid, err)
		}
		if state == 'Z' || state == 'X' {
			continue
		}
		files, fdErr := procOpenFiles(procDir, pid)
		if isProcGoneErr(fdErr) {
			continue
		}
		p, err := findProc(pid)
		if err != nil {
			releaseAll(found)
			return nil, err
		}
		// Whoever has the ID now is checked again. From then on, the handle in
		// p (or ident fallback when pidfd is unavailable) stands for this process.
		n2, err := ownerFromProc(procDir, pid)
		if isProcGoneErr(err) {
			_ = p.Release()
			continue
		}
		if err != nil {
			_ = p.Release()
			releaseAll(found)
			return nil, fmt.Errorf("cannot re-inspect process %d: %w", pid, err)
		}
		state2, startTime2, err := procStat(procDir, pid)
		if isProcGoneErr(err) {
			_ = p.Release()
			continue
		}
		if err != nil {
			_ = p.Release()
			releaseAll(found)
			return nil, fmt.Errorf("cannot re-inspect process %d stat: %w", pid, err)
		}
		if n2 != n || startTime2 != startTime || state2 == 'Z' || state2 == 'X' {
			_ = p.Release()
			continue
		}
		s := &survivor{
			ident: procIdent{pid: pid, number: n, startTime: startTime},
			proc:  p,
			files: files,
			fdErr: fdErr,
		}
		if existing := found[n]; existing != nil {
			existing.extras = append(existing.extras, s)
		} else {
			found[n] = s
		}
	}
	return found, nil
}

// pollProcess checks whether p has ended using its pidfd without blocking.
// Observation errors are reported as processUnknown rather than processGone.
func pollProcess(p *os.Process) (processState, error) {
	var (
		n       int
		revents int16
		pollErr error
	)
	err := p.WithHandle(func(pidfd uintptr) {
		pfd := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
		for {
			n, pollErr = unix.Poll(pfd, 0)
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			revents = pfd[0].Revents
			return
		}
	})
	if errors.Is(err, os.ErrProcessDone) {
		return processGone, nil
	}
	if err != nil {
		return processUnknown, err
	}
	if pollErr != nil {
		return processUnknown, pollErr
	}
	if n > 0 {
		if revents&unix.POLLNVAL != 0 {
			return processUnknown, unix.EBADF
		}
		if revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			return processGone, nil
		}
		if revents&unix.POLLERR != 0 {
			return processUnknown, unix.EIO
		}
	}
	return processRunning, nil
}

// observeProcess distinguishes running, gone, and unknown states for an adopted
// process. When pidfd is unavailable (os.ErrNoHandle), it falls back to /proc
// using the recorded VM UID and process starttime.
func observeProcess(p *os.Process, ident procIdent, procDir string) (processState, error) {
	state, err := pollProcess(p)
	if state != processUnknown || !errors.Is(err, os.ErrNoHandle) {
		return state, err
	}
	return observeProcFS(procDir, ident)
}

func observeProcFS(procDir string, ident procIdent) (processState, error) {
	if ident.pid <= 0 || ident.number <= 0 {
		return processUnknown, os.ErrNoHandle
	}
	confirmGone := func() (processState, error) {
		if _, err := os.Stat(procDir); err != nil {
			return processUnknown, err
		}
		return processGone, nil
	}
	state, startTime, err := procStat(procDir, ident.pid)
	if isProcGoneErr(err) {
		return confirmGone()
	}
	if err != nil {
		return processUnknown, err
	}
	n, err := ownerFromProc(procDir, ident.pid)
	if isProcGoneErr(err) {
		return confirmGone()
	}
	if err != nil {
		return processUnknown, err
	}
	if n != ident.number || (ident.startTime > 0 && startTime != ident.startTime) {
		return processGone, nil
	}
	if state == 'Z' || state == 'X' {
		return processGone, nil
	}
	return processRunning, nil
}

// captureProcIdent records the verified VM UID and starttime for pid.
func captureProcIdent(procDir string, pid, number int) (procIdent, error) {
	if pid <= 0 || number <= 0 || number > maxVMNumber {
		return procIdent{}, fmt.Errorf("invalid process %d for VM number %d", pid, number)
	}
	n, err := ownerFromProc(procDir, pid)
	if err != nil {
		return procIdent{}, err
	}
	if n != number {
		return procIdent{}, fmt.Errorf("process %d belongs to VM %d, expected %d", pid, n, number)
	}
	state, startTime, err := procStat(procDir, pid)
	if err != nil {
		return procIdent{}, err
	}
	if startTime == 0 || state == 'Z' || state == 'X' {
		return procIdent{}, fmt.Errorf("process %d is not active", pid)
	}
	return procIdent{pid: pid, number: number, startTime: startTime}, nil
}

// verifyProcIdent confirms pid still belongs to the recorded VM UID and starttime.
func verifyProcIdent(procDir string, ident procIdent) error {
	if ident.pid <= 0 || ident.number <= 0 || ident.number > maxVMNumber || ident.startTime == 0 {
		return errors.New("missing verified process identity")
	}
	n, err := ownerFromProc(procDir, ident.pid)
	if err != nil {
		return err
	}
	if n != ident.number {
		return fmt.Errorf("process %d belongs to VM %d, expected %d", ident.pid, n, ident.number)
	}
	state, startTime, err := procStat(procDir, ident.pid)
	if err != nil {
		return err
	}
	if startTime != ident.startTime || state == 'Z' || state == 'X' {
		return fmt.Errorf("process %d identity changed", ident.pid)
	}
	return nil
}

// writeOOMScoreAdj opens /proc/<pid>/oom_score_adj first so the kernel binds the fd
// to the task_struct, then verifies UID and starttime before writing.
func writeOOMScoreAdj(procDir string, ident procIdent, value string) error {
	if ident.pid <= 0 || ident.number <= 0 || ident.startTime == 0 {
		return errors.New("missing verified process identity")
	}
	f, err := os.OpenFile(filepath.Join(procDir, strconv.Itoa(ident.pid), "oom_score_adj"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := verifyProcIdent(procDir, ident); err != nil {
		_ = f.Close()
		return err
	}
	_, werr := f.Write([]byte(value))
	return errors.Join(werr, f.Close())
}

// isKernelThread reports whether tid looks like a Linux kernel thread (root-owned,
// parented to kthreadd PID 2, and without a userspace mm/VmSize).
func isKernelThread(procDir string, tid int) bool {
	text, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(tid), "status"))
	if err != nil {
		return false
	}
	s := string(text)
	uidOK := strings.Contains(s, "\nUid:\t0\t0\t0\t0\n") || strings.Contains(s, "\nUid:\t0\t0\t0\t0\r\n")
	ppidOK := strings.Contains(s, "\nPPid:\t2\n") || strings.Contains(s, "\nPPid:\t2\r\n")
	noVM := !strings.Contains(s, "\nVmSize:")
	return uidOK && ppidOK && noVM
}

type priorityTarget struct {
	ident procIdent
	nice  int
}

// prioritize gives all threads of the verified VM processes the lowest priority
// for CPU and disk, or the normal one. Threads that they start later inherit it.
func prioritize(idents []procIdent, low bool) error {
	targets := make([]priorityTarget, len(idents))
	for i, ident := range idents {
		targets[i] = priorityTarget{ident: ident}
	}
	return prioritizeTargets(targets, low)
}

// prioritizeTargets sets SCHED_IDLE (and idle I/O priority) when low is true, or
// SCHED_NORMAL with each target's clamped nice value (0..19) and normal I/O
// priority when low is false.
func prioritizeTargets(targets []priorityTarget, low bool) error {
	policy, ioPrio := unix.SCHED_NORMAL, 0
	if low {
		policy, ioPrio = unix.SCHED_IDLE, 3<<13 // see ioprio_set(2)
	}
	set := func(thread, nice int) error {
		if low {
			nice = 0
		} else {
			nice = min(max(nice, 0), 19)
		}
		err := unix.SchedSetAttr(thread, &unix.SchedAttr{Policy: uint32(policy), Nice: int32(nice)}, 0)
		if err == nil {
			if _, _, e := unix.Syscall(unix.SYS_IOPRIO_SET, 1, uintptr(thread), uintptr(ioPrio)); e != 0 {
				err = e
			}
		}
		return err
	}
	return prioritizeTargetsIn("/proc", targets, set)
}

func prioritizeIn(procDir string, idents []procIdent, set func(int) error) error {
	targets := make([]priorityTarget, len(idents))
	for i, ident := range idents {
		targets[i] = priorityTarget{ident: ident}
	}
	return prioritizeTargetsIn(procDir, targets, func(tid, _ int) error {
		return set(tid)
	})
}

func prioritizeTargetsIn(procDir string, targets []priorityTarget, set func(tid, nice int) error) error {
	var problems []error
	apply := func(thread, nice int) {
		if err := set(thread, nice); err != nil && !errors.Is(err, unix.ESRCH) {
			problems = append(problems, fmt.Errorf("cannot change the priority of thread %d: %w", thread, err))
		}
	}
	// Linux before 6.4 has separate kernel threads for the network of VMs, which
	// are named after the ID of the owner.
	network := map[string]priorityTarget{}
	for _, target := range targets {
		ident := target.ident
		if verifyProcIdent(procDir, ident) != nil {
			continue
		}
		network["vhost-"+strconv.Itoa(ident.pid)] = target
		alive := true
		for range 2 { // again for threads that have started meanwhile
			if !alive || verifyProcIdent(procDir, ident) != nil {
				break
			}
			threads, _ := os.ReadDir(filepath.Join(procDir, strconv.Itoa(ident.pid), "task"))
			for _, t := range threads {
				thread, err := strconv.Atoi(t.Name())
				if err != nil {
					continue
				}
				if verifyProcIdent(procDir, ident) != nil {
					alive = false
					break
				}
				apply(thread, target.nice)
			}
		}
	}
	if len(network) == 0 {
		return errors.Join(problems...)
	}
	names, _ := filepath.Glob(filepath.Join(procDir, "[0-9]*", "comm"))
	for _, file := range names {
		name, _ := os.ReadFile(file)
		owner, ok := network[strings.TrimSpace(string(name))]
		if !ok {
			continue
		}
		thread, err := strconv.Atoi(filepath.Base(filepath.Dir(file)))
		if err != nil {
			continue
		}
		if !isKernelThread(procDir, thread) || verifyProcIdent(procDir, owner.ident) != nil {
			continue
		}
		apply(thread, owner.nice)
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
