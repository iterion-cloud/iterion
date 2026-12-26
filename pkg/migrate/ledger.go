package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Ledger records, per step, what the runner counted, applied and
// verified. Two twins implement it — FSLedger and the Mongo
// schema_migrations collection — and both pass the same contract suite
// (migratetest.LedgerContract).
type Ledger interface {
	// Entries returns every recorded entry, sorted by step id. A ledger
	// that was never written (no file, no collection) has none.
	Entries(ctx context.Context) ([]Entry, error)
	// Entry returns one step's entry; ok is false when it is absent.
	Entry(ctx context.Context, stepID string) (e Entry, ok bool, err error)
	// Swap replaces prev with next when the stored entry still matches
	// prev on revision, state and census fingerprint; prev.Revision == 0
	// means the entry must be absent. It returns next as stored, with the
	// revision the ledger gave it, or ErrLedgerConflict when the stored
	// entry is not prev. A replace stores prev.Revision + 1; an insert
	// stores one past the highest revision an abort removed of the step
	// (Remover), 1 when none did: a step's revisions never repeat, so a
	// runner holding an entry an abort removed matches no entry inserted
	// after it.
	Swap(ctx context.Context, prev, next Entry) (Entry, error)
}

// Remover is a ledger that removes an entry by compare-and-delete: the abort
// of a censused or applying step (Runner.Abort). Both twins implement it and
// pass the same contract (migratetest.LedgerContract).
type Remover interface {
	// Remove deletes the stored entry when it still matches prev on
	// revision, state and census fingerprint (Matches), and records rec with
	// Removed set to the entry it deleted, history included: in one
	// transaction on Mongo; on the filesystem, rec first, in a file beside
	// the ledger, then the ledger without the entry. A stored entry that is
	// not prev, or none, is ErrLedgerConflict; a request CheckRemove
	// refuses never reaches storage, and a stored entry CheckRemovable
	// refuses is ErrAbortRefused; each writes nothing. It returns rec as
	// recorded. The step is then absent: a census inserts it again one
	// revision past the entry removed (Swap), which rec keeps.
	Remove(ctx context.Context, prev Entry, rec AbortRecord) (AbortRecord, error)
	// AbortRecords returns every recorded abort, sorted by time, then id.
	// The boot floor never reads them.
	AbortRecords(ctx context.Context) ([]AbortRecord, error)
}

// AbortRecord is the durable trace of an abort: who removed a step's entry,
// when, and the entry as it stood. It lives apart from the ledger — the
// schema_migration_aborts collection on Mongo, the
// schema_migration_aborts.json file beside the ledger on the filesystem — so
// no reader of the ledger (the boot floor, a step listing) ever counts it.
type AbortRecord struct {
	// ID keys the record; the runner draws it at random.
	ID     string    `json:"id" bson:"_id"`
	StepID string    `json:"step_id" bson:"step_id"`
	At     time.Time `json:"at" bson:"at"`
	Actor  string    `json:"actor" bson:"actor"`
	// Removed is the entry the abort deleted, its history included, as the
	// ledger stored it; the ledger sets it. Its revision is the one a census
	// of the step inserts past.
	Removed Entry `json:"removed" bson:"removed"`
}

// LastRemovedRevision is the highest revision recs removed of stepID, 0
// when none did: what an insert of the step stores one past (Ledger.Swap).
func LastRemovedRevision(recs []AbortRecord, stepID string) int64 {
	var last int64
	for _, rec := range recs {
		if rec.StepID == stepID && rec.Removed.Revision > last {
			last = rec.Removed.Revision
		}
	}
	return last
}

// CheckRemove validates a removal; both twins call it before touching
// storage. It refuses a request that names no stored entry, an abort record
// without its id, actor or time, or one of another step, and what
// CheckRemovable refuses of prev.
func CheckRemove(prev Entry, rec AbortRecord) error {
	switch {
	case prev.StepID == "":
		return errors.New("migrate: ledger remove: the entry has no step id")
	case prev.Revision <= 0:
		return fmt.Errorf("migrate: ledger remove %s: revision %d names no stored entry", prev.StepID, prev.Revision)
	case rec.ID == "" || rec.Actor == "" || rec.At.IsZero():
		return fmt.Errorf("migrate: ledger remove %s: the abort record needs an id, an actor and a time", prev.StepID)
	case rec.StepID != prev.StepID:
		return fmt.Errorf("migrate: ledger remove %s: the abort record names step %q", prev.StepID, rec.StepID)
	}
	return CheckRemovable(prev)
}

