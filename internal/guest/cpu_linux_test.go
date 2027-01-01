//go:build linux

package guest

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseProcStatAndAvgCPUMilli(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) cpuSample {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := readCPUSampleFile(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return s
	}

	// 4 vCPUs, guest/guest_nice included in user/nice (must not be double-counted).
	start := write("start", strings.Join([]string{
		"cpu  1000 100 500 8000 200 50 50 100 400 20",
		"cpu0 250 25 125 2000 50 12 12 25 100 5",
		"cpu1 250 25 125 2000 50 12 12 25 100 5",
		"cpu2 250 25 125 2000 50 13 13 25 100 5",
		"cpu3 250 25 125 2000 50 13 13 25 100 5",
		"intr 12345",
	}, "\n"))
	if start.numCPU != 4 || start.busy != 1700 || start.total != 10000 {
		t.Fatalf("unexpected start sample: %+v", start)
	}

	// +2000 busy, +2000 idle over 4 vCPUs => 50% of 4 vCPUs = 2.0 CPUs (2000 milli).
	end := write("end", strings.Join([]string{
		"cpu  2800 100 700 10000 200 50 50 100 900 20",
		"cpu0 700 25 175 2500 50 12 12 25 225 5",
		"cpu1 700 25 175 2500 50 12 12 25 225 5",
		"cpu2 700 25 175 2500 50 13 13 25 225 5",
		"cpu3 700 25 175 2500 50 13 13 25 225 5",
	}, "\n"))
	got, ok := avgCPUMilli(start, end)
	if !ok || got != 2000 {
		t.Errorf("avgCPUMilli = (%d, %v), want (2000, true)", got, ok)
	}

	// Two seconds of stolen time per four seconds halve the average.
	stolen := write("stolen", "cpu  2800 100 700 10000 200 50 50 4100\ncpu0 1\ncpu1 1\ncpu2 1\ncpu3 1\n")
	if got, ok := avgCPUMilli(start, stolen); !ok || got != 1000 {
		t.Errorf("with steal time = (%d, %v), want (1000, true)", got, ok)
	}

	// Too few ticks (< numCPU) => unavailable.
	if got, ok := avgCPUMilli(cpuSample{busy: 10, total: 100, numCPU: 4}, cpuSample{busy: 11, total: 103, numCPU: 4}); ok || got != 0 {
		t.Errorf("short window = (%d, %v), want (0, false)", got, ok)
	}

	// Regressed counters => unavailable.
	if got, ok := avgCPUMilli(end, start); ok || got != 0 {
		t.Errorf("regressed = (%d, %v), want (0, false)", got, ok)
	}

	// Tiny positive CPU delta rounds up to 1 millicore rather than misleading 0.
	if got, ok := avgCPUMilli(cpuSample{busy: 0, total: 0, numCPU: 1}, cpuSample{busy: 1, total: 10000, numCPU: 1}); !ok || got != 1 {
		t.Errorf("tiny positive delta = (%d, %v), want (1, true)", got, ok)
	}

	// Malformed / incomplete files return errors.
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("cpu 1 2 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCPUSampleFile(bad); err == nil {
		t.Error("expected error for incomplete /proc/stat")
	}
}

func TestStartCPUSmoke(t *testing.T) {
	if _, err := readCPUSample(); err != nil {
		t.Fatalf("readCPUSample on Linux: %v", err)
	}
	h := &Helper{StateDir: t.TempDir()}
	finish := h.startCPU(t.Context())
	time.Sleep(50 * time.Millisecond)
	finish()
	if got := h.avgCPU.Load(); got > 0 {
		raw, err := os.ReadFile(filepath.Join(h.StateDir, avgCPUFile))
		if err != nil {
			t.Fatalf("avg-cpu-milli not written despite avgCPU=%d: %v", got, err)
		}
		parsed, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || parsed != got {
			t.Fatalf("avg-cpu-milli = %q (%v), want %d", raw, err, got)
		}
	}
}
