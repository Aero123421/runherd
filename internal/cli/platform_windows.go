package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/presence"
)

// platformCommands adds what the service starts in the session of the person at
// the keyboard.
func platformCommands(root *cobra.Command) {
	cmd := command(presence.HelperCommand, "", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		return presence.Helper(ctx, args[0])
	})
	cmd.Hidden = true
	root.AddCommand(cmd)
}