// CheckRemovable refuses, wrapping ErrAbortRefused, an entry that is neither
// censused nor applying, or that records a finished apply (AppliedOnce):
// past an apply the rollback is the dump taken before the window (ADR-181
// D10), never an abort. CheckRemove runs it on the entry the caller read;
// both twins run it again on the stored entry they are about to delete, in
// the same lock or transaction, so the entry removed is judged, not the
// caller's copy of it.
func CheckRemovable(e Entry) error {
	switch e.State {
	case StateCensused, StateApplying:
	default:
		return fmt.Errorf("%w: step %s: the ledger records it %s: an abort removes a censused or applying entry only; past an apply, restore the dump taken before the window (ADR-181 D10)",
			ErrAbortRefused, e.StepID, e.State)
	}
	if e.AppliedOnce() {
		return fmt.Errorf("%w: step %s: the ledger records it %s and its apply finished before: an abort would hand a migrated store to binaries that do not know the step; restore the dump taken before the window (ADR-181 D10)",
			ErrAbortRefused, e.StepID, e.Recorded())
	}
	return nil
}

// ExclusiveLedger is a ledger that runs a section under its own
// cross-process lock: the filesystem twin, whose store has no fleet registry
// to keep the other processes out. Within fn, held reads the ledger and swaps
// it under the lock already held, which a swap through the ledger itself
// would wait on; held refuses every swap once fn has returned.
type ExclusiveLedger interface {
	Exclusive(ctx context.Context, fn func(held Ledger) error) error
}

// CommittedReader reads an entry as a failover cannot roll it back: what a
// majority of a replicated ledger acknowledged. What arms on a step's
// claim (the password hash sealing of every server pod) reads it here; the
// boot floor reads Entry, which sees a claim as soon as it is written.
type CommittedReader interface {
	CommittedEntry(ctx context.Context, stepID string) (e Entry, ok bool, err error)
}

// Activation separates the first confirmation of a claim from its first
// write. The claim can stay on a primary for days before reaching a
// majority. An opted-in step keeps this record through all later swaps.
type Activation struct {
	At time.Time `json:"at,omitzero" bson:"at,omitempty"`
}

// ActivationObserver fixes a committed claim's activation time on the
// store clock if a reader got there before the runner's acknowledgement.
// It never advances the claim revision or changes an existing timestamp.
type ActivationObserver interface {
	ObserveActivation(context.Context, Entry) (time.Time, error)
}

// ErrLedgerUnacknowledged is Swap's answer when the write was sent and a
// majority of a replicated ledger did not acknowledge it in time: the
// primary may hold it already, and it replicates once the set is whole. A
// census and an apply need that majority; a verify records nothing without
// it (Runner.Verify).
var ErrLedgerUnacknowledged = errors.New("migrate: the ledger write was not acknowledged by a majority of the replica set")

// ErrLedgerConflict is Swap's refusal: the stored entry moved since it was
// read (another runner, or a hand edit).
var ErrLedgerConflict = errors.New("migrate: ledger entry changed since it was read")

// State is where a step stands in the ledger.
type State string

const (
	// StateCensused: a census is recorded and the step owes an apply.
	StateCensused State = "censused"
	// StateApplying: an apply started and has not finished; --resume
	// continues it.
	StateApplying State = "applying"
	// StateApplied: the last apply finished with Verify at zero.
	StateApplied State = "applied"
)

// Entry is one step's ledger record.
type Entry struct {
	StepID   string `json:"step_id" bson:"_id"`
	State    State  `json:"state" bson:"state"`
	Revision int64  `json:"revision" bson:"revision"`
	// Census is the census that authorises the next apply.
	Census *CensusRecord `json:"census,omitempty" bson:"census,omitempty"`
	// Apply is the last apply, finished or not. A census keeps it: the
	// boot floor reads a censused entry that has one as a migrated store.
	Apply *ApplyRecord `json:"apply,omitempty" bson:"apply,omitempty"`
	// Activation is allocated at the first claim for TrackActivation steps.
	Activation *Activation `json:"activation,omitempty" bson:"activation,omitempty"`
	// Verify is the last verification.
	Verify *VerifyRecord `json:"verify,omitempty" bson:"verify,omitempty"`
	// History lists the actions taken on the step, oldest first: every
	// one but the failed applies older than the last HistoryFailuresKept,
	// which FailuresDropped counts, and a step's first claim that the
	// runner undid on a moved snapshot (it returns the entry to censused
	// as before the claim), which the apply-failed event that follows
	// records.
	History []Event `json:"history,omitempty" bson:"history,omitempty"`
	// FailuresDropped counts the failed applies History no longer lists.
	FailuresDropped int64 `json:"failures_dropped,omitempty" bson:"failures_dropped,omitempty"`
	// ClaimSnapshot is the opaque id the step's PreApply answered for what
	// it wrote before the step's FIRST claim (PreApplier): set by that
	// claim's compare-and-set, in the same write — a claim that loses the
	// swap records nothing, and a failover that rolls the claim back, or
	// the runner undoing it on a moved snapshot, rolls it back too — and
	// never replaced afterwards: not by a later claim after a re-census, a
	// --resume or a --verify. Empty: none.
	ClaimSnapshot string    `json:"claim_snapshot,omitempty" bson:"claim_snapshot,omitempty"`
	UpdatedAt     time.Time `json:"updated_at" bson:"updated_at"`
}

