package mongo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/migrate/preflight"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// drainedQueue is a drained broker as the drain reader reports it: the
// shared pair present and empty.
type drainedQueue struct{}

func (drainedQueue) QueueStreams(context.Context) ([]migrate.QueueStream, []string, error) {
	return []migrate.QueueStream{{Name: "ITERION_RUNS", LastSeq: 12}, {Name: "ITERION_RUNS_DLQ", DeadLetter: true, LastSeq: 2}}, nil, nil
}

// emptyBucket is a bucket that holds nothing under any root, as the S3
// client lists it (migrate.BucketReader): what these tests vouch for is the
// database, and pkg/migrate/steps/exactbirths lists a real bucket.
type emptyBucket struct{}

func (emptyBucket) Bucket() string { return "s3://exact-births-census" }
func (emptyBucket) ListPrefix(context.Context, string, int) ([]string, bool, error) {
	return nil, false, nil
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
	h.WithQueue(drainedQueue{}).WithBucket(emptyBucket{})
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
	h.WithFleet(&migratetest.FleetScript{}).WithQueue(drainedQueue{}).WithBucket(emptyBucket{})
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

// offenderNames lists a census refusal's offenders as kind:name:detail.
func offenderNames(nd *exactbirths.NotDrainedError) []string {
	var out []string
	for _, o := range nd.Offenders {
		out = append(out, string(o.Kind)+":"+o.Name+":"+o.Detail)
	}
	return out
}

// rewriteRunDocument replaces the stored document of run id with its own
// elements, each copied byte for byte, followed by extra: the way a key is
// repeated, which no update operator writes.
func rewriteRunDocument(ctx context.Context, t *testing.T, s *Store, id string, extra bson.D) {
	t.Helper()
	raw, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatalf("read run %s: %v", id, err)
	}
	elems, err := raw.Elements()
	if err != nil {
		t.Fatalf("run %s: list its elements: %v", id, err)
	}
	doc := make(bson.D, 0, len(elems)+len(extra))
	for _, e := range elems {
		doc = append(doc, bson.E{Key: e.Key(), Value: e.Value()})
	}
	doc = append(doc, extra...)
	if _, err := s.runs.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
		t.Fatalf("rewrite run %s: delete: %v", id, err)
	}
	if _, err := s.runs.InsertOne(ctx, doc); err != nil {
		t.Fatalf("rewrite run %s: insert: %v", id, err)
	}
}

