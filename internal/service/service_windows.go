package service

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/private"
)

const (
	prefix = "runherd-"

	// fileAllAccess is the FILE_ALL_ACCESS mask emitted by SDDL "FA".
	fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff

	// Win32 constants missing from golang.org/x/sys/windows.
	fileDeleteChild                    = 0x0040
	accessAllowedObjectAceType         = 5
	accessAllowedCallbackAceType       = 9
	accessAllowedCallbackObjectAceType = 11

	// unsafeWriteMask matches any right that can modify, delete, or alter the
	// security descriptor of a binary or directory holding a privileged binary.
	unsafeWriteMask = windows.GENERIC_ALL | windows.GENERIC_WRITE |
		windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE |
		windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA |
		windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES |
		fileDeleteChild

	// Service lifecycle timeouts. Stopping must accommodate build VM teardown
	// (up to 2 minutes) while advancing CheckPoint well before WaitHint expires.
	startWaitTimeout = 30 * time.Second
	stopWaitTimeout  = 150 * time.Second
	stopWaitHint     = 30 * time.Second
	stopPingInterval = 5 * time.Second

	// trustedInstallerSIDString is NT SERVICE\TrustedInstaller.
	trustedInstallerSIDString = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

// systemProtectedDirs resolves protected Windows locations using Known Folder
// APIs. Tests override it to avoid touching system directories or clashing with
// t.TempDir() under user profiles.
var systemProtectedDirs = lookupProtectedDirs

type protectedDirSet struct {
	// subtrees rejects the directory itself, anything below it, and any ancestor.
	subtrees []string
	// exactOrAncestors rejects the directory itself and any ancestor, while
	// allowing specific subdirectories (such as ProgramData\Runherd\logs).
	exactOrAncestors []string
}

func lookupProtectedDirs() (protectedDirSet, error) {
	var set protectedDirSet
	required := []*windows.KNOWNFOLDERID{
		windows.FOLDERID_Windows,
		windows.FOLDERID_System,
		windows.FOLDERID_ProgramFiles,
		windows.FOLDERID_UserProfiles,
	}
	for _, id := range required {
		p, err := windows.KnownFolderPath(id, windows.KF_FLAG_DEFAULT)
		if err != nil {
			return set, fmt.Errorf("locate protected Windows folder: %w", err)
		}
		set.subtrees = append(set.subtrees, filepath.Clean(p))
	}
	optional := []*windows.KNOWNFOLDERID{
		windows.FOLDERID_SystemX86,
		windows.FOLDERID_ProgramFilesX86,
		windows.FOLDERID_ProgramFilesX64,
		windows.FOLDERID_Public,
	}
	for _, id := range optional {
		if p, err := windows.KnownFolderPath(id, windows.KF_FLAG_DEFAULT); err == nil && p != "" {
			set.subtrees = append(set.subtrees, filepath.Clean(p))
		}
	}
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DEFAULT)
	if err != nil {
		return set, fmt.Errorf("locate ProgramData known folder: %w", err)
	}
	set.exactOrAncestors = append(set.exactOrAncestors, filepath.Clean(pd))
	return set, nil
}

// open connects to the service manager and finds the service. The error is
// ErrNotInstalled, with a manager, when there is none.
func open(r Role) (*mgr.Mgr, *mgr.Service, error) {
	m, err := mgr.Connect()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		err = errElevate
	}
	if err != nil {
		return nil, nil, err
	}
	s, err := m.OpenService(r.name())
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return m, nil, ErrNotInstalled
	}
	if err != nil {
		_ = m.Disconnect()
		return nil, nil, err
	}
	return m, s, nil
}

func with(r Role, fn func(*mgr.Service) error) error {
	m, s, err := open(r)
	if m != nil {
		defer m.Disconnect()
	}
	if err != nil {
		return err
	}
	defer s.Close()
	return fn(s)
}

// Allowed reports whether this person can install services, and what to do if
// not. It also closes the directory for settings and data to everybody else.
func Allowed() error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errElevate
	}
	return private.SettingsDir(config.DefaultDir(""))
}

var errElevate = errors.New("this needs administrator rights: open the terminal with \"Run as administrator\"")

func validateInstallDirs(d Definition) error {
	return validateInstallDirsFor(d, nil)
}

func validateInstallDirsFor(d Definition, serviceSID *windows.SID) error {
	protected, err := systemProtectedDirs()
	if err != nil {
		return err
	}
	settings := config.DefaultDir("")
	for _, dir := range d.Writable {
		if err := private.CheckDir(dir); err != nil {
			return err
		}
		if within(dir, settings) {
			return fmt.Errorf("%s has the settings in it, which the server must not change; "+
				"choose another directory for data_dir, audit.file and log.file, such as %s", dir, config.DefaultDir("logs"))
		}
		if err := rejectProtectedDir(dir, protected); err != nil {
			return err
		}
		if err := inspectInstallDirChain(dir, protected, settings, true, serviceSID); err != nil {
			return err
		}
	}
	if d.Role == Server {
		logDir := filepath.Dir(LogFile(Server))
		if err := private.CheckDir(logDir); err != nil {
			return err
		}
		if err := rejectProtectedDir(logDir, protected); err != nil {
			return err
		}
		if err := inspectInstallDirChain(logDir, protected, settings, false, serviceSID); err != nil {
			return err
		}
	}
	return nil
}

func rejectProtectedDir(dir string, protected protectedDirSet) error {
	clean := filepath.Clean(dir)
	for _, p := range protected.subtrees {
		if within(p, clean) || within(clean, p) {
			return fmt.Errorf("%s overlaps protected system directory %s; choose a dedicated Runherd directory", dir, p)
		}
	}
	for _, p := range protected.exactOrAncestors {
		if within(clean, p) {
			return fmt.Errorf("%s overlaps protected system directory %s; choose a dedicated subdirectory", dir, p)
		}
	}
	return nil
}

func programFilesDir() (string, error) {
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, windows.KF_FLAG_DEFAULT)
	if err != nil {
		return "", fmt.Errorf("locate Program Files known folder: %w", err)
	}
	if err := private.CheckDir(programs); err != nil {
		return "", fmt.Errorf("Program Files known folder %q is invalid: %w", programs, err)
	}
	if err := verifyTrustedDirChain(programs, programs); err != nil {
		return "", fmt.Errorf("Program Files known folder %q failed security check: %w", programs, err)
	}
	return filepath.Clean(programs), nil
}

type windowsService interface {
	Config() (mgr.Config, error)
	Query() (svc.Status, error)
	UpdateConfig(mgr.Config) error
	SetRecoveryActions([]mgr.RecoveryAction, uint32) error
	SetRecoveryActionsOnNonCrashFailures(bool) error
	Delete() error
	Close() error
}

type windowsMgr interface {
	CreateService(name, exepath string, c mgr.Config, args ...string) (windowsService, error)
	Disconnect() error
}

type realWindowsMgr struct{ m *mgr.Mgr }

func (r realWindowsMgr) CreateService(name, exepath string, c mgr.Config, args ...string) (windowsService, error) {
	return r.m.CreateService(name, exepath, c, args...)
}

func (r realWindowsMgr) Disconnect() error { return r.m.Disconnect() }

type windowsInstallOps struct {
	validateDirs     func(Definition, *windows.SID) error
	programFiles     func() (string, error)
	verifyDir        func(dir, aclRoot string) error
	verifyFile       func(path, aclRoot string) error
	open             func(Role) (windowsMgr, windowsService, error)
	letUse           func(context.Context, string, Definition) error
	place            func(dir, name string, safe func(string) bool) (*placedBinary, error)
	isTrustedProgram func(path, programs string) bool
	firewallPorts    func(Definition) []string
	ruleExists       func(context.Context, Role) bool
	letInPorts       func(context.Context, Role, string, []string) error
	deleteRule       func(context.Context, Role) error
	stop             func(context.Context, windowsService) error
	begin            func(context.Context, windowsService) error
	settle           func(context.Context, Role) error
}

