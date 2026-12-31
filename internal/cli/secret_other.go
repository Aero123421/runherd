//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package cli

import "io"

func disableEcho(io.Reader) (func(), bool, error) {
	return func() {}, false, nil
}
