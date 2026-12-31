package config

import (
	"strings"
	"testing"
	"time"
)

func TestWarmConfig(t *testing.T) {
	hours, err := ParseHours("mon-fri 08:00-20:00")
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		yaml     string
		want     Warm
		adaptive bool
	}{
		"static default": {
			yaml: "warm: {runherd-linux: {count: 2}}\n",
			want: Warm{Count: 2},
		},
		"static hours": {
			yaml: "warm: {runherd-linux: {count: 2, hours: 'mon-fri 08:00-20:00'}}\n",
			want: Warm{Count: 2, Hours: hours},
		},
		"adaptive from zero": {
			yaml:     "warm: {runherd-linux: {max: 4, idle_timeout: 10m}}\n",
			want:     Warm{Count: 0, Max: 4, IdleTimeout: Duration(10 * time.Minute)},
			adaptive: true,
		},
		"adaptive with labels": {
			yaml:     "warm: {runherd-linux: {count: 1, max: 5, idle_timeout: 15m, machines: {team: web}}}\n",
			want:     Warm{Count: 1, Max: 5, IdleTimeout: Duration(15 * time.Minute), Machines: map[string]string{"team": "web"}},
			adaptive: true,
		},
		"max equals count": {
			yaml: "warm: {runherd-linux: {count: 2, max: 2, idle_timeout: 10m}}\n",
			want: Warm{Count: 2, Max: 2, IdleTimeout: Duration(10 * time.Minute)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := LoadServer(write(t, tt.yaml))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := c.Warm["runherd-linux"]
			if got.Count != tt.want.Count || got.Max != tt.want.Max || got.IdleTimeout != tt.want.IdleTimeout || got.Hours.String() != tt.want.Hours.String() || got.Adaptive() != tt.adaptive {
				t.Errorf("got %+v (adaptive=%v), want %+v (adaptive=%v)", got, got.Adaptive(), tt.want, tt.adaptive)
			}
			if got.Machines["team"] != tt.want.Machines["team"] {
				t.Errorf("machines = %v, want %v", got.Machines, tt.want.Machines)
			}
		})
	}
	for name, tt := range map[string]struct{ yaml, want string }{
		"negative count":     {"warm: {runherd-linux: {count: -1}}\n", "warm.runherd-linux.count"},
		"count over 100":     {"warm: {runherd-linux: {count: 101}}\n", "warm.runherd-linux.count"},
		"negative max":       {"warm: {runherd-linux: {max: -1, idle_timeout: 10m}}\n", "warm.runherd-linux.max"},
		"max over 100":       {"warm: {runherd-linux: {max: 101, idle_timeout: 10m}}\n", "warm.runherd-linux.max"},
		"max below count":    {"warm: {runherd-linux: {count: 3, max: 2, idle_timeout: 10m}}\n", "at least count"},
		"idle without max":   {"warm: {runherd-linux: {count: 1, idle_timeout: 10m}}\n", "requires max"},
		"max without idle":   {"warm: {runherd-linux: {count: 1, max: 4}}\n", "must be set when max exceeds count"},
		"zero idle adaptive": {"warm: {runherd-linux: {count: 0, max: 4, idle_timeout: 0s}}\n", "must be set when max exceeds count"},
		"negative idle":      {"warm: {runherd-linux: {count: 0, max: 4, idle_timeout: -1m}}\n", "not a duration"},
		"empty label key":    {"warm: {runherd-linux: {count: 1, machines: {'': web}}}\n", "must not be empty"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
	c := Server{Warm: map[string]Warm{"runherd-linux": {Count: 0, Max: 4, IdleTimeout: -Duration(time.Minute)}}}
	if err := c.Finish(); err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Errorf("Finish error = %v, want negative idle_timeout rejection", err)
	}
}