// FirstApplyAt is the original claim on the store clock, even after a
// re-census and re-apply. No claim stands when the result is zero: none
// was made, or the first was undone, by a failover that rolled it back or
// by the runner on a moved snapshot.
func (e Entry) FirstApplyAt() time.Time {
	for _, ev := range e.History {
		if ev.Kind == EventApplyStart {
			return ev.At
		}
	}
	return time.Time{}
}

// ClaimsFirstApply reports whether this swap appends the first claim.
// A replay, a resume and a re-claim keep the original timestamp.
func (e Entry) ClaimsFirstApply() bool {
	h := e.History
	return len(h) != 0 && h[len(h)-1].Kind == EventApplyStart &&
		!slices.ContainsFunc(h[:len(h)-1], func(ev Event) bool { return ev.Kind == EventApplyStart })
}

// Recorded names what the ledger records of the step, as the boot floor's
// refusals and the `migrate epoch` report say it: its state, or "censused
// after an apply" for a census that kept an apply record, which is a
// migrated store and not a rehearsal.
func (e Entry) Recorded() string {
	if e.State == StateCensused && e.Apply != nil {
		return "censused after an apply"
	}
	return string(e.State)
}

// AppliedOnce reports whether the entry records a finished apply: the state
// applied, an apply record with a finish time (which a census after an apply
// keeps), or an apply-done in its history (which a claim after that census
// keeps).
func (e Entry) AppliedOnce() bool {
	if e.State == StateApplied || (e.Apply != nil && !e.Apply.FinishedAt.IsZero()) {
		return true
	}
	return slices.ContainsFunc(e.History, func(ev Event) bool { return ev.Kind == EventApplyDone })
}

// CensusRecord is a recorded census.
type CensusRecord struct {
	Fingerprint string    `json:"fingerprint" bson:"fingerprint"`
	Count       int64     `json:"count" bson:"count"`
	Notes       []string  `json:"notes,omitempty" bson:"notes,omitempty"`
	At          time.Time `json:"at" bson:"at"`
	Actor       string    `json:"actor" bson:"actor"`
	// Cutoff is the census's cutoff on the store clock (Census.Cutoff,
	// AsOfCensus): zero for a step that counts every record.
	Cutoff time.Time `json:"cutoff,omitzero" bson:"cutoff,omitempty"`
}

// ApplyRecord is a recorded apply.
type ApplyRecord struct {
	// Fingerprint is the census fingerprint the apply was authorised by.
	Fingerprint string `json:"fingerprint" bson:"fingerprint"`
	// Expected is the count the apply was authorised to change.
	Expected int64 `json:"expected" bson:"expected"`
	// Token identifies the runner holding the apply; a resume takes a new
	// one, so the runner it replaced fails its next swap.
	Token string `json:"token" bson:"token"`
	// Capabilities the step required; the boot floor checks them.
	Capabilities []string  `json:"capabilities,omitempty" bson:"capabilities,omitempty"`
	StartedAt    time.Time `json:"started_at" bson:"started_at"`
	// ClaimAcknowledgedAt is set by the swap that follows the claim (or a
	// resume's token) once the claim's swap returned: on a replicated ledger
	// that swap waits for a majority, so an entry carrying it holds a claim
	// no failover rolls back. Zero on a claim whose swap did not return.
	ClaimAcknowledgedAt time.Time `json:"claim_acknowledged_at" bson:"claim_acknowledged_at"`
	// FinishedAt is zero while the apply is running or interrupted.
	FinishedAt time.Time `json:"finished_at" bson:"finished_at"`
	// Changed sums what the recorded attempts changed; an attempt killed
	// before it returned is not counted.
	Changed int64  `json:"changed" bson:"changed"`
	Actor   string `json:"actor" bson:"actor"`
}

// VerifyRecord is a recorded verification.
type VerifyRecord struct {
	Remaining int64     `json:"remaining" bson:"remaining"`
	At        time.Time `json:"at" bson:"at"`
	Actor     string    `json:"actor" bson:"actor"`
}

// EventKind names an action recorded in an entry's history.
type EventKind string

