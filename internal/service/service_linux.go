package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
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
	text, err := renderUnit(program, d)
	if err != nil {
		panic(err)
	}
	return text
}

func validateUnitValue(label, s string) error {
	if strings.ContainsAny(s, "\r\n\x00") {
		return fmt.Errorf("%s contains control characters", label)
	}
	return nil
}

func validateUnitDef(d Definition) error {
	for _, a := range d.Args {
		if err := validateUnitValue("service argument", a); err != nil {
			return err
		}
	}
	for _, dir := range d.Writable {
		if err := validateUnitValue("writable path", dir); err != nil {
			return err
		}
	}
	for _, f := range d.Files {
		if err := validateUnitValue("file path", f); err != nil {
			return err
		}
	}
	return nil
}

func inHomeDir(dir string) bool {
	for _, home := range []string{"/home/", "/root/", "/run/user/"} {
		if strings.HasPrefix(dir+"/", home) {
			return true
		}
	}
	return false
}

// isSystemParentDir reports broad OS directories that must not be granted
// writable access under ProtectSystem=strict.
func isSystemParentDir(dir string) bool {
	switch filepath.Clean(dir) {
	case "/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib32", "/lib64",
		"/media", "/mnt", "/opt", "/proc", "/root", "/run", "/run/user",
		"/sbin", "/srv", "/sys", "/tmp", "/usr", "/usr/bin", "/usr/lib",
		"/usr/local", "/usr/sbin", "/usr/share", "/var", "/var/cache",
		"/var/lib", "/var/log", "/var/run", "/var/spool", "/var/tmp":
		return true
	}
	return false
}

// ValidateWritableDir reports whether dir is safe to list in a systemd
// ReadWritePaths directive for the agent service.
func ValidateWritableDir(dir string) error {
	if err := validateUnitValue("writable path", dir); err != nil {
		return err
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("writable path %s must be an absolute path", dir)
	}
	if isSystemParentDir(dir) {
		clean := filepath.Clean(dir)
		return fmt.Errorf("writable path %s is a system directory; use a dedicated subdirectory under %s instead", dir, clean)
	}
	return nil
}

// ServerSetupOwner returns the server service account that should own a
// freshly initialized SQLite data directory on Linux. allowAdopt is true only
// for the default StateDirectory, matching letWrite.
func ServerSetupOwner(ctx context.Context, d Definition) (uid, gid int, name string, allowAdopt, ok bool, err error) {
	if len(d.Writable) == 0 {
		return 0, 0, "", false, false, nil
	}
	dir := d.Writable[0]
	if inHomeDir(dir) {
		return 0, 0, "", false, false, fmt.Errorf("the server has no access to home directories, choose another place than %s", dir)
	}
	as, err := account(ctx)
	if err != nil {
		return 0, 0, "", false, false, err
	}
	return int(as.Uid), int(as.Gid), Account, isDefaultStateDir(dir), true, nil
}

func isDefaultStateDir(dir string) bool {
	return dir == stateDir || (filepath.Clean(dir) == stateDir && !slices.Contains(strings.Split(dir, "/"), ".."))
}

