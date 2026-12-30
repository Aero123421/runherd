package guest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var kernel = windows.NewLazySystemDLL("kernel32.dll")

// stopRunner presses Ctrl-C on the runner's console.
func stopRunner(context.Context) error {
	pid, err := runnerPID()
	if err != nil {
		return err
	}
	// A process has one console at most, and the runner gives every step its own.
	_, _, _ = kernel.NewProc("FreeConsole").Call()
	if ok, _, err := kernel.NewProc("AttachConsole").Call(uintptr(pid)); ok == 0 {
		return fmt.Errorf("AttachConsole: %w", err)
	}
	// Now this process is on that console too, but has to stay: once it ends, the
	// next step may begin.
	if ok, _, err := kernel.NewProc("SetConsoleCtrlHandler").Call(0, 1); ok == 0 {
		return fmt.Errorf("SetConsoleCtrlHandler: %w", err)
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0)
}

func runnerPID() (uint32, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("list the processes: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	processes := map[uint32]windows.ProcessEntry32{}
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &e); err == nil; err = windows.Process32Next(snapshot, &e) {
		processes[e.ProcessID] = e
	}
	pid := uint32(os.Getppid())
	for range len(processes) { // the number of a parent that has ended may belong to anybody
		p := processes[pid]
		if strings.EqualFold(windows.UTF16ToString(p.ExeFile[:]), listener+".exe") {
			return pid, nil
		}
		pid = p.ParentProcessID
	}
	return 0, errNoRunner
}

// ownConsole gives a program a console that this one does not share, so that Ctrl-C
// can be pressed there. The program would ignore that if whoever started this one
// had turned Ctrl-C off, because children inherit it.
func ownConsole(cmd *exec.Cmd) {
	_, _, _ = kernel.NewProc("SetConsoleCtrlHandler").Call(0, 0)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
