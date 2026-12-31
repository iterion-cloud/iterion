// Package mfastepup arms the action categories of ADR-191 §9.
package mfastepup

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

const (
	StepID     = mfa.StepUpStep
	Capability = "mfa-step-up-v1"
)

// Step changes no data. Its first claim orders writer annotations, while
// enrollment deadlines keep the enforcement step's original activation.
type Step struct{}

func (Step) ID() string      { return StepID }
func (Step) Summary() string { return "require the configured proof for each step-up category" }
func (Step) Requirements() migrate.Requirements {
	return migrate.Requirements{
		ExplicitOnly: true, FleetGuard: true,
		Capabilities: []string{Capability}, RequiresApplied: []string{mfa.EnforcementStep},
	}
}

func (Step) AppliesTo(backend migrate.Backend) (bool, string) {
	if backend != migrate.BackendMongo {
		return false, "only the cloud store holds accounts"
	}
	return true, ""
}

func (Step) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return migrate.Census{Fingerprint: migrate.NewFingerprint(StepID).Sum()}, nil
}

func (Step) Apply(_ context.Context, _ migrate.Target, expected int64) (int64, error) {
	if expected != 0 {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: 0}
	}
	return 0, nil
}

func (Step) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }
