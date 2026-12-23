//go:build iterion_exact

package mongo

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// unknownLaunchContext is an execution context both launches of a keyed run
// state: the known nested document, and the list of known documents, a field
// this binary does not know lands in.
func unknownLaunchContext() *store.ExecutionContext {
	return &store.ExecutionContext{
		Version: store.ExecutionContextVersion, Policy: store.ContextPolicyReport,
		RunStore:       store.ContextRef{ID: "runs", Kind: "mongo"},
		BusinessStores: []store.ContextRef{{ID: "b1", Kind: "kv", Namespace: "one"}, {ID: "b2", Kind: "kv", Namespace: "two"}},
		Workspace:      store.WorkspaceContext{Mode: store.WorkspaceIsolated},
		Workflow:       store.WorkflowContext{WorkflowRevision: "rev"},
	}
}

// unknownLaunchValue is the value a newer binary stores under a field this
// one does not know: an integer above 2^53, a datetime and a user-defined
// binary, each of a BSON type a lossy decode would change.
var unknownLaunchValue = bson.D{
	{Key: "integer", Value: int64(1<<53 + 1)},
	{Key: "date", Value: bson.NewDateTimeFromTime(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC))},
	{Key: "binary", Value: bson.Binary{Subtype: 0x80, Data: []byte{0, 255}}},
}

// unknownLaunchPaths are the fields a newer binary added to the run
// document: at its root, in its execution context, and in the second item of
// the context's business stores.
var unknownLaunchPaths = []string{"future_launch_field", "execution_context.future_nested", "execution_context.business_stores.1.future_item"}

// injectUnknownLaunchFields writes unknownLaunchValue under every
// unknownLaunchPaths field of run id, as a newer binary's write would,
// without moving its version.
func injectUnknownLaunchFields(t *testing.T, ctx context.Context, s *Store, id string) {
	t.Helper()
	set := bson.M{}
	for _, path := range unknownLaunchPaths {
		set[path] = unknownLaunchValue
	}
	if res, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": set}); err != nil || res.ModifiedCount != 1 {
		t.Fatalf("inject the unknown fields of %s: %+v, %v", id, res, err)
	}
}

// requireUnknownLaunchFields fails, one subtest per path, unless the stored
// document of run id holds unknownLaunchValue under every
// unknownLaunchPaths field, byte for byte, its BSON types included.
func requireUnknownLaunchFields(t *testing.T, ctx context.Context, s *Store, id, after string) {
	t.Helper()
	raw, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	want, err := bson.Marshal(bson.D{{Key: "v", Value: unknownLaunchValue}})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range unknownLaunchPaths {
		t.Run(path, func(t *testing.T) {
			got, err := raw.LookupErr(strings.Split(path, ".")...)
			if err != nil {
				t.Fatalf("%s dropped %s, a field this binary does not know: %v", after, path, err)
			}
			if !got.Equal(bson.Raw(want).Lookup("v")) {
				t.Fatalf("%s holds %s = %v, want %v as stored, its BSON types included", after, path, got, unknownLaunchValue)
			}
		})
	}
}

// TestMongoLaunchCompletionKeepsTheFieldsItDoesNotKnow: a completion
// replaces the run's document by its seal, and keeps every field of the
// stored document this binary does not know, at the root and nested, with
// its BSON type: the inputs and the version are the completion's, and the run
// reads back.
func TestMongoLaunchCompletionKeepsTheFieldsItDoesNotKnow(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "birth"}, ExecutionContext: unknownLaunchContext()})
	injectUnknownLaunchFields(t, ctx, s, "keyed")
	p := mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "completion"}, ExecutionContext: unknownLaunchContext()})
	if _, err := store.PersistLaunchCompletion(bound, s, p, born); err != nil {
		t.Fatalf("the completion: %v", err)
	}
	requireUnknownLaunchFields(t, ctx, s, "keyed", "the completion")
	raw, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := raw.LookupErr("execution_context", "business_stores", "0", "future_item"); err == nil {
		t.Fatalf("the completion moved the second business store's unknown field onto the first: %v", moved)
	}
	if version, ok := raw.Lookup("version").AsInt64OK(); !ok || version != born.CASVersion+1 {
		t.Fatalf("the completed document stands at version %v, want %d", raw.Lookup("version"), born.CASVersion+1)
	}
	_, completed, err := store.ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatalf("the completed run does not read back: %v", err)
	}
	requireMongoCompletionOf(t, completed, born, store.RunStatusQueued)
	if completed.Inputs["attempt"] != "completion" || len(completed.Inputs) != 1 {
		t.Fatalf("the completed run holds inputs %v, want the completion's", completed.Inputs)
	}
}

