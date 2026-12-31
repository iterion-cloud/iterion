package mongo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"
)

// pauselessStatuses are the statuses a run can move to that cannot carry a
// pause pointer (store.CarriesPausePointer): a transition into one consumes
// the pointer off the checkpoint it keeps.
func pauselessStatuses() []store.RunStatus {
	var out []store.RunStatus
	for _, status := range store.AllRunStatuses {
		if !status.CarriesPausePointer() {
			out = append(out, status)
		}
	}
	return out
}

// runDataProtocols are the protocols a run is born under; protocol 1 runs
// where the build admits it (storetest.RequireIncarnation).
var runDataProtocols = []store.RunDataProtocol{store.HistoricalRunData, store.IncarnationRunData}

// twinStores is a Mongo store on a private database and its filesystem twin,
// both serving runs born under protocol p (the Mongo blob serves exact
// artifacts and the incarnation's run objects), and a context carrying a
// principal.
func twinStores(t *testing.T, p store.RunDataProtocol) (*Store, context.Context, map[string]store.RunStore) {
	t.Helper()
	if p == store.IncarnationRunData {
		storetest.RequireIncarnation(t)
	}
	m, ctx := valueFormatMongo(t, true)
	m.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
	fs, err := store.New(filepath.Join(t.TempDir(), "fs"))
	if err != nil {
		t.Fatal(err)
	}
	return m, ctx, map[string]store.RunStore{"mongo": m, "fs": fs}
}

// transitionCheckpoint is the checkpoint the witnesses write before a
// transition: values only an exact record keeps (an integer beyond 2^53, a
// number beyond float64, bytes) and, when pending, the pause pointer.
func transitionCheckpoint(pending bool) *store.Checkpoint {
	cp := &store.Checkpoint{NodeID: "gate", Vars: mongoValuePayload(), Outputs: map[string]map[string]any{"gate": mongoValuePayload()}}
	if pending {
		cp.InteractionID = "q"
		cp.InteractionQuestions = mongoValuePayload()
	}
	return cp
}

