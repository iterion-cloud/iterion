package main

import (
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/spf13/cobra"
)

var fixOpts cli.FixOptions

// fixCmd applies the mechanical remedies of compile diagnostics — the edits
// a diagnostic carries because its fix is the same every time — to .bot
// files, on their own bytes, proving each result before it is written;
// with --to v8, it rewrites the DSL constructs v8 removes instead.
var fixCmd = &cobra.Command{
	Use:   "fix [--to v8] <file.bot | bundle dir | dir>...",
	Short: "Apply the mechanical remedies of compile diagnostics, or the v8 rewrites, to .bot files, provably",
	Long: "Apply, to each .bot file, the remedies that are the same every time — today\n" +
		"C137, a {{ref}} an author quoted in a tool's command: or postcondition: (the\n" +
		"runtime shell-quotes a ref already; the two quotings cancel) loses exactly the\n" +
		"quotes around it. The edit is made on the file's own bytes — comments and\n" +
		"layout untouched — and proven before it is written: the text parses, and\n" +
		"compiles to the same diagnostics minus the fixed. Quotes that hold more than\n" +
		"the reference are not mechanical and are left to you, said so; so is every\n" +
		"other diagnostic. --dry-run lists every edit and writes nothing.\n\n" +
		"--to v8 rewrites instead every DSL construct v8 removes whose rewrite reads\n" +
		"the same (docs/migrations/v8.md#dsl-constructs): the `dsl: 2` header with\n" +
		"the literal and paragraph rewrites of `dsl migrate --to 2`, the\n" +
		"`language:` aliases, a `project_root:` that adds nothing, the `presets:`\n" +
		"block moved to the bundle's presets/<name>.md, the manifest's `compat:`.\n" +
		"Each rewrite is proven before anything is written: the text parses,\n" +
		"compiles to the same diagnostics minus the fixed, reads as the same\n" +
		"document apart from the rewrite, and keeps its comments and frontmatter.\n" +
		"A case whose rewrite would not read the same, and every construct with\n" +
		"no mechanical rewrite, is left to you with the reason, the remedy and\n" +
		"its section. Every file is planned before any is written: one refused\n" +
		"file writes nothing. A bundle moved to profile 2 gets requires.iterion\n" +
		"raised as `dsl migrate` raises it. --check writes nothing and exits\n" +
		"non-zero when a file would change.",
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		fixOpts.Paths = args
		fixOpts.Printer = newPrinter()
		_, err := cli.RunFix(cmd.Context(), fixOpts)
		return err
	},
}

func init() {
	fixCmd.Flags().BoolVar(&fixOpts.DryRun, "dry-run", false, "List every edit and write nothing")
	fixCmd.Flags().StringVar(&fixOpts.To, "to", "", "Rewrite the DSL constructs this release removes (v8) instead of applying the diagnostics' remedies")
	fixCmd.Flags().BoolVar(&fixOpts.Check, "check", false, "With --to: write nothing; exit non-zero when a file would change")
	fixCmd.Flags().BoolVar(&fixOpts.StrictPrompts, "strict-prompts", false, "With --to: leave profile 1 to you in a file whose named prompts keep paragraph breaks they used to lose")
	fixCmd.Flags().BoolVar(&fixOpts.ShowPrompts, "show-prompts", false, "With --to: list the prompts whose rendering changes")
	fixCmd.Flags().StringVar(&fixOpts.Floor, "floor", "", "With --to: engine version a bundle moved to profile 2 must require at least (default: this build's)")
	rootCmd.AddCommand(fixCmd)
}
