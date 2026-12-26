package mongo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// drainedQueue is a drained broker as the drain reader reports it: the
// shared pair present and empty.
type drainedQueue struct{}

func (drainedQueue) QueueStreams(context.Context) ([]migrate.QueueStream, []string, error) {
	return []migrate.QueueStream{{Name: "ITERION_RUNS", LastSeq: 12}, {Name: "ITERION_RUNS_DLQ", DeadLetter: true, LastSeq: 2}}, nil, nil
}

// The exact-births census counts every incarnation run-data collection this
// store names, by the store's own constants: one document in each is named,
// with its count, and none reads as a collection the census does not know.
// The store's schema creates the collections it indexes, so a collection it
// adds under the prefix without the census learning it refuses here too.
func TestExactBirthsCensusCountsEveryIncarnationCollectionTheStoreNames(t *testing.T) {
	s := newCensusStore(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	colls := []string{colIncarnationEvents, colIncarnationLogs, colIncarnationSeq, colIncarnationPlans, colIncarnationNotes, colIncarnationUserMessages}
	for _, c := range colls {
		if _, err := s.db.Collection(c).InsertOne(ctx, bson.D{{Key: "_id", Value: "exact-births-probe"}}); err != nil {
			t.Fatalf("insert into %s: %v", c, err)
		}
	}
	h, err := migrate.ForMongo(s.db)
	if err != nil {
		t.Fatal(err)
	}
	h.WithQueue(drainedQueue{})
	_, err = exactbirths.Step{}.Census(ctx, h.Source())
	var nd *exactbirths.NotDrainedError
	if !errors.As(err, &nd) {
		t.Fatalf("census over a document in each incarnation collection: %v, want ErrNotDrained", err)
	}
	var got []string
	for _, o := range nd.Offenders {
		got = append(got, string(o.Kind)+":"+o.Name+":"+o.Detail)
	}
	want := make([]string, 0, len(colls))
	for _, c := range colls {
		want = append(want, "run-data:"+c+":1 document(s)")
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("offenders = %v, want %v", got, want)
	}
}

// The exact-births census reads the runs the Mongo store itself wrote,
// through the fields it writes them in: the live runs the cut strands refuse
// it, named, the cancelled and the deleted ones do not; once they end, the
// census passes, the apply records the claim under the token, a second apply
// is a recorded no-op, and no record of the store moved.
func TestExactBirthsCensusReadsTheRunsTheMongoStoreWrote(t *testing.T) {
	s := newCensusStore(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	// The store's writes are tenant-scoped; the census reads the database raw.
	wctx := store.WithIdentity(ctx, "team-a", "u1")
	for _, r := range []struct {
		id     string
		status store.RunStatus
	}{
		{"r1-running", store.RunStatusRunning},
		{"r2-operator", store.RunStatusPausedOperator},
		{"r3-resumable", store.RunStatusFailedResumable},
		{"r4-finished", store.RunStatusFinished},
		{"r5-cancelled", store.RunStatusCancelled},
		{"r6-deleted", store.RunStatusRunning},
	} {
		if _, err := s.CreateRun(wctx, r.id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(wctx, r.id, r.status, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpdateRunStatus(wctx, "r6-deleted", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(wctx, "r6-deleted"); err != nil {
		t.Fatal(err)
	}
	h, err := migrate.ForMongo(s.db)
	if err != nil {
		t.Fatal(err)
	}
	h.WithFleet(&migratetest.FleetScript{}).WithQueue(drainedQueue{})
	reg, err := migrate.NewRegistry(exactbirths.Step{})
	if err != nil {
		t.Fatal(err)
	}
	r := &migrate.Runner{Registry: reg, Ledger: NewSchemaMigrations(s.db), Handles: h,
		Capabilities: migrate.NewCapabilities(store.ExactBirthsToken), Actor: "exact-births-mongo-test"}
	ids := []string{exactbirths.StepID}

	_, err = r.Census(ctx, ids)
	var nd *exactbirths.NotDrainedError
	if !errors.As(err, &nd) {
		t.Fatalf("census over the live runs: %v, want ErrNotDrained", err)
	}
	var got []string
	for _, o := range nd.Offenders {
		got = append(got, string(o.Kind)+":"+o.Name+":"+o.Detail)
	}
	if want := []string{"run:r1-running:running", "run:r2-operator:paused_operator", "run:r3-resumable:failed_resumable"}; !slices.Equal(got, want) {
		t.Fatalf("offenders = %v, want %v", got, want)
	}

	for _, id := range []string{"r1-running", "r2-operator", "r3-resumable"} {
		if err := s.UpdateRunStatus(wctx, id, store.RunStatusFinished, ""); err != nil {
			t.Fatal(err)
		}
	}
	reps, err := r.Census(ctx, ids)
	if err != nil || reps[0].Count != 0 || !strings.Contains(strings.Join(reps[0].Notes, "\n"), "1 cancelled run(s) pass") {
		t.Fatalf("census once the runs ended: %+v, %v; want it to pass at 0, the cancelled run noted", reps, err)
	}
	before := withCensusSnapshot(migratetest.Env{Handles: h}).Snapshot(t)
	if reps, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("apply: %+v, %v; want applied", reps, err)
	}
	e, ok, err := r.Ledger.Entry(ctx, exactbirths.StepID)
	if err != nil || !ok || e.State != migrate.StateApplied || e.Apply == nil || !slices.Equal(e.Apply.Capabilities, []string{store.ExactBirthsToken}) {
		t.Fatalf("entry after the apply = %+v (%v, %v), want applied under the token", e, ok, err)
	}
	if reps, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || reps[0].Outcome != migrate.OutcomeNoop {
		t.Fatalf("second apply: %+v, %v; want a recorded noop", reps, err)
	}
	after := withCensusSnapshot(migratetest.Env{Handles: h}).Snapshot(t)
	if strip := func(snap string) string {
		lines := strings.Split(snap, "\n")
		return strings.Join(slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, "schema_migration") }), "\n")
	}; strip(after) != strip(before) {
		t.Fatalf("the apply moved a record of the store:\nbefore %s\n after %s", before, after)
	}
}
