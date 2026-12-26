package mongo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type valueDeletion struct {
	Format store.ValueFormat
	At     time.Time
	// ClaimedAt is the identity of the cleanup claim this call holds on the
	// pending tombstone it sweeps (valueCleanupClaimedAtField). It is zero
	// for a call that planted the tombstone: that pending cleanup is its
	// own, and a retry beside its sweep claims it and loses the claim at the
	// planter's completion. A call that holds a claim gives it back when its
	// sweep fails or panics (giveBackValueCleanupClaim).
	ClaimedAt time.Time
}

const valueCleanupPendingField = "value_cleanup_pending"

// valueCleanupClaimedAtField and valueCleanupRenewedAtField record on a
// tombstone whose cleanup is pending the claim the call sweeping that
// cleanup holds: when it took the cleanup — the claim's identity — and when
// it last kept it. They stand together or not at all. A sweep that stops
// leaves the tombstone pending, and the blob namespaces a legacy sweep
// empties are keyed by run ID alone: two sweeps of one pending tombstone
// leave one that outlives the other's completion, free to empty the objects
// of a successor born under the ID once the prune reaped the tombstone
// (#4479). The cleanup is therefore claimed one call at a time, in the
// transaction that decides it (beginValueDeletion), and the completion is
// written under that claim (completeValueDeletion). The call that plants the
// tombstone claims nothing (valueDeletion.ClaimedAt): its completion clears
// a claim taken beside its sweep.
const (
	valueCleanupClaimedAtField = "value_cleanup_claimed_at"
	valueCleanupRenewedAtField = "value_cleanup_renewed_at"
)

// valueCleanupClaimLease is how long a claim holds a pending cleanup since
// it was last kept. The decided-only delete keeps the claim it holds for as
// long as it sweeps (keepValueCleanupClaim), so a holder still sweeping is
// never taken over; a plain or bound DeleteRun keeps none. A claim no call
// keeps — its holder's process is gone, or the write giving it back was
// refused — is taken over by the next call once it is this old. Every call
// that took a claim gives it back as soon as its sweep fails or panics
// (giveBackValueCleanupClaim); the lease bounds what cannot be given back.
// Each instant is its writer's clock, read against the reader's: a claim
// whose last keeping reads older than the lease is taken over.
const valueCleanupClaimLease = 5 * time.Minute

// valueCleanupReleaseTimeout bounds the write that gives a claim back: it
// runs under the caller's identity without the caller's cancellation, so it
// carries a deadline of its own.
const valueCleanupReleaseTimeout = 10 * time.Second

// boundDeletionAbsence answers a delete bound to a run whose ID no document
// holds what a bound load of a run that is not stored answers:
// store.ErrRunNotFound. The run it observed was deleted and reaped since, and
// nothing is written: a tombstone planted here would hold a free ID against
// the next birth. An unbound delete gets nil: tombstoning an absent ID is the
// idempotent no-op of a gone run. It is judged on the transaction's read, the
// one every path to that tombstone crosses, so a run reaped after the
// delete's earlier reads is refused as one reaped before them.
func boundDeletionAbsence(ctx context.Context, id string) error {
	if _, bound := store.RunDataBindingFrom(ctx); bound {
		return fmt.Errorf("store/mongo: delete run %s: %w", id, store.ErrRunNotFound)
	}
	return nil
}

// decidedOnlyKey marks the context of a decided-only delete: one that
// finishes only a deletion the store already decided. DeleteDecidedRun is its
// one author. The read door refuses a deleted run (no binding to carry), and
// an unbound DeleteRun decides again: after a prune reaps a tombstone it
// removes a successor born under the same ID, and on the ID the prune freed
// it plants a fresh tombstone (#4479). Under the mark the transaction
// of beginValueDeletion proceeds only on a record its own read, inside that
// transaction, answers as a tombstone: that read is the store's lock on the
// decision.
type decidedOnlyKey struct{}

func withDecidedOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, decidedOnlyKey{}, true)
}

func decidedOnly(ctx context.Context) bool {
	decided, _ := ctx.Value(decidedOnlyKey{}).(bool)
	return decided
}

// errDecidedDeletionComplete answers a decided deletion whose tombstone
// already completed its cleanup: nothing is left to finish. DeleteDecidedRun
// reads it; no other caller meets it.
var errDecidedDeletionComplete = errors.New("store/mongo: the decided deletion is already complete")

// errDecidedDeletionGone answers a decided deletion whose tombstone no
// document holds, or whose ID a live run holds since the reap: the deletion
// is no longer the store's to make, and nothing was written.
func errDecidedDeletionGone(id string) error {
	return fmt.Errorf("store/mongo: delete run %s: its deletion is no longer decided, the tombstone is gone: %w", id, store.ErrRunNotFound)
}

// errDecidedDeletionHeld answers a delete — the decided-only delete or
// DeleteRun — that met the pending cleanup of a decided deletion in another
// call's hands: a claim kept more recently than valueCleanupClaimLease. This
// call swept nothing; the holder completes, or its claim ages and a later
// call takes the cleanup over. The message names when the claim was taken
// and the instant it lapses unless its holder keeps it, the earliest a retry
// can take the cleanup over. It carries store.ErrRunDeletionHeld.
func errDecidedDeletionHeld(id string, claim valueCleanupClaim) error {
	return fmt.Errorf("store/mongo: delete run %s: the cleanup of the decided deletion is held by another call since %s; the claim lapses at %s unless that call keeps it: %w", id, claim.At.UTC().Format(time.RFC3339), claim.Kept.Add(valueCleanupClaimLease).UTC().Format(valueCleanupInstantLayout), store.ErrRunDeletionHeld)
}

// valueCleanupInstantLayout renders a claim instant to the millisecond the
// store records it at: a lapse rounded down to the second would name an
// instant the claim still holds.
const valueCleanupInstantLayout = "2006-01-02T15:04:05.000Z07:00"

// valueCleanupClaim is the cleanup claim a pending tombstone records: At,
// the instant its holder took it (the claim's identity), Kept, the instant
// it was last kept, and whether the claim is live at now — kept less than
// valueCleanupClaimLease ago.
type valueCleanupClaim struct {
	At   time.Time
	Kept time.Time
	Live bool
}

