package guest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel = windows.NewLazySystemDLL("kernel32.dll")
	ntdll  = windows.NewLazySystemDLL("ntdll.dll")

	procNtResumeProcess = ntdll.NewProc("NtResumeProcess")
)

const processSuspendResume = 0x0800

// stopRunner presses Ctrl-C on the runner's console.
func stopRunner(context.Context) error {
	pid, wantCreated, err := runnerPID()
	if err != nil {
		return err
	}
	// Re-verify process creation time right before attaching.
	if created, err := processCreationTime(pid); err != nil || created != wantCreated {
		return errNoRunner
	}
	// A process has one console at most, and the runner gives every step its own.
	_, _, _ = kernel.NewProc("FreeConsole").Call()
	if ok, _, err := kernel.NewProc("AttachConsole").Call(uintptr(pid)); ok == 0 {
		return fmt.Errorf("AttachConsole: %w", err)
	}
	// Re-verify creation time after AttachConsole so a PID recycled in the window
	// does not receive a Ctrl-C intended for the runner.
	if created, err := processCreationTime(pid); err != nil || created != wantCreated {
		_, _, _ = kernel.NewProc("FreeConsole").Call()
		return errNoRunner
	}
	// Now this process is on that console too, but has to stay: once it ends, the
	// next step may begin.
	if ok, _, err := kernel.NewProc("SetConsoleCtrlHandler").Call(0, 1); ok == 0 {
		return fmt.Errorf("SetConsoleCtrlHandler: %w", err)
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0)
}

func processCreationTime(pid uint32) (uint64, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var created, exited, kernelTime, userTime windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernelTime, &userTime); err != nil {
		return 0, err
	}
	return uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), nil
}

func runnerPID() (uint32, uint64, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("list the processes: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	processes := map[uint32]windows.ProcessEntry32{}
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &e); err == nil; err = windows.Process32Next(snapshot, &e) {
		processes[e.ProcessID] = e
	}
	selfPID := uint32(os.Getpid())
	childCreated, err := processCreationTime(selfPID)
	if err != nil {
		return 0, 0, fmt.Errorf("read current process time: %w", err)
	}
	seen := map[uint32]bool{selfPID: true}
	pid := uint32(os.Getppid())
	for pid != 0 && !seen[pid] {
		seen[pid] = true
		p, ok := processes[pid]
		if !ok {
			return 0, 0, errNoRunner
		}
		created, err := processCreationTime(pid)
		if err != nil || created > childCreated {
			// A parent that started after its child is a reused PID.
			return 0, 0, errNoRunner
		}
		if strings.EqualFold(windows.UTF16ToString(p.ExeFile[:]), listener+".exe") {
			return pid, created, nil
		}
		childCreated = created
		pid = p.ParentProcessID
	}
	return 0, 0, errNoRunner
}

// ownConsole gives a program a console that this one does not share, so that Ctrl-C
// can be pressed there. The program would ignore that if whoever started this one
// had turned Ctrl-C off, because children inherit it.
func ownConsole(cmd *exec.Cmd) {
	_, _, _ = kernel.NewProc("SetConsoleCtrlHandler").Call(0, 0)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

// prepareRunnerCmd starts the runner suspended, assigns it to a Job Object
// configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, and then resumes it so
// no early child process can escape job containment. Setup or assignment errors
// fail closed instead of silently degrading.
func prepareRunnerCmd(cmd *exec.Cmd) (cleanup func(), attach func(*os.Process) error, err error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, nil, fmt.Errorf("configure job object: %w", err)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED

	var mu sync.Mutex
	assigned := false
	closed := false
	canceled := false
	cmd.Cancel = func() error {
		mu.Lock()
		canceled = true
		h := job
		hasJob := !closed && assigned
		mu.Unlock()
		if hasJob {
			if err := windows.TerminateJobObject(h, 1); err == nil {
				return nil
			}
		}
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
	attach = func(p *os.Process) error {
		if p == nil {
			return os.ErrProcessDone
		}
		ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|processSuspendResume, false, uint32(p.Pid))
		if err != nil {
			_ = p.Kill()
			return fmt.Errorf("open runner process %d for job assignment: %w", p.Pid, err)
		}
		defer func() { _ = windows.CloseHandle(ph) }()
		mu.Lock()
		if closed {
			mu.Unlock()
			_ = p.Kill()
			return os.ErrProcessDone
		}
		if err := windows.AssignProcessToJobObject(job, ph); err != nil {
			mu.Unlock()
			_ = windows.TerminateProcess(ph, 1)
			return fmt.Errorf("assign runner process %d to job object: %w", p.Pid, err)
		}
		assigned = true
		wasCanceled := canceled
		if wasCanceled {
			_ = windows.TerminateJobObject(job, 1)
		}
		mu.Unlock()
		if wasCanceled {
			return context.Canceled
		}
		if status, _, _ := procNtResumeProcess.Call(uintptr(ph)); status != 0 {
			_ = windows.TerminateJobObject(job, 1)
			return fmt.Errorf("resume runner process %d: NTSTATUS 0x%x", p.Pid, uint32(status))
		}
		return nil
	}
	cleanup = func() {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		shouldTerminate := canceled && assigned
		closed = true
		h := job
		job = 0
		mu.Unlock()
		if shouldTerminate {
			_ = windows.TerminateJobObject(h, 1)
		}
		_ = windows.CloseHandle(h)
	}
	return cleanup, attach, nil
}
