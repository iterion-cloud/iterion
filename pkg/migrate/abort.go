package migrate

import (
	"context"
	"errors"
	"fmt"
)

// Abort removes the ledger entry of the step id names while it is censused
// or applying, for a step that declares its apply writes only the ledger
// (Abortable): a compare-and-delete on the entry's revision, state and
// census fingerprint that records who aborted, when, and the entry it
// removed (Remover, AbortRecord). The step is then absent, as before its
// census: the boot floor of a binary that does not know the step passes
// again, and a census takes the step anew.
//
// It refuses, writing nothing and wrapping ErrAbortRefused: a step that does
// not apply to the store, a step that is not Abortable, a step the ledger
// holds no entry for, and — through CheckRemove and CheckRemovable, which
// both ledgers run, the latter on the stored entry too — an entry applied,
// or one censused or claimed again after an apply finished: past an apply
// the rollback is the dump taken before the window (ADR-181 D10). An entry
// that moved since it was read is ErrLedgerConflict.
//
// An apply still running when its entry is removed fails its next ledger
// swap, and so does a claim that read the entry before: an abortable step's
// apply has nothing else to leave behind, and a census that inserts the step
// again stores it one revision past the entry removed (Ledger.Swap), which
// no swap of the removed entry's runners expects.
func (r *Runner) Abort(ctx context.Context, id string) (Report, error) {
	rep := Report{StepID: id, Outcome: OutcomeFailed}
	fail := func(err error) (Report, error) {
		rep.Error = err.Error()
		return rep, err
	}
	if err := r.check(); err != nil {
		return fail(err)
	}
	s, ok := r.Registry.Lookup(id)
	if !ok {
		return fail(fmt.Errorf("migrate: step %q is not registered in this binary (known: %s)", id, r.Registry.idList()))
	}
	rep.Summary = s.Summary()
	if applies, reason := appliesTo(s, r.Handles.Backend()); !applies {
		return fail(fmt.Errorf("%w: step %s does not apply to the %s store (%s): its ledger records nothing to abort",
			ErrAbortRefused, id, r.Handles.Backend(), reason))
	}
	if _, ok := s.(Abortable); !ok {
		return fail(fmt.Errorf("%w: step %s does not declare that its apply writes only the ledger (migrate.Abortable): removing its entry would leave what its apply wrote; roll it back by restoring the dump taken before the window",
			ErrAbortRefused, id))
	}
	remover, ok := r.Ledger.(Remover)
	if !ok {
		return fail(fmt.Errorf("migrate: step %s: ledger %T cannot remove an entry", id, r.Ledger))
	}
	prev, ok, err := r.entry(ctx, id)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return fail(fmt.Errorf("%w: the ledger holds no entry for step %s: nothing to abort", ErrAbortRefused, id))
	}
	rep.State = prev.State
	token, err := newToken()
	if err != nil {
		return fail(err)
	}
	rec, err := remover.Remove(ctx, prev, AbortRecord{ID: token, StepID: id, At: r.now(), Actor: r.Actor})
	switch {
	case errors.Is(err, ErrLedgerUnacknowledged):
		return fail(fmt.Errorf("migrate: step %s: the abort was sent and a majority of the replica set did not acknowledge it: the primary may hold it already; once every member is back, an absent entry and abort record %s say it holds: %w", id, token, err))
	case errors.Is(err, ErrLedgerConflict):
		return fail(fmt.Errorf("migrate: step %s: the entry moved since it was read, and nothing was removed: read the ledger, and run --abort again if it is still censused or applying: %w", id, err))
	case err != nil:
		return fail(fmt.Errorf("migrate: step %s: abort: %w", id, err))
	}
	rep.Outcome, rep.State = OutcomeAborted, ""
	rep.Notes = append(rep.Notes, fmt.Sprintf("the ledger entry, %s at revision %d, is removed: the step is absent, as before its census; abort record %s keeps the entry and its history",
		prev.Recorded(), prev.Revision, rec.ID))
	return rep, nil
}
