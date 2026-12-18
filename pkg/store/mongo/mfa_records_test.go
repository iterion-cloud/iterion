package mongo

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfarecords"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// The fixture isolates the real cohort scan, role snapshot, claim swaps,
// backfill and verification passes from individual provenance field rules.
type recordFixture struct {
	visits int
	fail   bool
	before func() error
}

func (f *recordFixture) MigrateAccount(ctx context.Context, dst migrate.Target, id string, at time.Time, role bool) (bool, error) {
	f.visits++
	if f.fail && f.visits == 2 {
		return false, errors.New("interrupted")
	}
	result, err := dst.Mongo.Collection("users").UpdateOne(ctx, bson.M{"_id": id, "recorded": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"recorded": at, "held": role}})
	return err == nil && result.ModifiedCount == 1, err
}
func (*recordFixture) NeedsMigration(ctx context.Context, src migrate.Source, id string) (bool, error) {
	n, err := src.Mongo.Collection("users").CountDocuments(ctx, bson.M{"_id": id, "recorded": bson.M{"$exists": false}})
	return n != 0, err
}
func (*recordFixture) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	return []queue.FleetMember{{Role: queue.FleetRoleServer, Instance: "server", Capabilities: []string{mfarecords.Capability}}}, nil
}

func (f *recordFixture) WatchFleet(ctx context.Context, d time.Duration, check func([]queue.FleetMember) error) error {
	if d != 10*time.Minute {
		return errors.New("wrong skew watch")
	}
	if f.before != nil {
		if err := f.before(); err != nil {
			return err
		}
	}
	members, err := f.FleetMembers(ctx)
	if err != nil {
		return err
	}
	return check(members)
}

func recordsRunner(t *testing.T, db *mongo.Database, f *recordFixture) *migrate.Runner {
	t.Helper()
	handles, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := migrate.NewRegistry(mfarecords.New(f))
	if err != nil {
		t.Fatal(err)
	}
	return &migrate.Runner{Ledger: NewSchemaMigrations(db), Handles: handles.WithFleet(f), Registry: registry, Actor: "test", Capabilities: migrate.NewCapabilities(mfarecords.Capability),
		Now: func() time.Time { return time.Unix(1, 0) }}
}

