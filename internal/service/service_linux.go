package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strings"
	"time"
)

const (
	unitDir = "/etc/systemd/system/"
	// Account runs the server, which needs no rights on the machine.
	Account = "runherd"
)

// unit is the text of the systemd unit.
func unit(program string, d Definition) string {
	exec := quote(program) + " " + string(d.Role)
	for _, a := range d.Args {
		exec += " " + quote(a)
	}
	if d.Role == Server {
		var writable string
		for _, dir := range d.Writable {
			writable += "ReadWritePaths=" + quote(dir) + "\n"
		}
		return `[Unit]
Description=Runherd server
After=network-online.target postgresql.service
Wants=network-online.target

[Service]
ExecStart=` + exec + `
User=` + Account + `
Restart=always
RestartSec=2
StateDirectory=runherd/server
StateDirectoryMode=0700
` + writable + `UMask=0077
LimitNOFILE=65536
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ProtectHome=yes
ProtectProc=invisible
ProtectClock=yes
ProtectHostname=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
PrivateDevices=yes
PrivateTmp=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service

[Install]
WantedBy=multi-user.target
`
	}
	// The agent needs root for KVM, network interfaces and the firewall. It
	// starts VMs as users without any rights. KillMode leaves them alone when the
	// agent is restarted or updated.
	return `[Unit]
Description=Runherd agent
After=network-online.target nftables.service docker.service
Wants=network-online.target

[Service]
ExecStart=` + exec + `
Restart=always
RestartSec=2
KillMode=process
StateDirectory=runherd/agent
StateDirectoryMode=0711
UMask=0077
LimitNOFILE=1048576
TasksMax=infinity
OOMScoreAdjust=-500

[Install]
WantedBy=multi-user.target
`
}

// quote protects an argument from systemd's own substitutions.
func quote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(s)
	if strings.ContainsAny(s, " \t;'") {
		return `"` + s + `"`
	}
	return s
}

func systemctl(ctx context.Context, args ...string) error {
	_, err := output(ctx, "systemctl", args...)
	return err
}

// Allowed reports whether this person can install services, and what to do if
// not.
func Allowed() error {
	if os.Geteuid() != 0 {
		return errors.New("this needs root, use sudo")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return errors.New("this system does not use systemd; let the service manager it has run `runherd server` or `runherd agent`")
	}
	return nil
}

// private reports whether only root can replace the program at path.
func private(path string) bool {
	for _, dir := range []string{"/usr/", "/opt/", "/bin/", "/sbin/", "/nix/store/"} {
		if strings.HasPrefix(path, dir) {
			return true
		}
	}
	return false
}

// Install creates the service or replaces its definition, and (re)starts it.
func Install(ctx context.Context, d Definition) error {
	if err := Allowed(); err != nil {
		return err
	}
	program, err := place("/usr/local/bin", "runherd", private)
	if err != nil {
		return err
	}
	if d.Role == Server {
		if err := account(ctx); err != nil {
			return err
		}
	}
	name := d.Role.name() + ".service"
	if err := os.WriteFile(unitDir+name, []byte(unit(program, d)), 0o644); err != nil {
		return err
	}
	if err := systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := systemctl(ctx, "enable", name); err != nil {
		return err
	}
	if err := systemctl(ctx, "restart", name); err != nil {
		return err
	}
	return settled(ctx, d.Role)
}

func account(ctx context.Context) error {
	var unknown user.UnknownUserError
	if _, err := user.Lookup(Account); err == nil || !errors.As(err, &unknown) {
		return err
	}
	_, err := output(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/var/lib/runherd", "--shell", "/usr/sbin/nologin", Account)
	return err
}

// settled notices a service that ends right after its start.
func settled(ctx context.Context, r Role) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(1500 * time.Millisecond):
	}
	s, err := Status(ctx, r)
	if err == nil && !s.Running {
		err = fmt.Errorf("the service does not stay up; look at `%s`", Logs(r))
	}
	return err
}

// Remove stops the service and forgets it. Data stays.
func Remove(ctx context.Context, r Role) error {
	name := r.name() + ".service"
	if _, err := os.Stat(unitDir + name); errors.Is(err, fs.ErrNotExist) {
		return ErrNotInstalled
	}
	return errors.Join(systemctl(ctx, "disable", "--now", name), os.Remove(unitDir+name), systemctl(ctx, "daemon-reload"))
}

// Start starts the service.
func Start(ctx context.Context, r Role) error { return systemctl(ctx, "start", r.name()+".service") }

// Stop stops the service until the next boot.
func Stop(ctx context.Context, r Role) error { return systemctl(ctx, "stop", r.name()+".service") }

// Restart restarts the service.
func Restart(ctx context.Context, r Role) error {
	return systemctl(ctx, "restart", r.name()+".service")
}

// Status asks the system about the service.
func Status(ctx context.Context, r Role) (State, error) {
	out, err := output(ctx, "systemctl", "show", "--property=LoadState,ActiveState,SubState", r.name()+".service")
	if err != nil {
		return State{}, err
	}
	return parseShow(out), nil
}

func parseShow(out string) State {
	p := map[string]string{}
	for line := range strings.Lines(out) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		p[k] = v
	}
	return State{Installed: p["LoadState"] == "loaded", Running: p["ActiveState"] == "active", Detail: p["ActiveState"] + " (" + p["SubState"] + ")"}
}

// LogFile is empty: the journal keeps what the service prints.
func LogFile(Role) string { return "" }

// Logs is the command that shows what the service prints.
func Logs(r Role) string { return "journalctl -u " + r.name() }

// Run runs fn. systemd stops it with a signal.
func Run(_ Role, fn func(context.Context) error) error { return untilSignal(fn) }
