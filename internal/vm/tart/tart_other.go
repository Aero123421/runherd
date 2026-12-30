//go:build unix && !darwin

package tart

import "errors"

// New fails.
func New(Options) (*Backend, error) {
	return nil, errors.New("Tart runs on Macs only")
}
