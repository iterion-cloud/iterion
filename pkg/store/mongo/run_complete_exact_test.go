//go:build iterion_exact

package mongo

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// exactCompletionMongo is a Mongo store whose birth policy is exact.
func exactCompletionMongo(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, ctx := valueFormatMongo(t, true)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	return s, ctx
}

// mongoKeyedLaunch freezes launch as a keyed launch's attempt, recording its
// submission attempt, as a cloud launch's phase 0 does.
func mongoKeyedLaunch(t *testing.T, ctx context.Context, launch store.Run) *store.RunLaunchPreimage {
	t.Helper()
	p, err := store.FreezeRunLaunch(ctx, &launch)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RecordSubmissionAttempt(); err != nil {
		t.Fatal(err)
	}
	return p
}

// mongoBornKeyed births launch as a keyed launch on s and returns its run as
// ObserveRun reads it, Exact × Incarnation, with ctx bound to it.
func mongoBornKeyed(t *testing.T, ctx context.Context, s *Store, launch store.Run) (context.Context, *store.Run) {
	t.Helper()
	if _, err := store.PersistLaunchBirth(ctx, s, mongoKeyedLaunch(t, ctx, launch)); err != nil {
		t.Fatalf("birth of %s: %v", launch.ID, err)
	}
	bound, r, err := store.ObserveRun(ctx, s, launch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if format, protocol := store.ExactBirths.Binding(); store.ValueFormat(r.FormatVersion) != format || r.DataProtocol != protocol || r.BirthID == "" {
		t.Fatalf("run %s is born format %d × protocol %d, birth %q: want Exact × Incarnation", r.ID, r.FormatVersion, r.DataProtocol, r.BirthID)
	}
	// A completion sealed from here on is queued after the birth: Mongo
	// keeps a datetime to the millisecond.
	deadline := time.Now().Add(time.Second)
	for !time.Now().UTC().Truncate(time.Millisecond).After(*r.QueuedAt) {
		if time.Now().After(deadline) {
			t.Fatalf("the wall clock never passed %v", r.QueuedAt)
		}
		time.Sleep(100 * time.Microsecond)
	}
	return bound, r
}

// requireMongoCompletionOf fails unless completed is a completion of born:
// what the birth minted kept, the next version, a new queued attempt
// recorded as its submission's, in status.
func requireMongoCompletionOf(t *testing.T, completed, born *store.Run, status store.RunStatus) {
	t.Helper()
	if completed.BirthID != born.BirthID || completed.FormatVersion != born.FormatVersion || completed.DataProtocol != born.DataProtocol {
		t.Fatalf("the completion of %s is birth %q, format %d × protocol %d: want its birth's %q, %d × %d", born.ID, completed.BirthID, completed.FormatVersion, completed.DataProtocol, born.BirthID, born.FormatVersion, born.DataProtocol)
	}
	if completed.ExecutionEpoch != born.ExecutionEpoch || !completed.CreatedAt.Equal(born.CreatedAt) {
		t.Fatalf("the completion of %s holds epoch %q created %v: want its birth's %q, %v", born.ID, completed.ExecutionEpoch, completed.CreatedAt, born.ExecutionEpoch, born.CreatedAt)
	}
	if completed.CASVersion != born.CASVersion+1 || completed.Status != status {
		t.Fatalf("the completion of %s is %s at version %d, want %s at version %d", born.ID, completed.Status, completed.CASVersion, status, born.CASVersion+1)
	}
	if completed.QueuedAt == nil || !completed.QueuedAt.After(*born.QueuedAt) || completed.SubmissionAttemptAt == nil || !completed.SubmissionAttemptAt.Equal(*completed.QueuedAt) {
		t.Fatalf("the completion of %s is queued %v, submission attempt %v: want a queued attempt after the birth's (%v), recorded as its submission's", born.ID, completed.QueuedAt, completed.SubmissionAttemptAt, born.QueuedAt)
	}
}

// TestMongoLaunchCompletionKeepsWhatItsBirthMinted is
// TestALaunchCompletionKeepsWhatItsBirthMinted on Mongo, and its version
// precondition: of two completions sealed on one read, the first written wins
// and the second is refused, typed (store.ErrRunConflict), the document left
// as the first wrote it.
func TestMongoLaunchCompletionKeepsWhatItsBirthMinted(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "birth"}})
	first, err := s.ResolveRunLaunchCompletion(ctx, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "first"}}), born)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.ResolveRunLaunchCompletion(ctx, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "second"}}), born)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Write(bound); err != nil {
		t.Fatalf("the first completion: %v", err)
	}
	won, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	won = slices.Clone(won)
	if err := second.Write(bound); !errors.Is(err, store.ErrRunConflict) {
		t.Fatalf("a second completion of the run read at version %d, written after the first: %v, want ErrRunConflict", born.CASVersion, err)
	}
	after, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, won) || !bytes.Equal(after, first.Encoding()) {
		t.Fatalf("the refused completion moved the document the first wrote:\n%s\nwant:\n%s", after, won)
	}
	_, completed, err := store.ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireMongoCompletionOf(t, completed, born, store.RunStatusQueued)
	if completed.Inputs["attempt"] != "first" {
		t.Fatalf("the completed run holds inputs %v, want the first completion's", completed.Inputs)
	}
}

