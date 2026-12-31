package store

import (
	"context"
	"fmt"
)

// RunOutcomeExpectation is a mutation preimage, never execution authority.
type RunOutcomeExpectation struct {
	Version int64
	Epoch   string
	// ExpectMissingEpoch explicitly matches a legacy record observed without
	// an epoch. A zero-value expectation still grants no permission to write.
	ExpectMissingEpoch bool
}

func (e RunOutcomeExpectation) Validate() error {
	if e.Version < 0 || (e.Epoch == "") != e.ExpectMissingEpoch {
		return fmt.Errorf("invalid outcome preimage")
	}
	return nil
}
func (e RunOutcomeExpectation) Matches(r *Run) bool {
	return r != nil && r.CASVersion == e.Version && r.ExecutionEpoch == e.Epoch
}

type RunOutcomeCASStore interface {
	// UpdateRunOutcomeIf returns the epoch left by the atomic write. A
	// declined write returns an empty epoch.
	UpdateRunOutcomeIf(context.Context, string, RunOutcomeExpectation, RunStatus, string, RunOutcomeMeta, []RunStatus) (bool, string, error)
}

func AsRunOutcomeCASStore(s RunStore) RunOutcomeCASStore { return capability[RunOutcomeCASStore](s) }