// renderUnit builds and validates the text of the systemd unit.
func renderUnit(program string, d Definition) (string, error) {
	if err := validateUnitValue("executable path", program); err != nil {
		return "", err
	}
	if err := validateUnitDef(d); err != nil {
		return "", err
	}
	exec := quote(program) + " " + string(d.Role)
	for _, a := range d.Args {
		exec += " " + quote(a)
	}
	var mounts, writable string
	for _, dir := range d.Writable {
		if d.Role == Agent {
			if err := ValidateWritableDir(dir); err != nil {
				return "", err
			}
		}
		mounts += "RequiresMountsFor=" + quote(dir) + "\n"
		writable += "ReadWritePaths=" + quote("-"+dir) + "\n" // it starts without them as well
	}
	if d.Role == Server {
		return `[Unit]
Description=Runherd server
After=network-online.target postgresql.service
Wants=network-online.target
` + mounts + `StartLimitIntervalSec=0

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
`, nil
	}
	// The agent needs root for KVM, network interfaces and the firewall. It
	// starts VMs as users without any rights. KillMode leaves them alone when the
	// agent is restarted or updated, OOMPolicy when memory runs out and one of them
	// has to go.
	protectHome := "ProtectHome=yes\n"
	for _, dir := range d.Writable {
		if inHomeDir(dir) {
			protectHome = ""
			break
		}
	}
	gpuSettings := ""
	if d.GPU {
		gpuSettings = "LimitMEMLOCK=infinity\n"
	}
	gpuDevices := ""
	if d.GPU {
		gpuDevices = "DeviceAllow=/dev/iommu rw\nDeviceAllow=char-vfio-dev rw\n"
	}
	return `[Unit]
Description=Runherd agent
After=network-online.target nftables.service docker.service
Wants=network-online.target
` + mounts + `StartLimitIntervalSec=0

[Service]
ExecStart=` + exec + `
Restart=always
RestartSec=2
KillMode=process
OOMPolicy=continue
Slice=` + sliceName + `
StateDirectory=runherd/agent
StateDirectoryMode=0700
` + writable + `UMask=0077
LimitNOFILE=1048576
` + gpuSettings + `TasksMax=infinity
OOMScoreAdjust=-500
NoNewPrivileges=yes
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW CAP_NET_BIND_SERVICE CAP_SETUID CAP_SETGID CAP_SYS_ADMIN CAP_SYS_NICE CAP_SYS_RESOURCE CAP_KILL CAP_CHOWN CAP_FOWNER CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH
DevicePolicy=closed
DeviceAllow=/dev/kvm rw
DeviceAllow=/dev/vhost-net rw
DeviceAllow=/dev/net/tun rw
` + gpuDevices + `ProtectSystem=strict
` + protectHome + `ProtectClock=yes
ProtectHostname=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
PrivateTmp=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
`, nil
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

// systemBin picks the first existing absolute path from a fixed trusted list
// so privileged commands are never resolved through PATH.
func systemBin(paths ...string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return paths[0]
}

func systemctlBin() string  { return systemBin("/usr/bin/systemctl", "/bin/systemctl") }
func useraddBin() string    { return systemBin("/usr/sbin/useradd", "/sbin/useradd") }
func testBin() string       { return systemBin("/usr/bin/test", "/bin/test") }
func journalctlBin() string { return systemBin("/usr/bin/journalctl", "/bin/journalctl") }

func systemctl(ctx context.Context, args ...string) error {
	_, err := output(ctx, systemctlBin(), args...)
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
func rootOnly(path string) bool { return rootOnlyFor(path, 0) }

func safeRootOwner(info fs.FileInfo, ownerUID uint32) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == ownerUID
}

func rootOnlyFor(path string, ownerUID uint32) bool {
	const maxHops = 16
	cur := path
	for range maxHops {
		if cur == "" || !filepath.IsAbs(cur) || strings.ContainsRune(cur, 0) {
			return false
		}
		parts := strings.Split(cur, "/")[1:]
		prefix := "/"
		info, err := os.Lstat(prefix)
		if err != nil || !safeRootOwner(info, ownerUID) || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
			return false
		}
		restarted := false
		for i, part := range parts {
			if part == "" || part == "." || part == ".." {
				return false
			}
			next := filepath.Join(prefix, part)
			info, err = os.Lstat(next)
			if err != nil || !safeRootOwner(info, ownerUID) {
				return false
			}
			if info.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(next)
				if err != nil {
					return false
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(prefix, target)
				} else {
					target = filepath.Clean(target)
				}
				rest := strings.Join(parts[i+1:], "/")
				if rest != "" {
					cur = target + "/" + rest
				} else {
					cur = target
				}
				restarted = true
				break
			}
			if i < len(parts)-1 {
				if !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
					return false
				}
			} else if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
				return false
			}
			prefix = next
		}
		if !restarted {
			return true
		}
	}
	return false
}

type linuxInstallDeps struct {
	unitDir    string
	checkStart func(ctx context.Context, r Role, name string) error
	prepServer func(ctx context.Context, d Definition) error
	place      func() (*placedBinary, error)
	run        func(ctx context.Context, args ...string) error
	status     func(ctx context.Context, r Role) (State, error)
	settle     func(ctx context.Context, r Role) error
}

