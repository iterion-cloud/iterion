package mongo

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const pendingModelEffectsField = "pending_model_effects"

// Mongo keeps an empty subdocument after the last nested $unset. Legacy
// runs and filesystem imports can omit it altogether.
func requireNoModelEffects(filter bson.M) {
	filter[pendingModelEffectsField] = bson.M{"$in": bson.A{nil, bson.D{}}}
}

// Every caller has required an empty bank in the same update.
func reserveModelResume(ctx context.Context, set bson.M) {
	if id := store.ModelResumeEffectID(ctx); id != "" {
		set[pendingModelEffectsField] = bson.M{"$literal": bson.M{id: true}}
	}
}

// ArmModelEffectIf records the reservation with majority acknowledgement
// before the caller dispatches. A repeated arm must still match the grant,
// and leaves the version untouched if the reservation is already present.
func (s *Store) ArmModelEffectIf(ctx context.Context, id string, authority store.RunExecutionAuthority, effectID string) (bool, error) {
	return s.reserveModelEffectIf(ctx, id, authority, effectID, true)
}

// ReleaseModelEffectIf removes the reservation under the same grant and the
// same acknowledgement: a release that rolled back would refuse a sound resume.
func (s *Store) ReleaseModelEffectIf(ctx context.Context, id string, authority store.RunExecutionAuthority, effectID string) (bool, error) {
	return s.reserveModelEffectIf(ctx, id, authority, effectID, false)
}

func (s *Store) reserveModelEffectIf(ctx context.Context, id string, authority store.RunExecutionAuthority, effectID string, pending bool) (bool, error) {
	if err := store.ValidateModelEffectID(effectID); err != nil {
		return false, err
	}
	if authority.RunID != id || authority.Epoch == "" {
		return false, nil
	}
	// A caller's transaction suppresses the collection write concern.
	// An abort after we return true would erase an authorized dispatch.
	if session := mongo.SessionFromContext(ctx); session != nil && session.TransactionRunning() {
		return false, errors.New("store/mongo: cannot reserve a model effect inside a caller transaction")
	}
	filter := bson.M{"_id": id, "status": store.RunStatusRunning, "execution_epoch": authority.Epoch}
	key := pendingModelEffectsField + "." + effectID
	settled := bson.M{"$eq": bson.A{bson.M{"$ifNull": bson.A{"$" + key, false}}, pending}}
	next := bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$version", 0}}, 1}}
	set := bson.M{
		key:          true,
		"updated_at": bson.M{"$cond": bson.A{settled, "$updated_at", time.Now().UTC()}},
		"version":    bson.M{"$cond": bson.A{settled, "$version", next}},
	}
	if !pending {
		set[key] = "$$REMOVE"
	}
	result, err := s.updateRunMetadataOn(ctx, s.majorityRuns(), id, filter, statusTransitionPipeline(set))
	if err != nil {
		return false, err
	}
	return result.MatchedCount == 1, nil
}

// fenceModelEffect adds the preconditions of a continuation and returns the
// one field to remove in the checkpoint update. No fence means no removal.
func fenceModelEffect(ctx context.Context, id string, cp *store.Checkpoint, filter bson.M) (string, bool) {
	owner, fenced := store.ModelCheckpointOwner(ctx)
	if fenced {
		if owner.RunID != id || owner.Epoch == "" {
			return "", false
		}
		if store.ModelBranchPauseEpoch(ctx) == "" && cp != nil && cp.InteractionID != "" {
			filter["$or"] = bson.A{
				bson.M{"status": store.RunStatusRunning},
				bson.M{"status": store.RunStatusPausedWaitingHuman, "checkpoint.interaction_id": cp.InteractionID},
			}
		} else {
			filter["status"] = store.RunStatusRunning
		}
		filter["execution_epoch"] = owner.Epoch
	}
	a, effectID, ok := store.ModelEffectContinuationFromContext(ctx)
	if !ok {
		return "", true
	}
	if (fenced && owner != a) || cp == nil || cp.NodeID == "" || a.RunID != id || a.Epoch == "" || store.ValidateModelEffectID(effectID) != nil {
		return "", false
	}
	key := pendingModelEffectsField + "." + effectID
	// Only the paused sibling flush retains the interaction alternative.
	if !fenced || cp.Parallel == nil || cp.Parallel.PendingInteractionID != cp.InteractionID {
		filter["status"] = store.RunStatusRunning
	}
	filter["execution_epoch"] = a.Epoch
	filter[key] = true
	return key, true
}