// bornTransitionRun creates run id of format f under protocol p on s, and
// returns the context its writes are bound to. An exact run is born with
// inputs only an exact record keeps.
func bornTransitionRun(t *testing.T, ctx context.Context, s store.RunStore, id string, f store.ValueFormat, p store.RunDataProtocol) context.Context {
	t.Helper()
	inputs := map[string]any{"target": "main"}
	if f == store.ExactValueFormat {
		inputs = mongoValuePayload()
	}
	r, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: p, Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: id, Format: f, Protocol: p, BirthID: r.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunDataBinding(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	return mongoValueBind(t, bound, id, f)
}

// checkpointTransition writes the checkpoint of run id (a pause when the
// checkpoint carries a pointer, a save otherwise), then moves the run to
// status.
func checkpointTransition(t *testing.T, c context.Context, s store.RunStore, id string, cp *store.Checkpoint, status store.RunStatus) {
	t.Helper()
	if cp.InteractionID != "" {
		if err := s.PauseRun(c, id, cp); err != nil {
			t.Fatalf("PauseRun: %v", err)
		}
	} else if err := s.SaveCheckpoint(c, id, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if err := s.UpdateRunStatus(c, id, status, ""); err != nil {
		t.Fatalf("UpdateRunStatus %s: %v", status, err)
	}
}

// observedCheckpoint is what a reader of a checkpoint relies on, its exact
// payloads in canonical JSON: two stores agree on a checkpoint when their
// observations are equal.
type observedCheckpoint struct {
	NodeID, InteractionID               string
	Vars, Outputs, InteractionQuestions string
}

// observeTransitionedRun reads run id back through store.ObserveRun, the door
// every reader of a run crosses, and requires it in status with the pointer
// consumed and the checkpoint's values whole.
func observeTransitionedRun(t *testing.T, ctx context.Context, s store.RunStore, id string, status store.RunStatus) observedCheckpoint {
	t.Helper()
	_, r, err := store.ObserveRun(ctx, s, id)
	if err != nil {
		t.Fatalf("ObserveRun after the move to %s: %v", status, err)
	}
	if r.Status != status || r.Checkpoint == nil || r.Checkpoint.NodeID != "gate" {
		t.Fatalf("run reads status %s checkpoint %+v, want %s with the checkpoint at gate", r.Status, r.Checkpoint, status)
	}
	if r.Checkpoint.InteractionID != "" || len(r.Checkpoint.InteractionQuestions) != 0 {
		t.Fatalf("the move to %s left the pause pointer %q with %d questions", status, r.Checkpoint.InteractionID, len(r.Checkpoint.InteractionQuestions))
	}
	requireMongoValuePayload(t, r.Checkpoint.Vars)
	requireMongoValuePayload(t, r.Checkpoint.Outputs["gate"])
	requireMongoValuePayload(t, r.Inputs)
	canonical := func(v any) string {
		t.Helper()
		out, err := valuecodec.CanonicalJSON(t.Context(), v)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	return observedCheckpoint{NodeID: r.Checkpoint.NodeID, InteractionID: r.Checkpoint.InteractionID,
		Vars: canonical(r.Checkpoint.Vars), Outputs: canonical(r.Checkpoint.Outputs), InteractionQuestions: canonical(r.Checkpoint.InteractionQuestions)}
}

// TestExactCheckpointReadsBackAfterEveryPauselessTransition: an Exact run
// checkpointed, with and without pending interaction questions, then moved
// to each status that consumes the pause pointer (a finish, a park, a resume)
// reads back through store.ObserveRun on the Mongo store, and agrees with its
// filesystem twin: an exact checkpoint whose questions are consumed carries
// an empty payload, which the exact codec requires present on read.
func TestExactCheckpointReadsBackAfterEveryPauselessTransition(t *testing.T) {
	for _, p := range runDataProtocols {
		for _, status := range pauselessStatuses() {
			for _, pending := range []bool{false, true} {
				t.Run(fmt.Sprintf("p%d/%s/pending=%t", p, status, pending), func(t *testing.T) {
					t.Parallel()
					_, ctx, stores := twinStores(t, p)
					observed := map[string]observedCheckpoint{}
					for name, s := range stores {
						c := bornTransitionRun(t, ctx, s, "r", store.ExactValueFormat, p)
						checkpointTransition(t, c, s, "r", transitionCheckpoint(pending), status)
						observed[name] = observeTransitionedRun(t, ctx, s, "r", status)
					}
					if observed["mongo"] != observed["fs"] {
						t.Fatalf("the stores read the moved checkpoint apart:\nmongo %+v\nfs    %+v", observed["mongo"], observed["fs"])
					}
				})
			}
		}
	}
}

// TestExactCheckpointReadsBackAcrossTheResumeHop: an Exact run paused on a
// question keeps its pointer through the paused → queued hop of a cloud
// resume, and reads back once the resume claims it running, on both stores.
func TestExactCheckpointReadsBackAcrossTheResumeHop(t *testing.T) {
	for _, p := range runDataProtocols {
		t.Run(fmt.Sprintf("p%d", p), func(t *testing.T) {
			t.Parallel()
			_, ctx, stores := twinStores(t, p)
			observed := map[string]observedCheckpoint{}
			for name, s := range stores {
				c := bornTransitionRun(t, ctx, s, "r", store.ExactValueFormat, p)
				if err := s.PauseRun(c, "r", transitionCheckpoint(true)); err != nil {
					t.Fatal(err)
				}
				if ok, err := s.UpdateRunStatusIf(c, "r", store.RunStatusQueued, "", []store.RunStatus{store.RunStatusPausedWaitingHuman}); err != nil || !ok {
					t.Fatalf("%s: paused → queued: ok=%v err=%v", name, ok, err)
				}
				_, queued, err := store.ObserveRun(ctx, s, "r")
				if err != nil || queued.Checkpoint == nil || queued.Checkpoint.InteractionID != "q" {
					t.Fatalf("%s: the queued hop reads %+v, %v; want the pause pointer kept", name, queued, err)
				}
				requireMongoValuePayload(t, queued.Checkpoint.InteractionQuestions)
				if ok, err := s.UpdateRunStatusIf(c, "r", store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
					t.Fatalf("%s: queued → running: ok=%v err=%v", name, ok, err)
				}
				observed[name] = observeTransitionedRun(t, ctx, s, "r", store.RunStatusRunning)
			}
			if observed["mongo"] != observed["fs"] {
				t.Fatalf("the stores read the resumed checkpoint apart:\nmongo %+v\nfs    %+v", observed["mongo"], observed["fs"])
			}
		})
	}
}

// withoutElements is document doc with its elements named in drop removed,
// the others kept in their order, byte for byte.
func withoutElements(t *testing.T, doc bson.Raw, drop ...string) []byte {
	t.Helper()
	elems, err := bsoncore.Document(doc).Elements()
	if err != nil {
		t.Fatal(err)
	}
	var kept [][]byte
	for _, e := range elems {
		skip := false
		for _, key := range drop {
			skip = skip || e.Key() == key
		}
		if !skip {
			kept = append(kept, e)
		}
	}
	return bsoncore.BuildDocument(nil, kept...)
}

// TestLegacyCheckpointTransitionKeepsItsShape pins the legacy record of a
// pause-pointer transition byte for byte: a legacy checkpoint loses its
// interaction_id and interaction_questions elements and nothing else, every
// other element staying in place, and a checkpoint with no pointer is left
// as it was written.
func TestLegacyCheckpointTransitionKeepsItsShape(t *testing.T) {
	for _, p := range runDataProtocols {
		for _, status := range pauselessStatuses() {
			for _, pending := range []bool{false, true} {
				t.Run(fmt.Sprintf("p%d/%s/pending=%t", p, status, pending), func(t *testing.T) {
					t.Parallel()
					s, ctx, _ := twinStores(t, p)
					c := bornTransitionRun(t, ctx, s, "r", store.LegacyValueFormat, p)
					cp := transitionCheckpoint(pending)
					cp.Vars = map[string]any{"count": 3, "target": "main"}
					cp.Outputs = map[string]map[string]any{"gate": {"ok": true}}
					if pending {
						cp.InteractionQuestions = map[string]any{"approve": "yes?"}
						if err := s.PauseRun(c, "r", cp); err != nil {
							t.Fatal(err)
						}
					} else if err := s.SaveCheckpoint(c, "r", cp); err != nil {
						t.Fatal(err)
					}
					before, err := s.runs.FindOne(ctx, bson.M{"_id": "r"}).Raw()
					if err != nil {
						t.Fatal(err)
					}
					if err := s.UpdateRunStatus(c, "r", status, ""); err != nil {
						t.Fatal(err)
					}
					after, err := s.runs.FindOne(ctx, bson.M{"_id": "r"}).Raw()
					if err != nil {
						t.Fatal(err)
					}
					want := withoutElements(t, before.Lookup("checkpoint").Document(), "interaction_id", "interaction_questions")
					if pending && bytes.Equal(want, before.Lookup("checkpoint").Document()) {
						t.Fatal("fixture: the paused legacy checkpoint carries no pause pointer")
					}
					if got := after.Lookup("checkpoint").Document(); !bytes.Equal(got, want) {
						t.Fatalf("the legacy checkpoint after the move to %s is\n%v\nwant\n%v", status, got, bson.Raw(want))
					}
				})
			}
		}
	}
}

// TestDeletedRunReadsAsDeleted: a run deleted on the Mongo store reads back
// as deleted, as its filesystem twin does. An exact tombstone's inputs are the
// exact codec's empty payload, which the codec requires present, so it decodes
// instead of reading as undecodable, and the run's inputs are gone; a legacy
// tombstone holds no inputs. Neither holds a checkpoint, and every element the
// deletion does not write stays as the run held it.
func TestDeletedRunReadsAsDeleted(t *testing.T) {
	for _, p := range runDataProtocols {
		for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
			t.Run(fmt.Sprintf("p%d/f%d", p, f), func(t *testing.T) {
				t.Parallel()
				m, ctx, stores := twinStores(t, p)
				var before bson.Raw
				for name, s := range stores {
					c := bornTransitionRun(t, ctx, s, "r", f, p)
					cp := transitionCheckpoint(true)
					if f == store.LegacyValueFormat {
						cp.Vars = map[string]any{"count": 3}
						cp.Outputs = nil
						cp.InteractionQuestions = map[string]any{"approve": "yes?"}
					}
					if err := s.PauseRun(c, "r", cp); err != nil {
						t.Fatal(err)
					}
					if name == "mongo" {
						raw, err := m.runs.FindOne(ctx, bson.M{"_id": "r"}).Raw()
						if err != nil {
							t.Fatal(err)
						}
						before = raw
					}
					if err := s.DeleteRun(c, "r"); err != nil {
						t.Fatalf("%s: DeleteRun: %v", name, err)
					}
					// A protocol-1 run is read under its binding only.
					reads := []context.Context{c}
					if p == store.HistoricalRunData {
						reads = append(reads, ctx)
					}
					for _, read := range reads {
						if _, err := s.LoadRun(read, "r"); !errors.Is(err, store.ErrRunDeleted) {
							t.Fatalf("%s: LoadRun of the deleted run = %v, want ErrRunDeleted", name, err)
						}
					}
				}
				after, err := m.runs.FindOne(ctx, bson.M{"_id": "r"}).Raw()
				if err != nil {
					t.Fatal(err)
				}
				written := map[string]bool{"deleted_at": true, "status": true, "updated_at": true, valueCleanupPendingField: true, "version": true}
				if f == store.ExactValueFormat {
					if got := after.Lookup("inputs"); !got.Equal(exactDeletedInputs) {
						t.Fatalf("the exact tombstone's inputs are %v, want the codec's empty payload %v", got, exactDeletedInputs)
					}
					written["inputs"] = true
				} else if after.Lookup("inputs").Type != 0 {
					t.Fatalf("the legacy tombstone carries inputs: %v", after)
				}
				if after.Lookup("checkpoint").Type != 0 {
					t.Fatalf("the f%d tombstone carries checkpoint: %v", f, after)
				}
				elems, err := after.Elements()
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range elems {
					if key := e.Key(); !written[key] && !e.Value().Equal(before.Lookup(key)) {
						t.Fatalf("the f%d tombstone rewrote %s: %v, the run held %v", f, key, e.Value(), before.Lookup(key))
					}
				}
			})
		}
	}
}
