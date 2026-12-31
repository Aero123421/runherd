package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Aero123421/runherd/internal/private"
)

const (
	prefix  = "runherd-"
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
			writable += "ReadWritePaths=" + quote("-"+dir) + "\n" // it starts without them as well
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
StateDirectoryMode=0700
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
		return ErrNoManager
	}
	return nil
}

// rootOnly reports whether nobody else can replace the program at path.
func rootOnly(path string) bool {
	for _, dir := range []string{"/usr/", "/opt/", "/bin/", "/sbin/", "/nix/store/"} {
		if strings.HasPrefix(path, dir) {
			return true
		}
	}
	return false
}

func install(ctx context.Context, d Definition) error {
	program, err := place("/usr/local/bin", "runherd", rootOnly)
	if err != nil {
		return err
	}
	if d.Role == Server {
		as, err := account(ctx)
		if err != nil {
			return err
		}
		if err := letRead(settingsDir, int(as.Gid), d.Files); err != nil {
			return err
		}
		if err := letWrite(ctx, as, stateDir, d.Writable); err != nil {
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

// account makes sure that the server's account exists.
func account(ctx context.Context) (*syscall.Credential, error) {
	u, err := user.Lookup(Account)
	if unknown := user.UnknownUserError(""); errors.As(err, &unknown) {
		if _, err := output(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/var/lib/runherd", "--shell", "/usr/sbin/nologin", Account); err != nil {
			return nil, err
		}
		u, err = user.Lookup(Account)
	}
	if err != nil {
		return nil, err
	}
	groups, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	var ids []uint32
	for _, s := range append([]string{u.Uid, u.Gid}, groups...) {
		id, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil, err
		}
		ids = append(ids, uint32(id))
	}
	return &syscall.Credential{Uid: ids[0], Gid: ids[1], Groups: ids[2:]}, nil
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

const stateDir = "/var/lib/runherd/server" // StateDirectory in the unit

// letWrite makes those of the server's directories that do not exist, gives it the
// files in the first one, where a backup may have been put back, and makes sure that
// it can write to all of them. Only the usual directory certainly has no other use,
// so it takes that one from whoever made it.
func letWrite(ctx context.Context, as *syscall.Credential, usual string, dirs []string) error {
	for i, dir := range dirs {
		err := writable(ctx, as, dir, i == 0)
		if errors.Is(err, fs.ErrNotExist) || err != nil && dir == usual {
			if err = private.Dir(dir); err == nil {
				err = os.Lchown(dir, int(as.Uid), int(as.Gid))
			}
			if err == nil {
				err = writable(ctx, as, dir, i == 0)
			}
		}
		if err == nil && i == 0 {
			err = own(as, dir)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// own gives the files in a directory to an account that may already have been there
// before: links, which could lead to files of others, stay as they are.
func own(as *syscall.Credential, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		f, err := os.OpenFile(filepath.Join(dir, e.Name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err == nil && info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1 {
			err = f.Chown(int(as.Uid), int(as.Gid))
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// check finds out whether the server can write to its directories.
func check(ctx context.Context, d Definition) error {
	as, err := account(ctx)
	if err != nil {
		return err
	}
	for i, dir := range d.Writable {
		if err := writable(ctx, as, dir, i == 0); err != nil {
			return err
		}
	}
	return nil
}

// writable finds out whether the server can write to a directory. The one for its data
// has to belong to it, because it closes that one to everybody else.
func writable(ctx context.Context, as *syscall.Credential, dir string, data bool) error {
	for _, home := range []string{"/home/", "/root/", "/run/user/"} { // see ProtectHome above
		if strings.HasPrefix(dir+"/", home) {
			return fmt.Errorf("the server has no access to home directories, choose another place than %s", dir)
		}
	}
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	needs, lacks := "-w", "cannot write to"
	if data {
		needs, lacks = "-O", "does not own"
	}
	cmd := exec.CommandContext(ctx, "test", needs, dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: as}
	err := cmd.Run()
	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		return fmt.Errorf("the server runs as the user %s, who %s %s. If nothing else uses that directory, run `sudo chown %s: %s`, "+
			"or else choose another one. The directories above it must let everybody in", Account, lacks, dir, Account, dir)
	}
	return err
}

func lastWords(ctx context.Context, r Role) string {
	// Nothing from before this start: a program that cannot be run at all says nothing.
	out, _ := output(ctx, "journalctl", "--no-pager", "--output=cat", "--lines=1", "--since=-3s", "_SYSTEMD_UNIT="+r.name()+".service")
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
func Run(ctx context.Context, _ Role, fn func(context.Context) error) error {
	return untilSignal(ctx, fn)
}
