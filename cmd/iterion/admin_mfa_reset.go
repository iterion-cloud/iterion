package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"golang.org/x/term"

	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/pat"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

var adminMFAResetCmd = &cobra.Command{
	Use:   "reset --email <account>",
	Short: "Issue a temporary password and reset MFA directly on the cloud database",
	Long: "Recover an account using the deployment configuration, key ring and fleet registry.\n" +
		"The temporary password is shown once, on an interactive terminal after commit.\n" +
		"On an uncertain outcome use the same --act-id and account. A completed retry\n" +
		"returns no password. Start another reset if you need a new temporary password.\n" +
		"Use --assume-applied=<steps> only with an unreadable ledger. This audited\n" +
		"override assumes every known step has been applied, even with an empty list.",
	Args: cobra.NoArgs,
	RunE: runAdminMFAReset,
}

func init() {
	flags := adminMFAResetCmd.Flags()
	flags.String("email", "", "Account email")
	offlineMFAFlags(adminMFAResetCmd)
	_ = adminMFAResetCmd.MarkFlagRequired("email")
	adminMFACmd.AddCommand(adminMFAResetCmd)
}

func runAdminMFAReset(cmd *cobra.Command, _ []string) error {
	if jsonOutput || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("%w: offline reset requires an interactive terminal with private output and no --json", cli.ErrUserInput)
	}
	flags := cmd.Flags()
	email, _ := flags.GetString("email")
	email = identity.NormalizeEmail(email)
	if email == "" {
		return fmt.Errorf("%w: --email is required", cli.ErrUserInput)
	}
	return withOfflineMFA(cmd, func(ctx context.Context, policy resetPolicy, svc *auth.Service, events audit.Store, logger *iterlog.Logger) error {
		return executeReset(ctx, email, policy, svc, events, logger, cli.NewPrinter(cli.OutputHuman))
	})
}

func offlineMFAFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String("config", "", "Cloud YAML configuration")
	flags.String("act-id", "", "Original operation id, only when retrying the same action")
	flags.String("assume-applied", "", "Known migration steps, comma-separated (ledger outage only)")
}

// A present empty flag is an explicit override and still checks the fleet.
func offlineAssumptions(cmd *cobra.Command) (bool, []string) {
	flags := cmd.Flags()
	assumed, _ := flags.GetString("assume-applied")
	var names []string
	if assumed != "" {
		for _, name := range strings.Split(assumed, ",") {
			names = append(names, strings.TrimSpace(name))
		}
	}
	return flags.Changed("assume-applied"), names
}

func withOfflineMFA(cmd *cobra.Command, run func(context.Context, resetPolicy, *auth.Service, audit.Store, *iterlog.Logger) error) error {
	flags := cmd.Flags()
	id, _ := flags.GetString("act-id")
	ctx, err := auth.WithActID(cmd.Context(), id)
	if err != nil {
		return fmt.Errorf("%w: invalid --act-id", cli.ErrUserInput)
	}
	path, _ := flags.GetString("config")
	cfg, err := iterconfig.Load(iterconfig.LoadOptions{YAMLPath: path, DefaultLogFormat: iterconfig.LogFormatHuman})
	if err != nil {
		return errors.New("offline MFA recovery: cannot load cloud configuration including the key ring")
	}
	if cfg.Mode != iterconfig.ModeCloud || cfg.Mongo.URI == "" {
		return errors.New("offline MFA recovery requires the cloud database")
	}
	if err := applyMajorityTimeouts(cfg); err != nil {
		return err
	}
	ring, err := offlineRing(cfg)
	if err != nil {
		return err
	}
	db, err := mongostore.OpenMigrationDatabase(ctx, cfg.Mongo.URI, cfg.Mongo.DB)
	if err != nil {
		return errors.New("offline MFA recovery: cannot open cloud database")
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = db.Close(closing)
	}()
	fleet, err := natsq.OpenFleetReader(ctx, natsConfig(cfg, nil))
	if err != nil {
		return errors.New("offline MFA recovery: cannot open fleet registry")
	}
	defer fleet.Close()
	assume, names := offlineAssumptions(cmd)
	ledger := mongostore.NewSchemaMigrations(db.DB())
	policy, err := checkResetPolicy(ctx, ledger, fleet, assume, names)
	if err != nil {
		return err
	}
	svc, err := openResetService(ctx, cfg, db.DB(), ring, policy)
	if err != nil {
		return err
	}
	if err := policy.recheck(ctx, ledger, fleet, names); err != nil {
		return err
	}
	return run(ctx, policy, svc, audit.NewMongoStore(db.DB()), iterlog.New(iterlog.LevelWarn, os.Stderr))
}

func offlineRing(cfg iterconfig.Config) (mfa.KeyRing, error) {
	sealer, err := migrateEpochSealer(cfg, os.Stderr)
	ring, ok := sealer.(mfa.KeyRing)
	if err != nil || !ok || ring.CurrentKeyID() == "" {
		return nil, errors.New("offline MFA recovery requires a configured credential key ring even before password sealing")
	}
	return ring, nil
}