// valueCleanupClaimOf reads the claim raw records under
// valueCleanupClaimedAtField and valueCleanupRenewedAtField, as a
// runFormatMetadataProjection read shows the record. A claim that does not
// stand whole, each of its two instants a date, is refused, named: no call
// takes a cleanup whose claim it cannot read.
func valueCleanupClaimOf(raw bson.Raw, now time.Time) (valueCleanupClaim, error) {
	takenField, keptField := raw.Lookup(valueCleanupClaimedAtField), raw.Lookup(valueCleanupRenewedAtField)
	if takenField.Type == 0 && keptField.Type == 0 {
		return valueCleanupClaim{}, nil
	}
	taken, hasTaken := takenField.TimeOK()
	kept, hasKept := keptField.TimeOK()
	if !hasTaken || !hasKept {
		return valueCleanupClaim{}, fmt.Errorf("store/mongo: invalid cleanup claim (%s, %s): both instants stand together or not at all", valueCleanupClaimedAtField, valueCleanupRenewedAtField)
	}
	return valueCleanupClaim{At: taken, Kept: kept, Live: kept.After(now.Add(-valueCleanupClaimLease))}, nil
}

// valueCleanupHolder receives the claim a decided-only delete's transaction
// took, for DeleteDecidedRun to keep it while the delete sweeps and to give
// it back when the sweep fails. beginValueDeletion is the one writer of the
// claim it holds; the keeper reads it from its own goroutine, and
// completeValueDeletion records under the same lock that it wrote the
// completion, so every access takes mu.
type valueCleanupHolder struct {
	mu        sync.Mutex
	target    valueDeletion
	lost      bool
	completed bool
}

type valueCleanupHolderKey struct{}

// take records the claim target (ClaimedAt set) this call's transaction took.
func (h *valueCleanupHolder) take(target valueDeletion) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.target = target
}

// claimed answers the tombstone whose cleanup this call holds the claim of,
// and whether it holds one.
func (h *valueCleanupHolder) claimed() (valueDeletion, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.target, !h.target.ClaimedAt.IsZero()
}

// markLost records that the claim this call held is another call's now.
func (h *valueCleanupHolder) markLost() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lost = true
}

func (h *valueCleanupHolder) lostClaim() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lost
}

// markCompleted records that this call's completion wrote under its claim.
func (h *valueCleanupHolder) markCompleted() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.completed = true
}

func (h *valueCleanupHolder) isCompleted() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.completed
}

// The original format and deleted_at identify this cleanup. Pending tombstones
// cannot be pruned. A tombstone's cleanup state is read by
// valueCleanupPending. Under a decided-only context (withDecidedOnly) the
// transaction decides on its own read of the record: an absent ID or a live
// run is refused (errDecidedDeletionGone) before any write, a tombstone whose
// cleanup completed is nothing to finish (errDecidedDeletionComplete), and
// only a tombstone whose cleanup is pending goes on to its sweep.
//
// A pending cleanup the call did not plant is claimed in that same
// transaction (claimValueCleanup): the call that takes the claim sweeps, a
// call that meets a live one sweeps nothing and answers
// store.ErrRunDeletionHeld — the decided-only delete, a plain or a bound
// DeleteRun alike: the tombstone stands, its holder finishes the cleanup, and
// no caller reports a deletion whose objects still stand.
func (s *Store) beginValueDeletion(ctx context.Context, id string) (valueDeletion, bool, error) {
	var target valueDeletion
	pending := false
	original, _, err := s.readRunFormatMetadata(ctx, id)
	if err != nil {
		return target, false, err
	}
	if original == nil {
		original = &store.Run{ID: id, FormatVersion: 1}
	}
	if _, err = store.CheckRunFormatReplacement(ctx, original, original); err != nil {
		return target, false, err
	}
	originalFormat, err := store.CaptureRunValueFormat(original)
	if err != nil {
		return target, false, err
	}
	if s.beforeValueDeletionTxn != nil {
		s.beforeValueDeletionTxn(id)
	}
	session, err := s.client.StartSession()
	if err != nil {
		return target, false, err
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		target = valueDeletion{}
		pending = false
		decided := decidedOnly(sc)
		r, raw, err := s.readRunFormatMetadata(sc, id)
		if err == nil && r == nil {
			if decided {
				return nil, errDecidedDeletionGone(id)
			}
			if e := boundDeletionAbsence(sc, id); e != nil {
				return nil, e
			}
			if originalFormat.Format != store.LegacyValueFormat {
				return nil, store.ErrValueFormatChanged
			}
			r = &store.Run{ID: id, FormatVersion: 1}
			if _, e := store.CheckRunFormatReplacement(sc, r, r); e != nil {
				return nil, e
			}
			target = valueDeletion{Format: store.LegacyValueFormat, At: time.Now().UTC().Truncate(time.Millisecond)}
			pending = true
			doc := bson.M{"_id": id, "format_version": 1, "version": 1, "deleted_at": target.At, "status": "deleted", "updated_at": target.At, valueCleanupPendingField: true}
			if tenant, ok := store.TenantFromContext(sc); ok {
				doc["tenant_id"] = tenant
			}
			_, e := s.runs.InsertOne(sc, doc)
			return nil, e
		}
		if err != nil {
			return nil, err
		}
		// A live run under the ID is no decided deletion, whatever its
		// format: the marker was reaped and a successor may hold the ID.
		if decided && r.DeletedAt == nil {
			return nil, errDecidedDeletionGone(id)
		}
		current, err := store.CaptureRunValueFormat(r)
		if err != nil {
			return nil, err
		}
		if current != originalFormat {
			return nil, store.ErrValueFormatChanged
		}
		f := current.Format
		target.Format = f
		if r.DeletedAt != nil {
			target.At = *r.DeletedAt
			pending, err = valueCleanupPending(raw, r)
			if err == nil && decided && !pending {
				return nil, errDecidedDeletionComplete
			}
			if err != nil || !pending {
				return nil, err
			}
			claim, taken, err := s.claimValueCleanup(sc, id, target, raw)
			if err != nil {
				return nil, err
			}
			if !taken {
				return nil, errDecidedDeletionHeld(id, claim)
			}
			target.ClaimedAt = claim.At
			return nil, nil
		}
		shown, err := runRecordMetadataEntries(raw.Lookup("data_headers"))
		if err != nil {
			return nil, err
		}
		guard := withRunDeletionClause(withTenantFilter(sc, bson.M{"_id": id, "$and": bson.A{valueFormatPredicate(f), correctionVersionFilter(r.CASVersion)}}), runDeletionClause(shown))
		if err := s.clearRunDeletionMark(sc, guard, shown); err != nil {
			return nil, err
		}
		target.At = time.Now().UTC().Truncate(time.Millisecond)
		pending = true
		set := bson.M{"deleted_at": target.At, "status": "deleted", "updated_at": target.At, valueCleanupPendingField: true}
		unset := bson.M{"checkpoint": "", "inputs": "", "inputs_pr_url": "", "launch_env": "", "model_overrides": "", "launch_model_overrides": "", "budget": "", "loop_overrides": "", "budget_raises": "", "attachments": "", "watched_issue_ids": "", "pre_engine_refusal": "", codemodeScratchField: "", resumePauseHandoffField: ""}
		// The inputs of an exact tombstone are the empty payload its codec
		// requires present: the tombstone reads as deleted, not undecodable.
		if f == store.ExactValueFormat {
			delete(unset, "inputs")
			set["inputs"] = exactDeletedInputs
		}
		update := bson.M{"$set": set, "$unset": unset}
		filter := notDeleted(withTenantFilter(sc, bson.M{"_id": id, "$and": bson.A{valueFormatPredicate(f), correctionVersionFilter(r.CASVersion)}}))
		resultUpdate, err := s.runs.UpdateOne(sc, filter, versionRunUpdate(update))
		if err != nil {
			return nil, err
		}
		if resultUpdate.MatchedCount != 1 {
			return nil, store.ErrRunConflict
		}
		return nil, nil
	})
	if err == nil && !target.ClaimedAt.IsZero() {
		if holder, ok := ctx.Value(valueCleanupHolderKey{}).(*valueCleanupHolder); ok {
			holder.take(target)
		}
	}
	return target, pending, err
}

