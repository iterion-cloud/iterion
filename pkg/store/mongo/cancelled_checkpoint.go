package mongo

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var _ store.CancelledCheckpointStore = (*Store)(nil)

// HandOverCancelledCheckpoint judges the run and writes it in one filtered
// update — see store.CancelledCheckpointStore.
func (s *Store) HandOverCancelledCheckpoint(ctx context.Context, owner store.RunExecutionAuthority, cp *store.Checkpoint, owed map[string]string) (bool, error) {
	format, err := s.valueWriteFormat(ctx, owner.RunID)
	if err != nil {
		return false, err
	}
	unset := bson.M{"execution_grant_epoch": ""}
	var update any
	switch {
	case cp != nil:
		// Neither status carries a pause pointer (store.CarriesPausePointer).
		stopped := *cp
		stopped.ReplayOwed = owed
		_, consumed, err := checkpointValueDocuments(ctx, format, &stopped)
		if err != nil {
			return false, err
		}
		update = bson.M{"$set": bson.M{"checkpoint": consumed}, "$unset": unset}
	case len(owed) != 0:
		// A dotted write would give a checkpoint to a run that has none.
		update = mongo.Pipeline{
			{{Key: "$set", Value: bson.M{"checkpoint": bson.M{"$cond": bson.A{
				bson.M{"$eq": bson.A{bson.M{"$type": "$checkpoint"}, "object"}},
				bson.M{"$mergeObjects": bson.A{"$checkpoint", bson.M{"replay_owed": bson.M{"$literal": owed}}}},
				"$checkpoint",
			}}}}},
			{{Key: "$unset", Value: "execution_grant_epoch"}},
		}
	default:
		unset["checkpoint.replay_owed"] = ""
		update = bson.M{"$unset": unset}
	}
	if len(owed) == 0 {
		unset["cancelled_active_execution"] = ""
	}
	var stopped bson.A
	for _, status := range store.AllRunStatuses {
		if status.IsTerminalResumable() {
			stopped = append(stopped, status)
		}
	}
	filter := notDeleted(withTenantFilter(ctx, bson.M{
		"_id":                        owner.RunID,
		"status":                     bson.M{"$in": stopped},
		"cancelled_active_execution": true,
		"execution_grant_epoch":      owner.Epoch,
		"resume_requires_explicit":   bson.M{"$ne": true},
		"$and":                       bson.A{valueFormatPredicate(format)},
	}))
	result, err := s.updateRunMetadata(ctx, owner.RunID, filter, versionRunUpdate(update))
	if err != nil {
		return false, fmt.Errorf("store/mongo: hand over the checkpoint of cancelled run %s: %w", owner.RunID, err)
	}
	return result.MatchedCount == 1, nil
}
