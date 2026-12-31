package main

import (
	"errors"

	"github.com/spf13/cobra"
)

var replaySessionRemovalCmd = &cobra.Command{
	Use:   "replay-removal <server> sessions <account-id>",
	Short: "End all sessions of another account after a failed replication",
	Long:  "After restoring a replica set, end all sessions of the named account, including those created during the outage. Requires a fresh platform administrator sign-in. Use the original operation for other kinds of removal.",
	Args: cobra.MatchAll(cobra.ExactArgs(3), func(_ *cobra.Command, args []string) error {
		if args[1] != "sessions" {
			return errors.New("only the sessions operation is supported")
		}
		return nil
	}),
	RunE: runRemoteMFA,
}

func init() {
	replaySessionRemovalCmd.Flags().String("email", "", "Platform administrator email address")
	_ = replaySessionRemovalCmd.MarkFlagRequired("email")
	adminMFACmd.AddCommand(replaySessionRemovalCmd)
}
