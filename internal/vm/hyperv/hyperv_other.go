//go:build !windows

package hyperv

import "errors"

// New returns the backend for this machine.
func New(Options) (*Backend, error) { return nil, errors.New("Hyper-V is only available on Windows") }
