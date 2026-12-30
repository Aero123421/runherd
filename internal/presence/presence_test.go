package presence

import (
	"testing"
	"time"

	"runherd/internal/config"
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
		"owner is there":   {shared(config.Agent{}), noon, 4 * time.Minute, false, "its owner is using it"},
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
	now := time.Now()
	w.seen(now.Add(-time.Minute))
	w.seen(now.Add(-time.Hour)) // late news
	if got := w.Idle(); got < time.Minute || got > 2*time.Minute {
		t.Errorf("idle for %v, want a minute", got)
	}
}
