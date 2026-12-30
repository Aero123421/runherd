// Package service keeps the server and the agent running in the background, with
// what each system offers for that: systemd, launchd or Windows services.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Role is which part of Runherd a service runs.
type Role string

const (
	Server Role = "server"
	Agent  Role = "agent"
)

// Roles lists all roles.
var Roles = []Role{Server, Agent}

func (r Role) name() string { return "runherd-" + string(r) }

// Definition is how a service runs.
type Definition struct {
	Role    Role
	Program string   // absolute path of the runherd program
	Args    []string // more arguments after the role, such as --config
}

// State is what the system knows about a service.
type State struct {
	Installed bool
	Running   bool
	Detail    string // in the system's words
}

// ErrNotInstalled means there is no such service on this machine.
var ErrNotInstalled = errors.New("the service is not installed on this machine")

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
