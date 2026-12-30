package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

type resetLedger interface {
	sealingLedger
	Entries(context.Context) ([]migrate.Entry, error)
}

type resetPolicy struct {
	seal              bool
	records           migrate.Entry
	claim, activation time.Time
	stepUpClaim       time.Time
	idpTrustClaim     time.Time
	assumed           bool
}

var errUnreadableResetLedger = errors.New("cannot establish the migration ledger; check connectivity or use --assume-applied only during a ledger outage")

// The override compares in the opposite direction to the migration rollout:
// this binary must understand every capability any live process can write.
func checkResetPolicy(ctx context.Context, ledger resetLedger, fleet migrate.FleetReader, assume bool, named []string) (resetPolicy, error) {
	if fleet == nil {
		return resetPolicy{}, errors.New("offline MFA recovery requires the fleet registry")
	}
	members, err := fleet.FleetMembers(ctx)
	if err != nil {
		return resetPolicy{}, errors.New("cannot read the fleet registry")
	}
	epoch := compiledEpoch()
	have := migrate.NewCapabilities(advertisedCapabilities()...)
	if assume {
		if !slices.ContainsFunc(members, func(m queue.FleetMember) bool { return m.Role == queue.FleetRoleServer }) {
			return resetPolicy{}, errors.New("the override requires a live server")
		}
		for _, m := range members {
			if m.Role != queue.FleetRoleServer && m.Role != queue.FleetRoleRunner || m.Capabilities == nil || len(have.Missing(m.Capabilities)) != 0 {
				return resetPolicy{}, errors.New("the override requires a binary that understands the entire fleet")
			}
		}
		for _, name := range named {
			if !slices.Contains(epoch.Steps, name) {
				return resetPolicy{}, errors.New("unknown step in --assume-applied")
			}
		}
	}
	read, cancel := context.WithTimeout(ctx, migrationFloorRead)
	entries, err := ledger.Entries(read)
	cancel()
	if err != nil {
		if assume && ctx.Err() == nil {
			return resetPolicy{seal: true, assumed: true}, nil
		}
		return resetPolicy{}, errUnreadableResetLedger
	}
	if assume {
		return resetPolicy{}, errors.New("--assume-applied is refused while the ledger is readable")
	}
	applied := map[string]bool{}
	for _, e := range entries {
		if e.Apply == nil && e.State != migrate.StateApplying && e.State != migrate.StateApplied && e.FirstApplyAt().IsZero() {
			continue
		}
		if !slices.Contains(epoch.Steps, e.StepID) || e.Apply == nil || len(have.Missing(e.Apply.Capabilities)) != 0 {
			return resetPolicy{}, errors.New("the ledger records an unknown or incomplete apply; use a compatible binary")
		}
		applied[e.StepID] = true
	}
	var policy resetPolicy
	for _, id := range []string{passwordseal.StepID, identity.RecordsStep, mfa.EnforcementStep, mfa.StepUpStep, mfa.IdPTrustStep} {
		observation, err := readMigration(ctx, ledger, id, func(string, ...any) {})
		if err != nil {
			return resetPolicy{}, errUnreadableResetLedger
		}
		if !observation.started {
			if !observation.committed || applied[id] {
				return resetPolicy{}, fmt.Errorf("cannot confirm the %s claim at majority", id)
			}
			continue
		}
		if observation.entry.StepID != id || observation.entry.Apply == nil || len(have.Missing(observation.entry.Apply.Capabilities)) != 0 {
			return resetPolicy{}, errors.New("unrecognized applied capability")
		}
		if id == passwordseal.StepID {
			policy.seal = true
			continue
		}
		if id == mfa.StepUpStep {
			policy.stepUpClaim = observation.entry.FirstApplyAt()
			if policy.activation.IsZero() || policy.stepUpClaim.IsZero() {
				return resetPolicy{}, errors.New("incomplete MFA step-up claim")
			}
			continue
		}
		if id == mfa.IdPTrustStep {
			policy.idpTrustClaim = observation.entry.FirstApplyAt()
			if policy.stepUpClaim.IsZero() || policy.idpTrustClaim.IsZero() {
				return resetPolicy{}, errors.New("incomplete MFA identity-provider trust claim")
			}
			continue
		}
		if id == mfa.EnforcementStep {
			e := observation.entry
			if policy.records.Apply == nil || e.FirstApplyAt().IsZero() || e.Activation == nil {
				return resetPolicy{}, errors.New("incomplete MFA enforcement claim")
			}
			policy.claim, policy.activation = e.FirstApplyAt(), e.Activation.At
			if policy.activation.IsZero() {
				stamp, ok := ledger.(migrate.ActivationObserver)
				if !ok || !observation.committed {
					return resetPolicy{}, errUnreadableResetLedger
				}
				policy.activation, err = stamp.ObserveActivation(ctx, e)
				if err != nil || policy.activation.IsZero() {
					return resetPolicy{}, errUnreadableResetLedger
				}
			}
			continue
		}
		policy.records = observation.entry
		if policy.records.FirstApplyAt().IsZero() || policy.records.ClaimSnapshot == "" {
			return resetPolicy{}, errors.New("incomplete MFA records claim")
		}
	}
	return policy, nil
}

// Bind only dates established by the ledger. The audited outage override
// runs solely in the offline service and cannot fabricate a grace clock.
func (p resetPolicy) bindObservers(svc *auth.Service) {
	if !p.assumed {
		svc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return p.claim, p.activation, true })
		svc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return p.stepUpClaim, p.stepUpClaim, true })
		svc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return p.idpTrustClaim, p.idpTrustClaim, true })
	}
}

// Recheck the ledger and fleet after opening the recovery service. A new
// claim can change the required snapshot, key agreement or policy dates.
func (p resetPolicy) recheck(ctx context.Context, ledger resetLedger, fleet migrate.FleetReader, names []string) error {
	latest, err := checkResetPolicy(ctx, ledger, fleet, p.assumed, names)
	if err != nil {
		return err
	}
	if p.seal != latest.seal || p.records.ClaimSnapshot != latest.records.ClaimSnapshot ||
		!p.records.FirstApplyAt().Equal(latest.records.FirstApplyAt()) || !p.claim.Equal(latest.claim) || !p.activation.Equal(latest.activation) ||
		!p.stepUpClaim.Equal(latest.stepUpClaim) || !p.idpTrustClaim.Equal(latest.idpTrustClaim) {
		return errors.New("migration state changed while preparing offline recovery, retry the operation")
	}
	return nil
}
