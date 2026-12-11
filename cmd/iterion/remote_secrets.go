package main

import (
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/spf13/cobra"
)

// remote secrets / api-keys / bindings — sealed credential stores.
// Secret VALUES are read from --from-env/--from-file/stdin only.

var (
	remoteSecretScope    string
	remoteSecretFromEnv  string
	remoteSecretFromFile string
)

// remoteScopedBase resolves --scope to a REST prefix through the SAME
// authority the create/rotate helpers use (cli.RemoteSecretsBase). It used
// to carry its own copy of the switch, and a scope added to one of the two
// worked on `create` while `list` composed a path no route serves — a 404
// that reads as a broken instance rather than a missing case.
func remoteScopedBase(cmd *cobra.Command, c *cli.RemoteClient, resource string) (string, error) {
	return cli.RemoteSecretsBase(cmd.Context(), c, remoteSecretScope, remoteScopeFlag(), resource)
}

// remoteScopeFlag picks the tenant flag the active --scope reads: --org for
// the org tier, --team everywhere else. Passing --team for an org scope
// would resolve a team id into an /api/orgs/ path, which 404s with no hint
// that the wrong flag was used.
func remoteScopeFlag() string {
	if remoteSecretScope == "org" {
		return remoteOrgFlag
	}
	return remoteTeamFlag
}

var remoteSecretsCmd = &cobra.Command{
	Use:   "secrets",
	Short: "Generic named secrets (team or personal scope)",
}

var remoteSecretsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List secrets (metadata only — values are sealed)",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		base, err := remoteScopedBase(cmd, c, "secrets")
		if err != nil {
			return err
		}
		return cli.RemoteGetPrint(cmd.Context(), c, p, base)
	}),
}

var remoteSecretsSetCmd = &cobra.Command{
	Use:   "set <name>",
	Short: "Create a secret (value from --from-env/--from-file/stdin) — a team secret under a forge secret name: studio only from a stored token",
	Long: "Create a secret. A team secret named forge_token, gitlab_token, " +
		"github_token or the forge.secret a bot of the team declares is what " +
		"every lane with no pin or binding for that name presents to the forge, " +
		"so creating one takes a live session (the studio): from the personal " +
		"access token the CLI stores the instance answers 403. Any other name, " +
		"and a personal secret (--scope me), stay open.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		value, err := cli.ReadSecretValue(remoteSecretFromEnv, remoteSecretFromFile, true)
		if err != nil {
			return err
		}
		return cli.RemoteSecretsSet(cmd.Context(), c, p, remoteSecretScope, remoteTeamFlag, args[0], value)
	}),
}

var remoteSecretsRotateCmd = &cobra.Command{
	Use:   "rotate <secret-id>",
	Short: "Rotate a secret's value — a team secret presented to a forge: studio only from a stored token",
	Long: "Rotate a secret's value. The value of a team secret a lane presents to " +
		"a forge — named forge_token, gitlab_token, github_token or the forge.secret " +
		"a bot of the team declares, or bound or pinned under one of those names — " +
		"is what every such lane authenticates with, so rotating it takes a live " +
		"session (the studio): from the personal access token the CLI stores the " +
		"instance answers 403. Every other rotation, and a personal secret's " +
		"(--scope me), stay open.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		value, err := cli.ReadSecretValue(remoteSecretFromEnv, remoteSecretFromFile, true)
		if err != nil {
			return err
		}
		return cli.RemoteSecretsRotate(cmd.Context(), c, p, remoteSecretScope, remoteTeamFlag, args[0], value)
	}),
}

var remoteSecretsDeleteCmd = &cobra.Command{
	Use:   "delete <secret-id>",
	Short: "Delete a secret — a team secret: studio only from a stored token",
	Long: "Delete a secret. Deleting a team secret makes every lane that pinned, " +
		"bound or named it present the next candidate instead, so it takes a " +
		"live session (the studio): from the personal access token the CLI " +
		"stores the instance answers 403. A personal secret (--scope me) stays open.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		base, err := remoteScopedBase(cmd, c, "secrets")
		if err != nil {
			return err
		}
		return cli.RemoteSendPrint(cmd.Context(), c, p, "DELETE", base+"/"+args[0], nil)
	}),
}

// --- BYOK api-keys ---

var remoteAPIKeysCmd = &cobra.Command{
	Use:   "api-keys",
	Short: "BYOK LLM provider API keys (team, personal, org or platform scope)",
}

