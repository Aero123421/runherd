// Package service keeps the server and the agent running in the background, with
// what each system offers for that: systemd, launchd or Windows services.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

func (r Role) name() string { return "runherd-" + string(r) }

// Definition is how a service runs.
type Definition struct {
	Role Role
	Args []string // more arguments after the role, such as --config
	// Writable are directories outside of the usual ones that the service needs.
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

// ErrNotInstalled means there is no such service on this machine.
var ErrNotInstalled = errors.New("the service is not installed on this machine")

// Install creates the service or replaces its definition, and (re)starts it.
func Install(ctx context.Context, d Definition) error {
	if err := Allowed(); err != nil {
		return err
	}
	return settled(ctx, d.Role, install(ctx, d))
}

// Start starts the service.
func Start(ctx context.Context, r Role) error { return settled(ctx, r, start(ctx, r)) }

// Restart restarts the service.
func Restart(ctx context.Context, r Role) error { return settled(ctx, r, restart(ctx, r)) }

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
		err = fmt.Errorf("the service does not stay up, its last words are: %s (see `%s`)", lastWords(ctx, r), Logs(r))
	}
	return err
}

// lastLine returns the last line of a text file.
func lastLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 4096 {
		_, _ = f.Seek(-4096, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	b = bytes.TrimSpace(b)
	return string(bytes.TrimSpace(b[bytes.LastIndexByte(b, '\n')+1:]))
}

// place returns the path of this program for a service to use. A service has more
// rights than most people on the machine, so its program must not lie where
// anybody can replace it, such as in a home directory. Then it is copied to dir.
func place(dir, name string, safe func(path string) bool) (string, error) {
	self, err := os.Executable()
	if err != nil || safe(self) {
		return self, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	src, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer src.Close()
	// A new file under a new name first: the old one may be running.
	path := filepath.Join(dir, name)
	next, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(next, src)
	if err = errors.Join(err, next.Close()); err != nil {
		return "", err
	}
	_ = os.Remove(path + ".old")
	_ = os.Rename(path, path+".old")
	return path, os.Rename(path+".new", path)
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
