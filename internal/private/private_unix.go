//go:build unix

package private

import "os"

// Dir makes a directory for the current user only, unless it exists.
func Dir(path string) error { return os.MkdirAll(path, 0o700) }