const (
	EventCensus      EventKind = "census"
	EventApplyStart  EventKind = "apply-start"
	EventApplyDone   EventKind = "apply-done"
	EventApplyNoop   EventKind = "apply-noop"
	EventApplyFailed EventKind = "apply-failed"
	EventResume      EventKind = "resume"
	EventVerify      EventKind = "verify"
)

// Event is one recorded action.
type Event struct {
	Kind        EventKind `json:"kind" bson:"kind"`
	At          time.Time `json:"at" bson:"at"`
	Actor       string    `json:"actor" bson:"actor"`
	Count       int64     `json:"count" bson:"count"`
	Fingerprint string    `json:"fingerprint,omitempty" bson:"fingerprint,omitempty"`
	Error       string    `json:"error,omitempty" bson:"error,omitempty"`
	// Snapshot is, on an apply-start, the id the claim's PreApply answered
	// (its audit trail; Entry.ClaimSnapshot keeps the first one), except a
	// first claim the runner undoes on a moved snapshot (returnToCensus),
	// which takes its apply-start and snapshot id with it.
	Snapshot string `json:"snapshot,omitempty" bson:"snapshot,omitempty"`
}

// HistoryFailuresKept is how many failed applies an entry's History lists:
// the most recent ones. Each records an error of up to RecordedErrorBytes,
// and an apply that fails again and again would otherwise grow the entry
// past what one Mongo document holds (16 MiB) after about a thousand
// failures; the command's error carries each failure whole.
const HistoryFailuresKept = 64

// record appends ev to the entry's History; past HistoryFailuresKept
// failed applies, the oldest is taken out and counted in FailuresDropped.
func (e *Entry) record(ev Event) {
	e.History = append(e.History, ev)
	failures := 0
	for _, h := range e.History {
		if h.Kind == EventApplyFailed {
			failures++
		}
	}
	for i := 0; failures > HistoryFailuresKept && i < len(e.History); {
		if e.History[i].Kind != EventApplyFailed {
			i++
			continue
		}
		e.History = slices.Delete(e.History, i, i+1)
		e.FailuresDropped++
		failures--
	}
}

// CensusFingerprint is the fingerprint of the entry's census, empty when
// none is recorded.
func (e Entry) CensusFingerprint() string {
	if e.Census == nil {
		return ""
	}
	return e.Census.Fingerprint
}

// Clone returns a deep copy, so a runner can build next from prev without
// aliasing prev's records.
func (e Entry) Clone() Entry {
	out := e
	if e.Census != nil {
		c := *e.Census
		c.Notes = slices.Clone(e.Census.Notes)
		out.Census = &c
	}
	if e.Apply != nil {
		a := *e.Apply
		a.Capabilities = slices.Clone(e.Apply.Capabilities)
		out.Apply = &a
	}
	if e.Activation != nil {
		a := *e.Activation
		out.Activation = &a
	}
	if e.Verify != nil {
		v := *e.Verify
		out.Verify = &v
	}
	out.History = slices.Clone(e.History)
	return out
}

// CheckSwap validates a swap request; both twins call it before touching
// storage.
func CheckSwap(prev, next Entry) error {
	if next.StepID == "" {
		return errors.New("migrate: ledger swap: next entry has no step id")
	}
	if prev.Revision < 0 {
		return fmt.Errorf("migrate: ledger swap %s: negative previous revision %d", next.StepID, prev.Revision)
	}
	if prev.Revision > 0 && prev.StepID != next.StepID {
		return fmt.Errorf("migrate: ledger swap: previous entry is %s, next is %s", prev.StepID, next.StepID)
	}
	if prev.Activation != nil && (next.Activation == nil || !next.Activation.At.Equal(prev.Activation.At)) {
		return fmt.Errorf("migrate: ledger swap %s: activation belongs to the store", next.StepID)
	}
	if prev.Activation == nil && next.Activation != nil &&
		(!next.Activation.At.IsZero() || !next.ClaimsFirstApply() || next.Apply == nil) {
		return fmt.Errorf("migrate: ledger swap %s: only the first claim can request activation", next.StepID)
	}
	switch next.State {
	case StateCensused, StateApplying, StateApplied:
	default:
		return fmt.Errorf("migrate: ledger swap %s: unknown state %q", next.StepID, next.State)
	}
	return nil
}

// Matches reports whether a stored entry is the one a swap expects: same
// revision, state and census fingerprint. The FS twin compares with it;
// the Mongo twin puts the same three fields in its filter. A step's
// revisions never repeat, not even across an abort (Ledger.Swap): an entry
// an abort removed matches no entry stored after it.
func Matches(stored, prev Entry) bool {
	return stored.Revision == prev.Revision &&
		stored.State == prev.State &&
		stored.CensusFingerprint() == prev.CensusFingerprint()
}
