package hostinfo

import (
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func cpus() int { return runtime.NumCPU() }

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	length                                             uint32
	memoryLoad                                         uint32
	totalPhys, availPhys, totalPageFile, availPageFile uint64
	totalVirtual, availVirtual, availExtendedVirtual   uint64
}

func memory() (int64, error) {
	var m memoryStatusEx
	m.length = uint32(unsafe.Sizeof(m))
	if ok, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); ok == 0 {
		return 0, err
	}
	return int64(m.totalPhys), nil
}

const verNTWorkstation = 1

func osVersion() string {
	v := windows.RtlGetVersion()
	name := "Windows 10"
	switch {
	case v.ProductType != verNTWorkstation:
		name = "Windows Server"
	case v.BuildNumber >= 22000:
		name = "Windows 11"
	}
	return fmt.Sprintf("%s (%d)", name, v.BuildNumber)
}

func space(dir string) (Disk, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return Disk{}, err
	}
	var available, all uint64
	if err := windows.GetDiskFreeSpaceEx(p, &available, &all, nil); err != nil {
		return Disk{}, &os.PathError{Op: "GetDiskFreeSpaceEx", Path: dir, Err: err}
	}
	return Disk{Total: int64(all), Free: int64(available)}, nil
}
