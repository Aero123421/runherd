package presence

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/config"
)

func TestJudge(t *testing.T) {
	night, err := config.ParseHours("mon-fri 19:00-08:00")
	if err != nil {
		t.Fatal(err)
	}
	evening := time.Date(2026, 12, 28, 20, 0, 0, 0, time.Local) // a Monday
	noon := evening.Add(-8 * time.Hour)
	shared := func(c config.Agent) config.Agent { c.Mode = "shared"; return c }
	for name, tt := range map[string]struct {
		c       config.Agent
		now     time.Time
		idle    time.Duration
		battery bool
		want    string
	}{
		"dedicated":        {config.Agent{}, noon, 0, true, ""},
		"schedule, open":   {config.Agent{Hours: night}, evening, 0, true, ""},
		"schedule, closed": {config.Agent{Hours: night}, noon, time.Hour, false, "it only works mon-fri 19:00-08:00"},
		"owner is there":   {shared(config.Agent{}), noon, 4 * time.Minute, false, "somebody used it in the last 5m"},
		"owner is away":    {shared(config.Agent{}), noon, 6 * time.Minute, false, ""},
		"on battery":       {shared(config.Agent{}), noon, time.Hour, true, "it runs on battery"},
		"battery allowed":  {shared(config.Agent{Shared: config.Shared{OnBattery: true}}), noon, time.Hour, true, ""},
		"both":             {shared(config.Agent{Hours: night}), noon, time.Hour, false, "it only works mon-fri 19:00-08:00"},
	} {
		if err := tt.c.Finish(); err != nil {
			t.Fatal(err)
		}
		if ok, got := Judge(&tt.c, tt.now, tt.idle, tt.battery); got != tt.want || ok != (got == "") {
			t.Errorf("%s: %v, %q; want %q", name, ok, got, tt.want)
		}
	}
}

func TestIdle(t *testing.T) {
	w := &Watcher{}
	if w.Idle() < 1000*time.Hour {
		t.Error("a machine nobody touched is not idle")
	}
	w.seen(time.Minute)
	w.seen(time.Hour) // late news
	if got := w.Idle(); got < time.Minute || got > 2*time.Minute {
		t.Errorf("idle for %v, want a minute", got)
	}
	w.blinded(errors.New("sensor down"))
	if got := w.Idle(); got != 0 {
		t.Errorf("blind idle = %v, want 0", got)
	}
	w.clearBlind()
	if got := w.Idle(); got > time.Minute {
		t.Errorf("recovered idle = %v, want <= 1m", got)
	}
}

func TestNewWatchedStartsBlind(t *testing.T) {
	w := newWatched(nil)
	if got := w.Idle(); got != 0 {
		t.Fatalf("newly watched idle = %v, want 0 (blind)", got)
	}
	w.clearBlind()
	if got := w.Idle(); got < 1000*time.Hour {
		t.Fatalf("cleared idle = %v, want forever", got)
	}
}

func TestParseDarwinPower(t *testing.T) {
	for name, tt := range map[string]struct {
		out  string
		want powerState
	}{
		"ac desktop":     {"Now drawing from 'AC Power'\n", powerAC},
		"ac laptop":      {"Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t100%; charged\n", powerAC},
		"battery":        {"Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t80%; discharging\n", powerBattery},
		"ups":            {"Now drawing from 'UPS Power'\n -UPS-0\t95%; discharging\n", powerBattery},
		"empty":          {"", powerUnknown},
		"unrecognized":   {"unexpected pmset output\n", powerUnknown},
		"partial header": {"Now drawing from 'Unknown'\n", powerUnknown},
	} {
		if got := parseDarwinPower(tt.out); got != tt.want {
			t.Errorf("%s: got %v, want %v", name, got, tt.want)
		}
	}
}

func TestParseWindowsPower(t *testing.T) {
	for name, tt := range map[string]struct {
		ok                  uintptr
		acLine, batteryFlag byte
		want                powerState
	}{
		"syscall failed":             {0, 1, 128, powerUnknown},
		"ac online":                  {1, 1, 1, powerAC},
		"on battery":                 {1, 0, 1, powerBattery},
		"unknown ac with battery":    {1, 255, 1, powerUnknown},
		"unknown ac unknown battery": {1, 255, 255, powerUnknown},
		"unknown ac no battery":      {1, 255, 128, powerAC},
		"unexpected ac with battery": {1, 2, 0, powerUnknown},
	} {
		if got := parseWindowsPower(tt.ok, tt.acLine, tt.batteryFlag); got != tt.want {
			t.Errorf("%s: got %v, want %v", name, got, tt.want)
		}
	}
}

func TestRunCommandTimeout(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	start := time.Now()
	_, err := runCommand(t.Context(), 150*time.Millisecond, "sh", "-c", "sleep 10 & wait")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("runCommand took %v, expected bounded timeout", elapsed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := runCommand(ctx, 5*time.Second, "sh", "-c", "sleep 10"); err == nil {
		t.Fatal("expected cancellation error")
	}
}