// claimValueCleanup takes, for the call whose transaction ctx is, the
// cleanup of the pending tombstone target describes, as raw (the
// transaction's own read) shows its claim: no claim, or one no call kept for
// valueCleanupClaimLease, is taken by a conditional write inside the
// transaction, under the tombstone's own deleted_at and format; a claim a
// call keeps stays with its holder. It answers the claim that stood and
// whether this call holds the cleanup now.
func (s *Store) claimValueCleanup(ctx context.Context, id string, target valueDeletion, raw bson.Raw) (valueCleanupClaim, bool, error) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim, err := valueCleanupClaimOf(raw, now)
	if err != nil {
		return claim, false, err
	}
	if claim.Live {
		return claim, false, nil
	}
	filter := valueDeletionFilter(id, target)
	filter["$or"] = bson.A{
		bson.M{valueCleanupClaimedAtField: bson.M{"$exists": false}},
		bson.M{valueCleanupRenewedAtField: bson.M{"$lte": now.Add(-valueCleanupClaimLease)}},
	}
	taken, err := s.runs.UpdateOne(ctx, withTenantFilter(ctx, filter), bson.M{"$set": bson.M{valueCleanupClaimedAtField: now, valueCleanupRenewedAtField: now}})
	if err != nil {
		return claim, false, err
	}
	if taken.MatchedCount != 1 {
		return claim, false, s.unclaimableCleanup(ctx, id, target)
	}
	return valueCleanupClaim{At: now, Kept: now, Live: true}, true, nil
}

// unclaimableCleanup answers a claim (claimValueCleanup) that matched no
// record, in the transaction ctx whose own read decided the claim could be
// taken. The claim is written under the tombstone's canonical deleted_at
// (valueDeletionFilter); a record that, read again in the same transaction,
// does not hold there the deletion instant its decode reads (target.At) —
// its deletion marked under another spelling of the key, under a repeated
// key, or as another BSON type — is matched by no claim, on this pass or the
// next: the refusal says so, naming the run and what the record holds,
// rather than reading like a race a retry outlives. It stays
// store.ErrRunConflict, the answer every delete gives a record that no longer
// matches its read.
func (s *Store) unclaimableCleanup(ctx context.Context, id string, target valueDeletion) error {
	raw, err := s.runs.FindOne(ctx, withTenantFilter(ctx, bson.M{"_id": id}), options.FindOne().SetProjection(bson.M{"data_headers": runDeletionEntriesExpr()})).Raw()
	if err != nil {
		return fmt.Errorf("store/mongo: delete run %s: its pending tombstone matched no cleanup claim, and reading it again failed: %w: %w", id, err, store.ErrRunConflict)
	}
	holds := canonicalDeletionInstant(raw.Lookup("data_headers"), target.At)
	if holds == "" {
		return fmt.Errorf("store/mongo: delete run %s: its pending tombstone holds its deletion instant under the canonical deleted_at, yet matched no cleanup claim: %w", id, store.ErrRunConflict)
	}
	return fmt.Errorf("store/mongo: delete run %s: its pending tombstone does not hold its canonical deleted_at (%s), so no delete can claim its cleanup: this refusal is permanent until the record is repaired, not a race to retry: %w", id, holds, store.ErrRunConflict)
}

// canonicalDeletionInstant says how entries — a record's deletion mark
// entries as runDeletionEntriesExpr shows them — fail to hold at under the
// canonical deleted_at key, and "" when they hold it there.
func canonicalDeletionInstant(entries bson.RawValue, at time.Time) string {
	values, err := entries.Array().Values()
	if err != nil {
		return fmt.Sprintf("its deletion mark entries do not read: %v", err)
	}
	var canonical []bson.RawValue
	var others []string
	for _, entry := range values {
		document, ok := entry.DocumentOK()
		if !ok {
			return "its deletion mark entries do not read"
		}
		key, _ := document.Lookup("k").StringValueOK()
		if key == "deleted_at" {
			canonical = append(canonical, document.Lookup("v"))
		} else {
			others = append(others, key)
		}
	}
	switch {
	case len(canonical) == 0:
		return fmt.Sprintf("its deletion is marked under %s alone", strings.Join(others, ", "))
	case len(canonical) > 1:
		return fmt.Sprintf("deleted_at is repeated %d times", len(canonical))
	}
	stored, ok := canonical[0].TimeOK()
	switch {
	case !ok:
		return fmt.Sprintf("deleted_at is BSON %s, not the date %s its decode reads", canonical[0].Type, at.UTC().Format(valueCleanupInstantLayout))
	case !stored.Equal(at):
		return fmt.Sprintf("deleted_at is %s, not the instant %s its decode reads", stored.UTC().Format(valueCleanupInstantLayout), at.UTC().Format(valueCleanupInstantLayout))
	}
	return ""
}

