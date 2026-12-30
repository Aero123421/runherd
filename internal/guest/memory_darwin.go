package guest

import "golang.org/x/sys/unix"

// usedMiB returns how much memory is in use, without what the system would give
// up at once if a program asked for it.
func usedMiB() (int64, error) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, err
	}
	// The share of memory that is available, in percent.
	available, err := unix.SysctlUint32("kern.memorystatus_level")
	if err != nil {
		return 0, err
	}
	return int64(total >> 20 * uint64(100-min(available, 100)) / 100), nil
}
