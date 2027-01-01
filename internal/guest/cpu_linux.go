//go:build linux

package guest

import (
	"bufio"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
)

type cpuSample struct {
	busy   uint64
	total  uint64
	numCPU int
}

// readCPUSample reads aggregate CPU ticks and logical CPU count from /proc/stat.
// It does not depend on wall-clock time, so clock jumps cannot skew results.
func readCPUSample() (cpuSample, error) {
	return readCPUSampleFile("/proc/stat")
}

func readCPUSampleFile(path string) (cpuSample, error) {
	f, err := os.Open(path)
	if err != nil {
		return cpuSample{}, err
	}
	defer f.Close()
	return parseCPUProcStat(bufio.NewScanner(f))
}

func parseCPUProcStat(lines *bufio.Scanner) (cpuSample, error) {
	var s cpuSample
	var sawAggregate bool
	for lines.Scan() {
		line := lines.Text()
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			// Expect at least: cpu user nice system idle (iowait irq softirq steal optional).
			if len(fields) < 5 {
				return cpuSample{}, errors.New("/proc/stat cpu line is incomplete")
			}
			// Linux already folds guest (col 9) and guest_nice (col 10) into user and nice,
			// so only sum columns 1..8 (user, nice, system, idle, iowait, irq, softirq, steal).
			limit := min(len(fields), 9)
			var vals [8]uint64
			for i := 1; i < limit; i++ {
				v, err := strconv.ParseUint(fields[i], 10, 64)
				if err != nil {
					return cpuSample{}, err
				}
				vals[i-1] = v
			}
			idleAll := vals[3] + vals[4]
			busy := vals[0] + vals[1] + vals[2] + vals[5] + vals[6]
			s.busy = busy
			s.total = busy + idleAll + vals[7] // steal is time the vCPU could not run
			sawAggregate = true
			continue
		}
		if len(line) > 3 && strings.HasPrefix(line, "cpu") && line[3] >= '0' && line[3] <= '9' {
			s.numCPU++
		}
	}
	if err := lines.Err(); err != nil {
		return cpuSample{}, err
	}
	if !sawAggregate || s.numCPU < 1 {
		return cpuSample{}, errors.New("/proc/stat is missing aggregate or per-CPU lines")
	}
	return s, nil
}

// avgCPUMilli computes the average busy CPUs (in millicores, 1000 = 1.0 CPU)
// between start and end. It returns (0, false) when counters are missing,
// regressed, or cover less than 1 tick per logical CPU.
func avgCPUMilli(start, end cpuSample) (int, bool) {
	if start.numCPU < 1 || end.numCPU < 1 {
		return 0, false
	}
	if end.total <= start.total || end.busy < start.busy {
		return 0, false
	}
	dTotal := end.total - start.total
	if dTotal < uint64(end.numCPU) {
		return 0, false
	}
	dBusy := min(end.busy-start.busy, dTotal)
	milli := int(math.Round(float64(dBusy) / float64(dTotal) * float64(end.numCPU) * 1000))
	if dBusy > 0 && milli == 0 {
		milli = 1
	}
	return milli, true
}