// renewValueCleanupClaim keeps the cleanup claim target holds: it moves to
// now the instant the tombstone records as last kept, under that claim. It
// answers whether the tombstone still stood pending under the claim; a
// renewal the store refuses is an error, not the claim's end.
func (s *Store) renewValueCleanupClaim(ctx context.Context, id string, target valueDeletion) (bool, error) {
	kept, err := s.runs.UpdateOne(ctx, withTenantFilter(ctx, valueDeletionFilter(id, target)), bson.M{"$set": bson.M{valueCleanupRenewedAtField: time.Now().UTC().Truncate(time.Millisecond)}})
	if err != nil {
		return false, err
	}
	return kept.MatchedCount == 1, nil
}

// clearRunDeletionMark removes from a record LoadRun reads as not deleted
// every deletion mark entry but a lone canonical deleted_at, before its
// tombstone is written: a $set of deleted_at rewrites the first entry of that
// key only, so a later entry, or another spelling, would still be the one
// LoadRun's decode reads (the last). Each pass unsets the first remaining
// entry of every spelling. The first pass matches guard, the tombstone's own
// filter under the read's deletion clause; the next ones run in the same
// transaction on the record it already wrote, whose version they keep.
func (s *Store) clearRunDeletionMark(ctx context.Context, guard bson.M, shown runRecordMetadata) error {
	marks := shown.deletion()
	if len(marks) == 0 || (len(marks) == 1 && marks[0].key == "deleted_at") {
		return nil
	}
	remaining := map[string]int{}
	for _, e := range marks {
		remaining[e.key]++
	}
	filter := guard
	for len(remaining) > 0 {
		unset := bson.M{}
		for key, n := range remaining {
			unset[key] = ""
			if n == 1 {
				delete(remaining, key)
			} else {
				remaining[key] = n - 1
			}
		}
		result, err := s.runs.UpdateOne(ctx, filter, bson.M{"$unset": unset})
		if err != nil {
			return err
		}
		if result.MatchedCount != 1 {
			return store.ErrRunConflict
		}
		filter = withTenantFilter(ctx, bson.M{"_id": guard["_id"]})
	}
	return nil
}

// valueCleanupPending is the cleanup state the tombstone r records in raw
// (valueCleanupPendingField): true while its deletion's sweep is pending.
// Every reader of that state reads it here. A protocol-0 tombstone without
// the field completed the historical cleanup-before-tombstone protocol. The
// state ships with protocol 1 and every tombstone writer records it
// (beginValueDeletion), so a protocol-1 tombstone without it was written by a
// binary blind to the data header, whose cleanup swept the legacy namespaces
// only: it is refused, named, and no delete takes its cleanup as complete nor
// prune reaps it. A state that is not a boolean is refused the same way, the
// refusal naming the run, the field and its BSON type: it is
// store.ErrRunMetadataUndecodable, final — no retry reads it otherwise.
func valueCleanupPending(raw bson.Raw, r *store.Run) (bool, error) {
	v := raw.Lookup(valueCleanupPendingField)
	if v.Type == 0 {
		if r.DataProtocol == store.IncarnationRunData {
			return false, fmt.Errorf("store/mongo: run %s: its protocol-1 tombstone records no cleanup state (%s)", r.ID, valueCleanupPendingField)
		}
		return false, nil
	}
	pending, ok := v.BooleanOK()
	if !ok {
		return false, fmt.Errorf("store/mongo: run %s: invalid cleanup state: %s is BSON %s, not a boolean; no delete finishes this tombstone and no prune reaps it until the record is repaired: %w", r.ID, valueCleanupPendingField, v.Type, store.ErrRunMetadataUndecodable)
	}
	return pending, nil
}

// valueCleanupPendingIndex is the partial index of the runs collection that
// holds the tombstones whose cleanup is pending (valueCleanupPendingField
// true) and nothing else, keyed by tenant (EnsureSchema). The purge listing
// reads a tenant's pending deletions through it (pendingDeletionsFilter): a
// read of those tombstones, not of the tenant.
const valueCleanupPendingIndex = "tenant_value_cleanup_pending"

// purgeLiveCandidateField carries, on each record the purge listing's scan of
// a tenant returns (purgeScanQuery), whether the record passed the live
// listing's clause (notDeletedCandidates): the scan also returns the
// tombstones of an unreadable cleanup state, which that clause leaves out.
const purgeLiveCandidateField = "purge_live_candidate"

// purgeListing gathers the answer of ListRunIDsForPurge: the ids it lists,
// each once, and the rows that name no run by a string _id (unnamedRow),
// each once too: the tenant scan and the pending read can both return a row.
type purgeListing struct {
	ids     []string
	listed  map[string]bool
	unnamed []string
	named   map[string]bool
}

func (l *purgeListing) add(id string) {
	if l.listed == nil {
		l.listed = map[string]bool{}
	}
	if !l.listed[id] {
		l.listed[id] = true
		l.ids = append(l.ids, id)
	}
}

// addUnnamed records a row of the tenant the purge would delete or finish,
// were its _id the string a run is named by (raw, its own _id), unless it is
// already recorded. A row is keyed by its _id and the _id's BSON type, unique
// in the collection: a live row whose cleanup state is true, or a tombstone
// whose state is an array holding true, is returned by both the tenant scan
// and the pending read, and is one row.
func (l *purgeListing) addUnnamed(raw bson.Raw) {
	id := raw.Lookup("_id")
	row := fmt.Sprintf("_id %s (BSON %s)", id.String(), id.Type)
	if l.named == nil {
		l.named = map[string]bool{}
	}
	if !l.named[row] {
		l.named[row] = true
		l.unnamed = append(l.unnamed, row)
	}
}

// answer is the listing, and the refusal of the rows it could not name
// (UnnamedRunRowsError) beside it.
func (l *purgeListing) answer() ([]string, error) {
	ids := l.ids
	if ids == nil {
		ids = []string{}
	}
	if len(l.unnamed) > 0 {
		return ids, &UnnamedRunRowsError{Rows: l.unnamed}
	}
	return ids, nil
}

