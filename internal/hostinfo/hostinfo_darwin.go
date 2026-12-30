package hostinfo

import "golang.org/x/sys/unix"

func memory() (int64, error) {
	n, err := unix.SysctlUint64("hw.memsize")
	return int64(n), err
}

func osVersion() string {
	v, _ := unix.Sysctl("kern.osproductversion")
	return "macOS " + v
}
