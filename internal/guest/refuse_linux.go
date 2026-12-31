//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

type procStatInfo struct {
	comm      string
	ppid      int
	startTime uint64
}

func stopRunnerPlatform(context.Context) error {
	pid, info, err := findRunnerInProc("/proc", os.Getpid(), os.Getppid(), listener)
	if err != nil {
		return err
	}
	return signalVerifiedRunner("/proc", pid, info)
}

func readProcStat(procDir string, pid int) (procStatInfo, error) {
	data, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStatInfo{}, err
	}
	return parseProcStat(string(data))
}

// parseProcStat parses /proc/<pid>/stat safely even when comm contains spaces
// or parentheses.
func parseProcStat(data string) (procStatInfo, error) {
	open := strings.IndexByte(data, '(')
	closeIdx := strings.LastIndexByte(data, ')')
	if open < 0 || closeIdx <= open {
		return procStatInfo{}, fmt.Errorf("malformed proc stat")
	}
	comm := data[open+1 : closeIdx]
	fields := strings.Fields(data[closeIdx+1:])
	// After ')', fields are: 0=state, 1=ppid, ..., 19=starttime.
	if len(fields) < 20 {
		return procStatInfo{}, fmt.Errorf("short proc stat (%d fields)", len(fields))
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procStatInfo{}, fmt.Errorf("invalid ppid: %w", err)
	}
	startTime, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStatInfo{}, fmt.Errorf("invalid starttime: %w", err)
	}
	return procStatInfo{comm: comm, ppid: ppid, startTime: startTime}, nil
}

func findRunnerInProc(procDir string, selfPID, firstPPID int, target string) (int, procStatInfo, error) {
	selfInfo, err := readProcStat(procDir, selfPID)
	if err != nil {
		return 0, procStatInfo{}, fmt.Errorf("ask for process %d: %w", selfPID, err)
	}
	childStart := selfInfo.startTime
	seen := map[int]bool{selfPID: true}
	for pid := firstPPID; pid > 1; {
		if seen[pid] {
			return 0, procStatInfo{}, errNoRunner
		}
		seen[pid] = true
		info, err := readProcStat(procDir, pid)
		if err != nil {
			return 0, procStatInfo{}, fmt.Errorf("ask for process %d: %w", pid, err)
		}
		// A real parent must have started at or before its child.
		if info.startTime > childStart {
			return 0, procStatInfo{}, errNoRunner
		}
		if info.comm == target {
			return pid, info, nil
		}
		childStart = info.startTime
		pid = info.ppid
	}
	return 0, procStatInfo{}, errNoRunner
}

func matchesProcStat(cur, want procStatInfo) bool {
	return cur.comm == want.comm && cur.ppid == want.ppid && cur.startTime == want.startTime
}

func signalVerifiedRunner(procDir string, pid int, want procStatInfo) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if err == nil {
		defer func() { _ = unix.Close(fd) }()
		cur, readErr := readProcStat(procDir, pid)
		if readErr != nil || !matchesProcStat(cur, want) {
			return errNoRunner
		}
		return unix.PidfdSendSignal(fd, syscall.SIGINT, nil, 0)
	}
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM) {
		return err
	}
	cur, readErr := readProcStat(procDir, pid)
	if readErr != nil || !matchesProcStat(cur, want) {
		return errNoRunner
	}
	return syscall.Kill(pid, syscall.SIGINT)
}