// TestMongoLaunchCompletionKeepsTheLiveScratchBank: the codemode scratch
// bank, which no writer of the whole document carries, survives a
// completion byte for byte.
func TestMongoLaunchCompletionKeepsTheLiveScratchBank(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
	bank := bson.Binary{Data: []byte(`{"seed":0}`)}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "keyed"}, bson.M{"$set": bson.M{codemodeScratchField: bank}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(before.Lookup(codemodeScratchField).Value)
	if _, err := store.PersistLaunchCompletion(bound, s, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf"}), born); err != nil {
		t.Fatalf("the completion: %v", err)
	}
	after, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	got, err := after.LookupErr(codemodeScratchField)
	if err != nil || got.Type != bson.TypeBinary || !bytes.Equal(got.Value, want) {
		t.Fatalf("the completion left the scratch bank %v (%v), want %v byte for byte", got, err, bank)
	}
}

// TestMongoParkedLaunchCompletionKeepsTheFieldsItDoesNotKnow: a parked
// completion keeps them too, next to the retry its second stage arms.
func TestMongoParkedLaunchCompletionKeepsTheFieldsItDoesNotKnow(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf", ExecutionContext: unknownLaunchContext()})
	injectUnknownLaunchFields(t, ctx, s, "keyed")
	p := mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf", ExecutionContext: unknownLaunchContext()})
	park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 2}
	if err := p.Admit(ctx, store.RunLaunchAdmission{Park: &park}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchCompletion(bound, s, p, born); err != nil {
		t.Fatalf("a parked completion: %v", err)
	}
	requireUnknownLaunchFields(t, ctx, s, "keyed", "the parked completion")
	_, completed, err := store.ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireMongoCompletionOf(t, completed, born, store.RunStatusFailedResumable)
	if completed.FailureCode != store.FailureCredSlotWait || completed.RetryState == nil || completed.RetryState.RetryAfter == nil || completed.RetryState.Reason != store.RetryReasonCredSlot || completed.RetryState.Attempts != 1 {
		t.Fatalf("the parked completion reads code %q, retry %+v: want %s with its credential-slot retry armed, one attempt charged", completed.FailureCode, completed.RetryState, store.FailureCredSlotWait)
	}
}