// UnnamedRunRowsError is what ListRunIDsForPurge answers beside a listing
// that is otherwise complete, when rows of the tenant that the purge would
// delete or finish carry an _id that is not a string: a live row, or a
// tombstone whose cleanup is pending or whose cleanup state no delete reads.
// No delete names such a row (a run is named by a string), so its objects, if
// any, can be removed by no pass; the purge treats each as a run it could not
// delete: the pass is withheld, named, unless the operator forces the sweep
// past it. A tombstone whose cleanup completed — the historical protocol's,
// recording no state — is skipped, as under a string _id. Rows names each
// row's _id and its BSON type. It is store.ErrRunMetadataUndecodable: reading
// the rows again answers the same.
type UnnamedRunRowsError struct {
	Rows []string
}

// unnamedRowsShown is how many rows UnnamedRunRowsError.Error names, how many
// runs LiveRecordsSkippedError.Error names, and how many refusals
// CleanupStateSkippedError.Error quotes; the rest are counted. A tenant can
// hold any number of each, and the org sweep logs the purge listing's error
// on every pass, so each message stays one bounded line while Rows, Runs and
// Refusals keep every one.
const unnamedRowsShown = 20

func (e *UnnamedRunRowsError) Error() string {
	shown, more := e.Rows, ""
	if len(shown) > unnamedRowsShown {
		shown = shown[:unnamedRowsShown]
		more = fmt.Sprintf(" (the first %d shown, %d more: each is a row of the tenant in the runs collection whose _id is not a string, and UnnamedRunRows lists every one)", unnamedRowsShown, len(e.Rows)-unnamedRowsShown)
	}
	return fmt.Sprintf("store/mongo: list runs for purge: %d row(s) the purge would delete or finish name no run, their _id not a string (no delete can name them): %s%s: %v", len(e.Rows), strings.Join(shown, ", "), more, store.ErrRunMetadataUndecodable)
}

func (e *UnnamedRunRowsError) Unwrap() error { return store.ErrRunMetadataUndecodable }

// UnnamedRunRows names every row, each by its _id and the _id's BSON type,
// however many the message counts without naming.
func (e *UnnamedRunRowsError) UnnamedRunRows() []string { return e.Rows }

// unfinishedStateFilter and unfinishedNoStateFilter are the two branches of
// the deletions whose cleanup is not known complete that the purge scan
// carries (purgeScanQuery), beside the pending tombstones the partial index
// serves (pendingDeletionsFilter): a cleanup state present whose BSON type is
// not a boolean — a scalar of another type, a document, or an array whatever
// its elements — which no delete reads (valueCleanupPending), and no cleanup
// state beside a canonical deleted_at that is present and not null, of any
// BSON type (a protocol-0 tombstone that completed the historical protocol,
// or a protocol-1 one written blind to it). The state branch compares the
// field's $type, not its value: a query on the value reads an array through
// its elements, so it would leave out an array holding false. A record that
// marks its deletion only under another spelling of deleted_at, or beside a
// null one, and records no cleanup state, matches neither, so it is never
// returned, even when LoadRun refuses its mark.
func unfinishedStateFilter() bson.M {
	return bson.M{"$expr": bson.M{"$not": bson.A{bson.M{"$in": bson.A{bson.M{"$type": "$" + valueCleanupPendingField}, bson.A{"bool", "missing"}}}}}}
}

func unfinishedNoStateFilter() bson.M {
	return bson.M{valueCleanupPendingField: bson.M{"$exists": false}, "deleted_at": bson.M{"$exists": true, "$ne": nil}}
}

// pendingDeletionsFilter is the query of the tombstones of the tenant ctx
// carries whose cleanup is pending: the partial index
// valueCleanupPendingIndex holds them alone, so its read costs the pending
// tombstones, not the tenant.
func pendingDeletionsFilter(ctx context.Context) bson.M {
	return withTenantFilter(ctx, bson.M{valueCleanupPendingField: true})
}

// purgeScanQuery is the one scan of the tenant ctx carries that the purge
// listing makes: the records the live listing reads (notDeletedCandidates),
// and the tombstones of the two branches the pending index does not hold
// (unfinishedStateFilter, unfinishedNoStateFilter), which no index serves —
// they are rare, a corrupted state or a tombstone of the historical
// protocol — so they ride the scan the live listing makes anyway. Each record
// carries whether it passed the live listing's clause
// (purgeLiveCandidateField), and what the live verdict (servedRunMarks) and
// the deletion verdict (unfinishedDeletionListed) read.
func purgeScanQuery(ctx context.Context) (bson.M, bson.M) {
	live := notDeletedCandidates(bson.M{})["$expr"]
	filter := withTenantFilter(ctx, bson.M{"$or": bson.A{bson.M{"$expr": live}, unfinishedStateFilter(), unfinishedNoStateFilter()}})
	projection := withRunMarks(runFormatMetadataProjection())
	projection[purgeLiveCandidateField] = live
	return filter, projection
}

