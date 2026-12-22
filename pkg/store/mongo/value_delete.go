package mongo

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type valueDeletion struct {
	Format store.ValueFormat
	At     time.Time
	// ClaimedAt is the identity of the cleanup claim this call holds on the
	// pending tombstone it sweeps (valueCleanupClaimedAtField). It is zero
	// for a call that planted the tombstone: that pending cleanup is its
	// own, and a retry beside its sweep claims it and loses the claim at the
	// planter's completion. A call that holds a claim gives it back when its
	// sweep fails (giveBackValueCleanupClaim).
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
// that took a claim gives it back as soon as its sweep fails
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
		return claim, false, store.ErrRunConflict
	}
	return valueCleanupClaim{At: now, Kept: now, Live: true}, true, nil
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
// prune reaps it.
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
		return false, fmt.Errorf("store/mongo: invalid cleanup state")
	}
	return pending, nil
}

// unfinishedDeletionIDs returns the ids of the tombstones of the tenant ctx
// carries whose cleanup is not known complete, in cursor order: pending, or
// a state valueCleanupPending refuses, which every delete refuses, named.
// The query inspects two kinds of record only: one whose cleanup state
// (valueCleanupPendingField) is present and anything but false, and one
// that records no cleanup state beside a canonical deleted_at that is
// present and not null, of any BSON type (a protocol-0 tombstone that
// completed the historical protocol, or a protocol-1 one written blind to
// it). A record that marks its deletion only under another spelling of
// deleted_at, or beside a null one, and records no cleanup state, is not
// inspected, so it is never returned, even when LoadRun refuses its mark.
// Each inspected record is decoded as the prune decodes it (decidedDeletion
// for a protocol-1 tombstone): a record LoadRun reads as live is left to the
// live listing, one whose cleanup completed is not returned, and one the
// decode refuses is returned, so the delete that follows meets the refusal
// instead of the record being left out.
func (s *Store) unfinishedDeletionIDs(ctx context.Context) ([]string, error) {
	match := withTenantFilter(ctx, bson.M{"$or": bson.A{
		bson.M{valueCleanupPendingField: bson.M{"$exists": true, "$ne": false}},
		bson.M{valueCleanupPendingField: bson.M{"$exists": false}, "deleted_at": bson.M{"$exists": true, "$ne": nil}},
	}})
	cur, err := s.runs.Aggregate(ctx, mongo.Pipeline{{{Key: "$match", Value: match}}, {{Key: "$project", Value: runFormatMetadataProjection()}}})
	if err != nil {
		return nil, fmt.Errorf("store/mongo: list unfinished deletions: %w", err)
	}
	defer cur.Close(ctx)
	ids := []string{}
	for cur.Next(ctx) {
		raw := cur.Current
		id, ok := raw.Lookup("_id").StringValueOK()
		if !ok {
			return nil, fmt.Errorf("store/mongo: list unfinished deletions: _id is BSON %s, not a string", raw.Lookup("_id").Type)
		}
		r, _, err := decodeRunFormatRecord(ctx, s.runs, raw, false, false)
		if err != nil {
			_, r, err = decidedDeletion(ctx, s.runs, raw, err)
		}
		if err != nil {
			ids = append(ids, id)
			continue
		}
		if r == nil || r.DeletedAt == nil {
			continue
		}
		if pending, err := valueCleanupPending(raw, r); err != nil || pending {
			ids = append(ids, id)
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("store/mongo: list unfinished deletions: %w", err)
	}
	return ids, nil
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
func (s *Store) pruneValueDeletionMarkers(ctx context.Context, cutoff time.Time) (int, error) {
	cur, err := s.runs.Aggregate(ctx, mongo.Pipeline{{{Key: "$match", Value: withTenantFilter(ctx, bson.M{"deleted_at": bson.M{"$exists": true, "$lt": cutoff}, valueCleanupPendingField: bson.M{"$ne": true}})}}, {{Key: "$project", Value: runFormatMetadataProjection()}}})
	if err != nil {
		return 0, err
	}
	defer cur.Close(ctx)
	reaped := 0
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
			return reaped, err
		}
		f, err := store.NormalizeValueFormat(r.FormatVersion)
		if err != nil {
			return reaped, err
		}
		if r.DeletedAt == nil {
			continue
		}
		pending, err := valueCleanupPending(raw, r)
		if err != nil {
			return reaped, err
		}
		if pending {
			continue
		}
		changed, err := s.runs.DeleteOne(ctx, withTenantFilter(ctx, bson.M{"_id": r.ID, "deleted_at": *r.DeletedAt, "$and": bson.A{valueFormatPredicate(f)}, valueCleanupPendingField: bson.M{"$ne": true}}))
		if err != nil {
			return reaped, err
		}
		if changed.DeletedCount == 0 {
			_, current, _, e := s.readDecidedDeletion(ctx, r.ID)
			if e != nil {
				return reaped, e
			}
			if current != nil {
				cf, e := store.NormalizeValueFormat(current.FormatVersion)
				if e != nil {
					return reaped, e
				}
				if cf != f {
					return reaped, store.ErrValueFormatChanged
				}
			}
		}
		reaped += int(changed.DeletedCount)
	}
	return reaped, cur.Err()
}
