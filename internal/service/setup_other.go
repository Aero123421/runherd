//go:build !linux

package service

import "context"

// ValidateWritableDir reports whether dir is safe to list in a systemd
// ReadWritePaths directive. On non-Linux systems it is a no-op.
func ValidateWritableDir(string) error { return nil }

// ServerSetupOwner reports the dedicated service account that should own a
// newly initialized SQLite server data directory. On non-Linux systems the
// service runs as the caller, so ok is false.
func ServerSetupOwner(context.Context, Definition) (uid, gid int, name string, allowAdopt, ok bool, err error) {
	return 0, 0, "", false, false, nil
}