// listRunsForPurge lists, for ListRunIDsForPurge, the runs of the tenant ctx
// carries whose objects may still stand: the live runs, and the deletions
// whose cleanup is not known complete — pending, or a state
// valueCleanupPending refuses (any state that is not a boolean, an array
// included), which every delete refuses, named, so the org purge withholds
// the pass that meets it rather than sweep the row from under its objects.
// It reads the tenant once (purgeScanQuery) and the pending tombstones
// through their partial index (pendingDeletionsFilter), so a pass costs one
// read of the tenant, as the live listing alone did, plus the pending
// tombstones.
//
// A tombstone is decoded as the prune decodes it (unfinishedDeletionListed):
// one LoadRun reads as live is left to the live verdict, one whose cleanup
// completed is not listed, and one the decode refuses is listed, so the
// delete that follows meets the refusal instead of the record being left
// out. A row whose _id is not a string is never listed: the rows among them
// the purge would delete or finish are named in an UnnamedRunRowsError beside
// the listing.
func (s *Store) listRunsForPurge(ctx context.Context) ([]string, error) {
	var l purgeListing
	filter, projection := purgeScanQuery(ctx)
	cur, err := s.runs.Find(ctx, filter, options.Find().SetProjection(projection))
	if err != nil {
		return nil, fmt.Errorf("store/mongo: list runs for purge: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		raw := cur.Current
		candidate, _ := raw.Lookup(purgeLiveCandidateField).BooleanOK()
		// A record outside the live listing's clause matched one of the
		// unfinished branches; one inside it is judged as a deletion too when
		// it may match one of them (unfinishedShaped).
		unfinished := !candidate || unfinishedShaped(raw)
		id, ok := raw.Lookup("_id").StringValueOK()
		if !ok {
			if candidate || (unfinished && unnamedRowUnfinished(raw)) {
				l.addUnnamed(raw)
			}
			continue
		}
		if candidate {
			served, err := servedRunMarks(ctx, s.runs, id, raw)
			if err != nil {
				return nil, fmt.Errorf("store/mongo: list runs for purge: %w", err)
			}
			if served {
				l.add(id)
			}
		}
		if unfinished && s.unfinishedDeletionListed(ctx, raw) {
			l.add(id)
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("store/mongo: list runs for purge: %w", err)
	}
	if err := s.listPendingDeletions(ctx, &l); err != nil {
		return nil, err
	}
	return l.answer()
}

// listPendingDeletions adds to l the tombstones of the tenant ctx carries
// whose cleanup is pending (pendingDeletionsFilter) and that the deletion
// verdict lists (unfinishedDeletionListed). One whose _id is not a string is
// named instead: its cleanup is pending and no delete can finish it.
func (s *Store) listPendingDeletions(ctx context.Context, l *purgeListing) error {
	cur, err := s.runs.Find(ctx, pendingDeletionsFilter(ctx), options.Find().SetProjection(runFormatMetadataProjection()))
	if err != nil {
		return fmt.Errorf("store/mongo: list pending deletions: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		raw := cur.Current
		id, ok := raw.Lookup("_id").StringValueOK()
		if !ok {
			l.addUnnamed(raw)
			continue
		}
		if s.unfinishedDeletionListed(ctx, raw) {
			l.add(id)
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("store/mongo: list pending deletions: %w", err)
	}
	return nil
}

// unfinishedDeletionListed is the deletion verdict on one record raw, as a
// runFormatMetadataProjection read shows it: it is listed unless LoadRun
// reads it as live or its cleanup completed. The record is decoded as the
// prune decodes it (decidedDeletion for a protocol-1 tombstone), and one the
// decode refuses is listed.
func (s *Store) unfinishedDeletionListed(ctx context.Context, raw bson.Raw) bool {
	r, _, err := decodeRunFormatRecord(ctx, s.runs, raw, false, false)
	if err != nil {
		_, r, err = decidedDeletion(ctx, s.runs, raw, err)
	}
	if err != nil {
		return true
	}
	if r == nil || r.DeletedAt == nil {
		return false
	}
	pending, err := valueCleanupPending(raw, r)
	return err != nil || pending
}

// unfinishedShaped reports whether raw, a record of the purge listing's scan,
// may match one of the unfinished branches (unfinishedStateFilter,
// unfinishedNoStateFilter): a cleanup state present and not a boolean, or no
// cleanup state beside a canonical deleted_at entry that is not null. It
// errs on the side of a match — the deletion verdict leaves a live record to
// the live verdict — so no record of those branches goes unjudged.
func unfinishedShaped(raw bson.Raw) bool {
	if state := raw.Lookup(valueCleanupPendingField); state.Type != 0 {
		return state.Type != bson.TypeBoolean
	}
	return canonicalDeletionMarked(raw)
}

// canonicalDeletionMarked reports whether raw's deletion mark entries, as
// its data_headers projection shows them, hold a canonical deleted_at that is
// not null.
func canonicalDeletionMarked(raw bson.Raw) bool {
	entries, err := raw.Lookup("data_headers").Array().Values()
	if err != nil {
		return true
	}
	for _, entry := range entries {
		document, ok := entry.DocumentOK()
		if !ok {
			return true
		}
		if key, _ := document.Lookup("k").StringValueOK(); key == "deleted_at" && document.Lookup("v").Type != bson.TypeNull {
			return true
		}
	}
	return false
}

// unnamedRowUnfinished is the deletion verdict on a tombstone of the
// unfinished branches whose _id is not a string, which the decode cannot
// read (the data header names a run by a string): its cleanup is pending or
// unreadable when it records a cleanup state at all — the scan returns no
// complete one — and, recording none, complete under the historical protocol
// unless its data header names protocol 1, whose tombstones record their
// state (valueCleanupPending).
func unnamedRowUnfinished(raw bson.Raw) bool {
	if raw.Lookup(valueCleanupPendingField).Type != 0 {
		return true
	}
	entries, err := raw.Lookup("data_headers").Array().Values()
	if err != nil {
		return true
	}
	for _, entry := range entries {
		document, ok := entry.DocumentOK()
		if !ok {
			return true
		}
		if key, _ := document.Lookup("k").StringValueOK(); strings.EqualFold(key, "data_protocol") {
			protocol, ok := document.Lookup("v").AsInt64OK()
			return !ok || protocol != int64(store.HistoricalRunData)
		}
	}
	return false
}

// valueDeletionFilter matches the tombstone target describes while its
// cleanup is still pending and, when the call claimed that cleanup, while
// the claim is still this call's — its identity, not the instant it was last
// kept: a claim another call took over matches nothing.
func valueDeletionFilter(id string, target valueDeletion) bson.M {
	filter := bson.M{"_id": id, "deleted_at": target.At, "$and": bson.A{valueFormatPredicate(target.Format)}, valueCleanupPendingField: true}
	if !target.ClaimedAt.IsZero() {
		filter[valueCleanupClaimedAtField] = target.ClaimedAt
	}
	return filter
}

// releaseValueCleanupClaim gives back the cleanup claim a call took on id's
// pending tombstone: the sweep it preceded failed and this call sweeps no
// more, so the next call takes the cleanup at once instead of after the
// lease. A claim another call holds or took over matches nothing; a
// completed tombstone keeps none.
func (s *Store) releaseValueCleanupClaim(ctx context.Context, id string, target valueDeletion) error {
	_, err := s.runs.UpdateOne(ctx, withTenantFilter(ctx, valueDeletionFilter(id, target)), bson.M{"$unset": bson.M{valueCleanupClaimedAtField: "", valueCleanupRenewedAtField: ""}})
	return err
}

// giveBackValueCleanupClaim gives back the cleanup claim target holds
// (releaseValueCleanupClaim) after the sweep it preceded failed with swept,
// and answers swept. The write runs under the caller's identity without its
// cancellation, within valueCleanupReleaseTimeout: a caller that went away
// stopped its sweep, and its retry takes the cleanup at once instead of
// meeting a held claim until the lease ages. A write the store refuses is
// reported beside swept; the lease then ages the claim out.
func (s *Store) giveBackValueCleanupClaim(ctx context.Context, id string, target valueDeletion, swept error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), valueCleanupReleaseTimeout)
	defer cancel()
	if err := s.releaseValueCleanupClaim(rctx, id, target); err != nil {
		return errors.Join(swept, fmt.Errorf("store/mongo: release the cleanup claim of run %s: %w", id, err))
	}
	return swept
}

// giveBackPanickedClaim gives back the cleanup claim target holds when the
// sweep it preceded panicked with p (giveBackValueCleanupClaim): the panic
// goes on and carries no error, so a give-back the store refuses is logged,
// naming the run and the panic; the lease then ages the claim out.
func (s *Store) giveBackPanickedClaim(ctx context.Context, id string, target valueDeletion, p any) {
	if err := s.giveBackValueCleanupClaim(ctx, id, target, nil); err != nil && s.logger != nil {
		s.logger.Warn("store/mongo: delete run %s panicked (%v) and its cleanup claim was not given back: %v — the claim lapses %s after it was last kept", id, p, err, valueCleanupClaimLease)
	}
}

func (s *Store) completeValueDeletion(ctx context.Context, id string, target valueDeletion, cleanup func(context.Context) error) error {
	session, err := s.client.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		changed, err := s.runs.UpdateOne(sc, withTenantFilter(sc, valueDeletionFilter(id, target)), versionRunUpdate(bson.M{"$set": bson.M{valueCleanupPendingField: false}, "$unset": bson.M{valueCleanupClaimedAtField: "", valueCleanupRenewedAtField: ""}}))
		if err != nil {
			return nil, err
		}
		if changed.MatchedCount != 1 {
			// A duplicate delivery may finish after its peer. It must not sweep any
			// child unless it still owns this tombstone's pending cleanup.
			count, e := s.runs.CountDocuments(sc, withTenantFilter(sc, bson.M{"_id": id, "deleted_at": target.At, "$and": bson.A{valueFormatPredicate(target.Format)}, valueCleanupPendingField: false}))
			if e != nil {
				return nil, e
			}
			if count == 1 {
				return nil, nil
			}
			return nil, store.ErrRunConflict
		}
		if holder, ok := ctx.Value(valueCleanupHolderKey{}).(*valueCleanupHolder); ok {
			// Written under the claim: the keeper that meets the completed
			// tombstone has nothing left to keep, and stops.
			holder.markCompleted()
		}
		return nil, cleanup(sc)
	})
	return err
}

