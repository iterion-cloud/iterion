// Package mfarecords implements the explicit provenance backfill and
// first-claim role snapshot of ADR-191 §2 and §9.
package mfarecords

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

const (
	StepID          = mfa.RecordsStep
	Capability      = "mfa-records-v1"
	usersCollection = "users"
)

// Backfill is shared with the lazy migration on a serving pod. The
// snapshot is a fallback only for an unannotated platform role.
type Backfill interface {
	MigrateAccount(ctx context.Context, dst migrate.Target, id string, claimTime time.Time, hadPlatformRole bool) (bool, error)
	NeedsMigration(ctx context.Context, src migrate.Source, id string) (bool, error)
}

// Step counts a stable population, including already migrated accounts.
// Apply and Verify cover the entire store, including younger accounts.
type Step struct{ backfill Backfill }

func New(backfill Backfill) *Step { return &Step{backfill: backfill} }

func (*Step) ID() string      { return StepID }
func (*Step) Summary() string { return "record account credential, grant and session provenance" }
func (*Step) Requirements() migrate.Requirements {
	return migrate.Requirements{Capabilities: []string{Capability}, ExplicitOnly: true, StableCohort: true, FleetGuard: true}
}
func (*Step) AppliesTo(b migrate.Backend) (bool, string) {
	if b == migrate.BackendMongo {
		return true, ""
	}
	return false, "only the cloud store holds accounts"
}

func (s *Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if src.Mongo == nil {
		return migrate.Census{}, errors.New("mfarecords: no account store")
	}
	now, err := src.Mongo.Now(ctx)
	if err != nil {
		return migrate.Census{}, err
	}
	return s.CensusAsOf(ctx, src, now.Add(-migrate.ClockSkew))
}

func (*Step) CensusAsOf(ctx context.Context, src migrate.Source, cutoff time.Time) (migrate.Census, error) {
	return cohort(ctx, src.Mongo.Collection(usersCollection), cutoff)
}

// PreApply runs after the compatible fleet watch. A later census or
// resume cannot retake a snapshot, even after an interrupted apply.
func (s *Step) PreApply(ctx context.Context, dst migrate.Target) (string, error) {
	if s.backfill == nil {
		return "", errors.New("mfarecords: no provenance backfill")
	}
	if !dst.Claim.FirstApplyAt().IsZero() || dst.Claim.Apply != nil {
		if dst.Claim.ClaimSnapshot == "" || dst.Claim.FirstApplyAt().IsZero() {
			return "", errors.New("mfarecords: previous claim has no snapshot or timestamp")
		}
		return dst.Claim.ClaimSnapshot, nil
	}
	if dst.Claim.ClaimSnapshot != "" {
		return "", errors.New("mfarecords: snapshot without an apply claim")
	}
	var holders []string
	if dst.Backend == migrate.BackendMongo {
		users := dst.Mongo.Collection(usersCollection, options.Collection().
			SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Snapshot()))
		if err := eachID(ctx, users, bson.M{"is_super_admin": true}, func(id string) error {
			holders = append(holders, id)
			return nil
		}); err != nil {
			return "", fmt.Errorf("mfarecords: snapshot platform roles: %w", err)
		}
	}
	return migrate.SaveRoles(ctx, dst, holders)
}

func (s *Step) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	return s.ApplyAsOf(ctx, dst, expected, time.Time{})
}

func (s *Step) ApplyAsOf(ctx context.Context, dst migrate.Target, expected int64, cutoff time.Time) (int64, error) {
	at := dst.Claim.FirstApplyAt()
	if dst.Mongo == nil || dst.Claim.Apply == nil || at.IsZero() || dst.Claim.Apply.ClaimAcknowledgedAt.IsZero() || s.backfill == nil {
		return 0, errors.New("mfarecords: apply needs the account store, an acknowledged claim and a backfill")
	}
	users := dst.Mongo.Collection(usersCollection, options.Collection().SetReadPreference(readpref.Primary()))
	live, err := cohort(ctx, users, cutoff)
	if err != nil {
		return 0, err
	}
	if live.Count != expected {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: live.Count}
	}
	if live.Fingerprint != dst.Claim.Apply.Fingerprint {
		return 0, fmt.Errorf("mfarecords: %w", migrate.ErrSnapshotMoved)
	}
	roles, err := migrate.LoadRoles(ctx, dst.Mongo, dst.Claim.ClaimSnapshot)
	if err != nil {
		return 0, err
	}
	var n int64
	err = eachID(ctx, users, bson.D{}, func(id string) error {
		changed, err := s.backfill.MigrateAccount(ctx, dst, id, at, roles[id])
		if changed {
			n++
		}
		return err
	})
	return n, err
}

func (s *Step) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	if src.Mongo == nil || s.backfill == nil {
		return 0, errors.New("mfarecords: verify needs the account store and a backfill")
	}
	var n int64
	err := eachID(ctx, src.Mongo.Collection(usersCollection), bson.D{}, func(id string) error {
		missing, err := s.backfill.NeedsMigration(ctx, src, id)
		if missing {
			n++
		}
		return err
	})
	return n, err
}

type accountReader interface {
	Find(context.Context, any, ...options.Lister[options.FindOptions]) (*mongo.Cursor, error)
}

func cohort(ctx context.Context, users accountReader, cutoff time.Time) (migrate.Census, error) {
	filter := bson.D{}
	if !cutoff.IsZero() {
		filter = append(filter, bson.E{Key: "$or", Value: bson.A{
			bson.M{"created_at": bson.M{"$lt": cutoff}},
			bson.M{"created_at": bson.M{"$exists": false}},
		}})
	}
	fp := migrate.NewFingerprint(StepID)
	var n int64
	err := eachID(ctx, users, filter, func(id string) error {
		fp.Add(id)
		n++
		return nil
	})
	return migrate.Census{Fingerprint: fp.Sum(), Count: n, Cutoff: cutoff}, err
}

func eachID(ctx context.Context, users accountReader, filter any, visit func(string) error) error {
	cur, err := users.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return fmt.Errorf("mfarecords: list accounts: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		var row struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&row); err != nil {
			return fmt.Errorf("mfarecords: decode account id: %w", err)
		}
		if err := visit(row.ID); err != nil {
			return fmt.Errorf("mfarecords: account %s: %w", row.ID, err)
		}
	}
	return cur.Err()
}
