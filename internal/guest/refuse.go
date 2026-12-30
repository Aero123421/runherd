package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Refuse keeps a job from running whose job-started hook has failed. The error of
// the hook does not do that: GitHub's runner goes on with every step that has the
// condition always(). When the runner is told to stop, it skips those as well,
// sends off what the hook has printed, and ends this process too. Should that fail,
// this waits until the agent ends the VM.
func Refuse(ctx context.Context, log io.Writer, reason error) error {
	// GitHub shows this in the summary of the workflow run, too.
	fmt.Fprintf(log, "::error title=Runherd::%s\n", strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(reason.Error()))
	if err := stopRunner(ctx); err != nil {
		fmt.Fprintf(log, "Runherd could not stop the runner: %v\n", err)
	}
	<-ctx.Done()
	return errors.New("this job may not run")
}

// listener is the program of GitHub's runner that takes jobs. It starts another one
// for each job, and that one the hooks.
const listener = "Runner.Listener"

var errNoRunner = errors.New("it is not among the processes that led to this one")
