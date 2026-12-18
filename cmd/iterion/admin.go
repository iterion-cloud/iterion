package main

import "github.com/spf13/cobra"

var adminCmd = &cobra.Command{
	Use:   "admin",
	Short: "Operate a cloud deployment directly with the operator's configuration",
}

func init() { rootCmd.AddCommand(adminCmd) }