func recordsFixture(t *testing.T, db *mongo.Database) *migrate.Runner {
	t.Helper()
	_, err := db.Collection("users", options.Collection().SetWriteConcern(writeconcern.Majority())).InsertMany(t.Context(), []any{
		bson.M{"_id": "a", "is_super_admin": true}, bson.M{"_id": "b", "created_at": time.Unix(1, 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return recordsRunner(t, db, &recordFixture{})
}

func TestW401W706W1201RecordsCohortAndOriginalClaimSurviveSignups(t *testing.T) {
	ctx := t.Context()
	db := newMigrationBackend(t).New(t).Handles.Target().Mongo
	r := recordsFixture(t, db)
	steps := []string{mfarecords.StepID}
	reps, err := r.Census(ctx, steps)
	if err != nil || len(reps) != 1 || reps[0].Count != 2 {
		t.Fatalf("first census: %v %v", reps, err)
	}
	e, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil || e.Census.Cutoff.IsZero() {
		t.Fatalf("missing cutoff: %v", err)
	}
	users := db.Collection("users")
	add := func(id string, offset time.Duration) {
		t.Helper()
		if _, err := users.InsertOne(ctx, bson.M{"_id": id, "created_at": e.Census.Cutoff.Add(offset)}); err != nil {
			t.Fatal(err)
		}
	}
	add("c", 0)
	add("d", time.Minute)
	f := &recordFixture{fail: true}
	r = recordsRunner(t, db, f)
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err == nil || f.visits != 2 {
		t.Fatalf("interrupted apply: %v visits %d", err, f.visits)
	}
	first, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil || first.ClaimSnapshot == "" || first.FirstApplyAt().IsZero() || first.FirstApplyAt().Equal(time.Unix(1, 0)) {
		t.Fatalf("first claim not retained: %v", err)
	}
	// A grant after the snapshot must not be grandfathered on resume.
	if _, err := users.UpdateOne(ctx, bson.M{"_id": "b"}, bson.M{"$set": bson.M{"is_super_admin": true}}); err != nil {
		t.Fatal(err)
	}
	add("e", 2*time.Minute)
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{Resume: true}); err != nil {
		t.Fatal(err)
	}
	if n, err := users.CountDocuments(ctx, bson.M{"recorded": first.FirstApplyAt()}); err != nil || n != 5 {
		t.Fatalf("migrated %d accounts: %v", n, err)
	}
	if n, err := users.CountDocuments(ctx, bson.M{"_id": "b", "held": false}); err != nil || n != 1 {
		t.Fatal("late grant entered the role snapshot")
	}
	if _, err := r.Census(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	after, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil || after.ClaimSnapshot != first.ClaimSnapshot || !after.FirstApplyAt().Equal(first.FirstApplyAt()) {
		t.Fatal("second apply moved the first claim")
	}
	if n, err := db.Collection("mfa_role_snapshots").CountDocuments(ctx, bson.D{}); err != nil || n != 1 {
		t.Fatal("resume or re-apply retook the snapshot")
	}
	roles, err := migrate.LoadRoles(ctx, db, after.ClaimSnapshot)
	if err != nil || len(roles) != 1 || !roles["a"] {
		t.Fatalf("wrong original snapshot: %v", err)
	}
	add("f", 3*time.Minute)
	if reports, err := r.Verify(ctx, steps); !errors.Is(err, migrate.ErrNotDone) || reports[0].Count != 1 {
		t.Fatalf("verification missed a young account: %v %v", reports, err)
	}
}

func TestW1202StaleHookCannotPublishItsOwnRoleSnapshot(t *testing.T) {
	ctx := t.Context()
	db := newMigrationBackend(t).New(t).Handles.Target().Mongo
	r := recordsFixture(t, db)
	steps := []string{mfarecords.StepID}
	if _, err := r.Census(ctx, steps); err != nil {
		t.Fatal(err)
	}
	late := &recordFixture{before: func() error {
		if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err != nil {
			return err
		}
		_, err := db.Collection("users").UpdateOne(ctx, bson.M{"_id": "a"}, bson.M{"$set": bson.M{"is_super_admin": false}})
		return err
	}}
	if _, err := recordsRunner(t, db, late).Apply(ctx, steps, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerConflict) {
		t.Fatalf("stale claim: %v", err)
	}
	if n, err := db.Collection("mfa_role_snapshots").CountDocuments(ctx, bson.D{}); err != nil || n != 2 {
		t.Fatal("the losing snapshot was not stored independently")
	}
	e, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil {
		t.Fatal(err)
	}
	roles, err := migrate.LoadRoles(ctx, db, e.ClaimSnapshot)
	if err != nil || !roles["a"] || late.visits != 0 {
		t.Fatal("the losing hook replaced the first snapshot")
	}
}

func TestW701RoleSnapshotMustReachAMajority(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	ctx := t.Context()
	r := recordsFixture(t, db)
	r.Handles.WithLedgerWriteTimeout(3 * time.Second)
	steps := []string{mfarecords.StepID}
	if _, err := r.Census(ctx, steps); err != nil {
		t.Fatal(err)
	}
	stall()
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) {
		t.Fatalf("without majority: %v", err)
	}
	e, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil || e.Apply != nil || e.ClaimSnapshot != "" || e.State != migrate.StateCensused {
		t.Fatal("the failed role snapshot reached the ledger")
	}
	if n, err := db.Collection("mfa_role_snapshots").CountDocuments(ctx, bson.D{}); err != nil || n != 1 {
		t.Fatalf("snapshot did not reach the primary: %v", err)
	}
	restore()
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	e, _, err = r.Ledger.Entry(ctx, steps[0])
	if err != nil {
		t.Fatal(err)
	}
	roles, err := migrate.LoadRoles(ctx, db, e.ClaimSnapshot)
	if err != nil || !roles["a"] {
		t.Fatalf("acknowledged role missing: %v", err)
	}
}