func install(ctx context.Context, d Definition) error {
	return installWindowsWith(ctx, d, windowsInstallOps{
		validateDirs: validateInstallDirsFor,
		programFiles: programFilesDir,
		verifyDir:    verifyTrustedDirIfExists,
		verifyFile:   verifyTrustedFile,
		open: func(r Role) (windowsMgr, windowsService, error) {
			m, s, err := open(r)
			var wm windowsMgr
			if m != nil {
				wm = realWindowsMgr{m: m}
			}
			var ws windowsService
			if s != nil {
				ws = s
			}
			return wm, ws, err
		},
		letUse:           letUse,
		place:            placeManaged,
		isTrustedProgram: isTrustedProgram,
		firewallPorts:    firewallPorts,
		ruleExists:       func(ctx context.Context, r Role) bool { return rule(ctx, r, "show") == nil },
		letInPorts:       letInPorts,
		deleteRule:       func(ctx context.Context, r Role) error { return rule(ctx, r, "delete") },
		stop: func(ctx context.Context, ws windowsService) error {
			return stop(ctx, ws.(*mgr.Service))
		},
		begin: func(ctx context.Context, ws windowsService) error {
			return begin(ctx, ws.(*mgr.Service))
		},
		settle: func(ctx context.Context, r Role) error {
			return settled(ctx, r, nil)
		},
	})
}

