package mongo

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	drivermongo "go.mongodb.org/mongo-driver/v2/mongo"
)

// TestMongoLaunchBirthInsertsTheSealedBytes: the seal writes nothing; the
// insert, in the store's own transaction, stores exactly the sealed bytes;
// a reload is the launch with what the store minted; a second insert of the
// same birth is refused, never a second run.
func TestMongoLaunchBirthInsertsTheSealedBytes(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "born", WorkflowName: "wf", BotID: "bot", Inputs: map[string]any{"pr_url": "https://example.test/pr/1", "n": int64(9007199254740993)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RecordSubmissionAttempt(); err != nil {
		t.Fatal(err)
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": "born"}); err != nil || n != 0 {
		t.Fatalf("the seal wrote: %d documents, %v", n, err)
	}
	if err := birth.Insert(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := s.runs.FindOne(ctx, bson.M{"_id": "born"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, birth.Encoding()) {
		t.Fatalf("the stored document differs from the sealed encoding:\n%s\n%s", stored, bson.Raw(birth.Encoding()))
	}
	r, err := s.LoadRun(ctx, "born")
	if err != nil {
		t.Fatal(err)
	}
	if r.BirthID != birth.BirthID() || r.ExecutionEpoch == "" || r.CASVersion != 1 || r.SchemaVersion != SchemaVersion || r.Status != store.RunStatusQueued || r.QueuedAt == nil || r.SubmissionAttemptAt == nil || !r.QueuedAt.Equal(*r.SubmissionAttemptAt) || r.TenantID != "format-tenant" || r.OwnerID != "tester" || r.BotID != "bot" {
		t.Fatalf("reloaded birth = %+v", r)
	}
	if prs, err := s.ListRunsForPR(ctx, "https://example.test/pr/1"); err != nil || len(prs) != 1 {
		t.Fatalf("the PR projection of the sealed document: %v %v", prs, err)
	}
	if err := birth.Insert(ctx); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second insert of the same birth: %v, want already exists", err)
	}
}

// TestMongoParkedLaunchBirthArmsItsRetryInTheInsert: a parked preimage is
// born failed_resumable with its park's retry armed by the one insert, as
// SaveParkedLaunchRun arms the same launch (the arming they share,
// retryArmingSet); every field the seal encoded is stored as sealed.
func TestMongoParkedLaunchBirthArmsItsRetryInTheInsert(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	retryAfter := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked: no slot", Reason: store.RetryReasonCredSlot, RetryAfter: retryAfter, Charge: true, MaxAttempts: 3}
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "parked", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Admit(ctx, store.RunLaunchAdmission{CredStamp: &store.RunCredStamp{Fingerprints: []string{"fp-1"}}, Park: &park}); err != nil {
		t.Fatal(err)
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := birth.Insert(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := s.runs.FindOne(ctx, bson.M{"_id": "parked"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	var born bson.M
	if err := bson.Unmarshal(stored, &born); err != nil {
		t.Fatal(err)
	}
	var sealed bson.M
	if err := bson.Unmarshal(birth.Encoding(), &sealed); err != nil {
		t.Fatal(err)
	}
	armedFields := map[string]bool{retryStateField: true, "continuation_state": true}
	for k, v := range sealed {
		if armedFields[k] {
			continue
		}
		if got, ok := born[k]; !ok || !reflect.DeepEqual(got, v) {
			t.Errorf("sealed field %s = %v, stored %v", k, v, got)
		}
	}
	if born["status"] != string(store.RunStatusFailedResumable) || born["failure_code"] != string(store.FailureCredSlotWait) || born["error"] != "parked: no slot" || born["continuation_state"] != string(store.ContinuationRetryArmed) {
		t.Fatalf("parked birth = %v", born)
	}

	// The same launch saved parked through SaveParkedLaunchRun: its arming
	// is the reference.
	queuedAt := time.Now().UTC()
	ref := &store.Run{ID: "parked-ref", WorkflowName: "wf", Status: store.RunStatusFailedResumable, FailureCode: store.FailureCredSlotWait, Error: "parked: no slot", QueuedAt: &queuedAt, CredFingerprints: []string{"fp-1"}}
	if err := s.SaveParkedLaunchRun(ctx, ref, store.CapacityPark{From: store.RunStatusQueued, ExactQueuedAt: queuedAt, Code: park.Code, Error: park.Error, Reason: park.Reason, RetryAfter: park.RetryAfter, Charge: park.Charge, MaxAttempts: park.MaxAttempts}); err != nil {
		t.Fatal(err)
	}
	type arming struct {
		Retry        bson.M `bson:"retry_state"`
		Continuation string `bson:"continuation_state"`
		Code         string `bson:"failure_code"`
	}
	var got, want arming
	if err := s.runs.FindOne(ctx, bson.M{"_id": "parked"}).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if err := s.runs.FindOne(ctx, bson.M{"_id": "parked-ref"}).Decode(&want); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Retry["scheduled_at"]; !ok {
		t.Fatalf("the parked birth's retry has no scheduled_at: %v", got.Retry)
	}
	delete(got.Retry, "scheduled_at")
	delete(want.Retry, "scheduled_at")
	if !reflect.DeepEqual(got.Retry, want.Retry) || got.Continuation != want.Continuation || got.Code != want.Code {
		t.Fatalf("the parked birth's arming %+v differs from SaveParkedLaunchRun's %+v", got, want)
	}
}

// TestMongoLaunchBirthRefusesAnIncumbent: a birth whose run ID a run already
// holds is refused by its insert, never adopted.
func TestMongoLaunchBirthRefusesAnIncumbent(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if _, err := s.CreateRun(ctx, "taken", "wf", nil); err != nil {
		t.Fatal(err)
	}
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "taken", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchBirth(ctx, s, p); err == nil || errors.Is(err, store.ErrRunLaunchPreimage) {
		t.Fatalf("a birth over an incumbent: %v, want the insert's refusal", err)
	}
}

// TestMongoLaunchBirthInsertRefusesAParentMovedSinceTheSeal: the insert
// re-reads the parent inside its own transaction (LaunchResolution.Verify)
// and refuses a child whose parent changed its provenance between the seal
// and the insert, with no document: a store-bound child and an explicit
// legacy child alike. The FS twin is
// TestLaunchBirthInsertRefusesAParentMovedSinceTheSeal. A parent's trust and
// metering subject are write-once (SaveRun), so the move is their first
// write.
func TestMongoLaunchBirthInsertRefusesAParentMovedSinceTheSeal(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	freezes := map[string]func(parentCtx context.Context, child, parent string) (*store.RunLaunchPreimage, error){
		"store-bound": func(parentCtx context.Context, child, parent string) (*store.RunLaunchPreimage, error) {
			return store.FreezeRunLaunch(parentCtx, &store.Run{ID: child, WorkflowName: "wf", ParentRunID: parent})
		},
		"explicit legacy": func(_ context.Context, child, parent string) (*store.RunLaunchPreimage, error) {
			spec := store.RunCreateSpec{ID: child, WorkflowName: "wf", ParentRunID: parent, Format: store.LegacyValueFormat}
			return store.FreezeRunCreateSpec(ctx, spec, store.Run{ID: child, WorkflowName: "wf", ParentRunID: parent})
		},
	}
	for name, freeze := range freezes {
		t.Run(name, func(t *testing.T) {
			child, parent := "child-"+name, "parent-"+name
			if _, err := s.CreateRun(ctx, parent, "wf", nil); err != nil {
				t.Fatal(err)
			}
			parentCtx, _, err := store.LoadRunWithValueFormat(ctx, s, parent)
			if err != nil {
				t.Fatal(err)
			}
			p, err := freeze(parentCtx, child, parent)
			if err != nil {
				t.Fatal(err)
			}
			birth, err := s.SealRunLaunch(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			moved, err := s.LoadRun(ctx, parent)
			if err != nil {
				t.Fatal(err)
			}
			moved.Trust, moved.ForkAuthorSubject = store.RunTrustFork, "author"
			if err := s.SaveRun(ctx, moved); err != nil {
				t.Fatal(err)
			}
			if err := birth.Insert(ctx); !errors.Is(err, store.ErrBirthRefused) {
				t.Fatalf("an insert after the parent's provenance moved: %v, want ErrBirthRefused", err)
			}
			requireNoMongoRun(t, s, child)
		})
	}
}

// TestMongoCreatorCommitsInItsOwnTransaction: a creator called on a context
// that carries a running transaction writes in its own, so the run it
// returns stays committed when the caller aborts its transaction. A creator
// joining the caller's would return a run whose row the abort rolled back.
// Every legacy creator births through CreateRunWithValueFormat (CreateRun,
// CreateChildRun, an explicit spec, a reserved Publish).
func TestMongoCreatorCommitsInItsOwnTransaction(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if _, err := s.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	session, err := s.client.StartSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.EndSession(ctx)
	if err := session.StartTransaction(); err != nil {
		t.Fatal(err)
	}
	sc := drivermongo.NewSessionContext(ctx, session)
	var born []struct{ id, birth string }
	for _, c := range []struct {
		id     string
		create func() (*store.Run, error)
	}{
		{"created", func() (*store.Run, error) { return s.CreateRun(sc, "created", "wf", nil) }},
		{"child", func() (*store.Run, error) { return s.CreateChildRun(sc, "child", "wf", "parent", nil) }},
		{"explicit", func() (*store.Run, error) {
			return s.CreateRunWithValueFormat(sc, store.RunCreateSpec{ID: "explicit", WorkflowName: "wf", Format: store.LegacyValueFormat})
		}},
	} {
		r, err := c.create()
		if err != nil {
			t.Fatalf("%s inside the caller's transaction: %v", c.id, err)
		}
		if r == nil || r.ID != c.id || r.BirthID == "" {
			t.Fatalf("%s: the creator returned %+v", c.id, r)
		}
		born = append(born, struct{ id, birth string }{c.id, r.BirthID})
	}
	if err := session.AbortTransaction(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range born {
		if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": r.id, "birth_id": r.birth}); err != nil || n != 1 {
			t.Errorf("run %s after the caller's abort: %d documents under its returned birth (%v), want the one the creator committed", r.id, n, err)
		}
	}
}

// TestPersistLaunchBirthWithoutAGuardCommitsInItsOwnTransaction: a launch
// birth with no guard, called on a context that carries a running transaction
// of the caller's, is inserted in a transaction of the store's own. Its row is
// committed before the caller's transaction ends and stays after its abort:
// the receipt names a run that exists. Joining the caller's would return a
// receipt for a row the abort rolled back. Each insert is born on its own
// preimage: a root, a child under its parent's binding, and a parked launch,
// whose insert is an upsert. Under a guard the same insert joins the guard's
// transaction (TestScheduleGuardAbortLeavesNoBirthAndNoReceipt). The creators
// commit the same way (TestMongoCreatorCommitsInItsOwnTransaction).
func TestPersistLaunchBirthWithoutAGuardCommitsInItsOwnTransaction(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if _, err := s.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	parentCtx, _, err := store.LoadRunWithValueFormat(ctx, s, "parent")
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.client.StartSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.EndSession(ctx)
	if err := session.StartTransaction(); err != nil {
		t.Fatal(err)
	}
	// The caller's transaction, on a context a root is frozen under, and on
	// one bound to the parent's binding for its child.
	sc := drivermongo.NewSessionContext(ctx, session)
	childCtx := drivermongo.NewSessionContext(parentCtx, session)
	root, err := store.FreezeRunLaunch(sc, &store.Run{ID: "launch", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.FreezeRunLaunch(childCtx, &store.Run{ID: "launch-child", WorkflowName: "wf", ParentRunID: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	parked, err := store.FreezeRunLaunch(sc, &store.Run{ID: "launch-parked", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked: no slot", Reason: store.RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 3}
	if err := parked.Admit(sc, store.RunLaunchAdmission{Park: &park}); err != nil {
		t.Fatal(err)
	}
	var born []*store.Run
	for _, launch := range []struct {
		ctx      context.Context
		preimage *store.RunLaunchPreimage
	}{
		{sc, root},
		{childCtx, child},
		{sc, parked},
	} {
		r, err := store.PersistLaunchBirth(launch.ctx, s, launch.preimage)
		if err != nil {
			t.Fatalf("run inside the caller's transaction: %v", err)
		}
		if r == nil || r.BirthID == "" {
			t.Fatalf("PersistLaunchBirth returned %+v", r)
		}
		born = append(born, r)
	}
	for _, r := range born {
		if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": r.ID, "birth_id": r.BirthID}); err != nil || n != 1 {
			t.Errorf("run %s before the caller's transaction ended: %d documents under its receipt's birth (%v), want the one the birth committed", r.ID, n, err)
		}
	}
	if err := session.AbortTransaction(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range born {
		if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": r.ID, "birth_id": r.BirthID}); err != nil || n != 1 {
			t.Errorf("run %s after the caller's abort: %d documents under its receipt's birth (%v), want the one the birth committed", r.ID, n, err)
		}
	}
}
