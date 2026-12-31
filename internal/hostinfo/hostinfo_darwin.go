package hostinfo

import (
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func cpus() int { return runtime.NumCPU() }

func memory() (int64, error) {
	n, err := unix.SysctlUint64("hw.memsize")
	return int64(n), err
}

func space(dir string) (Disk, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Disk{}, &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	return Disk{Total: int64(st.Blocks) * int64(st.Bsize), Free: int64(st.Bavail) * int64(st.Bsize)}, nil
}

func osVersion() string {
	v, _ := unix.Sysctl("kern.osproductversion")
	return "macOS " + v
}
