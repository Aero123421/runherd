package presence

import (
	"context"
	"errors"
	"fmt"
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

type linuxPaths struct {
	inputDir    string
	sysInputDir string
	ptsDir      string
	asoundDir   string
}

var defaultLinuxPaths = linuxPaths{
	inputDir:    "/dev/input",
	sysInputDir: "/sys/class/input",
	ptsDir:      "/dev/pts",
	asoundDir:   "/proc/asound",
}

// run listens to the input devices, which works with every desktop and without
// one, and looks at terminals for people who work through SSH.
func (w *Watcher) run(ctx context.Context) {
	open := map[string]bool{}
	closed := make(chan string)
	w.scan(ctx, defaultLinuxPaths, open, closed)
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case d := <-closed:
			delete(open, d)
		case <-t.C:
			w.scan(ctx, defaultLinuxPaths, open, closed)
		}
	}
}

func (w *Watcher) scan(ctx context.Context, p linuxPaths, open map[string]bool, closed chan string) {
	var blindErr error
	recordErr := func(err error) {
		if blindErr == nil {
			blindErr = err
		}
	}
	entries, err := os.ReadDir(p.inputDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			recordErr(fmt.Errorf("read %s: %w", p.inputDir, err))
		}
	} else {
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "event") {
				continue
			}
			d := filepath.Join(p.inputDir, e.Name())
			if open[d] {
				continue
			}
			keys, err := hasKeysAt(p.sysInputDir, d)
			if err != nil {
				recordErr(err)
				continue
			}
			if !keys {
				continue
			}
			// Non-blocking, so that closing the file ends a pending read.
			f, err := os.OpenFile(d, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENODEV) {
					recordErr(err)
					if w.log != nil {
						w.log.Debug("cannot watch an input device", "device", d, "error", err)
					}
				}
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
	}
	terminals, err := os.ReadDir(p.ptsDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			recordErr(fmt.Errorf("read %s: %w", p.ptsDir, err))
		}
	} else {
		for _, e := range terminals {
			if !isDigits(e.Name()) {
				continue
			}
			// The kernel notes when input was last read from a terminal. When that is
			// still to come, the clock has been set back.
			st, err := os.Stat(filepath.Join(p.ptsDir, e.Name()))
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					recordErr(err)
				}
				continue
			}
			if sys, ok := st.Sys().(*syscall.Stat_t); ok {
				if ago := time.Since(time.Unix(sys.Atim.Unix())); ago >= 0 {
					w.seen(ago)
				}
			}
		}
	}
	if playing(p.asoundDir) {
		w.seen(0)
	}
	if blindErr != nil {
		w.blinded(blindErr)
	} else {
		w.clearBlind()
	}
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// hasKeysAt leaves out devices such as motion sensors, which report all the time.
func hasKeysAt(sysInputDir, device string) (bool, error) {
	b, err := os.ReadFile(filepath.Join(sysInputDir, filepath.Base(device), "device/capabilities/ev"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(device); errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENODEV) {
				return false, nil
			}
		}
		return false, err
	}
	bits, err := strconv.ParseUint(strings.TrimSpace(string(b)), 16, 64)
	if err != nil {
		return false, err
	}
	const evKey = 1
	return bits>>evKey&1 == 1, nil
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

// OnBattery reports whether the machine runs on battery power, or whether its
// power source cannot be determined.
func OnBattery() bool { return onBattery("/sys/class/power_supply") }

func onBattery(dir string) bool { return powerStatus(dir) != powerAC }

func powerStatus(dir string) powerState {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Inaccessible or absent power_supply (e.g. masked sysfs in a container)
		// cannot prove AC power. An existing empty directory means no battery.
		return powerUnknown
	}
	read := func(supply, name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(dir, supply, name))
		return strings.TrimSpace(string(b)), err
	}
	discharging := false
	unknown := false
	for _, e := range entries {
		s := e.Name()
		typ, err := read(s, "type")
		if err != nil {
			unknown = true
			continue
		}
		switch typ {
		case "Mains", "USB":
			online, err := read(s, "online")
			if err != nil || (online != "0" && online != "1") {
				unknown = true
				continue
			}
			if online == "1" {
				return powerAC
			}
		case "Battery", "UPS":
			// Mice and headsets have batteries too.
			scope, err := read(s, "scope")
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				unknown = true
				continue
			}
			if scope == "Device" {
				continue
			}
			status, err := read(s, "status")
			if err != nil {
				unknown = true
				continue
			}
			switch status {
			case "Discharging":
				discharging = true
			case "Charging", "Full", "Not charging":
			default:
				unknown = true
			}
		}
	}
	if discharging {
		return powerBattery
	}
	if unknown {
		return powerUnknown
	}
	return powerAC
}

// KeepAwake stops the machine from going to sleep by itself until ctx ends.
func KeepAwake(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "systemd-inhibit", "--what=sleep:idle", "--who=Runherd", "--why=It runs CI jobs", "--mode=block", "cat")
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
