package guest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"time"

	"golang.org/x/sys/windows"
)

// renameFile retries transient sharing violations and access-denied errors
// caused by antivirus scanners or brief concurrent readers on Windows.
func renameFile(from, to string) error {
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.Rename(from, to)
		if err == nil || wait > time.Second || (!errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION)) {
			return err
		}
		time.Sleep(wait)
	}
}

// become runs program in this process's place, which Windows cannot do by
// itself: this process waits and passes the exit code on.
func become(program string, args []string) (int, error) {
	// Ctrl-C and Ctrl-Break reach both programs, because they share a console. What
	// happens then is up to the real one, so this one must survive them.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	cmd := exec.Command(program, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		return exit.ExitCode(), nil
	}
	return 127, fmt.Errorf("start %s: %w", program, err)
}
