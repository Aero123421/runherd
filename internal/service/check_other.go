//go:build !linux

package service

import (
	"context"
	"fmt"
	"os"
)

// check verifies that every writable directory can actually be written to,
// catching read-only filesystems and missing permissions.
func check(_ context.Context, d Definition) error {
	for _, dir := range d.Writable {
		f, err := os.CreateTemp(dir, ".runherd-check-*")
		if err != nil {
			return fmt.Errorf("cannot write to %s: %w", dir, err)
		}
		name := f.Name()
		closeErr := f.Close()
		rmErr := os.Remove(name)
		if closeErr != nil {
			return fmt.Errorf("cannot write to %s: %w", dir, closeErr)
		}
		if rmErr != nil {
			return fmt.Errorf("cannot clean up write check in %s: %w", dir, rmErr)
		}
	}
	return nil
}
