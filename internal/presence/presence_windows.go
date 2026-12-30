package presence

import (
	"bufio"
	"context"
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
	ended := make(chan uint32)
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		for _, s := range activeSessions() {
			if watched[s] {
				continue
			}
			watched[s] = true
			go func() {
				if err := w.follow(ctx, s); err != nil && ctx.Err() == nil {
					w.log.Debug("cannot watch a session", "session", s, "error", err)
				}
				select {
				case ended <- s:
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case s := <-ended:
			delete(watched, s)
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

// Helper prints every few seconds for how many seconds its session has been idle.
func Helper(ctx context.Context, out io.Writer) error {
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

func (w *Watcher) follow(ctx context.Context, session uint32) error {
	r, process, err := startHelper(session)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	defer windows.TerminateProcess(process, 0)
	defer r.Close()
	stop := context.AfterFunc(ctx, func() { windows.TerminateProcess(process, 0) })
	defer stop()
	lines := bufio.NewScanner(io.LimitReader(r, 1<<30))
	for lines.Scan() {
		n, err := strconv.ParseInt(lines.Text(), 10, 32)
		if err != nil {
			return err
		}
		w.seen(time.Duration(n) * time.Second)
	}
	return errors.New("the helper has ended")
}

func startHelper(session uint32) (io.ReadCloser, windows.Handle, error) {
	var token windows.Token
	if err := windows.WTSQueryUserToken(session, &token); err != nil {
		return nil, 0, err
	}
	defer token.Close()
	exe, err := os.Executable()
	if err != nil {
		return nil, 0, err
	}
	command, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{exe, HelperCommand}))
	if err != nil {
		return nil, 0, err
	}
	desktop, err := windows.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return nil, 0, err
	}
	r, out, err := os.Pipe()
	if err != nil {
		return nil, 0, err
	}
	defer out.Close()
	if err := windows.SetHandleInformation(windows.Handle(out.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		r.Close()
		return nil, 0, err
	}
	si := windows.StartupInfo{Desktop: desktop, Flags: windows.STARTF_USESTDHANDLES, StdOutput: windows.Handle(out.Fd())}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, nil, command, nil, nil, true, windows.CREATE_NO_WINDOW, nil, nil, &si, &pi); err != nil {
		r.Close()
		return nil, 0, err
	}
	windows.CloseHandle(pi.Thread)
	return r, pi.Process, nil
}

func activeSessions() []uint32 {
	var list *windows.WTS_SESSION_INFO
	var n uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &list, &n); err != nil {
		return nil
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(list)))
	var out []uint32
	for _, s := range unsafe.Slice(list, n) {
		if s.State == windows.WTSActive {
			out = append(out, s.SessionID)
		}
	}
	return out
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
