package guest

import (
	"bufio"
	"errors"
	"os"
	"strconv"
	"strings"
)

// usedMiB returns how much memory is in use, without what the system would give
// up at once if a program asked for it.
func usedMiB() (int64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	kib := map[string]int64{}
	for lines := bufio.NewScanner(f); lines.Scan() && len(kib) < 3; { // the first three lines have it all
		name, rest, _ := strings.Cut(lines.Text(), ":")
		n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err != nil {
			return 0, err
		}
		kib[name] = n
	}
	if kib["MemTotal"] == 0 || kib["MemAvailable"] == 0 {
		return 0, errors.New("/proc/meminfo does not say how much memory is available")
	}
	return (kib["MemTotal"] - kib["MemAvailable"]) / 1024, nil
}
