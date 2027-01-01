package config

import (
	"maps"
	"math"
	"strings"
	"testing"
)

func TestSizeCPUReserveAndMachines(t *testing.T) {
	for name, tt := range map[string]struct {
		yaml      string
		wantMilli int
		wantCPU   int
	}{
		"omitted legacy": {
			yaml:      "sizes: {s: {cpu: 4, memory: 8GiB, disk: 20GiB}}\n",
			wantMilli: 0,
			wantCPU:   4,
		},
		"minimum 0.25": {
			yaml:      "sizes: {s: {cpu: 2, cpu_reserve: 0.25, memory: 4GiB, disk: 20GiB}}\n",
			wantMilli: 250,
			wantCPU:   2,
		},
		"float precision 0.29": {
			yaml:      "sizes: {s: {cpu: 2, cpu_reserve: 0.29, memory: 4GiB, disk: 20GiB}}\n",
			wantMilli: 290,
			wantCPU:   2,
		},
		"sub-millicore rounds up": {
			yaml:      "sizes: {s: {cpu: 2, cpu_reserve: 0.3333, memory: 4GiB, disk: 20GiB}}\n",
			wantMilli: 334,
			wantCPU:   2,
		},
		"fractional 1.5": {
			yaml:      "sizes: {s: {cpu: 4, cpu_reserve: 1.5, memory: 4GiB, disk: 20GiB}}\n",
			wantMilli: 1500,
			wantCPU:   4,
		},
		"equals cpu": {
			yaml:      "sizes: {s: {cpu: 4, cpu_reserve: 4, memory: 8GiB, disk: 20GiB}}\n",
			wantMilli: 4000,
			wantCPU:   4,
		},
	} {
		t.Run("valid/"+name, func(t *testing.T) {
			c, err := LoadServer(write(t, tt.yaml))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := c.Sizes["s"].Resources()
			if got.CPU != tt.wantCPU || got.CPUReserveMilli != tt.wantMilli {
				t.Errorf("Resources() = %+v, want CPU=%d CPUReserveMilli=%d", got, tt.wantCPU, tt.wantMilli)
			}
		})
	}

	for name, tt := range map[string]struct{ yaml, want string }{
		"below min":             {"sizes: {s: {cpu: 4, cpu_reserve: 0.2}}\n", "cpu_reserve"},
		"just below min":        {"sizes: {s: {cpu: 4, cpu_reserve: 0.2499}}\n", "cpu_reserve"},
		"negative":              {"sizes: {s: {cpu: 4, cpu_reserve: -1}}\n", "cpu_reserve"},
		"above cpu":             {"sizes: {s: {cpu: 4, cpu_reserve: 4.5}}\n", "cpu_reserve"},
		"nan":                   {"sizes: {s: {cpu: 4, cpu_reserve: .nan}}\n", "finite number"},
		"inf":                   {"sizes: {s: {cpu: 4, cpu_reserve: .inf}}\n", "finite number"},
		"neginf":                {"sizes: {s: {cpu: 4, cpu_reserve: -.inf}}\n", "finite number"},
		"string":                {"sizes: {s: {cpu: 4, cpu_reserve: '1'}}\n", "finite number"},
		"empty machine key":     {"sizes: {s: {cpu: 4, machines: {'': build}}}\n", "sizes.s.machines: label key must not be empty"},
		"empty machine value":   {"sizes: {s: {cpu: 4, machines: {tier: ''}}}\n", "sizes.s.machines.tier: label value must not be empty"},
		"warm label conflict":   {"sizes: {s: {cpu: 4, machines: {tier: build}}}\nwarm: {s: {count: 1, machines: {tier: test}}}\n", "conflicts with sizes.s.machines"},
		"github label conflict": {"sizes: {s: {cpu: 4, machines: {tier: build}}}\ngithub: [{name: a, labels: [s], machines: {tier: test}}]\n", "conflicts with github[0].machines"},
	} {
		t.Run("invalid/"+name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}

	// Unlisted GitHub App labels may conflict with a separate size; filtering happens at offer/launch time.
	c, err := LoadServer(write(t, "sizes: {build: {cpu: 4, machines: {tier: build}}, test: {cpu: 4, machines: {tier: test}}}\ngithub: [{name: a, machines: {tier: test}}]\n"))
	if err != nil {
		t.Fatalf("unlisted conflict should be allowed, got: %v", err)
	}
	if _, err := MergeLabels(c.Sizes["build"].Machines, c.GitHub[0].Machines); err == nil {
		t.Error("MergeLabels should report conflicting tier values")
	}
	merged, err := MergeLabels(c.Sizes["test"].Machines, map[string]string{"team": "web"})
	if err != nil || !maps.Equal(merged, map[string]string{"tier": "test", "team": "web"}) {
		t.Errorf("MergeLabels = %v, %v", merged, err)
	}
	same, err := MergeLabels(map[string]string{"tier": "test"}, map[string]string{"tier": "test"})
	if err != nil || !maps.Equal(same, map[string]string{"tier": "test"}) {
		t.Errorf("MergeLabels identical = %v, %v", same, err)
	}

	// Direct Finish() rejects NaN/Inf/out-of-range.
	for name, val := range map[string]float64{"nan": math.NaN(), "inf": math.Inf(1), "neg": -1, "small": 0.1, "big": 5} {
		t.Run("direct/"+name, func(t *testing.T) {
			s := Server{Sizes: map[string]Size{"s": {CPU: 4, CPUReserve: val}}}
			if err := s.Finish(); err == nil || !strings.Contains(err.Error(), "cpu_reserve") {
				t.Errorf("Finish(%v) = %v, want cpu_reserve error", val, err)
			}
		})
	}
}
