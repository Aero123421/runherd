//go:build unix

package tart

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// ownSession keeps a process alive when the agent ends.
func ownSession() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

// lockHolder returns the process that has a file locked, or 0 if the file does not
// exist or is unlocked. It returns an error if the lock state cannot be observed.
func lockHolder(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK}
	for {
		err = unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lock)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return 0, os.NewSyscallError("fcntl F_GETLK", err)
	}
	if lock.Type == unix.F_UNLCK {
		return 0, nil
	}
	if lock.Pid <= 0 {
		return 0, fmt.Errorf("file %s is locked by an unknown process (pid %d)", path, lock.Pid)
	}
	return int(lock.Pid), nil
}

// allocated is the space that a file takes up. Disks of VMs have large holes.
func allocated(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if st.Blocks <= 0 {
			return 0
		}
		if st.Blocks > math.MaxInt64/512 {
			return math.MaxInt64
		}
		return st.Blocks * 512
	}
	return max(info.Size(), 0)
}

// socketPair returns two sockets that are connected to each other.
func socketPair() (ours, theirs *os.File, err error) {
	syscall.ForkLock.RLock() // no process may start before both are marked
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err == nil {
		unix.CloseOnExec(fds[0])
		unix.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, os.NewSyscallError("socketpair", err)
	}
	return os.NewFile(uintptr(fds[0]), "softnet"), os.NewFile(uintptr(fds[1]), "softnet"), nil
}
