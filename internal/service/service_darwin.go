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

	"github.com/Aero123421/runherd/internal/private"
)

// Both parts are launch agents of the person who installs them and start at login.
// VMs need the keychain of a user who is logged in, and Tart keeps images in that
// user's home. On a Mac without a screen, automatic login has to be switched on.

const (
	prefix       = "dev.runherd."
	launchctlBin = "/bin/launchctl"
)

type location struct{ domain, plist, logs string }

func where(r Role) (location, error) {
	if os.Geteuid() == 0 {
		return location{}, errors.New("on a Mac, Runherd runs as the person who is logged in: call this without sudo")
	}
	u, err := user.Current()
	if err != nil {
		return location{}, err
	}
	return location{"gui/" + u.Uid, filepath.Join(u.HomeDir, "Library/LaunchAgents", r.name()+".plist"), filepath.Join(u.HomeDir, "Library/Logs/Runherd")}, nil
}

// installed is where, or ErrNotInstalled.
func installed(r Role) (location, error) {
	p, err := where(r)
	if err != nil {
		return p, err
	}
	if _, err := os.Stat(p.plist); errors.Is(err, fs.ErrNotExist) {
		return p, ErrNotInstalled
	}
	return p, nil
}

// Allowed reports whether this person can install services, and what to do if
// not.
func Allowed() error {
	p, err := where(Agent)
	if err != nil {
		return err
	}
	return p.session(context.Background())
}

// session reports whether the person is logged in at the screen. launchd has a place
// for their programs only then; a login over SSH is not enough.
func (p location) session(ctx context.Context) error {
	if launchctl(ctx, "print", p.domain) != nil {
		return errors.New("Runherd only runs while you are logged in at the screen of this Mac: log in there, or with Screen Sharing from another computer, best with automatic login (System Settings > Users & Groups), and try again")
	}
	return nil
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
	// AbandonProcessGroup leaves VMs alone when the agent is restarted. ExitTimeOut
	// gives it the time to end the one that prepares an image. Homebrew's directories
	// are not in the path of launchd jobs.
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	` + text(d.Role.name()) + `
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
	<key>ExitTimeOut</key>
	<integer>45</integer>
	<key>Umask</key>
	<integer>63</integer>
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
	_, err := output(ctx, launchctlBin, args...)
	return err
}

func launchctlOutput(ctx context.Context, args ...string) (string, error) {
	return output(ctx, launchctlBin, args...)
}

func isLaunchdDisabled(out, label string) bool {
	for line := range strings.Lines(out) {
		k, v, ok := strings.Cut(line, "=>")
		if !ok {
			continue
		}
		if strings.Trim(strings.TrimSpace(k), `"`) != label {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "disabled", "true":
			return true
		case "enabled", "false":
			return false
		}
	}
	return false
}

// checkLaunchdRestartAllowed refuses restarting a service that launchd marks as
// disabled before rewriting its plist or booting it out.
func checkLaunchdRestartAllowed(ctx context.Context, p location, r Role, runOut func(context.Context, ...string) (string, error)) error {
	out, err := runOut(ctx, "print-disabled", p.domain)
	if err != nil {
		return err
	}
	if isLaunchdDisabled(out, r.name()) {
		return fmt.Errorf("the service %s is disabled; enable it before restarting, or run `runherd service install %s`", r.name(), r)
	}
	return nil
}

func install(ctx context.Context, d Definition) error {
	p, err := where(d.Role)
	if err != nil {
		return err
	}
	if d.keepStart {
		if err := checkLaunchdRestartAllowed(ctx, p, d.Role, launchctlOutput); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(p.plist), 0o755); err != nil {
		return err
	}
	if err := private.Own(p.logs); err != nil {
		return err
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
	if err := writeAtomic(p.plist, []byte(plist(program, d, p.logs)), 0o644); err != nil {
		return err
	}
	if err := bootout(ctx, p, d.Role); err != nil { // an older one
		return err
	}
	return settled(ctx, d.Role, loadWith(ctx, p, d.Role, !d.keepStart, launchctl))
}

// load starts a service now and at every login.
func load(ctx context.Context, p location, r Role) error {
	return loadWith(ctx, p, r, true, launchctl)
}

func loadWith(ctx context.Context, p location, r Role, enable bool, run func(context.Context, ...string) error) error {
	target := p.domain + "/" + r.name()
	if enable {
		// launchd refuses what somebody has switched off, until it is switched on again.
		if err := run(ctx, "enable", target); err != nil {
			return err
		}
	}
	for try := 0; ; try++ {
		if run(ctx, "print", target) == nil {
			return nil // it is there already
		}
		err := run(ctx, "bootstrap", p.domain, p.plist)
		if err == nil {
			return nil
		}
		// After a bootout, launchd may refuse a moment longer than it shows the service.
		if try == 20 || ctx.Err() != nil {
			return fmt.Errorf("macOS does not start it, look whether runherd is switched on in System Settings > General > Login Items & Extensions: %w", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// bootout stops a service if it runs and waits until launchd has let go of it.
// Before that, launchd refuses to take it in again.
func bootout(ctx context.Context, p location, r Role) error {
	return bootoutWith(ctx, p, r, launchctl)
}

func bootoutWith(ctx context.Context, p location, r Role, run func(context.Context, ...string) error) error {
	target := p.domain + "/" + r.name()
	loaded := func() bool { return run(ctx, "print", target) == nil }
	if !loaded() {
		return nil
	}
	err := run(ctx, "bootout", target)
	for deadline := time.Now().Add(time.Minute); loaded(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return errors.Join(fmt.Errorf("%s does not stop", r.name()), err)
		}
	}
	return nil
}

// Remove stops the service and forgets it only after stop succeeds. Data stays.
func Remove(ctx context.Context, r Role) error {
	return removeWith(ctx, r, installed, bootout, os.Remove)
}

func removeWith(
	ctx context.Context,
	r Role,
	find func(Role) (location, error),
	stop func(context.Context, location, Role) error,
	rm func(string) error,
) error {
	p, err := find(r)
	if err != nil {
		return err
	}
	if err := stop(ctx, p, r); err != nil {
		return err
	}
	return rm(p.plist)
}

func start(ctx context.Context, r Role) error {
	p, err := installed(r)
	if err != nil {
		return err
	}
	if err := p.session(ctx); err != nil {
		return err
	}
	return load(ctx, p, r)
}

// Stop stops the service until the next boot or login.
func Stop(ctx context.Context, r Role) error {
	p, err := installed(r)
	if err != nil {
		return err
	}
	return bootout(ctx, p, r)
}

// Status asks the system about the service.
func Status(ctx context.Context, r Role) (State, error) {
	p, err := installed(r)
	if errors.Is(err, ErrNotInstalled) {
		return State{Detail: "not installed"}, nil
	}
	if err != nil {
		return State{}, err
	}
	out, err := output(ctx, launchctlBin, "print", p.domain+"/"+r.name())
	switch {
	case err == nil:
		return parsePrint(out), nil
	case p.session(ctx) != nil:
		return State{Installed: true, Detail: "starts when you log in at the screen of this Mac"}, nil
	}
	return State{Installed: true, Detail: "stopped"}, nil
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
func Run(ctx context.Context, r Role, fn func(context.Context) error) error {
	if p, err := where(r); err == nil {
		out := filepath.Join(p.logs, string(r)+".out")
		if st, err := os.Stat(out); err == nil && st.Size() > 20<<20 {
			_ = os.Truncate(out, 0) // launchd only ever adds to it
		}
	}
	return untilSignal(ctx, fn)
}
