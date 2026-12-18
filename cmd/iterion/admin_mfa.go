package main

import "github.com/spf13/cobra"

var adminMFACmd = &cobra.Command{
	Use:   "mfa",
	Short: "Recover a cloud account or replay a session removal",
}

func init() { adminCmd.AddCommand(adminMFACmd) }
