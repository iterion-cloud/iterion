// Package epoch is the persistence epoch this binary carries: the ordered
// steps `iterion migrate epoch` runs and the boot floor checks, the census
// items its --census reports, and the capabilities the binary compiles in.
//
// It lives apart from pkg/migrate so a step implemented in its own
// package (pkg/migrate/steps/<name>, pkg/auth/passwordseal) can import the
// migrate seam while this list imports the step. No step is Boot: the
// floor is a no-op on every deployment whose ledger is empty or missing,
// and a step runs only when an operator runs `iterion migrate epoch`.
// password-hash-sealing (pkg/auth/passwordseal) requires a capability, so
// once the ledger records it applying or applied the floor refuses every
// binary without that capability. The census items are the v8 cut's
// preflight (pkg/migrate/preflight): they read and record nothing, so they
// leave the floor dormant. exact-births (pkg/migrate/steps/exactbirths), the
// flip, is registered last and explicit-only, in the iterion_exact
// qualification build alone (store.ExactQualificationBuild): a release build
// does not know it, so its census never runs there and its floor refuses a
// store where it is applied.
package epoch

import (
	"fmt"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/preflight"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/dslv8"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfaenforcement"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfaidptrust"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfarecords"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfastepup"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/pairorder"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// These names let the boot observer follow the entry without importing
// the step implementation or constructing a runner.
const (
	RecordsStepID         = mfarecords.StepID
	RecordsCapability     = mfarecords.Capability
	EnforcementStepID     = mfaenforcement.StepID
	EnforcementCapability = mfaenforcement.Capability
	StepUpStepID          = mfastepup.StepID
	StepUpCapability      = mfastepup.Capability
	// IdPTrustStepID and IdPTrustCapability name mfa-idp-trust-armed for
	// its observer. The step is in none of steps(), stepIDs or
	// capabilities() until the slice's last commit registers it.
	IdPTrustStepID     = mfaidptrust.StepID
	IdPTrustCapability = mfaidptrust.Capability
)

// stepIDs are the ids of steps(), named apart so the sealing step can be
// told them without building the list it belongs to.
var stepIDs = withExactBirths([]string{dslv8.StepID, passwordseal.StepID, pairorder.StepID, RecordsStepID, EnforcementStepID, StepUpStepID}, exactbirths.StepID)

// withExactBirths returns list with last appended in the iterion_exact
// qualification build (store.ExactQualificationBuild), list alone in every
// other build: exact-births joins the epoch last, and only there (ADR-181
// D6, Q5 of #3967).
func withExactBirths[T any](list []T, last T) []T {
	if !store.ExactQualificationBuild() {
		return list
	}
	return append(list, last)
}

// steps returns the epoch's steps in apply order. A step joins by being
// appended here; its id never changes once shipped.
func steps() []migrate.Step {
	return withExactBirths([]migrate.Step{
		// v8 reads syntax profile 2 only: the stored bot sources are
		// rewritten with iterion fix --to v8 while 7.x reads both (#4216).
		&dslv8.Step{},
		// Every bare Argon2id password hash sealed under the secrets key
		// ring (ADR-190); it refuses a store migrated past this epoch.
		passwordseal.NewFor(passwordseal.Compat{Steps: stepIDs, Capabilities: capabilities()}),
		// The stored routing pair orders name claw where they named codex
		// (v8 L2-02); applied once claw serves the ChatGPT forfait.
		&pairorder.Step{},
		// Explicit-only, including in --census and --verify (ADR-191).
		mfarecords.New(auth.Backfill{}),
		mfaenforcement.Step{},
		mfastepup.Step{},
	},
		// The flip, last and explicit-only: the census of a drained store,
		// then the claim the ledger records under the token (ADR-181 D6).
		migrate.Step(exactbirths.Step{}))
}

// censusItems returns the census items --census reports, in report order.
func censusItems() []migrate.CensusItem {
	return preflight.Items()
}

// capabilities returns the capabilities this binary compiles in.
func capabilities() []string {
	return []string{passwordseal.Capability, RecordsCapability, EnforcementCapability, StepUpCapability}
}

// Registry returns the epoch's validated registry: its steps and its
// census items.
func Registry() (*migrate.Registry, error) {
	reg, err := migrate.NewRegistry(steps()...)
	if err != nil {
		return nil, fmt.Errorf("epoch: %w", err)
	}
	reg, err = reg.WithCensusItems(censusItems()...)
	if err != nil {
		return nil, fmt.Errorf("epoch: %w", err)
	}
	return reg, nil
}

// StepIDs returns the ids of the epoch's steps, in apply order.
func StepIDs() []string {
	return slices.Clone(stepIDs)
}

// CapabilityNames returns the capabilities this binary compiles in, as
// names.
func CapabilityNames() []string {
	return capabilities()
}

// Capabilities returns the capabilities this binary compiles in.
func Capabilities() migrate.Capabilities {
	return migrate.NewCapabilities(capabilities()...)
}
