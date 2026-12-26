// Command iterion-acp-guest is the entrypoint of the isolated ACP image.
package main

import (
	"context"
	"os"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
)

func main() {
	if acpbridge.Run(context.Background(), os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
}
