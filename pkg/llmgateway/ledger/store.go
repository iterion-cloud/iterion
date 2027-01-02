package ledger

import (
	"context"
	"time"
)

// Move is a change of an attempt's state. The outcome is written when To is
// Closed.
type Move struct {
	To  State
	Due time.Time
	Outcome
}

// Store keeps attempts and holders. Each method is one conditional write or
// one read; the protocol that orders them is Ledger's.
//
// A write that returns an error may have been applied, now or later. Insert,
// Hold, the Move to Sent and the decisions on a holder return nil only once the
// write survives the loss of the member that took it, as far as the store's
// mode promises.
type Store interface {
	// Clock is the store's own time. It fails while that time is unknown or
	// too far from this process's.
	Clock() (time.Time, error)

	// Insert records an attempt.
	Insert(ctx context.Context, a Attempt) error
	// Hold records a's hold on h and reports whether h took it. It refuses
	// exactly when Holder.blocks names a reason, when h does not exist, or
	// when h already has a hold for a.
	Hold(ctx context.Context, h HolderID, a Attempt) (bool, error)
	// Move changes the state of attempt id if it is one of from, and reports
	// whether it did.
	Move(ctx context.Context, id string, m Move, from ...State) (bool, error)
	// Settle replaces the hold of attempt id on h by amount, and reports
	// whether h still had it.
	Settle(ctx context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error)
	// Report keeps beside a closed attempt an amount learned too late, and
	// reports whether the attempt still has its record.
	Report(ctx context.Context, id string, amount Micros) (bool, error)

	// Due returns attempts in state whose Due is at or before now, the oldest
	// first, limit at most.
	Due(ctx context.Context, state State, now time.Time, limit int) ([]Attempt, error)
	// Attempts returns the attempts among ids that exist.
	Attempts(ctx context.Context, ids []string) (map[string]Attempt, error)
	// Holding returns holders with a hold, their id and their holds: those
	// whose id follows after, in order, limit at most.
	Holding(ctx context.Context, after HolderID, limit int) ([]Holder, error)
	// Remove deletes the closed attempt id.
	Remove(ctx context.Context, id string) error
	// Prune removes the amounts of every window that ended at or before before
	// and holds nothing, and raises the holder's cutoff in the same write. It
	// returns how many holders lost windows or counts. A count goes once its time
	// ended at or before counts.
	Prune(ctx context.Context, before, counts time.Time) (int, error)

	// Holders returns the holders among ids that exist.
	Holders(ctx context.Context, ids []HolderID) (map[HolderID]Holder, error)
	// HoldersFrom returns holders whose id starts with prefix and follows after,
	// in order, without their holds, limit at most: one or more.
	HoldersFrom(ctx context.Context, prefix string, after HolderID, limit int) ([]Holder, error)

	// The decisions on a holder. An edit carries the Rev it read and returns
	// ErrConflict when the holder has another one; after any other error it may
	// have been applied, and the holder is read again.

	// Configure sets h's settings; rev zero creates h. Its amounts and its stops
	// are untouched, but for StopUnset, which it lifts.
	Configure(ctx context.Context, h HolderID, rev int64, s Settings) error
	// TopUp sets what h may spend in w, a window of WindowsAt, on top of its
	// limit: a total for the window, not an increment.
	TopUp(ctx context.Context, h HolderID, rev int64, w Window, amount Micros) error
	// Stop puts s on h, whatever its Rev, and moves the Rev each time: an edit
	// or a Lift that read h before finds a conflict. It creates h if need be,
	// with StopUnset. A stop that closes an access is acknowledged by a
	// majority or fails, even in degraded mode.
	Stop(ctx context.Context, h HolderID, s Stop, m Mark) error
	// StopAt is Stop for who decided on what they read: ErrConflict when h is not
	// at rev any more, zero for a holder that did not exist.
	StopAt(ctx context.Context, h HolderID, rev int64, s Stop, m Mark) error
	// Lift removes s from h, and leaves its other stops.
	Lift(ctx context.Context, h HolderID, rev int64, s Stop) error
	// Drop deletes h, if it has a stop and no hold, and reports whether h is
	// gone. The stop goes with it, so only what purges an organization calls it,
	// long after the stop: a creation that read h before would open it again. A
	// majority acknowledges it, or it fails.
	Drop(ctx context.Context, h HolderID) (bool, error)
}
