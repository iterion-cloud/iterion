package store

import (
	"context"
	"errors"
)

var ErrRunBirthUnavailable = errors.New("store: atomic owned run birth unavailable")
var ErrRunBirthState = errors.New("store: run birth reservation already used or released")
var ErrRunBirthExpired = errors.New("store: run birth reservation lease expired")

// RunBirthReservation owns preparation outside the published run namespace.
// Publish is single-use and exclusive: an incumbent is never adopted. A nonnil
// Run together with an error means this reservation DID publish that birth but
// could not acknowledge durability/lifetime. Keep that receipt for retirement;
// do not run effects or reinterpret the error as an absent run.
// Unlock is idempotent and never removes a published run. A renewable
// reservation also exposes Refresh(context.Context) error and LeaseTTL().
// This is advisory liveness, not execution authority.
type RunBirthReservation interface {
	RunLock
	Publish(context.Context, RunCreateSpec) (*Run, error)
}

// RunLaunchReservation is a reservation that publishes a launch preimage
// (ADR-181 D3) under the same contract as Publish: single-use, exclusive, a
// nonnil Run beside an error a publication this reservation made. The store
// mints the binding (ADR-181 D4): a child shares its parent's, which the
// preimage captured, and the reservation refuses a birth in another format
// than the one it was reserved for (CheckReservedLaunch).
type RunLaunchReservation interface {
	PublishLaunch(context.Context, *RunLaunchPreimage) (*Run, error)
}

type RunBirthStore interface {
	BeginRunBirth(context.Context, string) (RunBirthReservation, error)
}

func AsRunBirthStore(s RunStore) RunBirthStore { return capability[RunBirthStore](s) }
