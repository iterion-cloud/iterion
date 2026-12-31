package store

import (
	"context"
	"errors"
	"fmt"
)

// LaunchPersistenceGuard atomically validates an admission and persists the
// run it authorizes. The write must contain database operations only: a cloud
// guard may retry its transaction, but queue publication must happen afterwards.
//
// A guard that runs its write in a transaction owns that transaction: it
// starts it and commits or aborts it as a whole, as cloudsched's
// MongoStore.WithSchedule does. That transaction reads on the primary,
// whatever the store's URI prefers: the Insert it runs reads in it (the birth
// policy, the parent, an exact birth's namespace), and a read in a
// transaction under any other preference fails.
//
// Such a guard hands its write the context its transaction runs in, marked
// WithLaunchTransaction, and a sealed birth's Insert joins a transaction its
// context carries only under that mark. Any other transaction a context
// carries is a caller's, which may still abort it: without a guard, and under
// a guard that runs its write in no transaction, as cloudsched's
// MemoryStore.WithSchedule, the birth is inserted in a transaction or lock of
// the store's own, so the receipt names a committed run.
type LaunchPersistenceGuard func(context.Context, func(context.Context) error) error

type (
	launchPersistenceKey struct{}
	launchTransactionKey struct{}
)

// WithLaunchPersistenceGuard carries a scheduler's fenced admission through
// compilation and credential resolution to the publisher's persistence boundary.
func WithLaunchPersistenceGuard(ctx context.Context, guard LaunchPersistenceGuard) context.Context {
	return context.WithValue(ctx, launchPersistenceKey{}, guard)
}

// PersistLaunch commits the run under its admission, when the launching surface
// supplied one. Ordinary launches retain their existing persistence path.
func PersistLaunch(ctx context.Context, write func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if guard, ok := ctx.Value(launchPersistenceKey{}).(LaunchPersistenceGuard); ok {
		return guard(ctx, write)
	}
	return write(ctx)
}

// UnderLaunchPersistenceGuard reports whether ctx carries a launch persistence
// guard, which may replay its write: a reserved birth is refused under one
// (RequireUnguardedReservedBirth). A guard's presence says nothing of the
// transaction a context carries: a birth's Insert joins only the one its guard
// marked as its own (InLaunchTransaction).
func UnderLaunchPersistenceGuard(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, guarded := ctx.Value(launchPersistenceKey{}).(LaunchPersistenceGuard)
	return guarded
}

// WithLaunchTransaction marks ctx as the context a launch persistence guard's
// own transaction runs in: the guard started that transaction and commits or
// aborts it as a whole, after its write returned (LaunchPersistenceGuard). A
// guard marks the very context it hands its write, never one that carries a
// transaction of somebody else's.
func WithLaunchTransaction(ctx context.Context) context.Context {
	return context.WithValue(ctx, launchTransactionKey{}, true)
}

// InLaunchTransaction reports whether ctx carries a guard's own transaction
// (WithLaunchTransaction): a sealed birth's Insert joins a transaction its
// context carries only then.
func InLaunchTransaction(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(launchTransactionKey{}).(bool)
	return marked
}

// PersistLaunchRun persists r through PersistLaunch with a callback a guard may
// replay, and is how a launch surface saves its run document under an
// admission.
//
// A run saver advances the run value's CAS version IN PLACE on a successful
// write (mongo.Store.SaveRun, FilesystemRunStore.writeRun), which makes
// "save this run value" a read-modify-write on the caller's own state rather
// than the idempotent operation a replay needs. A guard that runs the write in
// a Mongo transaction replays its callback on a TransientTransactionError, and
// the shape that bites is an abort AFTER the save's write succeeded: the insert
// is rolled back, the in-place version advance is not. Handed the same value a
// second time, the saver writes with its upsert switched off against a document
// that no longer exists, matches nothing, and refuses the launch with
// ErrRunConflict.
//
// In the guard that exists — cloudsched.MongoStore.WithSchedule — the run write
// is the transaction callback's last operation, so that abort is a commit-time
// TransientTransactionError: a primary stepdown between the write and the
// commit, a transaction killed by transactionLifetimeLimitSeconds. A write
// conflict, on the run write or on the lease $inc that precedes it, aborts
// before the version advance (mongo.Store.SaveRun increments only after its
// UpdateOne returned) and replays harmlessly even without this helper.
//
// Each attempt therefore saves a fresh copy of the run as it stood before the
// first one, and only a committed attempt publishes its post-save state back
// onto r. The copy is shallow by design: it isolates the fields a saver
// assigns on the run value, which is every mutation both savers make — they
// replace the pointer fields they clean rather than writing through them.
func PersistLaunchRun(ctx context.Context, r *Run, save func(context.Context, *Run) error) error {
	initial := *r
	committed := initial
	if err := PersistLaunch(ctx, func(ctx context.Context) error {
		attempt := initial
		if err := save(ctx, &attempt); err != nil {
			return err
		}
		committed = attempt
		return nil
	}); err != nil {
		return err
	}
	*r = committed
	return nil
}

// PersistLaunchBirth births p on runs under the launch's admission, when the
// launching surface installed a guard (ADR-181 D3, the replay invariant):
//
//   - the store seals p before the guard: the birth identity, the epoch, the
//     timestamps, the binding and the document's one encoding are minted
//     once (RunLaunchCreator.SealRunLaunch);
//   - the guard's callback is the sealed birth's Insert, which replays only
//     database operations on those same bytes, so a replayed transaction
//     inserts the same birth;
//   - the receipt is adopted only once the guard returned nil. After the
//     guard aborts its transaction no row exists and the caller holds no
//     receipt; a commit the guard reports uncertain is reported as not
//     persisted, as the guard says.
//
// Without a guard, or under one that runs its write in no transaction, the
// birth is inserted once, in the store's own transaction or lock: the insert
// joins no transaction the context carries unless its guard marked it as its
// own (InLaunchTransaction), so the run it returns is committed
// (TestPersistLaunchBirthWithoutAGuardCommitsInItsOwnTransaction,
// TestMemoryScheduleGuardBirthJoinsNoCallerTransaction).
func PersistLaunchBirth(ctx context.Context, runs RunStore, p *RunLaunchPreimage) (*Run, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	creator := AsRunLaunchCreator(runs)
	if creator == nil {
		return nil, fmt.Errorf("%w: %T births no launch preimage (RunLaunchCreator)", ErrValueFormatCapability, runs)
	}
	birth, err := creator.SealRunLaunch(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := PersistLaunch(ctx, birth.Insert); err != nil {
		return nil, err
	}
	return birth.receipt()
}

// ErrReservedBirthUnderGuard refuses a reserved birth on a context that
// carries a launch persistence guard: the guard may replay its write, and a
// reservation's Publish consumes the reservation on entry, so a replay would
// find it spent. The reservation stays unconsumed.
var ErrReservedBirthUnderGuard = errors.New("store: a reserved birth cannot publish under a launch persistence guard")

// RequireUnguardedReservedBirth is a RunBirthReservation's check before
// Publish consumes it: it refuses run id's reserved birth under a guard
// (ADR-181 D3). A guarded launch births through PersistLaunchBirth.
func RequireUnguardedReservedBirth(ctx context.Context, id string) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if UnderLaunchPersistenceGuard(ctx) {
		return fmt.Errorf("%w: run %s births through PersistLaunchBirth under its guard", ErrReservedBirthUnderGuard, id)
	}
	return nil
}
