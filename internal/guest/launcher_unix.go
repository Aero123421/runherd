//go:build !windows

package guest

import (
	"fmt"
	"os"
	"syscall"
)

// become replaces this process with program.
func become(program string, args []string) (int, error) {
	err := syscall.Exec(program, append([]string{os.Args[0]}, args...), os.Environ())
	return 127, fmt.Errorf("start %s: %w", program, err)
}

func renameFile(from, to string) error {
	return os.Rename(from, to)
}
