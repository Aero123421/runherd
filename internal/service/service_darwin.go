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
	"time"

	"runherd/internal/private"
)

// Both parts are launch agents of the person who installs them and start at login.
// VMs need the keychain of a user who is logged in, and Tart keeps images in that
// user's home. On a Mac without a screen, automatic login has to be switched on.

type location struct{ domain, plist, logs string }

func (r Role) label() string { return "dev.runherd." + string(r) }

func where(r Role) (location, error) {
	if os.Geteuid() == 0 {
		return location{}, errors.New("on a Mac, Runherd runs as the person who is logged in: call this without sudo")
	}
	u, err := user.Current()
	if err != nil {
		return location{}, err
	}
	return location{"gui/" + u.Uid, filepath.Join(u.HomeDir, "Library/LaunchAgents", r.label()+".plist"), filepath.Join(u.HomeDir, "Library/Logs/Runherd")}, nil
}

// Allowed reports whether this person can install services, and what to do if
// not.
func Allowed() error {
	_, err := where(Agent)
	return err
}

// plist is the text of the launchd job.
func plist(program string, d Definition, logs string) string {
	text := func(s string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(s))
		return "<string>" + b.String() + "</string>"
	}
	args := text(program) + "\n\t\t" + text(string(d.Role))
	for _, a := range d.Args {
		args += "\n\t\t" + text(a)
	}
	log := text(filepath.Join(logs, string(d.Role)+".out")) // what is said before LogFile is open, and crashes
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

func install(ctx context.Context, d Definition) error {
	p, err := where(d.Role)
	if err != nil {
		return err
	}
	for _, dir := range []string{filepath.Dir(p.plist), p.logs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	for _, dir := range d.Writable {
		if err := private.Dir(dir); err != nil {
			return err
		}
	}
	// It runs with the rights of its owner, who may keep it anywhere.
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.WriteFile(p.plist, []byte(plist(program, d, p.logs)), 0o644); err != nil {
		return err
	}
	if err := bootout(ctx, p, d.Role); err != nil { // an older one
		return err
	}
	if err := launchctl(ctx, "bootstrap", p.domain, p.plist); err != nil {
		return err
	}
	return launchctl(ctx, "enable", p.domain+"/"+d.Role.label())
}

// bootout stops a service if it runs and waits until launchd has let go of it.
// Before that, launchd refuses to take it in again.
func bootout(ctx context.Context, p location, r Role) error {
	target := p.domain + "/" + r.label()
	loaded := func() bool { return launchctl(ctx, "print", target) == nil }
	if !loaded() {
		return nil
	}
	err := launchctl(ctx, "bootout", target)
	for deadline := time.Now().Add(20 * time.Second); loaded(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return errors.Join(fmt.Errorf("%s does not stop", r.label()), err)
		}
	}
	return nil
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
	return errors.Join(bootout(ctx, p, r), os.Remove(p.plist))
}

func start(ctx context.Context, r Role) error {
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
	return bootout(ctx, p, r)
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

func lastWords(_ context.Context, r Role) string {
	log := LogFile(r)
	out := strings.TrimSuffix(log, ".log") + ".out"
	a, err1 := os.Stat(log)
	b, err2 := os.Stat(out)
	if err1 != nil || err2 == nil && b.ModTime().After(a.ModTime()) {
		log = out
	}
	return lastLine(log)
}

// Logs is the command that shows what the service prints.
func Logs(r Role) string { return fmt.Sprintf("tail -f %q", LogFile(r)) }

// Run runs fn. launchd stops it with a signal.
func Run(_ Role, fn func(context.Context) error) error { return untilSignal(fn) }
