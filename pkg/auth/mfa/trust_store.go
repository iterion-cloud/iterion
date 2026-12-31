package mfa

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// ErrTrustMoved is a trust write whose expected revision or link sequence
// the record no longer holds. Its expectations were read outside the
// attempt, so retrying in place would miss again: it is permanent for the
// act, never credentialtx.ErrConflict, and the act's transaction aborts.
var ErrTrustMoved = errors.New("mfa: provider trust record moved")

// ErrGenerationInTransaction refuses a trust generation read inside a
// credential transaction, which would read the transaction's own snapshot
// at local read concern instead of the majority's.
var ErrGenerationInTransaction = errors.New("mfa: the trust generation is read outside a transaction")

// TrustStore holds the provider trust records. Every write that changes a
// record's eligibility projection appends its TrustChange to the store's
// TrustLog in the same transaction (TestTrustRecordWritesLogged).
type TrustStore interface {
	// Get reads a record; an absent record is the zero value.
	Get(ctx context.Context, key ProviderKey) (ProviderTrust, error)
	// EnsureOff inserts the record off and unbound when absent and returns
	// the record as the caller's transaction holds it. It never moves
	// Revision or LinkSeq, and never logs.
	EnsureOff(ctx context.Context, key ProviderKey, at time.Time) (ProviderTrust, error)
	// ProviderEverOn reports whether the provider stood at any point after
	// the trust sequence after: the record stands, or a change with a
	// sequence above after had it standing before or after. An absent
	// record reads as on. Sequences, never clocks, order the answer.
	ProviderEverOn(ctx context.Context, key ProviderKey, after int64) (bool, error)
	// Put is an act's compare-and-set on Revision and LinkSeq; a miss is
	// ErrTrustMoved. It moves Revision and logs a projection change under
	// cause at now, the act's store clock.
	Put(ctx context.Context, next ProviderTrust, ifRevision, ifLinkSeq int64, cause TrustCause, now time.Time) (ProviderTrust, error)
	// AdvanceLinkSeq moves the membership fence, inserting the record off
	// when absent. It never moves Revision.
	AdvanceLinkSeq(ctx context.Context, key ProviderKey, at time.Time) (ProviderTrust, error)
	// MaterializeBinding is the one fenced writer of observers, the boot,
	// a writer's materialization and the purge: a compare-and-set on
	// Revision applying decideObserve under live, or, for direct
	// (CauseRowAbsent, CauseOrgPurged), the void itself. It never adopts.
	// Two pods: the loser's compare-and-set misses and writes nothing.
	MaterializeBinding(ctx context.Context, key ProviderKey, fenceRevision int64, live Live, direct BindingCause, reopened bool, now time.Time) (ProviderTrust, BindingOutcome, error)
	// Generation reads a record's revision and epoch as a majority holds
	// them, outside any transaction (ErrGenerationInTransaction); an
	// absent record reads zero. It never falls back to a weaker read.
	Generation(ctx context.Context, key ProviderKey) (revision, epoch int64, err error)
}

// errTrustWriteShape refuses a write whose Voids or Epoch move breaks the
// record's invariants: a programming error of the writer, never a race.
var errTrustWriteShape = errors.New("mfa: trust write moves Voids or Epoch outside a void or a new epoch")

// checkTrustWriteShape holds what a caller of Put could otherwise persist
// as handed: Voids moves only by one, on a void of a record that stood,
// with its epoch, under a void's cause and with its dates (VS1, VS4); the
// epoch moves only forward by one and
// leaves nothing standing (B6). A writer that restates a setting after a
// void writes the void first, then its change.
func checkTrustWriteShape(prev, next ProviderTrust, cause TrustCause) error {
	if next.Voids != prev.Voids && (prev.Voids == math.MaxInt64 || next.Voids != prev.Voids+1 || next.Epoch != prev.Epoch+1 || !prev.Stood() || next.Stood() ||
		cause != TrustCauseVoid && cause != TrustCausePurge || next.LastVoided.IsZero() || !next.LastVoided.Equal(next.LastDisabled)) {
		return errTrustWriteShape
	}
	if next.Epoch != prev.Epoch && (prev.Epoch == math.MaxInt64 || next.Epoch != prev.Epoch+1 || next.settingsStand()) {
		return errTrustWriteShape
	}
	return nil
}

