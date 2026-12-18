package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

var migratePasswordHashesOpts struct {
	apply      bool
	configPath string
	exportKey  string
}

// `iterion migrate password-hashes` reports the sealed account password
// hashes by the key each names and re-seals, with --apply, every hash not
// under the ring's current key: what retiring an old key from
// ITERION_SECRETS_KEYS waits for.
var migratePasswordHashesCmd = &cobra.Command{
	Use:   "password-hashes",
	Short: "Report password hashes, bootstrap verifiers and MFA credentials by key, and re-seal them (--apply)",
	Long: `Count the account password hashes in the users collection by the secrets
key each is sealed under. It loads and validates the server's whole cloud
configuration — ITERION_MODE=cloud, ITERION_MONGO_URI (ITERION_MONGO_DB),
ITERION_NATS_URL, ITERION_S3_ENDPOINT, ITERION_S3_BUCKET,
ITERION_JWT_SECRET, and the key ring: ITERION_SECRETS_KEY, or
ITERION_SECRETS_KEYS with ITERION_SECRETS_KEY_ID (given both, the ring
wins and the bare key is ignored, as on a server, with a warning on
stderr) — so run it inside a running server pod, where they are all set.
The report's first line names the key ring it used. Without --apply
nothing is written: the report
counts the hashes by the ring key that opens each, the unsealed ones, the
ones --apply would re-seal or seal, and the accounts whose hash no ring key
opens.

--apply seals again under the current key every hash the current key does
not open under its own name, and — once the password-hash-sealing step has
an apply recorded — seals the bare hashes left from before every server was
armed; each write is a compare-and-set on the value read: a hash a sign-in
or a password change rewrote meanwhile is left as it is. Both modes refuse
a ring that holds another key under a key id already pinned to a key
(secrets_key_pins). --apply also compares, for every server recorded in
the last five minutes, the current key id of this ring — the server must
hold it with the same check value and have it current — and every other
key id the server holds — this ring must hold it, with the same check value
(their key check values, never the keys) — and refuses, naming the key and
the servers that differ. The report alone is never refused by that
comparison. A key id of this ring no pin holds yet is listed as not pinned:
nothing was compared for it. --json carries the refusal as "error", without counts when the
hashes were not counted.
Both modes count current and replaced bootstrap verifiers and TOTP seeds.
--apply re-seals them under the current key. An outstanding batch of recovery
codes needs its original key until the owner uses the last code or replaces
the batch. Retire a key only after a successful report finds zero hashes,
verifiers, seeds and outstanding batches under it. A retry of a recent
credential change bound to a retired key returns idempotency_key_mismatch.

The command exits non-zero when a hash no ring key opens is found: the key
it was sealed under must come back to the ring, or the account's password
be reset. --json prints the report.

--export-key <id> writes the base64 key this process's ring holds under
<id> to stdout and does nothing else (no database): the ring is read as
the server loads it — --config's YAML, the environment winning — the
recovery of a key a running pod still holds (docs/cloud-admin.md §2).
Redirect it to a file only you can read:

  (umask 077; kubectl -n <namespace> exec <pod> -- iterion migrate password-hashes --export-key <id> > candidate-key.txt)

It refuses a terminal as its output. Through kubectl exec without -t its
output is a pipe, never your terminal: there the redirect is the only
protection, so never run it without the redirect. With -it it sees a
terminal and refuses — and the refusal lands in the file.`,
	Args: cobra.NoArgs,
	RunE: runMigratePasswordHashes,
}

func init() {
	f := migratePasswordHashesCmd.Flags()
	f.BoolVar(&migratePasswordHashesOpts.apply, "apply", false, "Re-seal every hash not under the current key (default: report only)")
	f.StringVar(&migratePasswordHashesOpts.configPath, "config", "", "Path to YAML config (env vars take precedence)")
	f.StringVar(&migratePasswordHashesOpts.exportKey, "export-key", "", "Write the base64 key this process's key ring holds under this id to stdout, read as the server reads ITERION_SECRETS_KEY / ITERION_SECRETS_KEYS (a recovery); refuses a terminal. Through kubectl exec without -t its output is a pipe: the redirect to a private file is then the only protection — never run it without the redirect")
	migrateCmd.AddCommand(migratePasswordHashesCmd)
}

