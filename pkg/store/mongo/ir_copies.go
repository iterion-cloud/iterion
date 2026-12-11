package mongo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// Mongo half of store.IRCopyLedger (ADR-186): one document per offloaded IR
// copy, keyed by its content id. Not tenant-scoped: the reaper and the DLQ
// replay act for the platform, and a content id names its run.
//
// Every write is one conditional single-document operation, which Mongo
// applies atomically: a claim matches only a record still due and
// unclaimed (or stale), a reference only a record still unclaimed, and a
// forget only the claim its claimant made. Reads go to the primary: a
// secondary that has not seen a claim would let a reference through.

const colIRCopies = "ir_copies"

var (
	_ store.IRCopyLedger  = (*Store)(nil)
	_ store.IRCopyObjects = (*Store)(nil)
	_ store.IRCopyAdopter = (*Store)(nil)
)

type irCopyDoc struct {
	ID           string     `bson:"_id"`
	RunID        string     `bson:"run_id"`
	StorageKey   string     `bson:"storage_key"`
	ReferencedAt time.Time  `bson:"referenced_at"`
	ReapingAt    *time.Time `bson:"reaping_at,omitempty"`
}

func (d irCopyDoc) copy() store.IRCopy {
	c := store.IRCopy{ID: d.ID, RunID: d.RunID, StorageKey: d.StorageKey, ReferencedAt: d.ReferencedAt.UTC()}
	if d.ReapingAt != nil {
		c.ReapingAt = d.ReapingAt.UTC()
	}
	return c
}

func irCopyDocOf(c store.IRCopy) irCopyDoc {
	return irCopyDoc{ID: c.ID, RunID: c.RunID, StorageKey: c.StorageKey, ReferencedAt: c.ReferencedAt.UTC()}
}

// irCopies is the ledger collection, read on the primary and written with a
// majority acknowledgement, like the other ledgers: a claim a failover rolls
// back would let a replay re-reference a copy the reaper then deletes.
func (s *Store) irCopies() *mongo.Collection {
	return s.db.Collection(colIRCopies, options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority()))
}

// RecordIRCopy implements store.IRCopyLedger.
func (s *Store) RecordIRCopy(ctx context.Context, c store.IRCopy) error {
	if _, err := s.irCopies().InsertOne(ctx, irCopyDocOf(c)); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("%w: %s", store.ErrIRCopyExists, c.ID)
		}
		return fmt.Errorf("store/mongo: record IR copy %s: %w", c.ID, err)
	}
	return nil
}

// AdoptIRCopy implements store.IRCopyLedger.
func (s *Store) AdoptIRCopy(ctx context.Context, c store.IRCopy) (bool, error) {
	doc := irCopyDocOf(c)
	res, err := s.irCopies().UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$setOnInsert": doc}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return false, nil
		}
		return false, fmt.Errorf("store/mongo: adopt IR copy %s: %w", c.ID, err)
	}
	return res.UpsertedCount == 1, nil
}

// ReferenceIRCopy implements store.IRCopyLedger.
func (s *Store) ReferenceIRCopy(ctx context.Context, id string, at time.Time) (store.IRCopyReference, error) {
	coll := s.irCopies()
	res, err := coll.UpdateOne(ctx,
		bson.M{"_id": id, "reaping_at": bson.M{"$exists": false}},
		bson.M{"$max": bson.M{"referenced_at": at.UTC()}})
	if err != nil {
		return store.IRCopyUnknown, fmt.Errorf("store/mongo: reference IR copy %s: %w", id, err)
	}
	if res.MatchedCount == 1 {
		return store.IRCopyReferenced, nil
	}
	err = coll.FindOne(ctx, bson.M{"_id": id}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		return store.IRCopyUnknown, nil
	case err != nil:
		return store.IRCopyUnknown, fmt.Errorf("store/mongo: read IR copy %s: %w", id, err)
	}
	return store.IRCopyClaimed, nil
}

