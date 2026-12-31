package presence

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")

	procGetLastInputInfo             = user32.NewProc("GetLastInputInfo")
	procGetTickCount                 = kernel32.NewProc("GetTickCount")
	procGetSystemPowerStatus         = kernel32.NewProc("GetSystemPowerStatus")
	procSetThreadExecutionState      = kernel32.NewProc("SetThreadExecutionState")
	procSHQueryUserNotificationState = shell32.NewProc("SHQueryUserNotificationState")
)

// Windows only tells a program about input in its own session, and services have
// a session without any. So a service starts this program once more in each
// session that somebody is signed in to, with HelperCommand, and listens to it.
func (w *Watcher) run(ctx context.Context) {
	if service, err := svc.IsWindowsService(); err != nil || !service {
		every(ctx, 5*time.Second, func() {
			idle, err := sessionIdle()
			if err != nil {
				if ctx.Err() == nil {
					w.blinded(err)
				}
				return
			}
			w.clearBlind()
			w.seen(idle)
		})
		return
	}
	pending := map[uint32]bool{}
	failing := map[uint32]bool{}
	current := map[uint32]uint64{}
	var nextGen uint64
	type end struct {
		session uint32
		gen     uint64
		err     error
	}
	type report struct {
		session uint32
		gen     uint64
	}
	ended := make(chan end)
	healthy := make(chan report, 16)
	activeErr := false
	updateBlind := func() {
		if !activeErr && len(failing) == 0 && len(pending) == 0 {
			w.clearBlind()
		}
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		sessions, err := activeSessions()
		if err != nil {
			activeErr = true
			w.blinded(err)
		} else {
			activeErr = false
			present := make(map[uint32]bool, len(sessions))
			for _, s := range sessions {
				present[s] = true
			}
			for s := range failing {
				if !present[s] {
					delete(failing, s)
				}
			}
			for s := range pending {
				if !present[s] {
					delete(pending, s)
				}
			}
			for _, s := range sessions {
				// A session can disappear from one enumeration while its
				// helper is still running. Keep its generation until exit.
				if _, watched := current[s]; watched {
					continue
				}
				pending[s] = true
				nextGen++
				gen := nextGen
				current[s] = gen
				go func() {
					err := w.follow(ctx, s, func() {
						select {
						case healthy <- report{s, gen}:
						default:
						}
					})
					select {
					case ended <- end{s, gen, err}:
					case <-ctx.Done():
					}
				}()
			}
			updateBlind()
		}
		select {
		case <-ctx.Done():
			return
		case r := <-healthy:
			if current[r.session] == r.gen {
				delete(pending, r.session)
				delete(failing, r.session)
				updateBlind()
			}
		case e := <-ended:
			if current[e.session] != e.gen {
				continue
			}
			delete(current, e.session)
			if errors.Is(e.err, errNoSessionToken) {
				delete(pending, e.session)
				delete(failing, e.session)
				updateBlind()
			} else if e.err != nil {
				delete(pending, e.session)
				failing[e.session] = true
				if ctx.Err() == nil {
					w.blinded(e.err)
				}
			}
			if e.err != nil {
				select { // not in a hurry when it fails at once
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		case <-t.C:
		}
	}
}

// HelperCommand is the hidden command of this program that calls Helper.
const HelperCommand = "watch-session"

// Helper says every few seconds for how many seconds its session has been idle. It
// writes that to the pipe that the service has opened for it.
func Helper(ctx context.Context, pipe string) error {
	out, err := os.OpenFile(pipe, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	for {
		idle, err := sessionIdle()
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, int64(idle/time.Second)); err != nil {
			return nil // the service has ended
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
}

const helperTimeout = 20 * time.Second

const stillActive = 259 // STILL_ACTIVE

var (
	errHelperTimeout  = errors.New("the program that looks for input stopped responding")
	errHelperEnded    = errors.New("the program that looks for input has ended")
	errNoSessionToken = errors.New("nobody is signed in to the session")
)

// follow watches a session until its user signs out or the helper hangs.
func (w *Watcher) follow(ctx context.Context, session uint32, onOK func()) error {
	h, err := startHelper(session)
	if errors.Is(err, windows.ERROR_NO_TOKEN) {
		return errNoSessionToken // nobody is signed in
	}
	if err != nil {
		return err
	}
	h.ctx = ctx
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		h.end()
	})
	defer h.Close()
	defer func() {
		if !stop() {
			<-done
		}
	}()
	return w.readHelper(ctx, h, h.exitCode, onOK)
}

func (w *Watcher) readHelper(ctx context.Context, r io.Reader, exitCode func() (uint32, error), onOK func()) error {
	type deadliner interface {
		setDeadline(time.Time)
	}
	lines := bufio.NewScanner(r)
	for {
		if d, ok := r.(deadliner); ok {
			d.setDeadline(time.Now().Add(helperTimeout))
		}
		if !lines.Scan() {
			break
		}
		n, err := strconv.ParseUint(lines.Text(), 10, 32)
		if err != nil {
			return err
		}
		w.seen(time.Duration(n) * time.Second)
		if onOK != nil {
			onOK()
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if exitCode != nil {
		code, err := exitCode()
		if err != nil {
			return fmt.Errorf("%w: %v", errHelperEnded, err)
		}
		if code != 0 && code != stillActive {
			return fmt.Errorf("%w (exit code %d)", errHelperEnded, code)
		}
	}
	return errHelperEnded
}

// helper is this program in the session of somebody else.
type helper struct {
	*os.File // our end of its pipe
	process  windows.Handle
	ctx      context.Context
	deadline time.Time

	mu     sync.Mutex
	ended  bool
	closed bool
}

// startHelper starts the helper in a session. Its pipe has a name, because a program
// cannot inherit handles from another session.
func startHelper(session uint32) (*helper, error) {
	var token windows.Token
	if err := windows.WTSQueryUserToken(session, &token); err != nil {
		return nil, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	name := `\\.\pipe\runherd-` + rand.Text()
	pipe, err := newPipe(name, user.User.Sid)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		pipe.Close()
		return nil, err
	}
	command, _ := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{exe, HelperCommand, name}))
	desktop, _ := windows.UTF16PtrFromString(`winsta0\default`)
	si := windows.StartupInfo{Desktop: desktop}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, nil, command, nil, nil, false, windows.CREATE_NO_WINDOW, nil, nil, &si, &pi); err != nil {
		pipe.Close()
		return nil, os.NewSyscallError("CreateProcessAsUser", err)
	}
	windows.CloseHandle(pi.Thread)
	return &helper{File: pipe, process: pi.Process}, nil
}

// newPipe makes a pipe that one user can write to. Opening it takes the right to read
// its attributes as well, but nobody can read what is in it.
func newPipe(name string, user *windows.SID) (*os.File, error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GRGW;;;" + user.String() + ")")
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateNamedPipe(p, windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS|windows.PIPE_NOWAIT, 1, 0, 0, 0, &sa)
	if err != nil {
		return nil, os.NewSyscallError("CreateNamedPipe", err)
	}
	return os.NewFile(uintptr(h), name), nil
}