// LiveRecordsSkippedError is what PruneDeletionMarkers answers beside the
// count of the tombstones it reaped when its query matched protocol-1 records
// that LoadRun's decode, bound to each record's own data header, reads as
// live: a canonical deleted_at older than the cutoff that a later entry of
// the deletion mark under another spelling (Deleted_At: null) overrides. A
// protocol-0 record of that shape is a run LoadRun serves to the prune's own
// read, kept as any live run is; no unbound read serves a protocol-1 one, so
// the prune keeps it and names it here. It reaps none of them and goes on
// with the next tombstone. Runs names each record by its run ID; reading
// them again answers the same until they are repaired.
type LiveRecordsSkippedError struct {
	Runs []string
}

func (e *LiveRecordsSkippedError) Error() string {
	shown, more := e.Runs, ""
	if len(shown) > unnamedRowsShown {
		shown = shown[:unnamedRowsShown]
		more = fmt.Sprintf(" (the first %d shown, %d more: SkippedRuns lists every one)", unnamedRowsShown, len(e.Runs)-unnamedRowsShown)
	}
	return fmt.Sprintf("store/mongo: prune deletion markers: %d protocol-1 record(s) the prune's query matched as aged tombstones are runs LoadRun reads as live (a later spelling of the deletion mark overrides deleted_at); none was reaped: %s%s", len(e.Runs), strings.Join(shown, ", "), more)
}

// SkippedRuns names every record the prune kept, by run ID, however many
// the message counts without naming.
func (e *LiveRecordsSkippedError) SkippedRuns() []string { return e.Runs }

// CleanupStateSkippedError is what PruneDeletionMarkers answers beside the
// count of the tombstones it reaped when its query matched tombstones whose
// cleanup state valueCleanupPending refuses: a protocol-1 tombstone that
// records no state, or a state that is not a boolean. No delete finishes such
// a tombstone and the prune reaps none of them: it keeps each and goes on
// with the next tombstone. Refusals holds valueCleanupPending's refusal of
// each, which names its run, and the error unwraps to every one, so a state
// that is not a boolean answers store.ErrRunMetadataUndecodable. Reading them
// again answers the same until they are repaired.
type CleanupStateSkippedError struct {
	Refusals []error
}

func (e *CleanupStateSkippedError) Error() string {
	shown, more := e.Refusals, ""
	if len(shown) > unnamedRowsShown {
		shown = shown[:unnamedRowsShown]
		more = fmt.Sprintf(" (the first %d shown, %d more: Refusals holds every one)", unnamedRowsShown, len(e.Refusals)-unnamedRowsShown)
	}
	quoted := make([]string, len(shown))
	for i, refusal := range shown {
		quoted[i] = refusal.Error()
	}
	return fmt.Sprintf("store/mongo: prune deletion markers: %d tombstone(s) kept, none reaped, their cleanup state not one a delete reads (%s absent from a protocol-1 tombstone, or not a boolean): %s%s", len(e.Refusals), valueCleanupPendingField, strings.Join(quoted, "; "), more)
}

// Unwrap answers every refusal, however many the message leaves out.
func (e *CleanupStateSkippedError) Unwrap() []error { return e.Refusals }