// stageTrustWrite is the part of a record write both twins share: it moves
// Revision, keeps LinkSeq and the sequences the writer owns, stamps the
// writer, and appends the TrustChange of a projection change, setting
// ChangeSeq and, on a void, VoidSeq. A twin persists the result in the
// same transaction or the transaction aborts.
func stageTrustWrite(ctx context.Context, log TrustLog, prev, next ProviderTrust, cause TrustCause, now time.Time) (ProviderTrust, error) {
	if err := checkTrustWriteShape(prev, next, cause); err != nil {
		return ProviderTrust{}, err
	}
	next = next.clone()
	next.Key = prev.Key
	if next.CreatedAt.IsZero() {
		next.CreatedAt = now
	}
	next.Revision = prev.Revision + 1
	next.LinkSeq = prev.LinkSeq
	next.ChangeSeq, next.VoidSeq = prev.ChangeSeq, prev.VoidSeq
	next.BindingDigest = next.Binding.Digest()
	next.Stamp = FactorStamp{Steps: WriterSteps(), WrittenAt: now}
	before, after := prev.State(), next.State()
	if before.Equal(after) {
		return next, nil
	}
	seq, err := log.CommitTrustChange(ctx, TrustChange{Key: next.Key, At: now, Before: before, After: after, Cause: cause})
	if err != nil {
		return ProviderTrust{}, err
	}
	next.ChangeSeq = seq
	if next.Voids != prev.Voids {
		next.VoidSeq = seq
	}
	return next, nil
}

// materialization decides MaterializeBinding's outcome on the fence record.
func materialization(prev ProviderTrust, live Live, direct BindingCause, reopened bool, now time.Time) (ProviderTrust, BindingOutcome, error) {
	switch direct {
	case "":
		// An observation is of a present row; an absent one is the direct
		// row_absent void, a deleted one the delete writer's.
		if live.Row != RowPresent {
			return ProviderTrust{}, BindingOutcome{}, fmt.Errorf("mfa: observing a provider whose row is not present (row state %d)", live.Row)
		}
		next, out := observe(prev, live, reopened, now)
		return next, out, nil
	case CauseRowAbsent, CauseOrgPurged:
		out := directOutcome(prev, direct)
		return applyOutcome(prev, live, out, now), out, nil
	}
	return ProviderTrust{}, BindingOutcome{}, fmt.Errorf("mfa: %q is no direct trust materialization", direct)
}

// MemoryTrustStore is the in-process twin. It stages on the coordinator its
// trust log shares, so a record write and its TrustChange publish together.
type MemoryTrustStore struct {
	coord   *credentialtx.Memory
	log     TrustLog
	records map[ProviderKey]ProviderTrust
}

var _ TrustStore = (*MemoryTrustStore)(nil)

// NewMemoryTrustStore returns a trust store on coord logging to log, which
// must stage on the same coordinator. A nil log panics: every record write
// that changes a projection is logged.
func NewMemoryTrustStore(coord *credentialtx.Memory, log TrustLog) *MemoryTrustStore {
	if log == nil {
		panic("mfa: a trust store needs its trust log")
	}
	if coord == nil {
		coord = credentialtx.SharedMemory()
	}
	return &MemoryTrustStore{coord: coord, log: log, records: map[ProviderKey]ProviderTrust{}}
}

func (m *MemoryTrustStore) view(ctx context.Context) (*MemoryTrustStore, func(), error) {
	return credentialtx.ViewContext(ctx, m.coord, m, func() *MemoryTrustStore {
		staged := *m
		staged.records = maps.Clone(m.records)
		return &staged
	}, func(staged *MemoryTrustStore) { m.records = staged.records })
}

func (m *MemoryTrustStore) Get(ctx context.Context, key ProviderKey) (ProviderTrust, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return ProviderTrust{}, err
	}
	defer unlock()
	return v.records[key].clone(), nil
}

func (m *MemoryTrustStore) EnsureOff(ctx context.Context, key ProviderKey, at time.Time) (ProviderTrust, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return ProviderTrust{}, err
	}
	defer unlock()
	rec, ok := v.records[key]
	if !ok {
		rec = ProviderTrust{Key: key, CreatedAt: at}
		v.records[key] = rec
	}
	return rec.clone(), nil
}

