// Package mfaenforcement arms the scoped MFA requirements of ADR-191 §9.
// The claim alone raises the boot floor. No account is rewritten here.
package mfaenforcement

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

const (
	StepID     = mfa.EnforcementStep
	Capability = "mfa-v1"
)

// Step is a named, data-free transition after the records claim.
type Step struct{}

func (Step) ID() string      { return StepID }
func (Step) Summary() string { return "enforce scoped MFA requirements and enrollment deadlines" }
func (Step) Requirements() migrate.Requirements {
	return migrate.Requirements{
		ExplicitOnly: true, FleetGuard: true, TrackActivation: true,
		Capabilities: []string{Capability}, RequiresApplied: []string{mfa.RecordsStep},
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
