package guest

import (
	"context"
	"os"
	"path/filepath"
)

func (h *Helper) existingGuestNoProxy() []string {
	return noProxyFromEnv(os.Environ())
}

// applyGitLabProxy writes proxy exports to the job user's ~/.zprofile, which
// sshd sources via ForceCommand exec /bin/zsh -l -c "$SSH_ORIGINAL_COMMAND".
func (h *Helper) applyGitLabProxy(_ context.Context, env []string) (func(), error) {
	if err := setProcessEnv(env); err != nil {
		return nil, err
	}
	home, err := h.jobHome()
	if err != nil {
		return nil, err
	}
	return applyShellProxyBlock(filepath.Join(home, ".zprofile"), env)
}

func (h *Helper) jobHome() (string, error) {
	if h.account != nil {
		return h.account.home, nil
	}
	return os.UserHomeDir()
}