// TestMongoLaunchCompletionReplayKeepsTheFieldsItDoesNotKnow: a completion
// the schedule guard's transaction replays reads the stored document again in
// the replay's transaction, and writes the very bytes of its first attempt,
// the fields this binary does not know kept by both.
func TestMongoLaunchCompletionReplayKeepsTheFieldsItDoesNotKnow(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	if err := cloudsched.EnsureSchema(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf", ExecutionContext: unknownLaunchContext()})
	injectUnknownLaunchFields(t, ctx, s, "keyed")
	p := mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf", ExecutionContext: unknownLaunchContext()})
	var (
		attempts  int
		written   [][]byte
		launchErr error
	)
	ok, err := cloudsched.NewMongoStore(s.db).WithSchedule(bound, "schedule-unknown-fields", func(fctx context.Context) {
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
		_, launchErr = store.PersistLaunchCompletion(replaying, s, p, born)
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
	if launchErr != nil {
		t.Fatalf("a replayed completion: %v", launchErr)
	}
	if attempts != 2 || len(written) != 2 || !bytes.Equal(written[0], written[1]) {
		t.Fatalf("attempts %d, written %d: want the replay to write the bytes of the first attempt:\n%s\nwant:\n%s", attempts, len(written), bson.Raw(written[len(written)-1]), bson.Raw(written[0]))
	}
	requireUnknownLaunchFields(t, ctx, s, "keyed", "the replayed completion")
}

// TestMongoSaveRunKeepsTheFieldsItDoesNotKnow is the control of the
// completion rows: the whole-document save keeps the same fields through the
// same merge (preserveUnknownBSON).
func TestMongoSaveRunKeepsTheFieldsItDoesNotKnow(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, _ := mongoBornKeyed(t, ctx, s, store.Run{ID: "control", WorkflowName: "wf", ExecutionContext: unknownLaunchContext()})
	injectUnknownLaunchFields(t, ctx, s, "control")
	_, r, err := store.ObserveRun(ctx, s, "control")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(bound, r); err != nil {
		t.Fatalf("the save: %v", err)
	}
	requireUnknownLaunchFields(t, ctx, s, "control", "the save")
}

// TestMongoLaunchCompletionWritesNoOtherSpellingOfItsMetadata: the stored
// document's other ASCII spellings of v and deleted_at are no fields to keep
// (runPreimageForMerge). A legacy record whose decode reads them passes the
// metadata guard, and its completion holds the seal's spellings alone. A
// protocol-1 record that holds one is refused by the guard's read before any
// write, the document left as it was.
func TestMongoLaunchCompletionWritesNoOtherSpellingOfItsMetadata(t *testing.T) {
	spellings := bson.M{"V": int32(SchemaVersion), "Deleted_At": nil}
	t.Run("legacy record", func(t *testing.T) {
		s, ctx := valueFormatMongo(t, true)
		if _, err := s.CreateRun(ctx, "legacy", "wf", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "legacy"}, bson.M{"$set": spellings}); err != nil {
			t.Fatal(err)
		}
		bound, born, err := store.ObserveRun(ctx, s, "legacy")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PersistLaunchCompletion(bound, s, mongoKeyedLaunch(t, ctx, store.Run{ID: "legacy", WorkflowName: "wf"}), born); err != nil {
			t.Fatalf("the completion of a legacy record: %v", err)
		}
		raw, err := s.runs.FindOne(ctx, bson.M{"_id": "legacy"}).Raw()
		if err != nil {
			t.Fatal(err)
		}
		elements, err := raw.Elements()
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range elements {
			if key := e.Key(); runRecordMetadataKey(key) && key != strings.ToLower(key) {
				t.Errorf("the completion wrote %s = %v, another spelling of %s than the seal's", key, e.Value(), strings.ToLower(key))
			}
		}
		if v, ok := raw.Lookup("v").AsInt64OK(); !ok || v != SchemaVersion {
			t.Errorf("the completion wrote v = %v, want %d", raw.Lookup("v"), SchemaVersion)
		}
	})
	t.Run("protocol-1 record", func(t *testing.T) {
		s, ctx := exactCompletionMongo(t)
		bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
		if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "keyed"}, bson.M{"$set": spellings}); err != nil {
			t.Fatal(err)
		}
		before, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
		if err != nil {
			t.Fatal(err)
		}
		before = slices.Clone(before)
		if _, err := store.PersistLaunchCompletion(bound, s, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf"}), born); !errors.Is(err, store.ErrInvalidRunDataIdentity) {
			t.Fatalf("the completion of a protocol-1 record holding another spelling of v or deleted_at: %v, want ErrInvalidRunDataIdentity", err)
		}
		if after, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw(); err != nil || !bytes.Equal(after, before) {
			t.Fatalf("the refused completion moved the document (%v)", err)
		}
	})
}

// TestMongoLaunchCompletionOfAMovedRunIsTheGuardsAnswer: a completion whose
// run moved since it was read merges nothing and leaves the refusal to the
// metadata guard: unbound, the protocol fence's, never a conflict the
// completion types itself.
func TestMongoLaunchCompletionOfAMovedRunIsTheGuardsAnswer(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
	first, err := s.SealRunLaunchCompletion(ctx, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf"}), born)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.SealRunLaunchCompletion(ctx, mongoKeyedLaunch(t, ctx, store.Run{ID: "keyed", WorkflowName: "wf"}), born)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Write(bound); err != nil {
		t.Fatalf("the first completion: %v", err)
	}
	if err := second.Write(ctx); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("an unbound completion of a run moved since its read: %v, want the fence's ErrRunDataBindingRequired", err)
	}
}

// otherFieldSpellings are keys a reader of this binary takes for a known run
// field, each with the value a writer this binary does not know stores under
// it: an ASCII case of error, workflow_name with U+212A KELVIN SIGN, which
// lowercases to k (the driver decodes both as the field), status with U+017F
// LATIN SMALL LETTER LONG S, which folds to s (the exact record codec refuses
// it), and an ASCII case of the execution context's launch_surface.
var otherFieldSpellings = bson.M{
	"Error":                            "stored error",
	"wor\u212Aflow_name":               "wf-stored",
	"\u017Ftatus":                      "stored status",
	"execution_context.Launch_Surface": "stored surface",
}

// injectOtherFieldSpellings writes otherFieldSpellings into run id without
// moving its version.
func injectOtherFieldSpellings(t *testing.T, ctx context.Context, s *Store, id string) {
	t.Helper()
	if res, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": otherFieldSpellings}); err != nil || res.ModifiedCount != 1 {
		t.Fatalf("write other spellings of known fields into %s: %+v, %v", id, res, err)
	}
}

// requireNoOtherFieldSpelling fails, one subtest per key, unless the stored
// document of run id holds no otherFieldSpellings key.
func requireNoOtherFieldSpelling(t *testing.T, ctx context.Context, s *Store, id, after string) {
	t.Helper()
	raw, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range slices.Sorted(maps.Keys(otherFieldSpellings)) {
		t.Run(path, func(t *testing.T) {
			if got, err := raw.LookupErr(strings.Split(path, ".")...); err == nil {
				t.Fatalf("%s wrote %s = %v, another spelling of a known field", after, path, got)
			}
		})
	}
}

