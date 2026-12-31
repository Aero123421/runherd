package cli

import "github.com/Aero123421/runherd/internal/private"

func validateAgentDirs(dirs []string) error {
	for _, dir := range dirs {
		if err := private.CheckDirCreation(dir); err != nil {
			return err
		}
	}
	return nil
}