// Read waits until the helper sends data, exits, or the deadline passes.
func (h *helper) Read(b []byte) (int, error) {
	for {
		n, err := h.File.Read(b)
		if !errors.Is(err, windows.ERROR_PIPE_LISTENING) && !errors.Is(err, windows.ERROR_NO_DATA) {
			return n, err
		}
		if h.ctx != nil && h.ctx.Err() != nil {
			return 0, h.ctx.Err()
		}
		if !h.deadline.IsZero() && time.Now().After(h.deadline) {
			return 0, errHelperTimeout
		}
		wait := uint32(100)
		if !h.deadline.IsZero() {
			if rem := time.Until(h.deadline); rem < 100*time.Millisecond {
				wait = uint32(max(rem/time.Millisecond, 1))
			}
		}
		if e, _ := windows.WaitForSingleObject(h.process, wait); e != uint32(windows.WAIT_TIMEOUT) {
			if n, err := h.File.Read(b); err == nil || (!errors.Is(err, windows.ERROR_PIPE_LISTENING) && !errors.Is(err, windows.ERROR_NO_DATA)) {
				return n, err
			}
			return 0, io.EOF
		}
	}
}

func (h *helper) setDeadline(t time.Time) { h.deadline = t }

func (h *helper) exitCode() (uint32, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.process == 0 {
		return 0, errors.New("helper handle closed")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h.process, &code); err != nil {
		return 0, err
	}
	return code, nil
}

func (h *helper) end() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.ended || h.process == 0 {
		return
	}
	h.ended = true
	_ = windows.TerminateProcess(h.process, 0)
}

func (h *helper) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	proc := h.process
	ended := h.ended
	h.ended = true
	h.process = 0
	f := h.File
	if proc != 0 {
		if !ended {
			_ = windows.TerminateProcess(proc, 0)
		}
		_ = windows.CloseHandle(proc)
	}
	h.mu.Unlock()
	if f == nil {
		return nil
	}
	return f.Close()
}

func activeSessions() ([]uint32, error) {
	var list *windows.WTS_SESSION_INFO
	var n uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &list, &n); err != nil {
		return nil, os.NewSyscallError("WTSEnumerateSessions", err)
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(list)))
	var out []uint32
	for _, s := range unsafe.Slice(list, n) {
		if s.State == windows.WTSActive {
			out = append(out, s.SessionID)
		}
	}
	return out, nil
}

// sessionIdle is how long ago the last input in this session was. A film, a game or
// a presentation that fills the screen counts like input.
func sessionIdle() (time.Duration, error) {
	const fullScreen, presentation = 2, 4 // of QUERY_USER_NOTIFICATION_STATE; 3 is a game in full screen
	var state int32
	if failed, _, _ := procSHQueryUserNotificationState.Call(uintptr(unsafe.Pointer(&state))); uint32(failed) == 0 && state >= fullScreen && state <= presentation {
		return 0, nil
	}
	var info struct{ size, tick uint32 }
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, err := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		return 0, err
	}
	now, _, _ := procGetTickCount.Call()
	return time.Duration(uint32(now)-info.tick) * time.Millisecond, nil // wraps every 49 days
}

// OnBattery reports whether the machine runs on battery power, or whether its
// power source cannot be determined.
func OnBattery() bool {
	var status struct {
		acLine, batteryFlag, batteryPercent, systemStatus byte
		lifeTime, fullLifeTime                            uint32
	}
	ok, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status)))
	return parseWindowsPower(ok, status.acLine, status.batteryFlag) != powerAC
}

// KeepAwake stops the machine from going to sleep by itself until ctx ends.
func KeepAwake(ctx context.Context) error {
	const continuous, systemRequired = 0x80000000, 0x1
	// The setting belongs to the thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if old, _, err := procSetThreadExecutionState.Call(continuous | systemRequired); old == 0 {
		return err
	}
	<-ctx.Done()
	procSetThreadExecutionState.Call(continuous)
	return nil
}
