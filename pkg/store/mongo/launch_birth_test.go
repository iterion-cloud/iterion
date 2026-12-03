package mongo

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestMongoLaunchBirthInsertsTheSealedBytes: the seal writes nothing; the
// insert, in the store's own transaction, stores exactly the sealed bytes;
// the receipt and a reload are the launch with what the store minted; a
// second insert of the same birth is refused, never a second run.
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
	r, err := birth.Receipt()
	if err != nil {
		t.Fatal(err)
	}
	if r.BirthID != birth.BirthID() || r.CASVersion != 1 || r.SchemaVersion != SchemaVersion || r.Status != store.RunStatusQueued || r.QueuedAt == nil || r.SubmissionAttemptAt == nil || !r.QueuedAt.Equal(*r.SubmissionAttemptAt) || r.TenantID != "format-tenant" || r.OwnerID != "tester" {
		t.Fatalf("receipt = %+v", r)
	}
	loaded, err := s.LoadRun(ctx, "born")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.BirthID != r.BirthID || loaded.ExecutionEpoch != r.ExecutionEpoch || loaded.BotID != "bot" {
		t.Fatalf("reloaded %+v, receipt %+v", loaded, r)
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
