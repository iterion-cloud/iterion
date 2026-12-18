package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func init() { adminMFACmd.AddCommand(newAdminMFAPolicyCmd()) }

func newAdminMFAPolicyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "Recover platform MFA policy directly on the cloud database",
		Long: "Set a platform role requirement, add allowed primary methods or reopen a broken class.\n" +
			"Each invocation changes one setting. Retry an uncertain operation with the same\n" +
			"arguments and --act-id. During a ledger outage --assume-applied allows only\n" +
			"a strict relaxation of a role requirement. Every override is logged and audited.",
		Example: "  iterion admin mfa policy --role super_admin --required=false\n" +
			"  iterion admin mfa policy --role super_admin --required=true --minimum aal2\n" +
			"  iterion admin mfa policy --widen-primary password\n" +
			"  iterion admin mfa policy --reopen-class symmetric",
		Args: cobra.NoArgs, RunE: runAdminMFAPolicy,
	}
	offlineMFAFlags(cmd)
	flags := cmd.Flags()
	flags.String("role", "", "Role key in platform policy (for example super_admin or team:admin)")
	flags.Bool("required", false, "Explicit role requirement (--required=true or --required=false)")
	flags.String("minimum", "", "Minimum level for a required role (aal1, aal2 or phishing_resistant)")
	flags.StringSlice("widen-primary", nil, "Primary methods to add (password, link)")
	flags.String("reopen-class", "", "Broken method class to reopen")
	return cmd
}

func parseOfflineMFAPolicy(cmd *cobra.Command) (mfa.OfflineChange, error) {
	f := cmd.Flags()
	bad := fmt.Errorf("%w: choose --role with --required, --widen-primary or --reopen-class", cli.ErrUserInput)
	role, _ := f.GetString("role")
	required, _ := f.GetBool("required")
	level, _ := f.GetString("minimum")
	widen, _ := f.GetStringSlice("widen-primary")
	class, _ := f.GetString("reopen-class")
	defaults := mfa.Defaults()
	var change mfa.OfflineChange
	switch {
	case f.Changed("role") || f.Changed("required") || f.Changed("minimum"):
		if _, ok := defaults.Roles[role]; !ok || !f.Changed("required") || f.Changed("widen-primary") || f.Changed("reopen-class") {
			return change, bad
		}
		if f.Changed("minimum") && (!required || !slices.Contains([]mfa.Level{mfa.AAL1, mfa.AAL2, mfa.PhishingResistant}, mfa.Level(level))) {
			return change, fmt.Errorf("%w: --minimum needs a required role and a valid level", cli.ErrUserInput)
		}
		change.Role, change.Required, change.Minimum = role, &required, mfa.Level(level)
	case f.Changed("widen-primary"):
		if f.Changed("reopen-class") || len(widen) == 0 {
			return change, bad
		}
		for _, v := range widen {
			kind := mfa.Kind(strings.TrimSpace(v))
			if !slices.Contains(defaults.Primaries, kind) || slices.Contains(change.WidenPrimaries, kind) {
				return change, fmt.Errorf("%w: invalid or duplicate primary method", cli.ErrUserInput)
			}
			change.WidenPrimaries = append(change.WidenPrimaries, kind)
		}
	case class != "":
		change.Reopen = mfa.Class(class)
		spec := mfa.PolicySpec{Broken: []mfa.Class{change.Reopen}}
		if spec.Validate(mfa.PlatformScope(), defaults) != nil {
			return change, fmt.Errorf("%w: invalid method class", cli.ErrUserInput)
		}
	default:
		return change, bad
	}
	return change, nil
}

func runAdminMFAPolicy(cmd *cobra.Command, _ []string) error {
	change, err := parseOfflineMFAPolicy(cmd)
	if err != nil {
		return err
	}
	return withOfflineMFA(cmd, func(ctx context.Context, policy resetPolicy, svc *auth.Service, events audit.Store, logger *iterlog.Logger) error {
		return executeOfflineMFAPolicy(ctx, change, policy, svc, events, logger, newPrinter())
	})
}

type offlinePolicyEditor interface {
	OfflineMFAPolicy(context.Context, mfa.OfflineChange) (mfa.PolicyView, error)
}

func executeOfflineMFAPolicy(ctx context.Context, change mfa.OfflineChange, policy resetPolicy, svc offlinePolicyEditor, events audit.Store, logger *iterlog.Logger, p *cli.Printer) error {
	id := auth.ActID(ctx)
	if id == "" {
		return errors.New("missing act id")
	}
	if p.Format != cli.OutputJSON {
		p.KV("act_id", id)
	}
	change.Assumed = policy.assumed
	if change.Assumed {
		logger.Error("offline MFA policy assumes the migration ledger unavailable (act_id=%s)", id)
		err := events.Insert(ctx, audit.Event{ID: uuid.NewString(), Scope: audit.ScopePlatform, ActorID: "offline", ActorKind: "system", Action: "mfa.assume_applied", Target: "policy", TargetID: "platform", CreatedAt: time.Now().UTC(), Meta: map[string]any{"act_id": id, "offline": true, "assume_applied": true}})
		if err != nil {
			return errors.New("offline policy refused because the override could not be audited")
		}
		if change.Role == "" || change.Required == nil || change.Reopen != "" || change.WidenPrimaries != nil {
			return errors.New("offline override permits only a role requirement relaxation")
		}
	}
	// The act checks the live policy inside its transaction, after receipt
	// lookup. A retry of a successful relaxation cannot relax it twice.
	view, err := svc.OfflineMFAPolicy(ctx, change)
	switch {
	case errors.Is(err, auth.ErrCredentialNotDurable):
		return fmt.Errorf("credential_not_durable: outcome unknown, retry with --act-id %s", id)
	case errors.Is(err, auth.ErrIdempotencyKeyMismatch):
		return errors.New("idempotency_key_mismatch: check the original policy operation")
	case errors.Is(err, auth.ErrPolicyNotMet):
		return errors.New("offline policy refused because a super-admin could not meet the requirement")
	case errors.Is(err, auth.ErrPolicyInvalid):
		return errors.New("offline policy change is invalid or does not make the requested recovery")
	case errors.Is(err, auth.ErrPolicyConflict):
		return fmt.Errorf("policy changed, review it and retry with --act-id %s", id)
	case err != nil:
		return fmt.Errorf("offline policy failed, check the operation with --act-id %s", id)
	}
	if p.Format == cli.OutputJSON {
		p.JSON(map[string]any{"act_id": id, "scope": "platform", "revision": view.Revision, "replayed": view.Replayed})
	} else {
		p.KV("scope", "platform")
		p.KV("revision", strconv.FormatInt(view.Revision, 10))
		if view.Replayed {
			p.Line("Operation already committed. Showing the current revision.")
		}
	}
	return nil
}
