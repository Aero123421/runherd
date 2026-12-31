//go:build !linux

package guest

import (
	"context"
	"errors"
	"os/exec"
)

// account does not exist here: the helper runs as the user whose jobs it runs.
type account struct{ home string }

func findAccount(string) (*account, error) {
	return nil, errors.New("another user can only be chosen on Linux")
}

func (a *account) use(*exec.Cmd) {}

func (a *account) own(string) error { return nil }

func accountOwnerInfo(*account) (uid, gid int, chown bool) { return 0, 0, false }

func (a *account) setEnvironment(context.Context, []string) error { return nil }
