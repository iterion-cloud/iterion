package main

import "github.com/spf13/cobra"

var remoteMFARecoveryCmd = &cobra.Command{
	Use:   "recovery <url>",
	Short: "Replace all recovery codes (invalidates every previous code)",
	Args:  cobra.ExactArgs(1),
	RunE:  runRemoteMFA,
}
