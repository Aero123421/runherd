package presence

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

type powerState uint8

const (
	powerUnknown powerState = iota
	powerAC
	powerBattery
)

type cmdRunner func(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error)

const commandTimeout = 5 * time.Second

func runCommand(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

func parseDarwinPower(out string) powerState {
	switch {
	case strings.Contains(out, "drawing from 'Battery Power'"),
		strings.Contains(out, "drawing from 'UPS Power'"):
		return powerBattery
	case strings.Contains(out, "drawing from 'AC Power'"):
		return powerAC
	default:
		return powerUnknown
	}
}

func parseWindowsPower(ok uintptr, acLine, batteryFlag byte) powerState {
	if ok == 0 {
		return powerUnknown
	}
	switch acLine {
	case 0:
		return powerBattery
	case 1:
		return powerAC
	default:
		// ACLineStatus=255 means unknown; only treat it as AC when Windows
		// explicitly reports no system battery (128).
		if batteryFlag == 128 {
			return powerAC
		}
		return powerUnknown
	}
}