func (m *MemoryTrustStore) ProviderEverOn(ctx context.Context, key ProviderKey, after int64) (bool, error) {
	rec, err := m.Get(ctx, key)
	if err != nil || !rec.Exists() || rec.Stood() {
		return err == nil, err
	}
	return everStood(ctx, m.log, key, after)
}

// everStood reports whether key's log has it standing at the cursor or at a
// change after it. The state at the cursor is the log's, never the record's:
// a record lost and inserted again reads off, and no change says so.
func everStood(ctx context.Context, log TrustLog, key ProviderKey, after int64) (bool, error) {
	changes, err := log.TrustChanges(ctx, []ProviderKey{key}, 0)
	if err != nil {
		return false, err
	}
	stood := false
	for _, c := range changes {
		switch {
		case c.Sequence <= after:
			stood = c.After.Standing
		case c.After.Standing:
			return true, nil
		}
	}
	return stood, nil
}

func (m *MemoryTrustStore) Put(ctx context.Context, next ProviderTrust, ifRevision, ifLinkSeq int64, cause TrustCause, now time.Time) (ProviderTrust, error) {
	if err := inAct(ctx); err != nil {
		return ProviderTrust{}, err
	}
	if next.Key == "" {
		return ProviderTrust{}, errors.New("mfa: a trust write names its record")
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return ProviderTrust{}, err
	}
	defer unlock()
	prev, existed := v.records[next.Key]
	if prev.Revision != ifRevision || prev.LinkSeq != ifLinkSeq {
		return ProviderTrust{}, ErrTrustMoved
	}
	prev.Key = next.Key
	return v.write(ctx, prev, existed, next, cause, now)
}

func (m *MemoryTrustStore) AdvanceLinkSeq(ctx context.Context, key ProviderKey, at time.Time) (ProviderTrust, error) {
	if err := inAct(ctx); err != nil {
		return ProviderTrust{}, err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return ProviderTrust{}, err
	}
	defer unlock()
	rec, ok := v.records[key]
	if !ok {
		rec = ProviderTrust{Key: key, CreatedAt: at}
	}
	rec.LinkSeq++
	v.records[key] = rec
	return rec.clone(), nil
}

func (m *MemoryTrustStore) MaterializeBinding(ctx context.Context, key ProviderKey, fenceRevision int64, live Live, direct BindingCause, reopened bool, now time.Time) (ProviderTrust, BindingOutcome, error) {
	if err := inAct(ctx); err != nil {
		return ProviderTrust{}, BindingOutcome{}, err
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return ProviderTrust{}, BindingOutcome{}, err
	}
	defer unlock()
	prev, existed := v.records[key]
	if prev.Revision != fenceRevision {
		return ProviderTrust{}, BindingOutcome{}, ErrTrustMoved
	}
	if !existed {
		return ProviderTrust{}, BindingOutcome{}, nil
	}
	next, out, err := materialization(prev, live, direct, reopened, now)
	if err != nil || out.Kind == OutcomeUnchanged {
		return prev.clone(), out, err
	}
	written, err := v.write(ctx, prev, true, next, outcomeCause(out), now)
	return written, out, err
}

// Generation reads the published record: outside a transaction the view
// is the live store.
func (m *MemoryTrustStore) Generation(ctx context.Context, key ProviderKey) (int64, int64, error) {
	if credentialtx.InTransaction(ctx) {
		return 0, 0, ErrGenerationInTransaction
	}
	v, unlock, err := m.view(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	rec := v.records[key]
	return rec.Revision, rec.Epoch, nil
}

// write is the memory twin's one record writer (TestTrustRecordWritesLogged).
func (m *MemoryTrustStore) write(ctx context.Context, prev ProviderTrust, existed bool, next ProviderTrust, cause TrustCause, now time.Time) (ProviderTrust, error) {
	if existed && m.records[prev.Key].Revision != prev.Revision {
		return ProviderTrust{}, ErrTrustMoved
	}
	next, err := stageTrustWrite(ctx, m.log, prev, next, cause, now)
	if err != nil {
		return ProviderTrust{}, err
	}
	m.records[next.Key] = next
	return next.clone(), nil
}