// TestMongoLaunchCompletionArmsItsParkInItsOneWrite: a completion its
// admission parked is written failed_resumable on the park's code, its retry
// armed by the same update, over the incarnation the birth minted.
func TestMongoLaunchCompletionArmsItsParkInItsOneWrite(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
	p := mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf"})
	park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 2}
	if err := p.Admit(ctx, store.RunLaunchAdmission{Park: &park}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchCompletion(bound, s, p, born); err != nil {
		t.Fatalf("a parked completion: %v", err)
	}
	_, completed, err := store.ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireMongoCompletionOf(t, completed, born, store.RunStatusFailedResumable)
	if completed.FailureCode != store.FailureCredSlotWait || completed.RetryState == nil || completed.RetryState.RetryAfter == nil || completed.RetryState.Reason != store.RetryReasonCredSlot || completed.RetryState.Attempts != 1 {
		t.Fatalf("the parked completion reads code %q, retry %+v: want %s with its credential-slot retry armed, one attempt charged", completed.FailureCode, completed.RetryState, store.FailureCredSlotWait)
	}
}

// TestMongoLaunchCompletionReplaysUnderTheScheduleGuard is the replay
// invariant of ADR-181 D3 on a completion, through the guard cloudsched
// installs (MongoStore.WithSchedule): the guard's transaction writes the
// completion, then fails with a transient label, and the driver replays the
// callback. The rollback restores the version the completion is conditional
// on, so the replay writes the very bytes the seal encoded, once.
func TestMongoLaunchCompletionReplaysUnderTheScheduleGuard(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	if err := cloudsched.EnsureSchema(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
	p := mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "replayed"}})
	var (
		attempts  int
		written   [][]byte
		receipt   *store.Run
		launchErr error
	)
	// The schedule's context carries the binding of the run read, as a
	// launch's completion is made under it.
	ok, err := cloudsched.NewMongoStore(s.db).WithSchedule(bound, "schedule-completion", func(fctx context.Context) {
		replaying := store.WithLaunchPersistenceGuard(fctx, func(_ context.Context, write func(context.Context) error) error {
			return store.PersistLaunch(fctx, func(tx context.Context) error {
				attempts++
				if err := write(tx); err != nil {
					return err
				}
				raw, err := s.runs.FindOne(tx, bson.M{"_id": "keyed"}).Raw()
				if err != nil {
					return err
				}
				written = append(written, slices.Clone(raw))
				if attempts == 1 {
					return transientLaunchErr{}
				}
				return nil
			})
		})
		receipt, launchErr = store.PersistLaunchCompletion(replaying, s, p, born)
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
	if launchErr != nil {
		t.Fatalf("a replayed completion: %v", launchErr)
	}
	if attempts != 2 || len(written) != 2 || !bytes.Equal(written[0], written[1]) {
		t.Fatalf("attempts %d, written %d: want the transient label to replay the completion once, on the same bytes", attempts, len(written))
	}
	stored, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, written[1]) {
		t.Fatal("the committed document differs from the bytes the attempts wrote")
	}
	_, completed, err := store.ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireMongoCompletionOf(t, completed, born, store.RunStatusQueued)
	if receipt.CASVersion != completed.CASVersion || receipt.BirthID != completed.BirthID {
		t.Fatalf("the receipt is birth %q at version %d, the store reads birth %q at version %d", receipt.BirthID, receipt.CASVersion, completed.BirthID, completed.CASVersion)
	}
}

// TestMongoUnboundLaunchCompletionIsRefusedByTheProtocolFence is
// TestAnUnboundLaunchCompletionIsRefusedByTheProtocolFence on Mongo: the
// metadata guard's read refuses the completion's write without the binding
// of the incarnation it completes, and the document is left as it was.
func TestMongoUnboundLaunchCompletionIsRefusedByTheProtocolFence(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	_, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
	before, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	before = slices.Clone(before)
	if _, err := store.PersistLaunchCompletion(ctx, s, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf"}), born); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("an unbound completion of a protocol-1 run: %v, want ErrRunDataBindingRequired", err)
	}
	if after, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw(); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the refused completion moved the document (%v)", err)
	}
}
