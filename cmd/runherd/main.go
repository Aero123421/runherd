// Command runherd is the server, the agent and the command line in one program.
package main

import (
	"context"
	"os"

	"github.com/Aero123421/runherd/internal/cli"
)

func main() {
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
