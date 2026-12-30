// Package hostinfo knows the machine that an agent runs on and how much of it
// jobs may use.
package hostinfo

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"runherd/internal/api"
	"runherd/internal/config"
)

// Info is what does not change while the agent runs.
type Info struct {
	Hostname  string
	OSVersion string
	CPUs      int
	MemoryMiB int64
}

// Read looks at this machine.
func Read() (Info, error) {
	i := Info{CPUs: runtime.NumCPU(), OSVersion: osVersion()}
	i.Hostname, _ = os.Hostname()
	total, err := memory()
	if err != nil {
		return i, fmt.Errorf("how much memory this machine has: %w", err)
	}
	i.MemoryMiB = total >> 20
	return i, nil
}

const gib = 1 << 30

// DiskReserve is what stays free on a file system, whatever happens. Without it
// a full disk would take down the machine and not just a job.
func DiskReserve(total int64) int64 { return min(total/20, 20*gib) }

// Disk is a file system, in bytes.
type Disk struct{ Total, Free int64 }

// Space looks at the file system of dir, which need not exist yet.
func Space(dir string) (Disk, error) {
	for {
		d, err := space(dir)
		if parent := filepath.Dir(dir); os.IsNotExist(err) && parent != dir {
			dir = parent
			continue
		}
		return d, err
	}
}

// Room is the most that all guests together may use. The machine keeps some
// memory for itself. VMs rarely fill their disks, so twice the space there is
// may be promised; LowDisk stops new VMs before it gets tight, and Full ends one.
func Room(i Info, l config.Limits, d Disk) api.Resources {
	r := api.Resources{CPU: i.CPUs, MemoryMiB: i.MemoryMiB - min(16<<10, 2<<10+i.MemoryMiB/16)}
	if l.CPU > 0 {
		r.CPU = min(l.CPU, i.CPUs)
	}
	if l.Memory > 0 {
		r.MemoryMiB = min(l.Memory.MiB(), i.MemoryMiB)
	}
	r.MemoryMiB = max(r.MemoryMiB, 0)
	// Steps, because every change of the room is news for the server.
	const step = 32
	usable := max(d.Free-DiskReserve(d.Total), 0) / gib
	r.DiskGiB = usable * 2 / step * step
	if l.Disk > 0 {
		r.DiskGiB = min(r.DiskGiB, l.Disk.GiB())
	}
	return r
}

// LowDisk reports whether another VM could fill the disk.
func LowDisk(d Disk) bool { return d.Free < DiskReserve(d.Total)+5*gib }

// Full reports whether the reserve is being used up, so that a VM has to go.
func Full(d Disk) bool { return d.Free < DiskReserve(d.Total) }
