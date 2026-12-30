package cli

import (
	"context"
	"os"

	"github.com/spf13/cobra"

	"runherd/internal/presence"
)

// platformCommands adds what the service starts in the session of the person at
// the keyboard.
func platformCommands(root *cobra.Command) {
	cmd := command(presence.HelperCommand, "", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return presence.Helper(ctx, os.Stdout)
	})
	cmd.Hidden = true
	root.AddCommand(cmd)
}