func parseIsEnabled(out string) string {
	for line := range strings.Lines(out) {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	return ""
}

// checkLinuxRestartAllowed refuses masked units before modifying binaries or
// unit files. Disabled units remain allowed on Linux because `systemctl restart`
// starts them while keeping boot auto-start disabled (e.g. packaging/postinstall.sh).
func checkLinuxRestartAllowed(ctx context.Context, r Role, name string, runOut func(context.Context, ...string) (string, error)) error {
	out, err := runOut(ctx, "is-enabled", name)
	state := parseIsEnabled(out)
	if state == "masked" || state == "masked-runtime" {
		return fmt.Errorf("the service %s is %s; unmask it before restarting", r.name(), state)
	}
	if state == "" && err != nil {
		return err
	}
	return nil
}

func placeForInstall(dir, name string, safe func(path string) bool) (*placedBinary, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if safe != nil && safe(self) {
		return &placedBinary{path: self}, nil
	}
	if err := validatePlaceTarget(dir, name); err != nil {
		return nil, err
	}
	return placeFileManaged(self, dir, name, true, 0, true)
}

type fileSnapshot struct {
	path    string
	existed bool
	data    []byte
	perm    fs.FileMode
	written []byte
	valid   bool
}

func snapshotRegularFile(path string) (fileSnapshot, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileSnapshot{path: path, valid: true}, nil
	}
	if err != nil {
		return fileSnapshot{}, err
	}
	if !info.Mode().IsRegular() {
		return fileSnapshot{path: path}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	return fileSnapshot{
		path:    path,
		existed: true,
		data:    data,
		perm:    info.Mode().Perm(),
		valid:   true,
	}, nil
}

func (s fileSnapshot) restore() error {
	if !s.valid || s.written == nil {
		return nil
	}
	cur, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !s.existed {
			return nil
		}
		return err
	}
	if !bytes.Equal(cur, s.written) {
		return fmt.Errorf("%s changed externally; refusing to roll back", s.path)
	}
	if s.existed {
		return writeAtomic(s.path, s.data, s.perm)
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func install(ctx context.Context, d Definition) error {
	return installLinuxWith(ctx, d, linuxInstallDeps{
		unitDir: unitDir,
		checkStart: func(ctx context.Context, r Role, name string) error {
			return checkLinuxRestartAllowed(ctx, r, name, func(ctx context.Context, args ...string) (string, error) {
				return output(ctx, systemctlBin(), args...)
			})
		},
		prepServer: func(ctx context.Context, d Definition) error {
			as, err := account(ctx)
			if err != nil {
				return err
			}
			if err := letRead(settingsDir, int(as.Gid), d.Files); err != nil {
				return err
			}
			return letWriteMode(ctx, as, stateDir, d.Writable, !d.keepStart)
		},
		place: func() (*placedBinary, error) {
			return placeForInstall("/usr/local/bin", "runherd", rootOnly)
		},
		run:    systemctl,
		status: Status,
		settle: func(ctx context.Context, r Role) error {
			return settled(ctx, r, nil)
		},
	})
}

func removeDanglingWantsLink(wantsPath, unitPath string) error {
	info, err := os.Lstat(wantsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	target, err := os.Readlink(wantsPath)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(wantsPath), target)
	}
	if filepath.Clean(target) != filepath.Clean(unitPath) {
		return nil
	}
	if err := os.Remove(wantsPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func installLinuxWith(ctx context.Context, d Definition, deps linuxInstallDeps) (retErr error) {
	if err := validateUnitDef(d); err != nil {
		return err
	}
	// Validate unit directives (including Agent Writable dirs) before replacing
	// the binary or mutating service permissions/files.
	if _, err := renderUnit("/usr/local/bin/runherd", d); err != nil {
		return err
	}
	name := d.Role.name() + ".service"
	if d.keepStart && deps.checkStart != nil {
		if err := deps.checkStart(ctx, d.Role, name); err != nil {
			return err
		}
	}
	if d.Role == Server && deps.prepServer != nil {
		if err := deps.prepServer(ctx, d); err != nil {
			return err
		}
	}
	placed, err := deps.place()
	if err != nil {
		return err
	}
	unitPath := filepath.Join(deps.unitDir, name)
	wantsPath := filepath.Join(deps.unitDir, "multi-user.target.wants", name)
	var (
		sliceSnap          fileSnapshot
		unitSnap           fileSnapshot
		reloaded           bool
		wantsExistedBefore bool
		enableAttempted    bool
		startAttempted     bool
		wasActive          bool
		settledFailed      bool
		skipRollback       bool
	)
	retainBackupNote := func(base error) error {
		if placed.bakName != "" {
			return fmt.Errorf("%w (service left as-is; previous binary backup retained at %s)", base, filepath.Join(placed.dir, placed.bakName))
		}
		return fmt.Errorf("%w (service left as-is)", base)
	}
	defer func() {
		if retErr == nil || skipRollback {
			return
		}
		if startAttempted && ctx.Err() != nil {
			retErr = retainBackupNote(retErr)
			return
		}
		var rbErrs []error
		if startAttempted && (!unitSnap.existed || settledFailed) {
			if stopErr := deps.run(ctx, "stop", name); stopErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("stop %s during rollback: %w", name, stopErr))
				retErr = retainBackupNote(retErr)
				return
			}
		}
		wantsChanged := false
		if enableAttempted && !wantsExistedBefore {
			wantsChanged = true
			if ctx.Err() == nil {
				_ = deps.run(ctx, "disable", name)
			}
			if wErr := removeDanglingWantsLink(wantsPath, unitPath); wErr != nil {
				rbErrs = append(rbErrs, fmt.Errorf("remove wants link %s: %w", wantsPath, wErr))
			}
		}
		uErr := unitSnap.restore()
		if uErr != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback %s: %w", unitSnap.path, uErr))
		}
		sErr := sliceSnap.restore()
		if sErr != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback %s: %w", sliceSnap.path, sErr))
		}
		if reloaded && (unitSnap.written != nil || sliceSnap.written != nil || wantsChanged) && ctx.Err() == nil {
			_ = deps.run(ctx, "daemon-reload")
		}
		bErr := placed.rollback()
		if bErr != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback %s: %w", placed.path, bErr))
		}
		if settledFailed && unitSnap.existed && wasActive && uErr == nil && sErr == nil && bErr == nil && ctx.Err() == nil {
			if rErr := deps.run(ctx, "restart", name); rErr != nil {
				rbErrs = append(rbErrs, fmt.Errorf("restart previous %s: %w", name, rErr))
			}
		}
		if len(rbErrs) > 0 {
			retErr = errors.Join(append([]error{retErr}, rbErrs...)...)
		}
	}()

	text, err := renderUnit(placed.path, d)
	if err != nil {
		return err
	}
	if d.Role == Agent {
		slicePath := filepath.Join(deps.unitDir, sliceName)
		snap, err := snapshotRegularFile(slicePath)
		if err != nil {
			return err
		}
		sliceBytes := []byte(slice)
		if !snap.existed || !bytes.Equal(snap.data, sliceBytes) || snap.perm != 0o644 {
			if err := writeAtomic(slicePath, sliceBytes, 0o644); err != nil {
				return err
			}
			snap.written = sliceBytes
			sliceSnap = snap
		}
	}
	snap, err := snapshotRegularFile(unitPath)
	if err != nil {
		return err
	}
	if snap.existed && deps.status != nil {
		if st, stErr := deps.status(ctx, d.Role); stErr == nil {
			wasActive = st.Running
		}
	}
	unitBytes := []byte(text)
	if !snap.existed || !bytes.Equal(snap.data, unitBytes) || snap.perm != 0o644 {
		if err := writeAtomic(unitPath, unitBytes, 0o644); err != nil {
			return err
		}
		snap.written = unitBytes
		unitSnap = snap
	} else {
		unitSnap = snap
	}
	if err := deps.run(ctx, "daemon-reload"); err != nil {
		return err
	}
	reloaded = true
	if !d.keepStart {
		if _, lErr := os.Lstat(wantsPath); !errors.Is(lErr, fs.ErrNotExist) {
			wantsExistedBefore = true
		}
		enableAttempted = true
		if err := deps.run(ctx, "enable", name); err != nil {
			return err
		}
	}
	startAttempted = true
	if err := deps.run(ctx, "restart", name); err != nil {
		if ctx.Err() != nil {
			skipRollback = true
			return retainBackupNote(err)
		}
		settledFailed = true
		return err
	}
	if deps.settle != nil {
		if err := deps.settle(ctx, d.Role); err != nil {
			if errors.Is(err, errDidNotStayUp) {
				settledFailed = true
				return err
			}
			skipRollback = true
			return retainBackupNote(err)
		}
	}
	_ = placed.commit()
	return nil
}

