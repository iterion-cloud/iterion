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
// Hold, the Move to Sent, Configure and TopUp return nil only once the write
// survives the loss of the member that took it, as far as the store's mode
// promises.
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
	// returns how many holders lost windows.
	Prune(ctx context.Context, before time.Time) (int, error)

	// Holders returns the holders among ids that exist.
	Holders(ctx context.Context, ids []HolderID) (map[HolderID]Holder, error)
	// Configure sets h's settings, and creates it if it does not exist. Its
	// amounts are untouched.
	Configure(ctx context.Context, h HolderID, s Settings) error
	// TopUp sets what h may spend in w, a window of WindowsAt, on top of its
	// limit: a total for the window, not an increment, so repeating it changes
	// nothing.
	TopUp(ctx context.Context, h HolderID, w Window, amount Micros) error
}
