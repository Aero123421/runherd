package presence

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

type cmdRunner func(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error)

const commandTimeout = 5 * time.Second

func (w *Watcher) run(ctx context.Context) {
	every(ctx, 10*time.Second, func() {
		w.poll(ctx, runCommand)
	})
}

func (w *Watcher) poll(ctx context.Context, run cmdRunner) {
	if out, err := run(ctx, commandTimeout, "/usr/bin/pmset", "-g", "assertions"); err == nil && displayStaysOn.Match(out) {
		w.clearBlind()
		w.seen(0)
		return
	}
	out, err := run(ctx, commandTimeout, "/usr/sbin/ioreg", "-r", "-d", "1", "-c", "IOHIDSystem")
	if err == nil {
		var idle time.Duration
		if idle, err = parseIdle(string(out)); err == nil {
			w.clearBlind()
			w.seen(idle)
			return
		}
	}
	if ctx.Err() == nil {
		w.blinded(err)
	}
}

// OnBattery reports whether the machine runs on battery power, or whether its
// power source cannot be determined.
func OnBattery() bool {
	return onBatteryDarwin(context.Background(), runCommand) != powerAC
}

func onBatteryDarwin(ctx context.Context, run cmdRunner) powerState {
	out, err := run(ctx, commandTimeout, "/usr/bin/pmset", "-g", "batt")
	if err != nil {
		return powerUnknown
	}
	return parseDarwinPower(string(out))
}

// KeepAwake stops the machine from going to sleep by itself until ctx ends.
func KeepAwake(ctx context.Context) error {
	return exec.CommandContext(ctx, "/usr/bin/caffeinate", "-i", "-s", "-w", strconv.Itoa(os.Getpid())).Run()
}

// displayStaysOn finds out from pmset whether a program keeps the display on, as
// players and video calls do.
var displayStaysOn = regexp.MustCompile(`(?m)^ *PreventUserIdleDisplaySleep +[1-9]`)

var idleLine = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

// parseIdle reads the output of ioreg, which has nanoseconds.
func parseIdle(out string) (time.Duration, error) {
	m := idleLine.FindStringSubmatch(out)
	if m == nil {
		return 0, errors.New("ioreg shows no HIDIdleTime")
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return time.Duration(n), err
}