// ClaimDueIRCopies implements store.IRCopyLedger: one conditional
// FindOneAndUpdate per claim, oldest first.
func (s *Store) ClaimDueIRCopies(ctx context.Context, dueBefore, staleClaimBefore, now time.Time, limit int) ([]store.IRCopy, error) {
	coll := s.irCopies()
	// The unclaimed first, then the stale claims: records that fail on every
	// pass (their claims go stale and come back) never sit in front of the
	// ones that can be reclaimed.
	filters := []bson.M{
		{"referenced_at": bson.M{"$lt": dueBefore.UTC()}, "reaping_at": bson.M{"$exists": false}},
		{"referenced_at": bson.M{"$lt": dueBefore.UTC()}, "reaping_at": bson.M{"$lt": staleClaimBefore.UTC()}},
	}
	opts := options.FindOneAndUpdate().
		SetSort(bson.D{{Key: "referenced_at", Value: 1}, {Key: "_id", Value: 1}}).
		SetReturnDocument(options.After)
	var out []store.IRCopy
	for _, filter := range filters {
		for limit <= 0 || len(out) < limit {
			var doc irCopyDoc
			err := coll.FindOneAndUpdate(ctx, filter, bson.M{"$set": bson.M{"reaping_at": now.UTC()}}, opts).Decode(&doc)
			if errors.Is(err, mongo.ErrNoDocuments) {
				break
			}
			if err != nil {
				return out, fmt.Errorf("store/mongo: claim due IR copies: %w", err)
			}
			out = append(out, doc.copy())
		}
	}
	return out, nil
}

// ForgetIRCopy implements store.IRCopyLedger.
func (s *Store) ForgetIRCopy(ctx context.Context, id string, claimedAt time.Time) error {
	if _, err := s.irCopies().DeleteOne(ctx, bson.M{"_id": id, "reaping_at": claimedAt.UTC()}); err != nil {
		return fmt.Errorf("store/mongo: forget IR copy %s: %w", id, err)
	}
	return nil
}

// AdoptIRCopies implements store.IRCopyAdopter: it lists one page of the IR
// key space and records every IR copy the ledger does not hold, referenced
// at its object's LastModified — the copies written before the ledger
// existed. An object listed without a modification time is referenced now:
// a missing date never makes a copy due at once.
func (s *Store) AdoptIRCopies(ctx context.Context, after string, limit int) (store.IRCopyAdoption, error) {
	var out store.IRCopyAdoption
	lister, ok := s.blob.(blob.IRBlobLister)
	if !ok {
		return out, fmt.Errorf("store/mongo: the blob backend cannot list the IR key space")
	}
	// last is the last key fully handled: the page resumes after it, and a
	// failure resumes on the key that failed.
	listed, last := 0, after
	err := lister.ListIRBlobs(ctx, after, func(key string, lastModified time.Time) error {
		if limit > 0 && listed >= limit {
			out.Next = last
			return blob.ErrStopListing
		}
		listed++
		id, ok := store.IRCopyIDOfKey(key)
		if !ok || key != "ir/"+id+".json" {
			last = key
			return nil
		}
		out.Seen++
		at := lastModified.UTC().Truncate(time.Millisecond)
		if lastModified.IsZero() {
			at = time.Now().UTC().Truncate(time.Millisecond)
		}
		runID, _ := store.IRContentRunID(id)
		adopted, err := s.AdoptIRCopy(ctx, store.IRCopy{ID: id, RunID: runID, StorageKey: key, ReferencedAt: at})
		if err != nil {
			return err
		}
		if adopted {
			out.Adopted++
		}
		last = key
		return nil
	})
	if err != nil {
		out.Next = last
	}
	return out, err
}

// DeleteIRCopyObject implements store.IRCopyObjects: the one object the
// record names, once the record proves the key is that content id's own.
func (s *Store) DeleteIRCopyObject(ctx context.Context, c store.IRCopy) error {
	if err := store.CheckIRCopyKey(c); err != nil {
		return err
	}
	if err := s.blob.DeleteIRBlobKey(ctx, c.StorageKey); err != nil {
		return fmt.Errorf("store/mongo: delete IR copy %s: %w", c.ID, err)
	}
	return nil
}
