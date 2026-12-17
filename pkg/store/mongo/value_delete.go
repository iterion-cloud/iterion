package mongo

import (
	"context"
	"errors"
	"fmt"
	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"time"
)

type valueDeletion struct {
	Format store.ValueFormat
	At     time.Time
}

const valueCleanupPendingField = "value_cleanup_pending"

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

// The original format and deleted_at identify this cleanup. Pending tombstones
// cannot be pruned. A tombstone's cleanup state is read by
// valueCleanupPending.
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
		r, raw, err := s.readRunFormatMetadata(sc, id)
		if err == nil && r == nil {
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
			target = valueDeletion{store.LegacyValueFormat, time.Now().UTC().Truncate(time.Millisecond)}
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
			return nil, err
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
	return target, pending, err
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

func valueDeletionFilter(id string, target valueDeletion) bson.M {
	return bson.M{"_id": id, "deleted_at": target.At, "$and": bson.A{valueFormatPredicate(target.Format)}, valueCleanupPendingField: true}
}
func (s *Store) completeValueDeletion(ctx context.Context, id string, target valueDeletion, cleanup func(context.Context) error) error {
	session, err := s.client.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		changed, err := s.runs.UpdateOne(sc, withTenantFilter(sc, valueDeletionFilter(id, target)), versionRunUpdate(bson.M{"$set": bson.M{valueCleanupPendingField: false}}))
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
