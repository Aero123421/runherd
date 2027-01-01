package tart

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// New prepares the directories. It succeeds without Tart; Probe says what is
// missing.
func New(o Options) (*Backend, error) {
	// Commands over SSH often lack Homebrew's directories, where Tart looks for Softnet.
	if err := os.Setenv("PATH", os.Getenv("PATH")+":/opt/homebrew/bin:/usr/local/bin"); err != nil {
		return nil, err
	}
	b := newBackend(o)
	b.look, b.console, b.throttle, b.setNice = look, openConsole, throttle, setNice
	return b, nil
}

// look collects the facts about this Mac.
func look(ctx context.Context) facts {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	arm64, _ := unix.SysctlUint32("hw.optional.arm64") // does not exist on Intel
	f := facts{appleSilicon: arm64 == 1, tart: version(ctx, "tart"), softnet: version(ctx, "softnet")}
	f.macOS, _ = unix.Sysctl("kern.osproductversion")
	if path, err := exec.LookPath("softnet"); err == nil {
		f.softnetPath, f.softnetRoot = path, actsAsRoot(ctx, path)
	}
	return f
}

// version returns what `program --version` prints last, or nothing if there is no
// such program.
func version(ctx context.Context, program string) string {
	if _, err := exec.LookPath(program); err != nil {
		return ""
	}
	out, err := exec.CommandContext(ctx, program, "--version").Output()
	words := strings.Fields(string(out))
	if err != nil || len(words) == 0 {
		return "unknown" // calling it for real gives a better message
	}
	return words[len(words)-1]
}

// actsAsRoot says whether Softnet can become root without asking anybody: because
// of its own SUID bit, or because sudo asks for no password.
func actsAsRoot(ctx context.Context, path string) bool {
	if st, err := os.Stat(path); err == nil && st.Mode()&fs.ModeSetuid != 0 {
		if owner, ok := st.Sys().(*syscall.Stat_t); ok && owner.Uid == 0 {
			return true
		}
	}
	return exec.CommandContext(ctx, "sudo", "--non-interactive", path, "--help").Run() == nil
}

// throttle puts a process into the background, as macOS does with backups: it only
// gets what other processes leave of the processor, the disk and the network.
func throttle(pid int, on bool) error {
	var priority int
	if on {
		priority = unix.PRIO_DARWIN_BG
	}
	if err := unix.Setpriority(unix.PRIO_DARWIN_PROCESS, pid, priority); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

// setNice applies a best-effort non-negative Darwin nice value (0..19) derived
// from cpu_reserve. macOS has no cgroups, so relative weighting is best-effort.
func setNice(pid int, nice int) error {
	nice = min(max(nice, 0), 19)
	if err := unix.Setpriority(unix.PRIO_PROCESS, pid, nice); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

// openConsole makes a terminal for the serial console of a VM and copies to out
// what the guest prints. finish returns when out has everything; the VM must have
// ended before.
func openConsole(out io.Writer) (path string, finish func(), err error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", nil, os.NewSyscallError("open /dev/ptmx", err)
	}
	ours := os.NewFile(uintptr(fd), "/dev/ptmx")
	var name [128]byte
	for _, request := range []uintptr{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK, unix.TIOCPTYGNAME} {
		//lint:ignore SA1019 nothing else takes a buffer
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
			ours.Close()
			return "", nil, os.NewSyscallError("ioctl /dev/ptmx", errno)
		}
	}
	n := bytes.IndexByte(name[:], 0)
	if n <= 0 {
		ours.Close()
		return "", nil, errors.New("ioctl /dev/ptmx: invalid pty name")
	}
	path = string(name[:n])
	// As long as we have the other end open as well, nothing gets lost when the VM
	// ends: closing it waits until everything has been read from ours.
	theirs, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		ours.Close()
		return "", nil, os.NewSyscallError("open "+path, err)
	}
	if err := raw(theirs); err != nil {
		_ = unix.Close(theirs)
		ours.Close()
		return "", nil, os.NewSyscallError("termios "+path, err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(out, ours) // ends with the last user of the other end
		close(done)
	}()
	var once sync.Once
	return path, func() {
		once.Do(func() {
			_ = unix.Close(theirs)
			select {
			case <-done:
				_ = ours.Close()
			case <-time.After(10 * time.Second):
				_ = ours.Close()
				// Closing ours should wake io.Copy; wait briefly so callers can safely flush/close out.
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
			}
		})
	}, nil
}

// raw makes a terminal pass everything on as it is.
func raw(fd int) error {
	t, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return err
	}
	t.Iflag, t.Oflag, t.Lflag = 0, 0, 0
	t.Cflag |= unix.CS8
	return unix.IoctlSetTermios(fd, unix.TIOCSETA, t)
}
