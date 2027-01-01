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
	// GPU enables VFIO/iommufd device access and memlock for dedicated Linux
	// GPU passthrough hosts. Non-GPU agents keep the narrower default policy.
	GPU bool
	// keepStart preserves the existing boot/login startup setting when renewing
	// an already installed service via Restart.
	keepStart bool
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
	return install(ctx, d)
}

// Check finds out whether the server's directories are there and it can write to them.
func Check(ctx context.Context, d Definition) error {
	for _, dir := range d.Writable {
		st, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s is missing. If it is not on a disk that has to be mounted first, "+
				"`runherd service install server` makes it anew, without what was in it", dir)
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
	}
	return check(ctx, d)
}

// Start starts the service.
func Start(ctx context.Context, r Role) error { return settled(ctx, r, start(ctx, r)) }

// Restart restarts the service. Its definition is renewed, because other settings
// or another version may need another one. The existing boot/login startup
// setting is preserved, and a missing server data directory is refused so an
// unmounted disk is not replaced with a fresh empty directory.
func Restart(ctx context.Context, d Definition) error {
	if s, err := Status(ctx, d.Role); err != nil {
		return err
	} else if !s.Installed {
		return ErrNotInstalled
	}
	if d.Role == Server && len(d.Writable) > 0 {
		if err := requireExistingDir(d.Writable[0]); err != nil {
			return err
		}
	}
	d.keepStart = true
	return Install(ctx, d)
}

func requireExistingDir(dir string) error {
	st, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is missing; if it is on a disk that is not mounted, mount it first "+
			"(for a new server, run `runherd service install server`)", dir)
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

const (
	settleDuration = 5 * time.Second
	settleInterval = 500 * time.Millisecond
)

// errDidNotStayUp marks a confirmed settle failure (the service stopped or
// exited during the startup window), as opposed to a status query error or
// caller cancellation where the service state is unknown.
var errDidNotStayUp = errors.New("the service does not stay up")

// settled notices a service that ends right after its start or fails during a
// slow initialization.
func settled(ctx context.Context, r Role, err error) error {
	return settledWith(ctx, r, err, Status, lastWords, settleDuration, settleInterval)
}

func settledWith(
	ctx context.Context,
	r Role,
	err error,
	status func(context.Context, Role) (State, error),
	words func(context.Context, Role) string,
	duration, interval time.Duration,
) error {
	if err != nil {
		return err
	}
	if interval <= 0 {
		interval = duration
	}
	deadline := time.Now().Add(duration)
	timer := time.NewTimer(min(interval, duration))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		s, statusErr := status(ctx, r)
		if statusErr != nil {
			return fmt.Errorf("could not check whether the service stayed up: %w", statusErr)
		}
		if !s.Running {
			said := ""
			if w := words(ctx, r); w != "" {
				said = ", its last words are: " + w
			}
			return fmt.Errorf("%w%s (see `%s`)", errDidNotStayUp, said, Logs(r))
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		timer.Reset(min(interval, remaining))
	}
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
