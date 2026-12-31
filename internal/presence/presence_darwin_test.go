package presence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestParseIdle(t *testing.T) {
	out := "+-o IOHIDSystem  <class IOHIDSystem, id 0x10000048e, registered, matched, active>\n    {\n      \"HIDIdleTime\" = 15263417458\n      \"HIDParameters\" = {}\n    }\n"
	if got, err := parseIdle(out); err != nil || got.Truncate(time.Second) != 15*time.Second {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := parseIdle(""); err == nil {
		t.Error("want an error")
	}
}

func TestDisplayStaysOn(t *testing.T) {
	const out = "2026-12-28 20:00:00 +0900 \nAssertion status system-wide:\n   BackgroundTask                 0\n   UserIsActive                   1\n" +
		"   PreventUserIdleDisplaySleep    %d\n   PreventUserIdleSystemSleep     1\nListed by owning process:\n" +
		"   pid 412(Runherd): [0x0000a7c500018a1e] 00:05:29 PreventUserIdleSystemSleep named: \"caffeinate command-line tool\" \n"
	for level, want := range []bool{false, true} {
		if got := displayStaysOn.MatchString(fmt.Sprintf(out, level)); got != want {
			t.Errorf("%d: %v, want %v", level, got, want)
		}
	}
}

func TestPollBlindAndBattery(t *testing.T) {
	fail := func(context.Context, time.Duration, string, ...string) ([]byte, error) {
		return nil, errors.New("timed out")
	}
	w := &Watcher{}
	w.poll(t.Context(), fail)
	if w.Idle() != 0 {
		t.Errorf("failed poll idle = %v, want 0", w.Idle())
	}

	okRun := func(_ context.Context, _ time.Duration, name string, _ ...string) ([]byte, error) {
		if name == "/usr/bin/pmset" {
			return []byte("PreventUserIdleDisplaySleep 0\n"), nil
		}
		return []byte("\"HIDIdleTime\" = 600000000000\n"), nil
	}
	w.poll(t.Context(), okRun)
	w.mu.Lock()
	blind := w.blind
	w.mu.Unlock()
	if blind {
		t.Error("expected poll recovery to clear blind")
	}

	if got := onBatteryDarwin(t.Context(), fail); got != powerUnknown {
		t.Errorf("failed battery check = %v, want powerUnknown", got)
	}
}
