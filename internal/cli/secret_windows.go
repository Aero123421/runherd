//go:build windows

package cli

import (
	"io"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

func disableEcho(r io.Reader) (restore func(), disabled bool, err error) {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return func() {}, false, nil
	}
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return func() {}, false, nil
	}
	if mode&windows.ENABLE_ECHO_INPUT == 0 {
		return func() {}, false, nil
	}
	if err := windows.SetConsoleMode(h, mode&^windows.ENABLE_ECHO_INPUT); err != nil {
		return func() {}, false, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = windows.SetConsoleMode(h, mode)
		})
	}, true, nil
}
