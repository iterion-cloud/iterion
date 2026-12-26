package main

import "github.com/spf13/cobra"

var remoteMFAEnrollCmd = &cobra.Command{
	Use:   "enroll <url>",
	Short: "Add an authenticator and verify its first code",
	Args:  cobra.ExactArgs(1),
	RunE:  runRemoteMFA,
}