// account makes sure that the server's account exists.
func account(ctx context.Context) (*syscall.Credential, error) {
	u, err := user.Lookup(Account)
	if unknown := user.UnknownUserError(""); errors.As(err, &unknown) {
		if _, err := output(ctx, useraddBin(), "--system", "--user-group", "--no-create-home", "--home-dir", "/var/lib/runherd", "--shell", "/usr/sbin/nologin", Account); err != nil {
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
		if path != dir && filepath.Dir(path) != dir {
			continue
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			continue
		}
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil {
			return errors.Join(err, f.Close())
		}
		add := fs.FileMode(0o040)
		if info.IsDir() {
			add = 0o050
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Gid != 0 || info.Mode().Perm()&0o077 != 0 || !info.IsDir() && !info.Mode().IsRegular() {
			if closeErr := f.Close(); closeErr != nil {
				return closeErr
			}
			continue
		}
		if err := errors.Join(f.Chown(-1, group), f.Chmod(info.Mode().Perm()|add), f.Close()); err != nil {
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
	return letWriteMode(ctx, as, usual, dirs, true)
}

func letWriteMode(ctx context.Context, as *syscall.Credential, usual string, dirs []string, createData bool) error {
	for i, dir := range dirs {
		err := writable(ctx, as, dir, i == 0)
		mayCreate := (errors.Is(err, fs.ErrNotExist) && (createData || i != 0)) || (err != nil && dir == usual && (createData || !errors.Is(err, fs.ErrNotExist)))
		if mayCreate {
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
	if inHomeDir(dir) { // see ProtectHome above
		return fmt.Errorf("the server has no access to home directories, choose another place than %s", dir)
	}
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	needs, lacks := "-w", "cannot write to"
	if data {
		needs, lacks = "-O", "does not own"
	}
	cmd := exec.CommandContext(ctx, testBin(), needs, dir)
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
	out, _ := output(ctx, journalctlBin(), "--no-pager", "--output=cat", "--lines=1", "--since=-3s", "_SYSTEMD_UNIT="+r.name()+".service")
	return strings.TrimSpace(out)
}

func isStopped(s State) bool {
	return !s.Running && (strings.HasPrefix(s.Detail, "inactive ") || strings.HasPrefix(s.Detail, "failed "))
}

// Remove stops the service, verifies it is stopped, disables it, and only then
// removes its unit definition. Data stays.
func Remove(ctx context.Context, r Role) error {
	return removeService(ctx, r, unitDir, systemctl, Status)
}

func removeService(
	ctx context.Context,
	r Role,
	dir string,
	run func(context.Context, ...string) error,
	status func(context.Context, Role) (State, error),
) error {
	name := r.name() + ".service"
	unitPath := filepath.Join(dir, name)
	if _, err := os.Stat(unitPath); errors.Is(err, fs.ErrNotExist) {
		return ErrNotInstalled
	} else if err != nil {
		return err
	}
	if err := run(ctx, "stop", name); err != nil {
		return err
	}
	s, err := status(ctx, r)
	if err != nil {
		return err
	}
	if !isStopped(s) {
		return fmt.Errorf("%s is still %s", name, s.Detail)
	}
	if err := run(ctx, "disable", name); err != nil {
		return err
	}
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if r == Agent {
		if e := os.Remove(filepath.Join(dir, sliceName)); e != nil && !errors.Is(e, fs.ErrNotExist) {
			return e
		}
	}
	return run(ctx, "daemon-reload")
}

func start(ctx context.Context, r Role) error { return systemctl(ctx, "start", r.name()+".service") }

// Stop stops the service until the next boot.
func Stop(ctx context.Context, r Role) error { return systemctl(ctx, "stop", r.name()+".service") }

// Status asks the system about the service.
func Status(ctx context.Context, r Role) (State, error) {
	out, err := output(ctx, systemctlBin(), "show", "--property=LoadState,ActiveState,SubState", r.name()+".service")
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
