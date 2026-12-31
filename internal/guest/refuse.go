package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const refuseFallbackWait = time.Minute

// Refuse keeps a job from running whose job-started hook has failed. The error of
// the hook does not do that: GitHub's runner goes on with every step that has the
// condition always(). When the runner is told to stop, it skips those as well,
// sends off what the hook has printed, and ends this process too. Should that fail,
// this waits until the agent ends the VM.
func Refuse(ctx context.Context, log io.Writer, reason error) error {
	return RefuseForState(ctx, log, "", reason)
}

// RefuseForState behaves like Refuse, and when stopping the runner fails it
// also notifies the agent via /guest/v1/exited so a start-hook communication
// failure does not leave the VM running until the job deadline.
func RefuseForState(ctx context.Context, log io.Writer, statePath string, reason error) error {
	return refuseWith(ctx, log, statePath, reason, stopRunner, refuseFallbackWait)
}

func refuseWith(ctx context.Context, log io.Writer, statePath string, reason error, stopFn func(context.Context) error, fallbackWait time.Duration) error {
	// GitHub shows this in the summary of the workflow run, too.
	fmt.Fprintf(log, "::error title=Runherd::%s\n", strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(reason.Error()))
	if err := stopFn(ctx); err != nil {
		fmt.Fprintf(log, "Runherd could not stop the runner: %v\n", err)
		msg := fmt.Sprintf("Runherd refused the job (%v) and could not stop the runner: %v", reason, err)
		if len(msg) > 1000 {
			msg = strings.ToValidUTF8(msg[:1000], "")
		}
		if reportRefusalExited(ctx, statePath, msg) {
			<-ctx.Done()
			return errors.New("this job may not run")
		}
		if fallbackWait > 0 {
			t := time.NewTimer(fallbackWait)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
			return errors.New("this job may not run")
		}
	}
	<-ctx.Done()
	return errors.New("this job may not run")
}

// reportRefusalExited asks the agent to end the VM immediately when stopping
// the runner failed. It returns true when the agent accepted the report (or
// reported the VM is already ending) or when ctx was canceled while retrying.
// It returns false only when the agent cannot be notified (unreadable bootstrap
// or permanent auth/request rejection).
func reportRefusalExited(ctx context.Context, statePath, msg string) bool {
	if statePath == "" {
		return false
	}
	b, err := ReadBootstrap(statePath)
	if err != nil {
		return false
	}
	agent := newClient(b)
	pause := 100 * time.Millisecond
	for {
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := agent.Do(reqCtx, http.MethodPost, "/guest/v1/exited", api.RunnerExitedRequest{ExitCode: 1, Output: msg}, nil)
		cancel()
		if err == nil || httpjson.IsCode(err, api.CodeConflict) {
			return true
		}
		if httpjson.IsCode(err, api.CodeUnauthorized) || httpjson.IsCode(err, api.CodeBadRequest) {
			return false
		}
		select {
		case <-ctx.Done():
			return true
		case <-time.After(pause):
		}
		pause = min(pause*2, 5*time.Second)
	}
}

// listener is the program of GitHub's runner that takes jobs. It starts another one
// for each job, and that one the hooks.
const listener = "Runner.Listener"

var errNoRunner = errors.New("it is not among the processes that led to this one")
