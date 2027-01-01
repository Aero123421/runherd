//go:build !linux

package guest

import "errors"

type cpuSample struct{}

var errCPUUnsupported = errors.New("average CPU observation is only supported on Linux guests")

func readCPUSample() (cpuSample, error) {
	return cpuSample{}, errCPUUnsupported
}

func avgCPUMilli(_, _ cpuSample) (int, bool) {
	return 0, false
}
