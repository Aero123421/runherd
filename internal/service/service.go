// Package service keeps the server and the agent running in the background, with
// what each system offers for that: systemd, launchd or Windows services.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Role is which part of Runherd a service runs.
type Role string

const (
	Server Role = "server"
	Agent  Role = "agent"
)

// Roles lists all roles.
var Roles = []Role{Server, Agent}

// name is what the system calls the service.
func (r Role) name() string { return prefix + string(r) }

// Definition is how a service runs.
type Definition struct {
	Role Role
	Args []string // more arguments after the role, such as --config
	// Writable are the directories that the server writes to. The first one is for
	// its data.
	Writable []string
	// Files are the settings and what they name, which the service has to read.
	Files []string
}

// State is what the system knows about a service.
type State struct {
	Installed bool
	Running   bool
	Detail    string // in the system's words
}

var (
	// ErrNotInstalled means there is no such service on this machine.
	ErrNotInstalled = errors.New("the service is not installed on this machine")
	// ErrNoManager means that Runherd cannot install services on this machine, but
	// runs without.
	ErrNoManager = errors.New("this system does not use systemd; let the service manager it has run `runherd server` or `runherd agent`")
)

// Install creates the service or replaces its definition, and (re)starts it.
func Install(ctx context.Context, d Definition) error {
	if err := Allowed(); err != nil {
		return err
	}
	return settled(ctx, d.Role, install(ctx, d))
}

// Check finds out whether the server's directories are there and it can write to them.
func Check(ctx context.Context, d Definition) error {
	for _, dir := range d.Writable {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s is missing. If it is not on a disk that has to be mounted first, "+
				"`runherd service restart server` makes it anew, without what was in it", dir)
		}
	}
	return check(ctx, d)
}

// Start starts the service.
func Start(ctx context.Context, r Role) error { return settled(ctx, r, start(ctx, r)) }

// Restart restarts the service. Its definition is renewed, because other settings
// or another version may need another one.
func Restart(ctx context.Context, d Definition) error {
	if s, err := Status(ctx, d.Role); err != nil {
		return err
	} else if !s.Installed {
		return ErrNotInstalled
	}
	return Install(ctx, d)
}

// settled notices a service that ends right after its start.
func settled(ctx context.Context, r Role, err error) error {
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(1500 * time.Millisecond):
	}
	s, err := Status(ctx, r)
	if err == nil && !s.Running {
		said := ""
		if w := lastWords(ctx, r); w != "" {
			said = ", its last words are: " + w
		}
		err = fmt.Errorf("the service does not stay up%s (see `%s`)", said, Logs(r))
	}
	return err
}

// output runs a system command. Its error contains what the command said.
func output(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		said := strings.TrimSpace(stderr.String() + " " + string(out))
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, said)
	}
	return string(out), nil
}
