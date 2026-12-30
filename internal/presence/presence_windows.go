package presence

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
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
			if idle, err := sessionIdle(); err == nil {
				w.seen(idle)
			}
		})
		return
	}
	watched := map[uint32]bool{}
	type end struct {
		session uint32
		err     error
	}
	ended := make(chan end)
	problem := ""
	// Whoever cannot be watched may well be at work.
	blind := func(err error) {
		w.seen(0)
		if err.Error() != problem {
			problem = err.Error()
			w.log.Warn("cannot tell whether somebody uses this computer, so it takes no jobs", "error", err)
		}
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		sessions, err := activeSessions()
		if err != nil {
			blind(err)
		}
		for _, s := range sessions {
			if watched[s] {
				continue
			}
			watched[s] = true
			go func() {
				err := w.follow(ctx, s)
				select {
				case ended <- end{s, err}:
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case e := <-ended:
			delete(watched, e.session)
			if e.err != nil {
				blind(e.err)
			}
			select { // not in a hurry when it fails at once
			case <-ctx.Done():
				return
			case <-t.C:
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

// follow watches a session until its user signs out.
func (w *Watcher) follow(ctx context.Context, session uint32) error {
	h, err := startHelper(session)
	if errors.Is(err, windows.ERROR_NO_TOKEN) {
		return nil // nobody is signed in
	}
	if err != nil {
		return err
	}
	defer h.Close()
	defer context.AfterFunc(ctx, h.end)()
	heard := false
	lines := bufio.NewScanner(h)
	for lines.Scan() {
		n, err := strconv.ParseUint(lines.Text(), 10, 32)
		if err != nil {
			return err
		}
		w.seen(time.Duration(n) * time.Second)
		heard = true
	}
	if !heard {
		return cmp.Or(lines.Err(), errors.New("the program that looks for input has ended"))
	}
	return nil
}

// helper is this program in the session of somebody else.
type helper struct {
	*os.File // our end of its pipe
	process  windows.Handle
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
	return &helper{pipe, pi.Process}, nil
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
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, &sa)
	if err != nil {
		return nil, os.NewSyscallError("CreateNamedPipe", err)
	}
	return os.NewFile(uintptr(h), name), nil
}

// Read waits until the helper has opened its end.
func (h *helper) Read(b []byte) (int, error) {
	for {
		n, err := h.File.Read(b)
		if !errors.Is(err, windows.ERROR_PIPE_LISTENING) {
			return n, err
		}
		if e, _ := windows.WaitForSingleObject(h.process, 100); e != uint32(windows.WAIT_TIMEOUT) {
			return 0, io.EOF
		}
	}
}

func (h *helper) end() { _ = windows.TerminateProcess(h.process, 0) }

func (h *helper) Close() error {
	h.end()
	windows.CloseHandle(h.process)
	return h.File.Close()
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

// OnBattery reports whether the machine runs on battery power.
func OnBattery() bool {
	var status struct {
		acLine, batteryFlag, batteryPercent, systemStatus byte
		lifeTime, fullLifeTime                            uint32
	}
	ok, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status)))
	return ok != 0 && status.acLine == 0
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
