//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package cli

import (
	"errors"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

func disableEcho(r io.Reader) (restore func(), disabled bool, err error) {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return func() {}, false, nil
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return func() {}, false, nil
	}
	var old *unix.Termios
	var getErr error
	if cerr := rc.Control(func(fd uintptr) {
		old, getErr = unix.IoctlGetTermios(int(fd), ioctlGetTermios)
	}); cerr != nil {
		return func() {}, false, nil
	}
	if getErr != nil {
		if errors.Is(getErr, unix.ENOTTY) || errors.Is(getErr, unix.EINVAL) || errors.Is(getErr, unix.EBADF) {
			return func() {}, false, nil
		}
		return func() {}, false, getErr
	}
	if old.Lflag&unix.ECHO == 0 {
		return func() {}, false, nil
	}
	next := *old
	next.Lflag &^= unix.ECHO | unix.ECHONL
	var setErr error
	if cerr := rc.Control(func(fd uintptr) {
		setErr = unix.IoctlSetTermios(int(fd), ioctlSetTermios, &next)
	}); cerr != nil {
		return func() {}, false, cerr
	}
	if setErr != nil {
		return func() {}, false, setErr
	}
	var once sync.Once
	saved := *old
	return func() {
		once.Do(func() {
			if rc, err := f.SyscallConn(); err == nil {
				_ = rc.Control(func(fd uintptr) {
					_ = unix.IoctlSetTermios(int(fd), ioctlSetTermios, &saved)
				})
			}
		})
	}, true, nil
}
