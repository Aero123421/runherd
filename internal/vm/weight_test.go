package vm

import (
	"math"
	"testing"
)

func TestHyperVWeight(t *testing.T) {
	cases := []struct {
		milli int
		want  int
	}{
		{milli: 0, want: 0},
		{milli: -500, want: 0},
		{milli: 1, want: 10},
		{milli: 99, want: 10},
		{milli: 250, want: 25},
		{milli: 500, want: 50},
		{milli: 1000, want: 100},
		{milli: 1500, want: 150},
		{milli: 4000, want: 400},
		{milli: 100000, want: 10000},
		{milli: 500000, want: 10000},
		{milli: math.MaxInt, want: 10000},
	}
	for _, c := range cases {
		if got := HyperVWeight(c.milli); got != c.want {
			t.Errorf("HyperVWeight(%d) = %d, want %d", c.milli, got, c.want)
		}
	}
}

func TestReserveNice(t *testing.T) {
	cases := []struct {
		cpu   int
		milli int
		want  int
	}{
		// Legacy / full reserve / invalid -> 0 (no effect).
		{cpu: 4, milli: 0, want: 0},
		{cpu: 4, milli: -1000, want: 0},
		{cpu: 0, milli: 1000, want: 0},
		{cpu: 4, milli: 4000, want: 0},
		{cpu: 4, milli: 6000, want: 0},
		// Fractional per-vCPU reserve ratios.
		{cpu: 4, milli: 2000, want: 3},
		{cpu: 4, milli: 1000, want: 6},
		{cpu: 4, milli: 500, want: 9},
		{cpu: 4, milli: 250, want: 12},
		{cpu: 8, milli: 250, want: 16},
		// Clamped to 19.
		{cpu: 64, milli: 250, want: 19},
		{cpu: 4, milli: 1, want: 19},
	}
	for _, c := range cases {
		if got := ReserveNice(c.cpu, c.milli); got != c.want {
			t.Errorf("ReserveNice(%d, %d) = %d, want %d", c.cpu, c.milli, got, c.want)
		}
	}
	// Monotonic: lower reserve ratio never gets a lower nice value.
	prev := 0
	for _, milli := range []int{4000, 3000, 2000, 1500, 1000, 500, 250} {
		got := ReserveNice(4, milli)
		if got < prev {
			t.Errorf("ReserveNice(4, %d) = %d < previous %d", milli, got, prev)
		}
		prev = got
	}
}
