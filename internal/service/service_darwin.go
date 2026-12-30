package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// The server is a daemon that starts at boot. The agent belongs to a person: VMs
// need the login keychain of a user who is logged in, and Tart keeps its images
// in that user's home. So the agent is a launch agent and starts at login; on a
// Mac without a screen, automatic login has to be switched on.

type place struct {
	domain, plist, logs string
}

func (r Role) label() string { return "dev.runherd." + string(r) }

func where(r Role) (place, error) {
	if r == Server {
		return place{"system", "/Library/LaunchDaemons/" + r.label() + ".plist", "/Library/Logs/Runherd"}, nil
	}
	if os.Geteuid() == 0 {
		return place{}, errors.New("the agent runs as the person who is logged in, call this without sudo")
	}
	u, err := user.Current()
	if err != nil {
		return place{}, err
	}
	return place{"gui/" + u.Uid, filepath.Join(u.HomeDir, "Library/LaunchAgents", r.label()+".plist"), filepath.Join(u.HomeDir, "Library/Logs/Runherd")}, nil
}

// Plist is the text of the launchd job.
func Plist(d Definition, logs string) string {
	text := func(s string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(s))
		return "<string>" + b.String() + "</string>"
	}
	args := text(d.Program) + "\n\t\t" + text(string(d.Role))
	for _, a := range d.Args {
		args += "\n\t\t" + text(a)
	}
	log := text(filepath.Join(logs, string(d.Role)+".out")) // crashes only, see LogFile
	// AbandonProcessGroup leaves VMs alone when the agent is restarted. Homebrew's
	// directories are not in the path of launchd jobs.
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	` + text(d.Role.label()) + `
	<key>ProgramArguments</key>
	<array>
		` + args + `
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>5</integer>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	` + log + `
	<key>StandardErrorPath</key>
	` + log + `
</dict>
</plist>
`
}

func launchctl(ctx context.Context, args ...string) error {
	_, err := output(ctx, "/bin/launchctl", args...)
	return err
}

// Install creates the service or replaces its definition, and (re)starts it.
func Install(ctx context.Context, d Definition) error {
	p, err := where(d.Role)
	if err != nil {
		return err
	}
	if d.Role == Server && os.Geteuid() != 0 {
		return errors.New("installing the server needs root, use sudo")
	}
	for _, dir := range []string{filepath.Dir(p.plist), p.logs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(p.plist, []byte(Plist(d, p.logs)), 0o644); err != nil {
		return err
	}
	_ = launchctl(ctx, "bootout", p.domain+"/"+d.Role.label()) // an older one
	if err := launchctl(ctx, "bootstrap", p.domain, p.plist); err != nil {
		return err
	}
	return launchctl(ctx, "enable", p.domain+"/"+d.Role.label())
}

// Remove stops the service and forgets it. Data stays.
func Remove(ctx context.Context, r Role) error {
	p, err := where(r)
	if err != nil {
		return err
	}
	if _, err := os.Stat(p.plist); errors.Is(err, fs.ErrNotExist) {
		return ErrNotInstalled
	}
	return errors.Join(launchctl(ctx, "bootout", p.domain+"/"+r.label()), os.Remove(p.plist))
}

// Start starts the service.
func Start(ctx context.Context, r Role) error {
	p, err := where(r)
	if err != nil {
		return err
	}
	return launchctl(ctx, "bootstrap", p.domain, p.plist)
}

// Stop stops the service until the next boot or login.
func Stop(ctx context.Context, r Role) error {
	p, err := where(r)
	if err != nil {
		return err
	}
	return launchctl(ctx, "bootout", p.domain+"/"+r.label())
}

// Restart restarts the service.
func Restart(ctx context.Context, r Role) error {
	p, err := where(r)
	if err != nil {
		return err
	}
	return launchctl(ctx, "kickstart", "-k", p.domain+"/"+r.label())
}

// Status asks the system about the service.
func Status(ctx context.Context, r Role) (State, error) {
	p, err := where(r)
	if err != nil {
		return State{}, err
	}
	if _, err := os.Stat(p.plist); errors.Is(err, fs.ErrNotExist) {
		return State{Detail: "not installed"}, nil
	}
	out, err := output(ctx, "/bin/launchctl", "print", p.domain+"/"+r.label())
	if err != nil {
		return State{Installed: true, Detail: "not loaded"}, nil
	}
	return parsePrint(out), nil
}

func parsePrint(out string) State {
	s := State{Installed: true, Detail: "loaded"}
	for line := range strings.Lines(out) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "state = "); ok {
			s.Detail, s.Running = v, v == "running"
			break
		}
	}
	return s
}

// LogFile is where the service writes its log.
func LogFile(r Role) string {
	p, err := where(r)
	if err != nil {
		return ""
	}
	return filepath.Join(p.logs, string(r)+".log")
}

// Logs is the command that shows what the service prints.
func Logs(r Role) string { return fmt.Sprintf("tail -f %q", LogFile(r)) }

// Run runs fn. launchd stops it with a signal.
func Run(_ Role, fn func(context.Context) error) error { return untilSignal(fn) }