func openResetService(ctx context.Context, cfg iterconfig.Config, db *mongo.Database, ring mfa.KeyRing, policy resetPolicy) (*auth.Service, error) {
	keys, ok := ring.(keyagreement.Ring)
	if !ok || keys.CurrentKeyID() == "" {
		return nil, errors.New("missing key ring")
	}
	checks := keyagreement.NewMongoStore(db)
	if err := keyagreement.CheckPins(ctx, checks, keys, false); err != nil {
		return nil, errors.New("cannot verify credential key pins")
	}
	if policy.seal {
		if err := keyagreement.Agree(ctx, checks, keys, keyagreement.LiveWindow); err != nil {
			return nil, errors.New("credential key ring does not agree with the live servers")
		}
	}
	if cfg.Auth.CredentialActTimeout < 0 || cfg.Auth.CredentialActIDTTL < 0 {
		return nil, errors.New("invalid credential act duration")
	}
	acts := auth.NewMongoCredentialActs(db, ring, cfg.Auth.CredentialActTimeout, cfg.Auth.CredentialActIDTTL)
	records, err := auth.NewRecords(mfa.NewMongoStore(db), ring, acts, auth.Backfill{DB: db, Timeout: cfg.Auth.CredentialActTimeout}, mfa.Options{})
	if err != nil {
		return nil, err
	}
	records.ObserveRecords(recordObserver(audit.NewMongoStore(db), iterlog.New(iterlog.LevelWarn, os.Stderr)))
	hash := cfg.Auth.PasswordHash
	svc, err := auth.NewOfflineRecovery(identity.NewMongoStore(db), auth.NewMongoSessionStore(db), auth.NewMongoEmailChangeStore(db), records, auth.PasswordHashConfig{
		MemoryKiB: hash.MemoryKiB, Time: hash.Time, Threads: hash.Threads, BudgetKiB: hash.BudgetKiB, Wait: hash.Wait,
	}, ring, pat.NewMongoStore(db))
	if err != nil {
		return nil, err
	}
	svc.SetDeviceRevoker(agora.Departures{Devices: devicetoken.NewMongoStore(db), Store: agora.NewMongoStore(db)})
	if policy.seal {
		if err := svc.ArmPasswordSealing(); err != nil {
			return nil, err
		}
	}
	if policy.assumed {
		if err := svc.AssumeRecords(); err != nil {
			return nil, err
		}
	} else if policy.records.Apply != nil {
		roles, err := migrate.LoadRoles(ctx, db, policy.records.ClaimSnapshot)
		if err != nil {
			return nil, errors.New("cannot read the first-apply role snapshot")
		}
		if err := svc.ArmRecords(ctx, policy.records.FirstApplyAt(), roles); err != nil {
			return nil, err
		}
	}
	policy.bindObservers(svc)
	return svc, nil
}

type accountResetter interface {
	OfflineReset(context.Context, string) (auth.ResetResult, error)
}

func executeReset(ctx context.Context, email string, policy resetPolicy, svc accountResetter, events audit.Store, logger *iterlog.Logger, p *cli.Printer) error {
	id := auth.ActID(ctx)
	if id == "" {
		return errors.New("missing act id")
	}
	p.KV("act_id", id)
	record := func(action, target string) error {
		return events.Insert(ctx, audit.Event{ID: uuid.NewString(), Scope: audit.ScopePlatform, ActorID: "offline", ActorKind: "system", Action: action, Target: "user", TargetID: target, CreatedAt: time.Now().UTC(), Meta: map[string]any{"act_id": id, "offline": true, "assume_applied": policy.assumed}})
	}
	if policy.assumed {
		logger.Error("offline reset assumes all known migration steps applied (act_id=%s)", id)
		if err := record("mfa.assume_applied", ""); err != nil {
			return errors.New("offline reset refused: could not audit the override")
		}
	}
	result, err := svc.OfflineReset(ctx, email)
	switch {
	case errors.Is(err, auth.ErrCredentialNotDurable):
		return fmt.Errorf("credential_not_durable: outcome unknown; retry this reset with --act-id %s", id)
	case errors.Is(err, auth.ErrIdempotencyKeyMismatch):
		return errors.New("idempotency_key_mismatch: check the original operation and account")
	case err != nil:
		return fmt.Errorf("offline reset failed (act_id=%s)", id)
	case result.Replayed:
		p.Line("Reset already committed. No temporary password can be displayed on replay.")
		return nil
	}
	auditErr := record("user.password_reset", result.User.ID)
	if result.Temporary == "" {
		return errors.New("reset committed without a temporary password; start a new reset")
	}
	p.Line("Temporary password (shown once)")
	p.Line("%s", result.Temporary)
	if auditErr != nil {
		return errors.New("reset committed, but its audit event could not be stored")
	}
	return nil
}
