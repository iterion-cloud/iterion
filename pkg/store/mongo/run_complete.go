package mongo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var _ store.RunLaunchCompleter = (*Store)(nil)

// SealRunLaunchCompletion is Mongo's completion (ADR-181 D3): it resolves
// the completed run (store.LaunchCompletionOf) and seals its document,
// encoded once as a birth's is (sealResolvedLaunch): the exact or legacy
// record, the PR URL projection, and for a completion its admission parks,
// the park's arming. The seal reads and writes nothing. The completion's
// Write replaces the run's document with those bytes, merged with the stored
// document's fields this binary does not know, in one update through the
// metadata guard (writeLaunchCompletion), the park's retry armed by its
// second stage.
func (s *Store) SealRunLaunchCompletion(ctx context.Context, p *store.RunLaunchPreimage, prior *store.Run) (store.RunLaunchCompletion, error) {
	completed, park, err := store.LaunchCompletionOf(ctx, p, prior, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	completed.SchemaVersion = SchemaVersion
	stampTenant(ctx, completed)
	format := store.ValueFormat(completed.FormatVersion)
	raw, err := store.EncodeValueRecordBSON(ctx, format, store.ExactRun, completed)
	if err != nil {
		return nil, fmt.Errorf("store/mongo: marshal run %s: %w", completed.ID, err)
	}
	var doc bson.M
	if err = bson.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if err = setInputPRURLProjection(ctx, doc, format); err != nil {
		return nil, fmt.Errorf("store/mongo: project run PR URL: %w", err)
	}
	if raw, err = runDocumentBytes(doc); err != nil {
		return nil, err
	}
	var arming bson.Raw
	if park != nil {
		// The completion replaces a run its launch queued, which holds no
		// retry: the arming reads the sealed document alone and states the
		// park's code itself, as a parked birth's does.
		armed := retryArmingSet(park.RetryAfter, time.Time{}, park.Reason, string(park.Code), park.Charge, completed.UpdatedAt)
		armed["failure_code"] = bson.M{"$literal": string(park.Code)}
		if arming, err = bson.Marshal(bson.D{{Key: "$set", Value: sortedDocument(armed)}}); err != nil {
			return nil, err
		}
	}
	id, version := completed.ID, prior.CASVersion
	return store.SealLaunchCompletion(p, completed, raw, func(ctx context.Context, raw []byte) error {
		return s.writeLaunchCompletion(ctx, id, version, bson.Raw(raw), arming)
	})
}

// writeLaunchCompletion replaces the document of run id with raw, the sealed
// encoding, merged with the fields of the stored document this binary does
// not know, in one update, the park's arming as its second stage, provided
// the run stands at version: the update's filter holds the version, and the
// metadata guard (updateRunMetadata), whose read reaches the protocol fence,
// holds the run's format, the birth ctx's binding names and its deletion
// mark. A run written since is ErrRunConflict, and nothing is written. The
// update never upserts: no run is born here.
//
// The merge keeps those fields at the root and nested, as the whole-document
// save does (preserveUnknownBSON), on the pre-image this call reads on ctx:
// a guard's replay reads its own attempt's, and with nothing unknown stored
// it writes raw itself. A run at another version, or none, is merged with
// nothing, and the guard answers the update. Known fields stay the seal's:
// one it omits is cleared, and a stored key that lowercases or case-folds to
// a field's name is dropped (bsonKnownKey). The codemode scratch bank is the
// live document's.
func (s *Store) writeLaunchCompletion(ctx context.Context, id string, version int64, raw, arming bson.Raw) error {
	doc := raw
	stored, err := s.primaryRuns().FindOne(ctx, withTenantFilter(ctx, bson.M{"_id": id, "version": version}),
		options.FindOne().SetProjection(bson.M{codemodeScratchField: 0})).Raw()
	switch {
	case err == nil:
		previous, err := runPreimageForMerge(stored)
		if err != nil {
			return fmt.Errorf("store/mongo: decode run %s before its completion: %w", id, err)
		}
		var sealed bson.M
		if err := bson.Unmarshal(raw, &sealed); err != nil {
			return fmt.Errorf("store/mongo: decode the completion of run %s: %w", id, err)
		}
		merged, err := preserveUnknownBSON(previous, sealed, reflect.TypeFor[store.Run]())
		if err != nil {
			return fmt.Errorf("store/mongo: preserve unknown fields of run %s: %w", id, err)
		}
		if doc, err = runDocumentBytes(merged.(bson.M)); err != nil {
			return fmt.Errorf("store/mongo: encode the completion of run %s: %w", id, err)
		}
	case !errors.Is(err, mongo.ErrNoDocuments):
		return fmt.Errorf("store/mongo: read run %s before its completion: %w", id, err)
	}
	pipeline := bson.A{bson.D{{Key: "$replaceWith", Value: bson.D{{Key: "$mergeObjects", Value: bson.A{
		bson.D{{Key: "$literal", Value: doc}},
		bson.D{{Key: codemodeScratchField, Value: bson.D{{Key: "$ifNull", Value: bson.A{"$" + codemodeScratchField, "$$REMOVE"}}}}},
	}}}}}}
	if arming != nil {
		pipeline = append(pipeline, arming)
	}
	// The sealed document cannot carry reservations from an active owner.
	filter := bson.M{"version": version}
	requireNoModelEffects(filter)
	res, err := s.updateRunMetadata(ctx, id, filter, pipeline)
	if err != nil {
		return fmt.Errorf("store/mongo: complete run %s: %w", id, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store/mongo: complete run %s read at version %d: %w", id, version, store.ErrRunConflict)
	}
	return nil
}