func runMigratePasswordHashes(cmd *cobra.Command, _ []string) error {
	if id := migratePasswordHashesOpts.exportKey; id != "" {
		// The ring as the server loads it: --config's YAML (auth.secrets_key,
		// auth.secrets_keys), the environment winning over it.
		cfg, err := iterconfig.Load(iterconfig.LoadOptions{YAMLPath: migratePasswordHashesOpts.configPath, DefaultLogFormat: iterconfig.LogFormatHuman})
		if err != nil {
			return fmt.Errorf("migrate password-hashes --export-key: load config: %w", err)
		}
		return exportSecretsKey(os.Stdout, cfg.Auth.SecretsKey, cfg.Auth.SecretsKeys, id)
	}
	cfg, err := iterconfig.Load(iterconfig.LoadOptions{
		YAMLPath:         migratePasswordHashesOpts.configPath,
		DefaultLogFormat: iterconfig.LogFormatHuman,
	})
	if err != nil {
		return fmt.Errorf("migrate password-hashes: load config: %w", err)
	}
	if err := applyMajorityTimeouts(cfg); err != nil {
		return fmt.Errorf("migrate password-hashes: %w", err)
	}
	if cfg.Mode != iterconfig.ModeCloud {
		return fmt.Errorf("%w: migrate password-hashes: the password hashes live in the cloud database; set ITERION_MODE=cloud", cli.ErrUserInput)
	}
	if cfg.Mongo.URI == "" {
		return errors.New("migrate password-hashes: ITERION_MODE=cloud needs ITERION_MONGO_URI")
	}
	keyagreement.SetFallbackWarn(warnOnStderr)
	sealer, err := migrateEpochSealer(cfg, os.Stderr)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	mdb, err := mongostore.OpenMigrationDatabase(ctx, cfg.Mongo.URI, cfg.Mongo.DB)
	if err != nil {
		return fmt.Errorf("migrate password-hashes: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mdb.Close(closeCtx)
	}()
	// The bare hashes are sealed too once the password-hash-sealing step has
	// an apply recorded: what is left of them was written by a pod not yet
	// armed.
	started, err := passwordSealingStarted(ctx, mongostore.NewSchemaMigrations(mdb.DB()), warnOnStderr)
	if err != nil {
		return fmt.Errorf("migrate password-hashes: %w", err)
	}
	rep, err := passwordseal.Reseal(ctx, mdb.DB(), sealer, passwordseal.ResealOptions{Apply: migratePasswordHashesOpts.apply, SealUnsealed: started, Compat: compiledEpoch()})
	p := newPrinter()
	if jsonOutput {
		p.JSON(passwordHashReportJSON(rep, err))
		if err != nil {
			return fmt.Errorf("%v: %w", err, cli.ErrReported)
		}
		return nil
	}
	printPasswordHashReport(p, rep, migratePasswordHashesOpts.apply, err)
	return err
}

// warnOnStderr is a tool's warning: one line on stderr.
func warnOnStderr(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "warning: "+format+"\n", args...)
}

// exportSecretsKey writes the base64 key the ring holds under id to out —
// the ring read from single (ITERION_SECRETS_KEY) and spec
// (ITERION_SECRETS_KEYS) exactly as a server reads them
// (secrets.ParseKeyRingKeys), whatever spelling the deployment used. It
// refuses an out that is a terminal (the tty driver answers for it; a
// character device such as /dev/null is no terminal), with no override: the
// key goes to a file. Through kubectl exec without -t the
// process sees a pipe, never the operator's terminal, so there the
// redirect to a private file is the only protection. A refusal carries no
// key text: the ids the ring holds, and a bare key the ring form leaves
// ignored.
func exportSecretsKey(out io.Writer, single, spec, id string) error {
	if f, ok := out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return fmt.Errorf("%w: migrate password-hashes --export-key: stdout is a terminal — redirect it to a private file: (umask 077; … --export-key <id> > candidate-key.txt)", cli.ErrUserInput)
	}
	keys, err := secrets.ParseKeyRingKeys(single, spec)
	if err != nil {
		return fmt.Errorf("migrate password-hashes --export-key: %w", err)
	}
	key, ok := keys[id]
	if !ok {
		ids := make([]string, 0, len(keys))
		for k := range keys {
			ids = append(ids, k)
		}
		sort.Strings(ids)
		ignored := ""
		if strings.TrimSpace(single) != "" && strings.TrimSpace(spec) != "" {
			ignored = "; a bare ITERION_SECRETS_KEY is set and ignored because ITERION_SECRETS_KEYS wins — a server of this configuration does not hold it either"
		}
		return fmt.Errorf("%w: migrate password-hashes --export-key: this process's key ring holds no key under %q (its ids: %s)%s", cli.ErrUserInput, id, strings.Join(ids, ", "), ignored)
	}
	_, err = fmt.Fprintln(out, base64.StdEncoding.EncodeToString(key))
	return err
}