// TestMongoLaunchCompletionWritesNoOtherSpellingOfAKnownField: a key the
// stored document holds that a reader of this binary takes for a known field
// is that field's, no field to keep. The completion of a legacy record whose
// decode reads such keys writes none, and the run reads the seal's values. A
// protocol-1 record that gains them between the seal and its Write reads back
// after the completion. The whole-document save drops them too, through the
// same merge (preserveUnknownBSON).
func TestMongoLaunchCompletionWritesNoOtherSpellingOfAKnownField(t *testing.T) {
	launch := store.Run{ID: "spelled", WorkflowName: "wf", ExecutionContext: unknownLaunchContext()}
	t.Run("legacy record", func(t *testing.T) {
		s, ctx := valueFormatMongo(t, true)
		if _, err := s.CreateRun(ctx, launch.ID, launch.WorkflowName, nil); err != nil {
			t.Fatal(err)
		}
		injectOtherFieldSpellings(t, ctx, s, launch.ID)
		bound, born, err := store.ObserveRun(ctx, s, launch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if born.Error != "stored error" || born.WorkflowName != "wf-stored" || born.ExecutionContext == nil || born.ExecutionContext.LaunchSurface != "stored surface" {
			t.Fatalf("the legacy record reads error %q, workflow %q, execution context %+v: want the other spellings read as their fields", born.Error, born.WorkflowName, born.ExecutionContext)
		}
		if _, err := store.PersistLaunchCompletion(bound, s, mongoKeyedLaunch(t, ctx, launch), born); err != nil {
			t.Fatalf("the completion of a legacy record: %v", err)
		}
		requireNoOtherFieldSpelling(t, ctx, s, launch.ID, "the completion")
		_, completed, err := store.ObserveRun(ctx, s, launch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if completed.Error != "" || completed.WorkflowName != "wf" || completed.Status != store.RunStatusQueued || completed.ExecutionContext == nil || completed.ExecutionContext.LaunchSurface != "" {
			t.Fatalf("the completed run reads error %q, workflow %q, status %s, execution context %+v: want the seal's none, wf, queued, no launch surface", completed.Error, completed.WorkflowName, completed.Status, completed.ExecutionContext)
		}
	})
	t.Run("protocol-1 record", func(t *testing.T) {
		s, ctx := exactCompletionMongo(t)
		bound, born := mongoBornKeyed(t, ctx, s, launch)
		completion, err := s.SealRunLaunchCompletion(ctx, mongoKeyedLaunch(t, ctx, launch), born)
		if err != nil {
			t.Fatal(err)
		}
		injectOtherFieldSpellings(t, ctx, s, launch.ID)
		if err := completion.Write(bound); err != nil {
			t.Fatalf("the completion of a protocol-1 record: %v", err)
		}
		requireNoOtherFieldSpelling(t, ctx, s, launch.ID, "the completion")
		_, completed, err := store.ObserveRun(ctx, s, launch.ID)
		if err != nil {
			t.Fatalf("the completed run does not read back: %v", err)
		}
		requireMongoCompletionOf(t, completed, born, store.RunStatusQueued)
		if completed.Error != "" || completed.WorkflowName != "wf" || completed.ExecutionContext == nil || completed.ExecutionContext.LaunchSurface != "" {
			t.Fatalf("the completed run reads error %q, workflow %q, execution context %+v: want the seal's none, wf, no launch surface", completed.Error, completed.WorkflowName, completed.ExecutionContext)
		}
	})
	t.Run("save", func(t *testing.T) {
		s, ctx := valueFormatMongo(t, true)
		if _, err := s.CreateRun(ctx, launch.ID, launch.WorkflowName, nil); err != nil {
			t.Fatal(err)
		}
		injectOtherFieldSpellings(t, ctx, s, launch.ID)
		bound, r, err := store.ObserveRun(ctx, s, launch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SaveRun(bound, r); err != nil {
			t.Fatalf("the save: %v", err)
		}
		requireNoOtherFieldSpelling(t, ctx, s, launch.ID, "the save")
		_, saved, err := store.ObserveRun(ctx, s, launch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.WorkflowName != "wf-stored" || saved.ExecutionContext == nil || saved.ExecutionContext.LaunchSurface != "stored surface" {
			t.Fatalf("the saved run reads workflow %q, execution context %+v: want the values the save was given", saved.WorkflowName, saved.ExecutionContext)
		}
	})
}