var remoteAPIKeysListCmd = &cobra.Command{
	Use:   "list",
	Short: "List API keys (metadata only)",
	Args:  cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		base, err := remoteScopedBase(cmd, c, "api-keys")
		if err != nil {
			return err
		}
		return cli.RemoteGetPrint(cmd.Context(), c, p, base)
	}),
}

var (
	remoteAPIKeyProvider string
	remoteAPIKeyName     string
	remoteAPIKeyDefault  bool
	remoteAPIKeyBaseURL  string
	remoteAPIKeyRepos    []string
)

var remoteAPIKeysCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Add an API key (--provider + --name; value from --from-env/--from-file/stdin) — a shared default or gateway: studio only from a stored token",
	Long: "Add an API key. A team, org or platform key created as the default " +
		"(--default) outranks every other shared key of its provider, so it is what " +
		"the scope's lanes spend, and one carrying its own gateway (--base-url, " +
		"openai_compatible) sends the scope's prompts to that host: creating either " +
		"takes a live session (the studio) — from the personal access token the CLI " +
		"stores the instance answers 403. A non-default vendor key, and a personal " +
		"key (--scope me), stay open.",
	Args: cobra.NoArgs,
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		if remoteAPIKeyProvider == "" || remoteAPIKeyName == "" {
			return fmt.Errorf("--provider and --name are required")
		}
		value, err := cli.ReadSecretValue(remoteSecretFromEnv, remoteSecretFromFile, true)
		if err != nil {
			return err
		}
		return cli.RemoteAPIKeysCreate(cmd.Context(), c, p, remoteSecretScope, remoteScopeFlag(), remoteAPIKeyProvider, remoteAPIKeyName, value, remoteAPIKeyDefault, remoteAPIKeyBaseURL, remoteAPIKeyRepos)
	}),
}

var remoteAPIKeysUpdateData string

var remoteAPIKeysUpdateCmd = &cobra.Command{
	Use:   "update <key-id>",
	Short: "Update an API key's metadata (--data JSON); the secret and a gateway move go through rotate",
	Long: "Update an API key's metadata. On a team, org or platform key, " +
		"is_default, bots and repos decide which key the scope's lanes spend, so a " +
		"change to one of them takes a live session (the studio): from the personal " +
		"access token the CLI stores the instance answers 403. A rename, a cap, and " +
		"every change to a personal key stay open.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		base, err := remoteScopedBase(cmd, c, "api-keys")
		if err != nil {
			return err
		}
		return cli.RemoteSendData(cmd.Context(), c, p, "PATCH", base+"/"+args[0], remoteAPIKeysUpdateData, "patch JSON")
	}),
}

var remoteAPIKeysRotateBaseURL string

var remoteAPIKeysRotateCmd = &cobra.Command{
	Use:   "rotate <key-id>",
	Short: "Rotate an API key's secret (value from --from-env/--from-file/stdin); --base-url moves a gateway key in the same write",
	Long: "Rotate an API key's secret. --base-url moves an openai_compatible key to " +
		"another gateway in the same write; on a team, org or platform key that move " +
		"sends every prompt of the scope's lanes to another host, so it takes a live " +
		"session (the studio): from the personal access token the CLI stores the " +
		"instance answers 403. A rotation that keeps the gateway, and every rotation " +
		"of a personal key (--scope me), stay open.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		value, err := cli.ReadSecretValue(remoteSecretFromEnv, remoteSecretFromFile, true)
		if err != nil {
			return err
		}
		return cli.RemoteAPIKeysRotate(cmd.Context(), c, p, remoteSecretScope, remoteScopeFlag(), args[0], value, remoteAPIKeysRotateBaseURL)
	}),
}

var remoteAPIKeysDeleteCmd = &cobra.Command{
	Use:   "delete <key-id>",
	Short: "Delete an API key — a shared key: studio only from a stored token",
	Long: "Delete an API key. Deleting a team, org or platform key moves every lane " +
		"that spent it onto the next key, so it takes a live session (the studio): " +
		"from the personal access token the CLI stores the instance answers 403. " +
		"A personal key (--scope me) stays open.",
	Args: cobra.ExactArgs(1),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		base, err := remoteScopedBase(cmd, c, "api-keys")
		if err != nil {
			return err
		}
		return cli.RemoteSendPrint(cmd.Context(), c, p, "DELETE", base+"/"+args[0], nil)
	}),
}

// --- bot-secret bindings (team-scoped only) ---

var remoteBindingsData string

