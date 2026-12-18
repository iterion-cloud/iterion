package main

import (
	"context"
	"errors"
	"fmt"
	"slices"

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
	seal    bool
	records migrate.Entry
	assumed bool
}

var errUnreadableResetLedger = errors.New("cannot establish the migration ledger; check connectivity or use --assume-applied only during a ledger outage")

// The override compares in the opposite direction to the migration rollout:
// this binary must understand every capability any live process can write.
func checkResetPolicy(ctx context.Context, ledger resetLedger, fleet migrate.FleetReader, assume bool, named []string) (resetPolicy, error) {
	if fleet == nil {
		return resetPolicy{}, errors.New("offline reset requires the fleet registry")
	}
	members, err := fleet.FleetMembers(ctx)
	if err != nil {
		return resetPolicy{}, errors.New("cannot read the fleet registry")
	}
	epoch := compiledEpoch()
	have := migrate.NewCapabilities(epoch.Capabilities...)
	if assume {
		if !slices.ContainsFunc(members, func(m queue.FleetMember) bool { return m.Role == queue.FleetRoleServer }) {
			return resetPolicy{}, errors.New("the override requires a live server")
		}
		for _, m := range members {
			if m.Role != queue.FleetRoleServer && m.Role != queue.FleetRoleRunner || len(have.Missing(m.Capabilities)) != 0 {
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
	for _, id := range []string{passwordseal.StepID, identity.RecordsStep} {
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
		if observation.entry.Apply == nil || len(have.Missing(observation.entry.Apply.Capabilities)) != 0 {
			return resetPolicy{}, errors.New("unrecognized applied capability")
		}
		if id == passwordseal.StepID {
			policy.seal = true
			continue
		}
		policy.records = observation.entry
		if policy.records.FirstApplyAt().IsZero() || policy.records.ClaimSnapshot == "" {
			return resetPolicy{}, errors.New("incomplete MFA records claim")
		}
	}
	return policy, nil
}