// The exact-births census reads a run's status and deletion mark as LoadRun
// does: the whole document as stored, through the driver's struct decode,
// where a key in another ASCII case names the same field, the last entry of
// a repeated key wins, and a deletion mark of null or undefined is no mark.
// Every run LoadRun serves in a status the cut strands refuses the census,
// named; a run it reads as deleted or ended passes.
func TestExactBirthsCensusJudgesARunDocumentAsLoadRunDoes(t *testing.T) {
	s := newCensusStore(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	wctx := store.WithIdentity(ctx, "team-a", "u1")
	when := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	runs := []struct {
		id     string
		status store.RunStatus
		// set is written by $set; extra is appended to the stored document.
		set, extra bson.D
	}{
		{id: "d-cased", status: store.RunStatusRunning, set: bson.D{{Key: "Deleted_At", Value: when}}},
		{id: "d-deleted", status: store.RunStatusRunning, extra: bson.D{{Key: "deleted_at", Value: nil}, {Key: "deleted_at", Value: when}}},
		{id: "d-null", status: store.RunStatusRunning, set: bson.D{{Key: "deleted_at", Value: nil}}},
		{id: "d-served", status: store.RunStatusPausedWaitingHuman, extra: bson.D{{Key: "deleted_at", Value: when}, {Key: "deleted_at", Value: nil}}},
		{id: "d-undefined", status: store.RunStatusFailedResumable, set: bson.D{{Key: "deleted_at", Value: bson.Undefined{}}}},
		{id: "s-cased", status: store.RunStatusFinished, set: bson.D{{Key: "Status", Value: string(store.RunStatusRunning)}}},
		{id: "s-ended", status: store.RunStatusRunning, extra: bson.D{{Key: "status", Value: string(store.RunStatusFinished)}}},
		{id: "s-repeated", status: store.RunStatusFinished, extra: bson.D{{Key: "status", Value: string(store.RunStatusRunning)}}},
	}
	for _, r := range runs {
		if _, err := s.CreateRun(wctx, r.id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(wctx, r.id, r.status, ""); err != nil {
			t.Fatal(err)
		}
		if len(r.set) > 0 {
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": r.id}, bson.M{"$set": r.set}); err != nil {
				t.Fatalf("set %v on run %s: %v", r.set, r.id, err)
			}
		}
		if len(r.extra) > 0 {
			rewriteRunDocument(ctx, t, s, r.id, r.extra)
		}
	}
	want := []string{"run:d-null:running", "run:d-served:paused_waiting_human", "run:d-undefined:failed_resumable", "run:s-cased:running", "run:s-repeated:running"}
	var served []string
	for _, r := range runs {
		got, err := s.LoadRun(wctx, r.id)
		switch {
		case errors.Is(err, store.ErrRunDeleted):
		case err != nil:
			t.Fatalf("setup: LoadRun(%s): %v", r.id, err)
		case preflight.HeldAtExactBirths(got.Status):
			served = append(served, "run:"+r.id+":"+string(got.Status))
		}
	}
	if !slices.Equal(served, want) {
		t.Fatalf("setup: LoadRun serves %v in a status the cut strands, want %v", served, want)
	}

	h, err := migrate.ForMongo(s.db)
	if err != nil {
		t.Fatal(err)
	}
	h.WithQueue(drainedQueue{}).WithBucket(emptyBucket{})
	_, err = exactbirths.Step{}.Census(ctx, h.Source())
	var nd *exactbirths.NotDrainedError
	if !errors.As(err, &nd) {
		t.Fatalf("census over the runs LoadRun serves live: %v, want ErrNotDrained naming %v", err, want)
	}
	if got := offenderNames(nd); !slices.Equal(got, want) {
		t.Fatalf("census offenders = %v, want the runs LoadRun serves in a status the cut strands, %v", got, want)
	}
}

// The exact-births census parses each run document's data header whole, as
// LoadRun does: a document whose header LoadRun refuses, a format_version or
// data_protocol key in another case, refuses the census with the run named.
func TestExactBirthsCensusRefusesARunDocumentWhoseHeaderLoadRunRefuses(t *testing.T) {
	s := newCensusStore(t)
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	wctx := store.WithIdentity(ctx, "team-a", "u1")
	h, err := migrate.ForMongo(s.db)
	if err != nil {
		t.Fatal(err)
	}
	h.WithQueue(drainedQueue{}).WithBucket(emptyBucket{})
	step := exactbirths.Step{}
	for _, c := range []struct {
		id  string
		set bson.D
	}{
		{"h-format", bson.D{{Key: "Format_Version", Value: int32(2)}}},
		{"h-protocol", bson.D{{Key: "Data_Protocol", Value: int32(1)}}},
	} {
		if _, err := s.CreateRun(wctx, c.id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(wctx, c.id, store.RunStatusFinished, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := step.Census(ctx, h.Source()); err != nil {
			t.Fatalf("setup: census over the finished run %s alone: %v, want it to pass", c.id, err)
		}
		if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": c.id}, bson.M{"$set": c.set}); err != nil {
			t.Fatalf("set %v on run %s: %v", c.set, c.id, err)
		}
		if _, err := s.LoadRun(wctx, c.id); !errors.Is(err, store.ErrRunMetadataUndecodable) {
			t.Fatalf("setup: LoadRun(%s) = %v, want ErrRunMetadataUndecodable", c.id, err)
		}
		_, err := step.Census(ctx, h.Source())
		if err == nil || errors.Is(err, exactbirths.ErrNotDrained) || !strings.Contains(err.Error(), c.id) || !strings.Contains(err.Error(), "read its data header") {
			t.Fatalf("census over run %s, whose header LoadRun refuses: %v, want a refusal naming the run and its data header", c.id, err)
		}
		if _, err := s.runs.DeleteOne(ctx, bson.M{"_id": c.id}); err != nil {
			t.Fatal(err)
		}
	}
}
