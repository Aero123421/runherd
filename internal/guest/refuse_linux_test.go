//go:build linux

package guest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func writeFakeStat(t *testing.T, procDir string, pid int, comm string, ppid int, startTime uint64) {
	t.Helper()
	p := filepath.Join(procDir, strconv.Itoa(pid))
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	// Format matches /proc/<pid>/stat: pid (comm) state ppid + 17 filler fields + starttime.
	content := fmt.Sprintf("%d (%s) S %d 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %d 0\n", pid, comm, ppid, startTime)
	if err := os.WriteFile(filepath.Join(p, "stat"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseProcStatWithParensAndSpaces(t *testing.T) {
	info, err := parseProcStat("123 (my (weird) proc) S 99 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 4567 0\n")
	if err != nil {
		t.Fatal(err)
	}
	if info.comm != "my (weird) proc" || info.ppid != 99 || info.startTime != 4567 {
		t.Fatalf("got %+v", info)
	}
}

func TestFindRunnerInProc(t *testing.T) {
	proc := t.TempDir()
	// Valid ancestor chain: self(300,t=300) -> worker(200,t=200) -> Runner.Listener(100,t=100) -> init(1,t=10)
	writeFakeStat(t, proc, 300, "runherd-guest", 200, 300)
	writeFakeStat(t, proc, 200, "Runner.Worker", 100, 200)
	writeFakeStat(t, proc, 100, "Runner.Listener", 1, 100)
	pid, info, err := findRunnerInProc(proc, 300, 200, "Runner.Listener")
	if err != nil || pid != 100 || info.startTime != 100 {
		t.Fatalf("valid chain: got pid=%d info=%+v err=%v", pid, info, err)
	}

	// Reused parent PID (parent started AFTER child) must be rejected.
	procReuse := t.TempDir()
	writeFakeStat(t, procReuse, 300, "runherd-guest", 200, 300)
	writeFakeStat(t, procReuse, 200, "Runner.Worker", 100, 200)
	writeFakeStat(t, procReuse, 100, "Runner.Listener", 1, 250)
	if _, _, err := findRunnerInProc(procReuse, 300, 200, "Runner.Listener"); err == nil {
		t.Fatal("expected PID reuse rejection when parent startTime > child startTime")
	}

	// Cycle in ppid chain must fail cleanly instead of looping forever.
	procCycle := t.TempDir()
	writeFakeStat(t, procCycle, 300, "runherd-guest", 200, 300)
	writeFakeStat(t, procCycle, 200, "bash", 150, 200)
	writeFakeStat(t, procCycle, 150, "bash", 200, 150)
	if _, _, err := findRunnerInProc(procCycle, 300, 200, "Runner.Listener"); err == nil {
		t.Fatal("expected cycle error")
	}

	// matchesProcStat must check comm, ppid, and startTime.
	want := procStatInfo{comm: "Runner.Listener", ppid: 1, startTime: 100}
	if !matchesProcStat(want, want) {
		t.Fatal("expected identical procStatInfo to match")
	}
	if matchesProcStat(procStatInfo{comm: "Runner.Listener", ppid: 2, startTime: 100}, want) {
		t.Fatal("expected ppid mismatch to be rejected")
	}
	if matchesProcStat(procStatInfo{comm: "Runner.Listener", ppid: 1, startTime: 101}, want) {
		t.Fatal("expected startTime mismatch to be rejected")
	}
	if matchesProcStat(procStatInfo{comm: "other", ppid: 1, startTime: 100}, want) {
		t.Fatal("expected comm mismatch to be rejected")
	}
}
