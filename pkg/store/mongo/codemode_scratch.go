package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The field is deliberately absent from store.Run. SaveRun preserves it
// from the live document without decoding it, and the version bump protects
// older savers that carry the field via unknown-field preservation. The
// whole bank is BSON binary: neither its keys nor its JSON enter BSON syntax.
const codemodeScratchField = "codemode_scratch"

var _ store.CodemodeScratchStore = (*Store)(nil)

// readCodemodeScratch reads the scratch bank of runID with the record's
// schema version and deletion mark, judged as LoadRun judges them
// (runRecordRefusal), and the deletion clause of a write decided on this read
// (runDeletionClause).
func (s *Store) readCodemodeScratch(ctx context.Context, runID string) ([]byte, *store.Run, bson.M, error) {
	// A secondary can return a stale missing/deleted/over-quota result
	// without ever entering the CAS retry loop.
	runs := s.runs.Clone(options.Collection().SetReadPreference(readpref.Primary()))
	projection := runFormatMetadataProjection()
	projection[codemodeScratchField] = 1
	parent, raw, err := readRunMetadataProjection(ctx, runs, runID, false, false, true, projection)
	if err != nil {
		return nil, nil, nil, err
	}
	if parent == nil {
		return nil, nil, nil, store.ErrRunNotFound
	}
	if err := runRecordRefusal(runID, parent); err != nil {
		return nil, nil, nil, err
	}
	deletion, err := runDeletionClauseOf(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	v := raw.Lookup(codemodeScratchField)
	if v.Type == 0 {
		return nil, parent, deletion, nil
	}
	subtype, data, ok := v.BinaryOK()
	if !ok || subtype != 0 || len(data) == 0 {
		return nil, nil, nil, errors.New("store/mongo: invalid persisted codemode scratch bank")
	}
	return data, parent, deletion, nil
}

func (s *Store) PutCodemodeScratch(ctx context.Context, runID, key string, value json.RawMessage, limits store.CodemodeScratchLimits) error {
	put, err := store.PrepareCodemodeScratchPut(key, value, limits)
	if err != nil {
		return err
	}
	if err := store.SanitizePathComponent("run ID", runID); err != nil {
		return err
	}
	for {
		data, parent, deletion, err := s.readCodemodeScratch(ctx, runID)
		if err != nil {
			return err
		}
		next, err := put.Apply(data)
		if err != nil {
			return err
		}
		observation, err := store.CaptureRunObservation(store.RunDataHeader{
			RunID: parent.ID, Format: store.ValueFormat(parent.FormatVersion), Protocol: parent.DataProtocol, BirthID: parent.BirthID,
		}, parent.TenantID, true)
		if err != nil {
			return err
		}
		ctx, err = store.BindRunObservation(ctx, observation)
		if err != nil {
			return err
		}
		format, err := store.CaptureRunValueFormat(parent)
		if err != nil {
			return err
		}
		guard := runMetadataFormat{original: format, bound: true, birth: parent.BirthID, deletion: deletion}
		filter := guard.filter(ctx, correctionVersionFilter(parent.CASVersion))
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := s.runs.UpdateOne(ctx, filter, versionRunUpdate(bson.M{"$set": bson.M{codemodeScratchField: next}}))
		if err != nil {
			return fmt.Errorf("store/mongo: persist codemode scratch bank: %w", err)
		}
		if result.MatchedCount != 0 {
			return nil
		}
		// A concurrent update or tombstone won; recheck before any retry.
	}
}

func (s *Store) LoadCodemodeScratch(ctx context.Context, runID, key string) (json.RawMessage, bool, error) {
	if err := store.ValidateCodemodeScratchKey(key); err != nil {
		return nil, false, err
	}
	if err := store.SanitizePathComponent("run ID", runID); err != nil {
		return nil, false, err
	}
	data, _, _, err := s.readCodemodeScratch(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	return store.LoadCodemodeScratchValue(data, key)
}
