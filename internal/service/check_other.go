//go:build !linux

package service

import "context"

// check has nothing to find out: the server may write to its directories, on Windows
// since its installation, on a Mac because it is the same person.
func check(context.Context, Definition) error { return nil }
