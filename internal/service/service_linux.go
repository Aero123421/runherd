package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	unitDir = "/etc/systemd/system/"
	// Account runs the server, which needs no rights on the machine except for
	// ports such as 443.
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
StartLimitIntervalSec=0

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
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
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
	// agent is restarted or updated, OOMPolicy when memory runs out and one of them
	// has to go.
	return `[Unit]
Description=Runherd agent
After=network-online.target nftables.service docker.service
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
ExecStart=` + exec + `
Restart=always
RestartSec=2
KillMode=process
OOMPolicy=continue
Slice=` + sliceName + `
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

// slice makes the agent and its VMs step back when others need the CPU or a disk
// at the same time. That only works against everybody when it is on a level with
// the system's own slices for services and for people.
const (
	sliceName = "runherd.slice"
	slice     = `[Unit]
Description=Runherd agent and its virtual machines

[Slice]
CPUWeight=10
IOWeight=10
`
)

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

func install(ctx context.Context, d Definition) error {
	program, err := place("/usr/local/bin", "runherd", private)
	if err != nil {
		return err
	}
	if d.Role == Server {
		group, err := account(ctx)
		if err != nil {
			return err
		}
		if err := letRead(settingsDir, group, d.Files); err != nil {
			return err
		}
	}
	if d.Role == Agent {
		if err := os.WriteFile(unitDir+sliceName, []byte(slice), 0o644); err != nil {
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
	return systemctl(ctx, "restart", name)
}

// account makes sure that the server's account exists and returns its group.
func account(ctx context.Context) (group int, err error) {
	u, err := user.Lookup(Account)
	if unknown := user.UnknownUserError(""); errors.As(err, &unknown) {
		if _, err := output(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/var/lib/runherd", "--shell", "/usr/sbin/nologin", Account); err != nil {
			return 0, err
		}
		u, err = user.Lookup(Account)
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Gid)
}

const settingsDir = "/etc/runherd"

// letRead opens files in the directory for Runherd's settings to a group when
// nobody but root can read them. Files elsewhere and files that somebody shared
// with others on purpose stay as they are.
func letRead(dir string, group int, files []string) error {
	for _, path := range append([]string{dir}, files...) {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || path != dir && filepath.Dir(path) != dir {
			continue
		}
		if err != nil {
			return err
		}
		add := fs.FileMode(0o040)
		if info.IsDir() {
			add = 0o050
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Gid != 0 || info.Mode().Perm()&0o077 != 0 || !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		if err := errors.Join(os.Chown(path, -1, group), os.Chmod(path, info.Mode().Perm()|add)); err != nil {
			return err
		}
	}
	return nil
}

func lastWords(ctx context.Context, r Role) string {
	out, _ := output(ctx, "journalctl", "--no-pager", "--output=cat", "--lines=1", "_SYSTEMD_UNIT="+r.name()+".service")
	return strings.TrimSpace(out)
}

// Remove stops the service and forgets it. Data stays.
func Remove(ctx context.Context, r Role) error {
	name := r.name() + ".service"
	if _, err := os.Stat(unitDir + name); errors.Is(err, fs.ErrNotExist) {
		return ErrNotInstalled
	}
	err := errors.Join(systemctl(ctx, "disable", "--now", name), os.Remove(unitDir+name))
	if r == Agent {
		if e := os.Remove(unitDir + sliceName); !errors.Is(e, fs.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}
	return errors.Join(err, systemctl(ctx, "daemon-reload"))
}

func start(ctx context.Context, r Role) error { return systemctl(ctx, "start", r.name()+".service") }

// Stop stops the service until the next boot.
func Stop(ctx context.Context, r Role) error { return systemctl(ctx, "stop", r.name()+".service") }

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