// protocolOneRecordLive answers the run ID of raw, a record the prune's
// query matched, when raw is a protocol-1 record that LoadRun's decode,
// bound to the record's own data header as decidedDeletion binds it, reads as
// live: the record decidedDeletion keeps its refusal for.
func protocolOneRecordLive(ctx context.Context, runs *mongo.Collection, raw bson.Raw) (string, bool) {
	if _, bound := store.RunDataBindingFrom(ctx); bound {
		return "", false
	}
	header, err := projectedRunDataHeader(ctx, raw)
	if err != nil || header.Protocol != store.IncarnationRunData {
		return "", false
	}
	binding, err := store.CaptureRunDataBinding(header)
	if err != nil {
		return "", false
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		return "", false
	}
	r, _, err := decodeRunFormatRecord(bound, runs, raw, false, false)
	if err != nil || r == nil || r.DeletedAt != nil {
		return "", false
	}
	return r.ID, true
}

// valueCleanupCompleteClause is the cleanup state valueCleanupPending reads
// as complete, as the prune's DeleteOne holds it: false on a protocol-1
// tombstone, which records its state, and on a protocol-0 one false or no
// state at all, the historical protocol's completed tombstone. The protocol-1
// clause compares the field itself, so an absent state, an array or a value of
// another type matches nothing: a state another writer changed between the
// prune's read and its write keeps the record.
func valueCleanupCompleteClause(protocol store.RunDataProtocol) bson.M {
	if protocol == store.IncarnationRunData {
		return bson.M{"$expr": bson.M{"$eq": bson.A{"$" + valueCleanupPendingField, false}}}
	}
	return bson.M{valueCleanupPendingField: bson.M{"$ne": true}}
}

// pruneValueDeletionMarkers reaps, for PruneDeletionMarkers, the tombstones
// of the tenant ctx carries deleted before cutoff whose cleanup completed:
// each is read as LoadRun reads it, unbound (decidedDeletion for a protocol-1
// tombstone), and deleted only in the format and cleanup state that read
// judged (valueCleanupCompleteClause). A protocol-1 record LoadRun reads as
// live is kept and named in a LiveRecordsSkippedError, a tombstone whose
// cleanup state valueCleanupPending refuses is kept with that refusal in a
// CleanupStateSkippedError, and both are returned beside the count once every
// other tombstone was judged; any other refusal stops the prune there, its
// run named, beside what it kept before the stop (pruneStopped).
func (s *Store) pruneValueDeletionMarkers(ctx context.Context, cutoff time.Time) (int, error) {
	cur, err := s.runs.Aggregate(ctx, mongo.Pipeline{{{Key: "$match", Value: withTenantFilter(ctx, bson.M{"deleted_at": bson.M{"$exists": true, "$lt": cutoff}, valueCleanupPendingField: bson.M{"$ne": true}})}}, {{Key: "$project", Value: runFormatMetadataProjection()}}})
	if err != nil {
		return 0, err
	}
	defer cur.Close(ctx)
	reaped := 0
	var live []string
	var states []error
	for cur.Next(ctx) {
		raw := cur.Current
		r, _, err := decodeRunFormatRecord(ctx, s.runs, raw, false, false)
		if err != nil {
			// A protocol-1 tombstone this build stores is reaped unbound once
			// its deletion is decided (decidedDeletion).
			_, r, err = decidedDeletion(ctx, s.runs, raw, err)
		}
		if errors.Is(err, errRunRecordMarkUndecodable) {
			// LoadRun refuses this record for its deletion mark: it is no
			// tombstone LoadRun reads, and none is reaped.
			continue
		}
		if err != nil {
			if id, ok := protocolOneRecordLive(ctx, s.runs, raw); ok {
				live = append(live, id)
				continue
			}
			return reaped, pruneStopped(raw, live, states, err)
		}
		f, err := store.NormalizeValueFormat(r.FormatVersion)
		if err != nil {
			return reaped, pruneStopped(raw, live, states, err)
		}
		if r.DeletedAt == nil {
			continue
		}
		pending, err := valueCleanupPending(raw, r)
		if err != nil {
			states = append(states, err)
			continue
		}
		if pending {
			continue
		}
		changed, err := s.runs.DeleteOne(ctx, withTenantFilter(ctx, bson.M{"_id": r.ID, "deleted_at": *r.DeletedAt, "$and": bson.A{valueFormatPredicate(f), valueCleanupCompleteClause(r.DataProtocol)}}))
		if err != nil {
			return reaped, pruneStopped(raw, live, states, err)
		}
		if changed.DeletedCount == 0 {
			_, current, _, e := s.readDecidedDeletion(ctx, r.ID)
			if e != nil {
				return reaped, pruneStopped(raw, live, states, e)
			}
			if current != nil {
				cf, e := store.NormalizeValueFormat(current.FormatVersion)
				if e != nil {
					return reaped, pruneStopped(raw, live, states, e)
				}
				if cf != f {
					return reaped, pruneStopped(raw, live, states, store.ErrValueFormatChanged)
				}
			}
		}
		reaped += int(changed.DeletedCount)
	}
	if err := cur.Err(); err != nil {
		return reaped, errors.Join(append(pruneSkips(live, states), err)...)
	}
	return reaped, errors.Join(pruneSkips(live, states)...)
}

// pruneSkips is what pruneValueDeletionMarkers kept and names: the
// protocol-1 records it read as live and the refusals of the cleanup states
// it kept, nothing when it kept neither.
func pruneSkips(live []string, states []error) []error {
	var skipped []error
	if len(live) > 0 {
		skipped = append(skipped, &LiveRecordsSkippedError{Runs: live})
	}
	if len(states) > 0 {
		skipped = append(skipped, &CleanupStateSkippedError{Refusals: states})
	}
	return skipped
}

// pruneStopped is the answer of a pruneValueDeletionMarkers that err stopped
// at raw: err, its run named, beside what the prune kept before it
// (pruneSkips), so a stop never hides an earlier skip.
func pruneStopped(raw bson.Raw, live []string, states []error, err error) error {
	named := fmt.Errorf("store/mongo: prune deletion markers: run %s: %w", pruneRunID(raw), err)
	return errors.Join(append(pruneSkips(live, states), named)...)
}

// pruneRunID renders the _id of raw, a record the prune's query matched:
// the run ID itself when it is a string, else its BSON type and extended
// JSON, so a record keyed otherwise is still named.
func pruneRunID(raw bson.Raw) string {
	v, err := raw.LookupErr("_id")
	if err != nil {
		return "(no _id: " + err.Error() + ")"
	}
	if id, ok := v.StringValueOK(); ok {
		return id
	}
	return fmt.Sprintf("(_id is BSON %s: %s)", v.Type, v)
}