// passwordHashReportJSON is the --json document of a run: the report with
// the run's error (the key and the servers that differ, the accounts no
// ring key opens), and no count when the hashes were not counted.
func passwordHashReportJSON(rep passwordseal.ResealReport, err error) any {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if !rep.Measured {
		return struct {
			Current  string                `json:"current"`
			Servers  []keyagreement.Record `json:"servers"`
			Measured bool                  `json:"measured"`
			Error    string                `json:"error,omitempty"`
		}{rep.Current, rep.Servers, false, msg}
	}
	return struct {
		passwordseal.ResealReport
		Error string `json:"error,omitempty"`
	}{rep, msg}
}

// printPasswordHashReport prints rep: the current key, the hashes by the
// key that opens each, the counts; after --apply, the same counts once the
// re-seal wrote.
func printPasswordHashReport(p *cli.Printer, rep passwordseal.ResealReport, applied bool, runErr error) {
	mode := "report"
	if applied {
		mode = "apply"
	}
	p.Header("migrate password-hashes --" + mode)
	if len(rep.Ring) > 0 {
		p.Line("key ring used: %s (current %s)", strings.Join(rep.Ring, ", "), rep.Current)
	}
	servers := make([][]string, 0, len(rep.Servers))
	for _, r := range rep.Servers {
		servers = append(servers, []string{r.ID, r.Host, r.Current})
	}
	p.Line("live servers (their current key must be %s before a retired key leaves the ring):", rep.Current)
	p.Table([]string{"SERVER", "HOST", "CURRENT KEY"}, servers)
	for _, id := range rep.Unpinned {
		p.Line("key id %s: not pinned — nothing compared (no server booted with it yet)", id)
	}
	if !rep.Measured {
		// Refused before the hashes were counted: no count to print.
		p.KV("current", rep.Current)
		p.Line("the hashes were not counted")
		if runErr != nil {
			p.Line("refused: %v", runErr)
		}
		return
	}
	printPasswordHashCounts(p, rep)
	if applied {
		p.KV("re-sealed", fmt.Sprint(rep.Resealed))
		p.KV("sealed", fmt.Sprint(rep.Sealed))
		p.KV("moved meanwhile", fmt.Sprint(rep.Moved))
		if rep.After != nil {
			p.Blank()
			p.Header("after the re-seal")
			printPasswordHashCounts(p, *rep.After)
		}
	}
}

// printPasswordHashCounts prints one pass's counts.
func printPasswordHashCounts(p *cli.Printer, rep passwordseal.ResealReport) {
	p.KV("current", rep.Current)
	keys := make([]string, 0, len(rep.ByKey))
	for k := range rep.ByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		note := ""
		if k == rep.Current {
			note = "current"
		}
		rows = append(rows, []string{k, fmt.Sprint(rep.ByKey[k]), note})
	}
	p.Table([]string{"KEY", "SEALED HASHES", ""}, rows)
	for _, record := range []struct {
		name  string
		usage passwordseal.KeyUsage
	}{
		{"CURRENT VERIFIERS", rep.CurrentVerifiers},
		{"REPLACED VERIFIERS", rep.ReplacedVerifiers},
		{"TOTP SEEDS", rep.Seeds},
	} {
		keys = keys[:0]
		for id := range record.usage.ByKey {
			keys = append(keys, id)
		}
		sort.Strings(keys)
		rows = nil
		for _, id := range keys {
			rows = append(rows, []string{id, fmt.Sprint(record.usage.ByKey[id])})
		}
		if len(rows) == 0 {
			p.KV(record.name, "0")
			continue
		}
		p.Table([]string{"KEY", record.name}, rows)
		p.Line("  to re-seal %d, re-sealed %d", record.usage.ToReseal, record.usage.Resealed)
	}
	rows = nil
	for _, b := range rep.Batches {
		rows = append(rows, []string{b.KeyID, b.Owner, b.ID, fmt.Sprint(b.Remaining)})
	}
	if len(rows) == 0 {
		p.KV("RECOVERY BATCHES", "0")
	} else {
		p.Table([]string{"KEY", "ACCOUNT", "RECOVERY BATCH", "CODES LEFT"}, rows)
	}
	if len(rows) > 0 {
		p.Line("Keep each batch key until the owner regenerates or uses all remaining codes.")
	}
	if len(rep.Unreadable) > 0 {
		p.Line("Unreadable credentials (%d), keep all ring keys", len(rep.Unreadable))
	}
	p.KV("unsealed", fmt.Sprint(rep.Unsealed))
	p.KV("to re-seal", fmt.Sprint(rep.ToReseal))
	p.KV("to seal", fmt.Sprint(rep.ToSeal))
	if len(rep.Unopenable) > 0 {
		p.Line("! %d hashes no ring key opens: %s", len(rep.Unopenable), strings.Join(rep.Unopenable, ", "))
	}
}
