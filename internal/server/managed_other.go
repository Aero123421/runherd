//go:build !unix

package server

import "errors"

type setupDir struct {
	path    string
	created bool
	handoff bool
}

func (d *setupDir) close() {}

func (d *setupDir) createKey(*SetupOwner) error {
	return errors.New("setup ownership handoff is only supported on Unix")
}

func (d *setupDir) chown(*SetupOwner) error { return nil }

func openSetupDir(string, *SetupOwner) (*setupDir, error) {
	return nil, errors.New("setup ownership handoff is only supported on Unix")
}

func fchownRegularNoFollow(string, *SetupOwner) error { return nil }
