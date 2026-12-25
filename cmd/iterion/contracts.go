package main

import (
	"os"
	"sort"

	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/spf13/cobra"
)

// This probe describes this executable, never the state of a live deployment.
var contractsCmd = &cobra.Command{
	Use:   "contracts",
	Short: "Print compiled deployment contracts without network or database access",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, _ []string) {
		p := newPrinter()
		p.W = cmd.OutOrStdout()
		p.JSON(map[string]any{
			"build":  cli.Version(),
			"commit": cli.RawCommit(),
			"queue":  map[string]int{"schema_version": queue.SchemaVersion, "min_schema_version": queue.MinSchemaVersion},
			"store": map[string]any{"run_format_version": store.RunFormatVersion, "mongo_schema_version": mongostore.SchemaVersion,
				"migrations": "no compiled migration registry in pkg/store"},
			"build_skew":    "unknown: server and runner builds cannot be compared from this binary alone",
			"migrate_epoch": compiledMigrateEpoch(),
		})
	},
}

// compiledMigrateEpoch describes the data-migration steps (pkg/migrate/epoch)
// and the capabilities this binary compiles in (compiledCapabilities, the
// epoch's and the tokens): what the boot floor of a store migrated by
// `iterion migrate epoch` asks of it, and the set it holds that store against.
func compiledMigrateEpoch() map[string]any {
	reg, err := epoch.Registry()
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	steps := []map[string]any{}
	for _, s := range reg.Steps() {
		req := s.Requirements()
		steps = append(steps, map[string]any{"id": s.ID(), "capabilities": req.Capabilities, "boot": req.Boot})
	}
	caps := append([]string{}, compiledCapabilities()...)
	sort.Strings(caps)
	return map[string]any{"steps": steps, "capabilities": caps}
}

// Even opt-in telemetry must not turn the local probe into network traffic.
func isContractsInvocation() bool {
	cmd, _, err := rootCmd.Find(os.Args[1:])
	return err == nil && cmd == contractsCmd
}

func init() { rootCmd.AddCommand(contractsCmd) }