func installWindowsWith(ctx context.Context, d Definition, ops windowsInstallOps) (retErr error) {
	if err := ops.validateDirs(d, serverServiceSID(d.Role)); err != nil {
		return err
	}
	programs, err := ops.programFiles()
	if err != nil {
		return err
	}
	installDir := filepath.Join(programs, "Runherd")
	if err := ops.verifyDir(installDir, programs); err != nil {
		return fmt.Errorf("service binary directory %q failed security check: %w", installDir, err)
	}
	ports := ops.firewallPorts(d)
	m, s, err := ops.open(d.Role)
	if m != nil {
		defer m.Disconnect()
	}
	isNew := errors.Is(err, ErrNotInstalled)
	if err != nil && !isNew {
		return err
	}
	if d.keepStart && isNew {
		return ErrNotInstalled
	}
	// Register s.Close before the rollback defer so LIFO execution keeps the
	// service handle open throughout rollback for both new and existing services.
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	args := append([]string{string(d.Role)}, d.Args...)
	conf := mgr.Config{
		ServiceType: windows.SERVICE_WIN32_OWN_PROCESS, StartType: mgr.StartAutomatic, ErrorControl: mgr.ErrorNormal,
		DisplayName: "Runherd " + string(d.Role), Description: "Runs CI jobs in virtual machines",
	}
	if d.Role == Server {
		// An account that exists only for this service and has no rights.
		conf.ServiceStartName = `NT SERVICE\` + d.Role.name()
	}
	var (
		existingConf mgr.Config
		wasRunning   bool
	)
	if !isNew {
		existingConf, err = s.Config()
		if err != nil {
			return err
		}
		conf, err = checkRestartStartConfig(conf, d.keepStart, d.Role, func() (mgr.Config, error) {
			return existingConf, nil
		})
		if err != nil {
			return err
		}
		if q, qErr := s.Query(); qErr == nil {
			wasRunning = q.State == svc.Running
		}
		if d.Role == Server {
			if err := ops.letUse(ctx, conf.ServiceStartName, d); err != nil {
				return err
			}
		}
	}
	placed, err := ops.place(installDir, "runherd.exe", func(path string) bool {
		return ops.isTrustedProgram(path, programs)
	})
	if err != nil {
		return err
	}
	var (
		createdService  bool
		stopped         bool
		configUpdated   bool
		firewallCreated bool
		startAttempted  bool
		skipRollback    bool
	)
	retainBackupNote := func(base error) error {
		if placed.backupPath != "" {
			return fmt.Errorf("%w (service left as-is; previous binary backup retained at %s)", base, placed.backupPath)
		}
		return fmt.Errorf("%w (service left as-is)", base)
	}
	defer func() {
		if retErr == nil || skipRollback {
			return
		}
		if startAttempted {
			if ctx.Err() != nil {
				retErr = retainBackupNote(retErr)
				return
			}
			if stopErr := ops.stop(ctx, s); stopErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("stop %s during rollback: %w", d.Role.name(), stopErr))
				retErr = retainBackupNote(retErr)
				return
			}
		}
		if isNew && createdService {
			if delErr := s.Delete(); delErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("remove newly created service %s: %w", d.Role.name(), delErr))
				retErr = retainBackupNote(retErr)
				return
			}
		}
		if firewallCreated && ops.ruleExists(ctx, d.Role) {
			if fwErr := ops.deleteRule(ctx, d.Role); fwErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("remove newly created firewall rule for %s: %w", d.Role.name(), fwErr))
			}
		}
		rbErr := placed.rollback()
		if rbErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("rollback %s: %w", placed.path, rbErr))
		}
		var rcErr error
		if !isNew && configUpdated {
			rcErr = s.UpdateConfig(existingConf)
			if rcErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("restore service configuration: %w", rcErr))
			}
		}
		if !isNew && stopped && wasRunning && rbErr == nil && rcErr == nil && ctx.Err() == nil {
			if startErr := ops.begin(ctx, s); startErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("restart previous %s: %w", d.Role.name(), startErr))
			}
		}
	}()
	if err := ops.verifyFile(placed.path, programs); err != nil {
		return fmt.Errorf("service binary %q failed security check: %w", placed.path, err)
	}
	conf.BinaryPathName = windows.ComposeCommandLine(append([]string{placed.path}, args...))
	if isNew {
		if s, err = m.CreateService(d.Role.name(), placed.path, conf, args...); err != nil {
			s = nil
			return err
		}
		createdService = true
	} else {
		if err := ops.stop(ctx, s); err != nil {
			return err
		}
		stopped = true
		if err := s.UpdateConfig(conf); errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			return errors.New("Windows still holds the service that was removed: close Services, Task Manager and whatever else shows it, and try again")
		} else if err != nil {
			return err
		}
		configUpdated = true
	}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 2 * time.Second}, {Type: mgr.ServiceRestart, Delay: 10 * time.Second}, {Type: mgr.ServiceRestart, Delay: time.Minute},
	}, 24*60*60); err != nil {
		return err
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return err
	}
	if isNew && d.Role == Server {
		if err := ops.letUse(ctx, conf.ServiceStartName, d); err != nil {
			return err
		}
	}
	ruleExistedBefore := ops.ruleExists(ctx, d.Role)
	if !ruleExistedBefore && len(ports) > 0 {
		firewallCreated = true
	}
	if err := ops.letInPorts(ctx, d.Role, placed.path, ports); err != nil {
		return err
	}
	startAttempted = true
	if err := ops.begin(ctx, s); err != nil {
		if ctx.Err() != nil {
			skipRollback = true
			return retainBackupNote(err)
		}
		return err
	}
	if ops.settle != nil {
		if err := ops.settle(ctx, d.Role); err != nil {
			if errors.Is(err, errDidNotStayUp) {
				return err
			}
			skipRollback = true
			return retainBackupNote(err)
		}
	}
	_ = placed.commit()
	return nil
}

// checkRestartStartConfig preserves existing startup settings during Restart
// and refuses StartDisabled services before stopping or modifying anything.
func checkRestartStartConfig(conf mgr.Config, keepStart bool, r Role, readConfig func() (mgr.Config, error)) (mgr.Config, error) {
	conf, err := applyExistingStartConfig(conf, keepStart, readConfig)
	if err != nil {
		return mgr.Config{}, err
	}
	if keepStart && conf.StartType == mgr.StartDisabled {
		return mgr.Config{}, fmt.Errorf("the service %s is disabled; enable it before restarting, or run `runherd service install %s`", r.name(), r)
	}
	return conf, nil
}

// applyExistingStartConfig preserves the administrator's startup settings only
// when keepStart is true (service.Restart). When false (service.Install), conf
// keeps mgr.StartAutomatic so disabled or manual services are restored.
func applyExistingStartConfig(conf mgr.Config, keepStart bool, readConfig func() (mgr.Config, error)) (mgr.Config, error) {
	if !keepStart {
		return conf, nil
	}
	existing, err := readConfig()
	if err != nil {
		return mgr.Config{}, err
	}
	return mergeStartConfig(conf, existing), nil
}

// mergeStartConfig preserves the administrator's StartType and DelayedAutoStart
// settings when updating an existing service (e.g. during restart/upgrade).
func mergeStartConfig(conf, existing mgr.Config) mgr.Config {
	conf.StartType = existing.StartType
	conf.DelayedAutoStart = existing.DelayedAutoStart
	return conf
}

func serverServiceSID(r Role) *windows.SID {
	if r != Server {
		return nil
	}
	return virtualServiceSID(r.name())
}

// virtualServiceSID derives the deterministic Windows virtual service account SID
// (S-1-5-80-<5 little-endian uint32s of SHA-1(UTF-16LE(UPPER(name)))>).
func virtualServiceSID(service string) *windows.SID {
	units := utf16.Encode([]rune(strings.ToUpper(service)))
	raw := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], u)
	}
	sum := sha1.Sum(raw)
	s := fmt.Sprintf("S-1-5-80-%d-%d-%d-%d-%d",
		binary.LittleEndian.Uint32(sum[0:4]),
		binary.LittleEndian.Uint32(sum[4:8]),
		binary.LittleEndian.Uint32(sum[8:12]),
		binary.LittleEndian.Uint32(sum[12:16]),
		binary.LittleEndian.Uint32(sum[16:20]),
	)
	sid, err := windows.StringToSid(s)
	if err != nil {
		return nil
	}
	return sid
}

// letUse makes the server's directories and lets its account use them and read the
// files in the directory for settings as well as a default master.key in the
// server's data directory when it cannot inherit the directory grant. Files
// elsewhere stay as they are.
// All permission changes are performed via validated open handles to avoid
// symlink/reparse redirection and TOCTOU races.
func letUse(_ context.Context, account string, d Definition) error {
	accountSID, _, _, err := windows.LookupSID("", account)
	if err != nil || accountSID == nil || !accountSID.IsValid() {
		if err == nil {
			err = errors.New("resolved SID is invalid")
		}
		return fmt.Errorf("resolve service account %q: %w", account, err)
	}
	if err := validateInstallDirsFor(d, accountSID); err != nil {
		return err
	}
	protected, err := systemProtectedDirs()
	if err != nil {
		return err
	}
	tok := windows.GetCurrentProcessToken()
	me, err := tok.GetTokenUser()
	if err != nil {
		return err
	}
	elevated := tok.IsElevated()
	serviceSID := serverServiceSID(d.Role)
	settings := config.DefaultDir("")
	logDir := filepath.Dir(LogFile(Server))
	dirs := append([]string{logDir}, d.Writable...)
	for i, dir := range dirs {
		isWritable := i > 0
		if err := ensureServiceDir(dir, d.Role.name()); err != nil {
			return err
		}
		// private.Admins would take the server's files in settings\... for planted ones.
		protect := within(settings, dir)
		if err := validateAndGrantDir(dir, accountSID, me.User.Sid, serviceSID, protected, settings, isWritable, protect, elevated); err != nil {
			return err
		}
	}
	var dataDir string
	if len(d.Writable) > 0 {
		dataDir = d.Writable[0]
	}
	for _, file := range d.Files {
		dir := settings
		key := isDefaultMasterKeyFile(file, dataDir)
		if key {
			dir = dataDir
		} else if !isFileInDir(file, settings) {
			continue
		}
		realDir, err := resolveDirNoReparse(dir)
		if err != nil {
			return err
		}
		if err := validateAndGrantFile(file, accountSID, me.User.Sid, serviceSID, realDir, key, elevated); err != nil {
			return err
		}
	}
	return nil
}

func ensureServiceDir(dir, serviceName string) error {
	err := inspectOneDirNoReparse(dir)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return private.Ensure(dir, serviceName)
	}
	return err
}

func validateAndGrantDir(dir string, accountSID, me, serviceSID *windows.SID, protected protectedDirSet, settings string, forbidSettingsAncestor, protect, elevated bool) error {
	if err := inspectDirNoReparseChain(dir); err != nil {
		return err
	}
	h, hasWriteOwner, err := openForSecurityFor(dir, true, windows.READ_CONTROL|windows.WRITE_DAC, elevated)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err := checkHandleType(h, dir, true); err != nil {
		return err
	}
	realPath, err := finalPathByHandle(h)
	if err != nil {
		return &os.PathError{Op: "resolve", Path: dir, Err: err}
	}
	if err := rejectProtectedDir(realPath, protected); err != nil {
		return err
	}
	if forbidSettingsAncestor {
		realSettings := settings
		if rs, err := resolveDirNoReparse(settings); err == nil {
			realSettings = rs
		}
		if within(realPath, realSettings) {
			return fmt.Errorf("%s resolves to %s, which contains the settings directory %s", dir, realPath, realSettings)
		}
	}
	if err := checkHandleOwner(h, dir, me, accountSID, serviceSID); err != nil {
		return err
	}
	return grantHandle(h, dir, accountSID, me, serviceSID, fileAllAccess, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE, protect, true, elevated, hasWriteOwner, false)
}

func isFileInDir(file, dir string) bool {
	if file == "" || dir == "" || private.CheckDir(file) != nil {
		return false
	}
	return strings.EqualFold(normalizeDOSPath(filepath.Dir(file)), normalizeDOSPath(filepath.Clean(dir)))
}

func isDefaultMasterKeyFile(file, dataDir string) bool {
	return isFileInDir(file, dataDir) &&
		strings.EqualFold(filepath.Base(file), "master.key")
}

func checkMasterKeyFinalPath(realFile, realDataDir string) error {
	if !strings.EqualFold(filepath.Dir(realFile), realDataDir) ||
		!strings.EqualFold(filepath.Base(realFile), "master.key") {
		return fmt.Errorf("master key resolves to %s, outside %s", realFile, filepath.Join(realDataDir, "master.key"))
	}
	return nil
}

func needsMasterKeyGrant(control windows.SECURITY_DESCRIPTOR_CONTROL, acl *windows.ACL, accountSID *windows.SID) bool {
	if control&windows.SE_DACL_PROTECTED != 0 || acl == nil || accountSID == nil {
		return true
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			return true
		}
		if sid, ok := aceSID(ace); ok && sid.Equals(accountSID) &&
			ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE &&
			ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0 &&
			ace.Mask&windows.FILE_GENERIC_READ == windows.FILE_GENERIC_READ {
			return false
		}
	}
	return true
}

func checkHandleNotHardLink(h windows.Handle, path string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.NumberOfLinks > 1 {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("hard link is not allowed")}
	}
	return nil
}

func validateAndGrantFile(file string, accountSID, me, serviceSID *windows.SID, realDir string, key, elevated bool) error {
	h, hasWriteOwner, err := openForSecurityFor(file, false, windows.READ_CONTROL|windows.WRITE_DAC, elevated)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err := checkHandleType(h, file, false); err != nil {
		return err
	}
	realFile, err := finalPathByHandle(h)
	if err != nil {
		return &os.PathError{Op: "resolve", Path: file, Err: err}
	}
	noHardLink := key || strings.EqualFold(filepath.Base(realFile), "master.key")
	if noHardLink {
		if err := checkHandleNotHardLink(h, file); err != nil {
			return err
		}
	}
	if key {
		// A protected key created before the service was installed cannot
		// inherit the grant on the data directory. Leave inherited keys alone.
		if err := checkMasterKeyFinalPath(realFile, realDir); err != nil {
			return err
		}
		sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return &os.PathError{Op: "inspect", Path: file, Err: err}
		}
		_, oldACL, control, err := checkServiceSD(sd, file, me, accountSID, serviceSID)
		if err != nil {
			return err
		}
		if !needsMasterKeyGrant(control, oldACL, accountSID) {
			return nil
		}
	} else if !strings.EqualFold(filepath.Dir(realFile), realDir) {
		return fmt.Errorf("%s resolves to %s, outside settings directory %s", file, realFile, realDir)
	}
	return grantHandle(h, file, accountSID, me, serviceSID, windows.FILE_GENERIC_READ, 0, false, false, elevated, hasWriteOwner, noHardLink)
}

func openForSecurityFor(path string, isDir bool, access uint32, elevated bool) (windows.Handle, bool, error) {
	if elevated {
		h, err := openForSecurity(path, isDir, access|windows.WRITE_OWNER)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return h, err == nil, err
		}
	}
	h, err := openForSecurity(path, isDir, access)
	return h, false, err
}

func checkServiceSD(sd *windows.SECURITY_DESCRIPTOR, path string, me, accountSID, serviceSID *windows.SID) (*windows.SID, *windows.ACL, windows.SECURITY_DESCRIPTOR_CONTROL, error) {
	owner, _, err := sd.Owner()
	if err != nil {
		return nil, nil, 0, &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if err := checkOwnerSID(owner, path, me, accountSID, serviceSID); err != nil {
		return nil, nil, 0, err
	}
	control, _, err := sd.Control()
	if err != nil {
		return nil, nil, 0, &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return nil, nil, 0, fmt.Errorf("%s has no access control list; restrict its permissions before granting service access", path)
	}
	oldACL, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && (oldACL == nil || oldACL.AceCount == 0)) {
		return nil, nil, 0, fmt.Errorf("%s has a null or empty access control list; restrict its permissions before granting service access", path)
	}
	if err != nil {
		return nil, nil, 0, &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	for i := uint32(0); i < uint32(oldACL.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(oldACL, i, &ace); err != nil {
			return nil, nil, 0, &os.PathError{Op: "inspect", Path: path, Err: err}
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return nil, nil, 0, fmt.Errorf("%s has an unsupported access control entry; restrict its permissions before granting service access", path)
		}
		sid, ok := aceSID(ace)
		if !ok || !isTrustedServiceACESID(sid, me, accountSID, serviceSID) {
			return nil, nil, 0, fmt.Errorf("%s grants access to %s, which is not trusted for a Runherd service path", path, sidName(sid))
		}
	}
	return owner, oldACL, control, nil
}

func isTrustedServiceACESID(sid, me, accountSID, serviceSID *windows.SID) bool {
	if sid == nil || !sid.IsValid() {
		return false
	}
	return sid.IsWellKnown(windows.WinLocalSystemSid) ||
		sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		sid.IsWellKnown(windows.WinCreatorOwnerRightsSid) ||
		isTrustedInstallerSID(sid) ||
		(me != nil && sid.Equals(me)) ||
		(accountSID != nil && sid.Equals(accountSID)) ||
		(serviceSID != nil && sid.Equals(serviceSID))
}

func aclHasSID(acl *windows.ACL, target *windows.SID) bool {
	if acl == nil || target == nil {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			continue
		}
		sid, ok := aceSID(ace)
		if ok && sid.Equals(target) {
			return true
		}
	}
	return false
}

func aclHasFullAdmin(acl *windows.ACL, requireInherit bool) bool {
	if acl == nil {
		return false
	}
	const wantFlags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if requireInherit && ace.Header.AceFlags&wantFlags != wantFlags {
			continue
		}
		if ace.Mask&windows.GENERIC_ALL == 0 && ace.Mask&fileAllAccess != fileAllAccess {
			continue
		}
		sid, ok := aceSID(ace)
		if ok && sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return true
		}
	}
	return false
}

func buildServiceACL(oldACL *windows.ACL, grantSID *windows.SID, mask windows.ACCESS_MASK, inheritance uint32, dropSID *windows.SID, clearInherited bool) (*windows.ACL, error) {
	srcACL := oldACL
	if clearInherited && oldACL != nil {
		copied, err := windows.ACLFromEntries(nil, oldACL)
		if err != nil {
			return nil, err
		}
		clearInheritedFlags(copied)
		srcACL = copied
	}
	var entries []windows.EXPLICIT_ACCESS
	if dropSID != nil && aclHasSID(srcACL, dropSID) {
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessMode:  windows.REVOKE_ACCESS,
			Inheritance: inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(dropSID),
			},
		})
	}
	entries = append(entries, windows.EXPLICIT_ACCESS{
		AccessPermissions: mask,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       inheritance,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(grantSID),
		},
	})
	return windows.ACLFromEntries(entries, srcACL)
}

func aclHasInheritedSID(acl *windows.ACL, target *windows.SID) bool {
	if acl == nil || target == nil {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			continue
		}
		if ace.Header.AceFlags&windows.INHERITED_ACE == 0 {
			continue
		}
		if sid, ok := aceSID(ace); ok && sid.Equals(target) {
			return true
		}
	}
	return false
}

func shouldDropPersonalSID(elevated bool, me, grantSID, serviceSID *windows.SID, oldACL *windows.ACL, isDir bool) bool {
	return elevated && me != nil &&
		!me.IsWellKnown(windows.WinLocalSystemSid) &&
		!me.IsWellKnown(windows.WinBuiltinAdministratorsSid) &&
		!me.Equals(grantSID) &&
		(serviceSID == nil || !me.Equals(serviceSID)) &&
		aclHasFullAdmin(oldACL, isDir)
}

func shouldClaimOwner(elevated bool, owner, me, grantSID, serviceSID *windows.SID) bool {
	return elevated && me != nil &&
		owner != nil && owner.Equals(me) &&
		!me.IsWellKnown(windows.WinLocalSystemSid) &&
		!me.IsWellKnown(windows.WinBuiltinAdministratorsSid) &&
		!me.Equals(grantSID) &&
		(serviceSID == nil || !me.Equals(serviceSID))
}

func aclHasWriteOwnerForAdmin(acl *windows.ACL) bool {
	if acl == nil {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if ace.Mask&(windows.WRITE_OWNER|windows.GENERIC_ALL) == 0 {
			continue
		}
		if sid, ok := aceSID(ace); ok && sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return true
		}
	}
	return false
}

func aclHasGrant(acl *windows.ACL, target *windows.SID, want windows.ACCESS_MASK) bool {
	if acl == nil || target == nil {
		return false
	}
	var got windows.ACCESS_MASK
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if sid, ok := aceSID(ace); ok && sid.Equals(target) {
			got |= ace.Mask
		}
	}
	return got&want == want
}

func buildWriteOwnerACL(base *windows.ACL, ba *windows.SID) (*windows.ACL, error) {
	return windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.WRITE_OWNER,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       0,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(ba),
		},
	}}, base)
}

func sameFileID(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

func verifyGrantedSD(sd *windows.SECURITY_DESCRIPTOR, path string, me, grantSID, serviceSID, dropSID *windows.SID, mask windows.ACCESS_MASK, requireProtected, forbidAdminWO bool) error {
	owner, acl, control, err := checkServiceSD(sd, path, me, grantSID, serviceSID)
	if err != nil {
		return err
	}
	if !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) && !owner.IsWellKnown(windows.WinLocalSystemSid) {
		return fmt.Errorf("%s owner is %s after claiming ownership, expected Administrators or SYSTEM", path, sidName(owner))
	}
	if requireProtected && control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("%s access control list is not protected after granting service access", path)
	}
	if dropSID != nil && aclHasSID(acl, dropSID) {
		return fmt.Errorf("%s still grants access to %s after granting service access", path, sidName(dropSID))
	}
	if !aclHasGrant(acl, grantSID, mask) {
		return fmt.Errorf("%s does not grant expected access (0x%x) to %s", path, mask, sidName(grantSID))
	}
	if forbidAdminWO && aclHasWriteOwnerForAdmin(acl) {
		return fmt.Errorf("%s retained temporary WRITE_OWNER access for Administrators", path)
	}
	return nil
}

type grantOps struct {
	getSD       func(h windows.Handle) (*windows.SECURITY_DESCRIPTOR, error)
	setSecurity func(h windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error
	fileID      func(h windows.Handle) (windows.ByHandleFileInformation, error)
	finalPath   func(h windows.Handle) (string, error)
	reopen      func(path string) (windows.Handle, error)
	close       func(h windows.Handle)
}

func grantHandle(h windows.Handle, path string, sid, me, serviceSID *windows.SID, mask windows.ACCESS_MASK, inheritance uint32, protect, isDir, elevated, hasWriteOwner, noHardLink bool) error {
	return grantHandleWith(h, path, sid, me, serviceSID, mask, inheritance, protect, isDir, elevated, hasWriteOwner, grantOps{
		getSD: func(target windows.Handle) (*windows.SECURITY_DESCRIPTOR, error) {
			return windows.GetSecurityInfo(target, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		},
		setSecurity: func(target windows.Handle, secInfo windows.SECURITY_INFORMATION, owner *windows.SID, acl *windows.ACL) error {
			return windows.SetSecurityInfo(target, windows.SE_FILE_OBJECT, secInfo, owner, nil, acl, nil)
		},
		fileID: func(target windows.Handle) (windows.ByHandleFileInformation, error) {
			var info windows.ByHandleFileInformation
			err := windows.GetFileInformationByHandle(target, &info)
			return info, err
		},
		finalPath: finalPathByHandle,
		reopen: func(targetPath string) (windows.Handle, error) {
			reopened, err := openForSecurity(targetPath, isDir, windows.READ_CONTROL|windows.WRITE_OWNER)
			if err != nil {
				return 0, err
			}
			if err := checkHandleType(reopened, path, isDir); err != nil {
				_ = windows.CloseHandle(reopened)
				return 0, err
			}
			if noHardLink {
				if err := checkHandleNotHardLink(reopened, path); err != nil {
					_ = windows.CloseHandle(reopened)
					return 0, err
				}
			}
			return reopened, nil
		},
		close: func(target windows.Handle) {
			_ = windows.CloseHandle(target)
		},
	})
}

func grantHandleWith(h windows.Handle, path string, sid, me, serviceSID *windows.SID, mask windows.ACCESS_MASK, inheritance uint32, protect, isDir, elevated, hasWriteOwner bool, ops grantOps) error {
	sd, err := ops.getSD(h)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	owner, oldACL, control, err := checkServiceSD(sd, path, me, sid, serviceSID)
	if err != nil {
		return err
	}
	var dropSID *windows.SID
	if shouldDropPersonalSID(elevated, me, sid, serviceSID, oldACL, isDir) {
		dropSID = me
	}
	wasProtected := control&windows.SE_DACL_PROTECTED != 0
	makeProtected := protect || wasProtected ||
		(!isDir && dropSID != nil && aclHasInheritedSID(oldACL, dropSID))
	newACL, err := buildServiceACL(oldACL, sid, mask, inheritance, dropSID, makeProtected)
	if err != nil {
		return &os.PathError{Op: "build ACL", Path: path, Err: err}
	}
	daclSecInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if makeProtected {
		clearInheritedFlags(newACL)
		daclSecInfo |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	needOwner := shouldClaimOwner(elevated, owner, me, sid, serviceSID)
	var ba *windows.SID
	if needOwner {
		ba, err = windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return err
		}
	}
	if !needOwner || hasWriteOwner {
		secInfo := daclSecInfo
		if needOwner {
			secInfo |= windows.OWNER_SECURITY_INFORMATION
		}
		if err := ops.setSecurity(h, secInfo, ba, newACL); err != nil {
			return &os.PathError{Op: "grant service access", Path: path, Err: err}
		}
		return nil
	}

	// Fallback handle lacks WRITE_OWNER: update the DACL first so
	// Administrators can reopen the pinned object with WRITE_OWNER, claim
	// ownership, and restore the intended DACL if temporary WRITE_OWNER was added.
	tempSecInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if wasProtected {
		tempSecInfo |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	needTempWO := !aclHasWriteOwnerForAdmin(newACL)
	if needTempWO {
		tempACL, err := buildWriteOwnerACL(oldACL, ba)
		if err != nil {
			return &os.PathError{Op: "build temporary ACL", Path: path, Err: err}
		}
		if err := ops.setSecurity(h, tempSecInfo, nil, tempACL); err != nil {
			return &os.PathError{Op: "prepare owner change", Path: path, Err: err}
		}
	} else {
		if err := ops.setSecurity(h, daclSecInfo, nil, newACL); err != nil {
			return &os.PathError{Op: "grant service access", Path: path, Err: err}
		}
	}

	rollbackTempACL := func(base error) error {
		if !needTempWO {
			return base
		}
		if rbErr := ops.setSecurity(h, tempSecInfo, nil, oldACL); rbErr != nil {
			return errors.Join(base, fmt.Errorf("restore previous ACL on %s: %w", path, rbErr))
		}
		return base
	}

	beforeID, err := ops.fileID(h)
	if err != nil {
		return rollbackTempACL(&os.PathError{Op: "stat", Path: path, Err: err})
	}
	beforePath, err := ops.finalPath(h)
	if err != nil {
		return rollbackTempACL(&os.PathError{Op: "resolve", Path: path, Err: err})
	}
	reopened, err := ops.reopen(beforePath)
	if err != nil {
		return rollbackTempACL(err)
	}
	defer ops.close(reopened)

	afterID, err := ops.fileID(reopened)
	if err != nil {
		return rollbackTempACL(&os.PathError{Op: "stat", Path: path, Err: err})
	}
	if !sameFileID(beforeID, afterID) {
		return rollbackTempACL(&os.PathError{Op: "open", Path: path, Err: errors.New("entry changed while claiming ownership")})
	}
	afterPath, err := ops.finalPath(reopened)
	if err != nil {
		return rollbackTempACL(&os.PathError{Op: "resolve", Path: path, Err: err})
	}
	if !strings.EqualFold(beforePath, afterPath) {
		return rollbackTempACL(&os.PathError{Op: "open", Path: path, Err: errors.New("entry path changed while claiming ownership")})
	}

	reopenedSD, err := ops.getSD(reopened)
	if err != nil {
		return rollbackTempACL(&os.PathError{Op: "inspect", Path: path, Err: err})
	}
	reopenedOwner, _, _, err := checkServiceSD(reopenedSD, path, me, sid, serviceSID)
	if err != nil {
		return rollbackTempACL(err)
	}
	if shouldClaimOwner(elevated, reopenedOwner, me, sid, serviceSID) {
		if err := ops.setSecurity(reopened, windows.OWNER_SECURITY_INFORMATION, ba, nil); err != nil {
			return rollbackTempACL(&os.PathError{Op: "set owner", Path: path, Err: err})
		}
	}

	if needTempWO {
		if err := ops.setSecurity(h, daclSecInfo, nil, newACL); err != nil {
			return rollbackTempACL(&os.PathError{Op: "grant service access", Path: path, Err: err})
		}
	}

	finalSD, err := ops.getSD(reopened)
	if err != nil {
		return &os.PathError{Op: "verify", Path: path, Err: err}
	}
	return verifyGrantedSD(finalSD, path, me, sid, serviceSID, dropSID, mask, makeProtected, needTempWO)
}

func clearInheritedFlags(acl *windows.ACL) {
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			continue
		}
		ace.Header.AceFlags &^= windows.INHERITED_ACE
	}
}

func openForSecurity(path string, isDir bool, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if isDir {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES|access, share, nil, windows.OPEN_EXISTING, flags, 0)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, flags, 0)
	}
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return h, nil
}

func checkHandleType(h windows.Handle, path string, wantDir bool) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("reparse point is not allowed")}
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if wantDir && !isDir {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("not a directory")}
	}
	if !wantDir && isDir {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("expected a file, not a directory")}
	}
	return nil
}

func finalPathByHandle(h windows.Handle) (string, error) {
	size := uint32(260)
	for {
		buf := make([]uint16, size)
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], size, 0)
		if err != nil {
			return "", err
		}
		if n < size {
			return normalizeDOSPath(windows.UTF16ToString(buf[:n])), nil
		}
		if n > 64<<10 {
			return "", errors.New("resolved path exceeds maximum length")
		}
		size = n + 1
	}
}

func normalizeDOSPath(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	if rest, ok := strings.CutPrefix(p, `\\?\`); ok && len(rest) >= 2 && rest[1] == ':' {
		return rest
	}
	return p
}

func resolveDirNoReparse(dir string) (string, error) {
	if err := inspectDirNoReparseChain(dir); err != nil {
		return "", err
	}
	h, err := openForSecurity(dir, true, windows.READ_CONTROL)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	if err := checkHandleType(h, dir, true); err != nil {
		return "", err
	}
	return finalPathByHandle(h)
}

func inspectDirNoReparseChain(dir string) error {
	root, parts, err := splitWindowsPath(dir)
	if err != nil {
		return err
	}
	cur := root
	if err := inspectOneDirNoReparse(cur); err != nil {
		return err
	}
	for _, seg := range parts {
		if strings.HasSuffix(cur, `\`) {
			cur += seg
		} else {
			cur += `\` + seg
		}
		if err := inspectOneDirNoReparse(cur); err != nil {
			return err
		}
	}
	return nil
}

func inspectOneDirNoReparse(path string) error {
	h, err := openForSecurity(path, true, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return checkHandleType(h, path, true)
}

// inspectInstallDirChain validates all existing path components leading to dir
// without creating anything. It rejects reparse points, non-directories, final
// paths that land in protected directories (or contain settings for writable
// dirs), and untrusted owners on the deepest existing non-root directory.
func inspectInstallDirChain(dir string, protected protectedDirSet, settings string, forbidSettingsAncestor bool, serviceSID *windows.SID) error {
	root, parts, err := splitWindowsPath(dir)
	if err != nil {
		return err
	}
	if err := inspectOneDirNoReparse(root); err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return err
	}
	cur := root
	deepestPath := ""
	deepestIdx := -1
	for i, seg := range parts {
		if strings.HasSuffix(cur, `\`) {
			cur += seg
		} else {
			cur += `\` + seg
		}
		err := inspectOneDirNoReparse(cur)
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			break
		}
		if err != nil {
			return err
		}
		deepestPath = cur
		deepestIdx = i
	}
	if deepestIdx < 0 {
		return nil
	}
	h, err := openForSecurity(deepestPath, true, windows.READ_CONTROL)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err := checkHandleType(h, deepestPath, true); err != nil {
		return err
	}
	realDeepest, err := finalPathByHandle(h)
	if err != nil {
		return &os.PathError{Op: "resolve", Path: deepestPath, Err: err}
	}
	realCandidate := realDeepest
	for _, seg := range parts[deepestIdx+1:] {
		realCandidate = filepath.Join(realCandidate, seg)
	}
	if err := rejectProtectedDir(realCandidate, protected); err != nil {
		return err
	}
	if forbidSettingsAncestor {
		realSettings := settings
		if rs, err := resolveDirNoReparse(settings); err == nil {
			realSettings = rs
		}
		if within(realCandidate, realSettings) {
			return fmt.Errorf("%s resolves to %s, which contains the settings directory %s", dir, realCandidate, realSettings)
		}
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	return checkHandleOwner(h, deepestPath, me.User.Sid, serviceSID, serviceSID)
}

func checkHandleOwner(h windows.Handle, path string, me, accountSID, serviceSID *windows.SID) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	return checkOwnerSID(owner, path, me, accountSID, serviceSID)
}

func checkOwnerSID(owner *windows.SID, path string, me, accountSID, serviceSID *windows.SID) error {
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if owner.IsWellKnown(windows.WinLocalSystemSid) ||
		owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		isTrustedInstallerSID(owner) ||
		(me != nil && owner.Equals(me)) ||
		(accountSID != nil && owner.Equals(accountSID)) ||
		(serviceSID != nil && owner.Equals(serviceSID)) {
		return nil
	}
	return fmt.Errorf("%s belongs to %s, which is not trusted for a Runherd service directory", path, sidName(owner))
}

func isTrustedInstallerSID(sid *windows.SID) bool {
	ti, err := windows.StringToSid(trustedInstallerSIDString)
	return err == nil && sid != nil && sid.Equals(ti)
}

func sidName(sid *windows.SID) string {
	if name, domain, _, err := sid.LookupAccount(""); err == nil {
		if domain != "" {
			return domain + `\` + name
		}
		return name
	}
	return sid.String()
}

func isTrustedProgram(path, programs string) bool {
	if private.CheckDir(path) != nil {
		return false
	}
	return verifyTrustedFile(path, programs) == nil
}

func verifyTrustedDirIfExists(dir, aclRoot string) error {
	err := verifyTrustedDirChain(dir, aclRoot)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	return err
}

func verifyTrustedDirChain(target, aclRoot string) error {
	if err := private.CheckDir(target); err != nil {
		return err
	}
	realRoot, err := resolveDirNoReparse(aclRoot)
	if err != nil {
		return err
	}
	root, parts, err := splitWindowsPath(target)
	if err != nil {
		return err
	}
	if err := inspectOneDirNoReparse(root); err != nil {
		return err
	}
	cur := root
	verifiedRoot := false
	for _, seg := range parts {
		if strings.HasSuffix(cur, `\`) {
			cur += seg
		} else {
			cur += `\` + seg
		}
		h, err := openForSecurity(cur, true, windows.READ_CONTROL)
		if err != nil {
			return err
		}
		err = func() error {
			defer windows.CloseHandle(h)
			if err := checkHandleType(h, cur, true); err != nil {
				return err
			}
			realCur, err := finalPathByHandle(h)
			if err != nil {
				return &os.PathError{Op: "resolve", Path: cur, Err: err}
			}
			if within(realRoot, realCur) {
				if err := checkTrustedHandleSD(h, cur); err != nil {
					return err
				}
				verifiedRoot = true
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	if !verifiedRoot {
		return fmt.Errorf("%s is outside trusted directory %s", target, aclRoot)
	}
	return nil
}

func verifyTrustedFile(path, aclRoot string) error {
	if err := private.CheckDir(path); err != nil {
		return err
	}
	realRoot, err := resolveDirNoReparse(aclRoot)
	if err != nil {
		return err
	}
	if err := verifyTrustedDirChain(filepath.Dir(path), realRoot); err != nil {
		return err
	}
	h, err := openForSecurity(path, false, windows.READ_CONTROL)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err := checkHandleType(h, path, false); err != nil {
		return err
	}
	realFile, err := finalPathByHandle(h)
	if err != nil {
		return &os.PathError{Op: "resolve", Path: path, Err: err}
	}
	if !withinStrict(realRoot, realFile) {
		return fmt.Errorf("%s resolves to %s, outside trusted directory %s", path, realFile, realRoot)
	}
	return checkTrustedHandleSD(h, path)
}

func checkTrustedHandleSD(h windows.Handle, path string) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	return checkTrustedSD(sd, path)
}

// checkTrustedSD verifies that path is owned by SYSTEM, Builtin Administrators,
// or TrustedInstaller, has a present non-NULL DACL, and grants no write, modify,
// delete, or ACL-changing access to any other identity (ignoring inherit-only
// ACEs for CREATOR OWNER, as Windows ships on Program Files).
func checkTrustedSD(sd *windows.SECURITY_DESCRIPTOR, path string) error {
	owner, _, err := sd.Owner()
	if err != nil {
		return &os.PathError{Op: "inspect owner", Path: path, Err: err}
	}
	if owner == nil || !owner.IsValid() {
		return fmt.Errorf("%s has no valid owner", path)
	}
	if !isPrivilegedBinarySID(owner) {
		return fmt.Errorf("%s belongs to %s, not SYSTEM, Administrators, or TrustedInstaller", path, sidName(owner))
	}
	control, _, err := sd.Control()
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return fmt.Errorf("%s has no DACL", path)
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && dacl == nil) {
		return fmt.Errorf("%s has a null DACL", path)
	}
	if err != nil {
		return &os.PathError{Op: "inspect", Path: path, Err: err}
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return &os.PathError{Op: "inspect", Path: path, Err: err}
		}
		if ace == nil {
			return fmt.Errorf("%s has an invalid access control entry", path)
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		case accessAllowedObjectAceType, accessAllowedCallbackAceType, accessAllowedCallbackObjectAceType:
			return fmt.Errorf("%s has an unsupported allow access control entry (type %d)", path, ace.Header.AceType)
		default:
			continue
		}
		if ace.Mask&unsafeWriteMask == 0 {
			continue
		}
		sid, ok := aceSID(ace)
		if !ok {
			return fmt.Errorf("%s has an invalid access control entry", path)
		}
		if isPrivilegedBinarySID(sid) {
			continue
		}
		if sid.IsWellKnown(windows.WinCreatorOwnerSid) && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		return fmt.Errorf("%s grants write access (0x%x) to %s", path, ace.Mask, sidName(sid))
	}
	return nil
}

func isPrivilegedBinarySID(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinLocalSystemSid) ||
		sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		isTrustedInstallerSID(sid)
}

func aceSID(ace *windows.ACCESS_ALLOWED_ACE) (*windows.SID, bool) {
	sidOffset := unsafe.Offsetof(ace.SidStart)
	if int(ace.Header.AceSize) < int(sidOffset)+8 {
		return nil, false
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if !sid.IsValid() || sid.Len() > int(ace.Header.AceSize)-int(sidOffset) {
		return nil, false
	}
	return sid, true
}

func splitWindowsPath(path string) (root string, parts []string, err error) {
	if path == "" {
		return "", nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_INVALID_NAME}
	}
	full := path
	if !strings.HasPrefix(full, `\\?\`) && !strings.HasPrefix(full, `\\.\`) && !filepath.IsAbs(full) {
		full, err = filepath.Abs(full)
		if err != nil {
			return "", nil, err
		}
	}
	vol := filepath.VolumeName(full)
	if vol == "" {
		return "", nil, &os.PathError{Op: "open", Path: path, Err: windows.ERROR_INVALID_NAME}
	}
	rest := strings.TrimLeft(full[len(vol):], `\/`)
	for _, seg := range strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' }) {
		if seg != "" && seg != "." {
			parts = append(parts, seg)
		}
	}
	return vol + `\`, parts, nil
}

// within reports whether path is dir or something below it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// withinStrict reports whether path is strictly below dir.
func withinStrict(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel) && rel != "."
}

func systemOutput(ctx context.Context, exe string, args ...string) (string, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("locate Windows system directory: %w", err)
	}
	return output(ctx, filepath.Join(system, exe), args...)
}

// configArg extracts the value passed to --config in args.
func configArg(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(args[i], "--config="); ok {
			return v
		}
	}
	return ""
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseListenPort(addr string) (string, bool) {
	if addr == "" || addr == "off" {
		return "", false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || isLoopbackHost(host) {
		return "", false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", false
	}
	return port, true
}

func firewallPorts(d Definition) []string {
	cfgFile := configArg(d.Args)
	if cfgFile == "" {
		cfgFile = config.DefaultFile(string(d.Role))
	}
	switch d.Role {
	case Server:
		cfg, err := config.LoadServer(cfgFile)
		if err != nil {
			return []string{"7443"}
		}
		return serverFirewallPorts(cfg)
	case Agent:
		cfg, err := config.LoadAgent(cfgFile)
		if err != nil {
			return []string{"7444"}
		}
		return agentFirewallPorts(cfg)
	default:
		return nil
	}
}

func serverFirewallPorts(cfg config.Server) []string {
	var ports []string
	for _, addr := range []string{cfg.Listen, cfg.UI.Listen, cfg.Metrics.Listen} {
		if port, ok := parseListenPort(addr); ok && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports
}

func agentFirewallPorts(cfg config.Agent) []string {
	if port, ok := parseListenPort(cfg.Peer.Listen); ok {
		return []string{port}
	}
	return nil
}

func netshAddRuleArgs(program string, ports []string) []string {
	return []string{
		"dir=in", "action=allow", "protocol=TCP",
		"profile=domain,private",
		"localport=" + strings.Join(ports, ","),
		"program=" + program,
	}
}

// letIn opens the firewall for what a service listens on: Windows lets nothing in
// without a rule. What administrators have changed about the rule stays while ports
// remain open; when no non-loopback ports are configured, any existing rule is removed.
func letInPorts(ctx context.Context, r Role, program string, ports []string) error {
	return letInPortsWith(
		func() bool { return rule(ctx, r, "show") == nil },
		func(verb string, args ...string) error { return rule(ctx, r, verb, args...) },
		program,
		ports,
	)
}

func letInPortsWith(exists func() bool, exec func(verb string, args ...string) error, program string, ports []string) error {
	if exists() {
		if len(ports) == 0 {
			return exec("delete")
		}
		return exec("set", "new", "program="+program, "localport="+strings.Join(ports, ","))
	}
	if len(ports) == 0 {
		return nil
	}
	return exec("add", netshAddRuleArgs(program, ports)...)
}

func rule(ctx context.Context, r Role, verb string, args ...string) error {
	_, err := systemOutput(ctx, "netsh.exe", append([]string{"advfirewall", "firewall", verb, "rule", "name=" + r.name()}, args...)...)
	return err
}

var errStoppedBeforeRunning = errors.New("stopped before reaching running")

func serviceFailureHint(name string) string {
	if r, ok := strings.CutPrefix(name, prefix); ok && (Role(r) == Server || Role(r) == Agent) {
		return fmt.Sprintf("check %s and Windows Event Viewer (Application and System logs) for %s", LogFile(Role(r)), name)
	}
	return fmt.Sprintf("check Windows Event Viewer (Application and System logs) for %s", name)
}

func begin(ctx context.Context, s *mgr.Service) error {
	return beginWith(s.Name, func() error { return s.Start() }, func() error {
		return wait(ctx, s, svc.Running)
	})
}

func beginWith(name string, startFn, waitFn func() error) error {
	err := startFn()
	if errors.Is(err, windows.ERROR_SERVICE_LOGON_FAILED) {
		return fmt.Errorf("%w A policy has to allow \"NT SERVICE\\ALL SERVICES\" to log on as a service", err)
	}
	if errors.Is(err, windows.ERROR_SERVICE_REQUEST_TIMEOUT) {
		return fmt.Errorf("%w: the service %s did not connect to the Windows Service Control Manager in time; %s",
			err, name, serviceFailureHint(name))
	}
	if err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	return waitFn()
}

func waitTimeout(want svc.State) time.Duration {
	if want == svc.Stopped {
		return stopWaitTimeout
	}
	return startWaitTimeout
}

func wait(ctx context.Context, s *mgr.Service, want svc.State) error {
	err := waitWith(ctx, s.Name, want, s.Query, waitTimeout(want), 200*time.Millisecond)
	if err != nil && want == svc.Running && errors.Is(err, errStoppedBeforeRunning) {
		return fmt.Errorf("%w. %s", err, serviceFailureHint(s.Name))
	}
	return err
}

func waitWith(
	ctx context.Context,
	name string,
	want svc.State,
	query func() (svc.Status, error),
	timeout, interval time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		st, err := query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		if want != svc.Stopped && st.State == svc.Stopped {
			if want == svc.Running {
				return fmt.Errorf("the service %s %w (win32 exit %d, service exit %d)",
					name, errStoppedBeforeRunning, st.Win32ExitCode, st.ServiceSpecificExitCode)
			}
			return fmt.Errorf("the service %s stopped before reaching state %d (win32 exit %d, service exit %d)",
				name, want, st.Win32ExitCode, st.ServiceSpecificExitCode)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the service %s does not react", name)
		case <-timer.C:
			timer.Reset(interval)
		}
	}
}

func stop(ctx context.Context, s *mgr.Service) error {
	return stopWith(
		ctx,
		s.Name,
		func() error {
			_, err := s.Control(svc.Stop)
			return err
		},
		func() (svc.State, error) {
			st, err := s.Query()
			if err != nil {
				return 0, err
			}
			return st.State, nil
		},
		stopWaitTimeout,
		200*time.Millisecond,
	)
}

func stopWith(
	ctx context.Context,
	name string,
	control func() error,
	query func() (svc.State, error),
	timeout, interval time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sendStop := func() (retry bool, err error) {
		err = control()
		if err == nil || errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return false, nil
		}
		if errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL) {
			return true, nil
		}
		return false, err
	}

	retryStop, err := sendStop()
	if err != nil {
		return err
	}
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		st, err := query()
		if err != nil {
			return err
		}
		if st == svc.Stopped {
			return nil
		}
		if st == svc.StopPending {
			retryStop = false
		} else if retryStop {
			// StartPending rejected the initial Stop; resend until accepted so
			// we do not wait for timeout after the service reaches Running.
			retryStop, err = sendStop()
			if err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the service %s does not react", name)
		case <-timer.C:
			timer.Reset(interval)
		}
	}
}

type removeOps struct {
	name       string
	stop       func() error
	del        func() error
	ruleExists func() bool
	ruleDelete func() error
}

// removeSequential stops the service and confirms it stopped before deleting the
// service registration or its firewall rule.
func removeSequential(ops removeOps) error {
	if err := ops.stop(); err != nil {
		return fmt.Errorf("stop %s before removing it: %w", ops.name, err)
	}
	if err := ops.del(); err != nil {
		return err
	}
	if ops.ruleExists() {
		return ops.ruleDelete()
	}
	return nil
}

// Remove stops the service and forgets it. Data stays.
func Remove(ctx context.Context, r Role) error {
	return with(r, func(s *mgr.Service) error {
		return removeSequential(removeOps{
			name:       s.Name,
			stop:       func() error { return stop(ctx, s) },
			del:        s.Delete,
			ruleExists: func() bool { return rule(ctx, r, "show") == nil },
			ruleDelete: func() error { return rule(ctx, r, "delete") },
		})
	})
}

func start(ctx context.Context, r Role) error {
	return with(r, func(s *mgr.Service) error { return begin(ctx, s) })
}

// Stop stops the service until the next boot.
func Stop(ctx context.Context, r Role) error {
	return with(r, func(s *mgr.Service) error { return stop(ctx, s) })
}

// Status asks the system about the service.
func Status(_ context.Context, r Role) (st State, err error) {
	err = with(r, func(s *mgr.Service) error {
		q, err := s.Query()
		names := map[svc.State]string{svc.Stopped: "stopped", svc.StartPending: "starting", svc.StopPending: "stopping", svc.Running: "running"}
		st = State{Installed: true, Running: q.State == svc.Running, Detail: names[q.State]}
		return err
	})
	if errors.Is(err, ErrNotInstalled) {
		return State{Detail: "not installed"}, nil
	}
	return st, err
}

// LogFile is where the service writes its log. Each has its own directory, because
// the server's account may not write to those of the agent.
func LogFile(r Role) string {
	return filepath.Join(config.DefaultDir(string(r)), string(r)+".log")
}

func lastWords(_ context.Context, r Role) string { return lastLine(LogFile(r)) }

// Logs is the command that shows what the service prints.
func Logs(r Role) string { return "Get-Content -Encoding UTF8 -Wait -Tail 50 '" + LogFile(r) + "'" }

// Run runs fn, as a Windows service if the service manager started this process.
func Run(ctx context.Context, r Role, fn func(context.Context) error) error {
	if service, err := svc.IsWindowsService(); err != nil {
		return err
	} else if service {
		h := &handler{name: r.name(), fn: fn}
		return errors.Join(svc.Run(r.name(), h), h.err)
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return fn(ctx)
}

type handler struct {
	name     string
	fn       func(context.Context) error
	err      error
	waitHint time.Duration
	tick     time.Duration
	report   func(name string, err error)
}

// The Application log can be read more widely than the service log. Do not
// copy raw errors, configuration values or arbitrary file names into it.
func serviceEventSummary(name string, err error) string {
	where := "service"
	role, ok := strings.CutPrefix(name, prefix)
	var pathErr *os.PathError
	if ok && (Role(role) == Server || Role(role) == Agent) && errors.As(err, &pathErr) {
		path := filepath.Clean(pathErr.Path)
		switch {
		case strings.EqualFold(path, config.DefaultDir("")):
			where = "settings directory"
		case strings.EqualFold(path, config.DefaultDir(role)):
			where = "data directory"
		case strings.EqualFold(path, config.DefaultFile(role)):
			where = "configuration file"
		case strings.EqualFold(path, LogFile(Role(role))):
			where = "log file"
		default:
			where = "file system"
		}
	}
	var code syscall.Errno
	if errors.As(err, &code) {
		return fmt.Sprintf("Runherd %s failure (Windows error %d).", where, code)
	}
	return fmt.Sprintf("Runherd %s failure. Check the service log.", where)
}

func reportEventLogError(name string, err error) {
	if err == nil {
		return
	}
	el, oerr := eventlog.Open(name)
	if oerr != nil {
		return
	}
	defer el.Close()
	_ = el.Error(1, serviceEventSummary(name, err))
}

// Execute implements svc.Handler.
func (h *handler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.fn(ctx) }()
	waitHint := h.waitHint
	if waitHint <= 0 {
		waitHint = stopWaitHint
	}
	tickInterval := h.tick
	if tickInterval <= 0 {
		tickInterval = stopPingInterval
	}
	hintMS := uint32(waitHint / time.Millisecond)
	if hintMS == 0 {
		hintMS = 1
	}
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	var (
		stopping   bool
		checkpoint uint32
		ticker     *time.Ticker
		tickCh     <-chan time.Time
	)
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		select {
		case h.err = <-done:
			if h.err != nil {
				if h.name != "" {
					report := h.report
					if report == nil {
						report = reportEventLogError
					}
					report(h.name, h.err)
				}
				return true, 1 // lets the service manager restart it
			}
			return false, 0
		case <-tickCh:
			checkpoint++
			status <- svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: hintMS}
		case r := <-requests:
			switch r.Cmd {
			case svc.Interrogate:
				if stopping {
					status <- svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: hintMS}
				} else {
					status <- r.CurrentStatus
				}
			case svc.Stop, svc.Shutdown:
				if !stopping {
					stopping = true
					checkpoint = 1
					status <- svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: hintMS}
					cancel()
					ticker = time.NewTicker(tickInterval)
					tickCh = ticker.C
				}
			}
		}
	}
}
