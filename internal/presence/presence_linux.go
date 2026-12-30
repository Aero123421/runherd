package presence

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// run listens to the input devices, which works with every desktop and without
// one, and looks at terminals for people who work through SSH.
func (w *Watcher) run(ctx context.Context) {
	open := map[string]bool{}
	closed := make(chan string)
	scan := func() {
		devices, _ := filepath.Glob("/dev/input/event*")
		for _, d := range devices {
			if open[d] || !hasKeys(d) {
				continue
			}
			// Non-blocking, so that closing the file ends a pending read.
			f, err := os.OpenFile(d, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				w.log.Debug("cannot watch an input device", "device", d, "error", err)
				continue
			}
			open[d] = true
			go func() {
				w.listen(ctx, f)
				select {
				case closed <- d:
				case <-ctx.Done():
				}
			}()
		}
		terminals, _ := filepath.Glob("/dev/pts/[0-9]*")
		for _, t := range terminals {
			// The kernel notes when input was last read from a terminal. When that is
			// still to come, the clock has been set back.
			if st, err := os.Stat(t); err == nil {
				if sys, ok := st.Sys().(*syscall.Stat_t); ok {
					if ago := time.Since(time.Unix(sys.Atim.Unix())); ago >= 0 {
						w.seen(ago)
					}
				}
			}
		}
		if playing("/proc/asound") {
			w.seen(0)
		}
	}
	scan()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case d := <-closed:
			delete(open, d)
		case <-t.C:
			scan()
		}
	}
}

// hasKeys leaves out devices such as motion sensors, which report all the time.
func hasKeys(device string) bool {
	b, err := os.ReadFile(filepath.Join("/sys/class/input", filepath.Base(device), "device/capabilities/ev"))
	if err != nil {
		return false
	}
	bits, err := strconv.ParseUint(strings.TrimSpace(string(b)), 16, 64)
	const evKey = 1
	return err == nil && bits>>evKey&1 == 1
}

// playing reports whether the machine plays sound, as films and games do. Desktops
// do not tell other programs that a player wants the display to stay on.
func playing(dir string) bool {
	outputs, _ := filepath.Glob(filepath.Join(dir, "card*/pcm*p/sub*/status"))
	return slices.ContainsFunc(outputs, func(f string) bool {
		b, _ := os.ReadFile(f)
		return strings.HasPrefix(string(b), "state: RUNNING")
	})
}

func (w *Watcher) listen(ctx context.Context, f io.ReadCloser) {
	stop := context.AfterFunc(ctx, func() { f.Close() })
	defer func() {
		if stop() {
			f.Close()
		}
	}()
	for buf := make([]byte, 4096); ; {
		if _, err := f.Read(buf); err != nil {
			return // unplugged
		}
		w.seen(0)
		// A mouse sends a thousand events per second; one is enough. The kernel
		// drops what nobody reads.
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// OnBattery reports whether the machine runs on battery power.
func OnBattery() bool { return onBattery("/sys/class/power_supply") }

func onBattery(dir string) bool {
	read := func(supply, name string) string {
		b, _ := os.ReadFile(filepath.Join(supply, name))
		return strings.TrimSpace(string(b))
	}
	supplies, _ := filepath.Glob(filepath.Join(dir, "*"))
	discharging := false
	for _, s := range supplies {
		switch read(s, "type") {
		case "Mains", "USB":
			if read(s, "online") == "1" {
				return false
			}
		case "Battery":
			// Mice and headsets have batteries too.
			discharging = discharging || read(s, "scope") != "Device" && read(s, "status") == "Discharging"
		}
	}
	return discharging
}

// KeepAwake stops the machine from going to sleep by itself until ctx ends.
func KeepAwake(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "systemd-inhibit", "--what=sleep:idle", "--who=Runherd", "--why=A CI job is running", "--mode=block", "cat")
	// cat ends together with this process, however that ends.
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	if err := cmd.Run(); !errors.Is(err, exec.ErrNotFound) {
		return err
	}
	return nil // systems without systemd do not go to sleep by themselves
}
