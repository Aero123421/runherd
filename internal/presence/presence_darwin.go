package presence

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (w *Watcher) run(ctx context.Context) {
	every(ctx, 10*time.Second, func() {
		if out, err := exec.CommandContext(ctx, "/usr/bin/pmset", "-g", "assertions").Output(); err == nil && displayStaysOn.Match(out) {
			w.seen(0)
			return
		}
		out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-d", "1", "-c", "IOHIDSystem").Output()
		if err == nil {
			var idle time.Duration
			if idle, err = parseIdle(string(out)); err == nil {
				w.seen(idle)
			}
		}
		if err != nil && ctx.Err() == nil {
			w.log.Debug("cannot find out whether the machine is in use", "error", err)
		}
	})
}

// OnBattery reports whether the machine runs on battery power.
func OnBattery() bool {
	out, err := exec.Command("/usr/bin/pmset", "-g", "batt").Output()
	return err == nil && strings.Contains(string(out), "drawing from 'Battery Power'")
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