var remoteBindingsCmd = &cobra.Command{
	Use:   "bindings <bot-id> [create|delete <binding-id>]",
	Short: "Bot↔secret bindings for a bot (team scope; create and delete — studio only from a stored token)",
	Long: "List, create or delete a bot's secret bindings. A binding chooses which " +
		"stored team secret every unattended lane of the bot presents under a " +
		"workflow secret name, and deleting one makes those lanes present the " +
		"team's own secret of that name instead, so creating or deleting one takes " +
		"a live session (the studio): from the personal access token the CLI " +
		"stores the instance answers 403.",
	Args: cobra.RangeArgs(1, 3),
	RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
		base, err := teamBase(cmd, c, "/bots/"+args[0]+"/bindings")
		if err != nil {
			return err
		}
		switch {
		case len(args) == 1:
			return cli.RemoteGetPrint(cmd.Context(), c, p, base)
		case args[1] == "create":
			return cli.RemoteSendData(cmd.Context(), c, p, "POST", base, remoteBindingsData, "binding JSON")
		case args[1] == "delete" && len(args) == 3:
			return cli.RemoteSendPrint(cmd.Context(), c, p, "DELETE", base+"/"+args[2], nil)
		default:
			return fmt.Errorf("usage: bindings <bot-id> [create --data @f|delete <binding-id>]")
		}
	}),
}

func init() {
	for _, c := range []*cobra.Command{
		remoteSecretsListCmd, remoteSecretsSetCmd, remoteSecretsRotateCmd, remoteSecretsDeleteCmd,
		remoteAPIKeysListCmd, remoteAPIKeysCreateCmd, remoteAPIKeysRotateCmd, remoteAPIKeysUpdateCmd, remoteAPIKeysDeleteCmd,
	} {
		c.Flags().StringVar(&remoteSecretScope, "scope", "team", "Store scope (team|me|org|platform — org/platform are api-keys only)")
		c.Flags().StringVar(&remoteTeamFlag, "team", "", "Team id (default: switched/active team)")
		c.Flags().StringVar(&remoteOrgFlag, "org", "", "Org id for --scope org (default: switched/active org)")
	}
	for _, c := range []*cobra.Command{remoteSecretsSetCmd, remoteSecretsRotateCmd, remoteAPIKeysCreateCmd, remoteAPIKeysRotateCmd} {
		c.Flags().StringVar(&remoteSecretFromEnv, "from-env", "", "Read the value from this environment variable")
		c.Flags().StringVar(&remoteSecretFromFile, "from-file", "", "Read the value from this file")
	}
	remoteAPIKeysCreateCmd.Flags().StringVar(&remoteAPIKeyProvider, "provider", "", "LLM provider: "+strings.Join(secrets.ProviderIDs(), "|")+" (moonshot = Kimi)")
	remoteAPIKeysCreateCmd.Flags().StringVar(&remoteAPIKeyName, "name", "", "Key display name")
	remoteAPIKeysCreateCmd.Flags().BoolVar(&remoteAPIKeyDefault, "default", false, "Make this the provider's default key")
	remoteAPIKeysCreateCmd.Flags().StringVar(&remoteAPIKeyBaseURL, "base-url", "", "Gateway root for provider openai_compatible (https, no /v1); refused on other providers")
	remoteAPIKeysCreateCmd.Flags().StringSliceVar(&remoteAPIKeyRepos, "repos", nil, "Restrict the key to these repositories (owner/repo); empty = every repository")
	remoteAPIKeysRotateCmd.Flags().StringVar(&remoteAPIKeysRotateBaseURL, "base-url", "", "Move an openai_compatible key to this gateway root in the same write (the server refuses a move without the secret)")
	remoteAPIKeysUpdateCmd.Flags().StringVar(&remoteAPIKeysUpdateData, "data", "", "Patch JSON (literal or @file)")
	remoteBindingsCmd.Flags().StringVar(&remoteBindingsData, "data", "", "Binding JSON for create (literal or @file)")
	remoteBindingsCmd.Flags().StringVar(&remoteTeamFlag, "team", "", "Team id (default: switched/active team)")

	remoteSecretsCmd.AddCommand(remoteSecretsListCmd, remoteSecretsSetCmd, remoteSecretsRotateCmd, remoteSecretsDeleteCmd)
	remoteAPIKeysCmd.AddCommand(remoteAPIKeysListCmd, remoteAPIKeysCreateCmd, remoteAPIKeysRotateCmd, remoteAPIKeysUpdateCmd, remoteAPIKeysDeleteCmd)
	remoteCmd.AddCommand(remoteSecretsCmd, remoteAPIKeysCmd, remoteBindingsCmd)
}
