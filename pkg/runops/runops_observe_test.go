package runops

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The run tools read a run through the read door (store.ObserveRunFrom). These
// tests hold the four properties that read gives them:
//   - from inside a run (the in-run run_get and run_events tools are called
//     under the invocation context of the run they run in, which carries that
//     run's own format and binding), a read of ANOTHER run works: the door
//     refuses it under that context as it is, so the read drops what the
//     context carries for the other run;
//   - a read of the run its context addresses keeps that binding: a successor
//     born under the run's ID since is refused, never diagnosed or streamed
//     as the run;
//   - a run born again between the header and the load, or between the load
//     and the events read, is refused: the tools never answer with a
//     successor's record or events;
//   - no read takes the run's write lock: the tools write nothing to a run.

// inRunContexts returns the contexts a run tool is called under from inside
// run self: the invocation context the engine executes the run under, which
// carries the run's format intent, and the context a fresh read of the run
// returns, which carries its binding and format. The fixture check makes
// sure each refuses a fresh read of another run as it is.
func inRunContexts(t *testing.T, s store.RunStore, self, other string) map[string]context.Context {
	t.Helper()
	ctx := context.Background()
	inv, err := store.PrepareRunInvocation(ctx, s, store.ExistingRunInvocation{ID: self})
	if err != nil {
		t.Fatal(err)
	}
	observed, _, err := store.ObserveRun(ctx, s, self)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]context.Context{"invocation": inv.Context, "observation": observed}
	for name, c := range out {
		if _, _, err := store.ObserveRun(c, s, other); !errors.Is(err, store.ErrValueFormatChanged) && !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Fatalf("fixture: the door's fresh read of %s under the %s context of %s = %v, want a refusal", other, name, self, err)
		}
	}
	return out
}

// lineagedStore is a store holding run-other, whose parent is run-ancestor,
// with a failure event on run-other that names its failing node.
func lineagedStore(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := rs.CreateRun(ctx, "run-ancestor", "wf-parent", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.CreateChildRun(ctx, "run-other", "wf", "run-ancestor", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.AppendEvent(ctx, "run-other", store.Event{
		Type: store.EventRunFailed, NodeID: "seal_experience",
		Data: map[string]any{"code": "EXECUTION_FAILED", "error": "candidate artifact missing"},
	}); err != nil {
		t.Fatal(err)
	}
	return rs
}

// TestRunGetFromInsideARunDiagnosesAnotherRun: the in-run run_get tool asked
// about another run answers that run's diagnosis, lineage and failing node.
// The run, each ancestor and the events are reads of other runs than the
// caller, made under the caller's own context.
func TestRunGetFromInsideARunDiagnosesAnotherRun(t *testing.T) {
	rs := lineagedStore(t)
	if _, err := rs.CreateRun(context.Background(), "run-self", "wf", nil); err != nil {
		t.Fatal(err)
	}
	caps := NewCapabilities(CapRunsRead)
	for name, inRun := range inRunContexts(t, rs, "run-self", "run-other") {
		t.Run(name, func(t *testing.T) {
			raw, err := Call(inRun, rs, caps, "run_get", json.RawMessage(`{"run_id":"run-other"}`))
			if err != nil {
				t.Fatalf("run_get of another run from inside run-self: %v", err)
			}
			var got runDiagnosis
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.ID != "run-other" || got.ParentRunID != "run-ancestor" || got.FailingNode != "seal_experience" || got.ErrorCode != "EXECUTION_FAILED" {
				t.Fatalf("run_get of run-other from inside run-self = %s, want its id, lineage and failing node", raw)
			}
			if len(got.Ancestors) != 1 || got.Ancestors[0].ID != "run-ancestor" || got.RootID != "run-ancestor" {
				t.Fatalf("the lineage of run-other read from inside run-self = %+v (root %q), want [run-ancestor]", got.Ancestors, got.RootID)
			}
		})
	}
}

// TestRunEventsFromInsideARunReadsAnotherRun: the in-run run_events tool
// asked about another run answers that run's stream. It answered "run events
// unavailable" before, the store refusing the events of a run under the
// format intent of another.
func TestRunEventsFromInsideARunReadsAnotherRun(t *testing.T) {
	rs := lineagedStore(t)
	if _, err := rs.CreateRun(context.Background(), "run-self", "wf", nil); err != nil {
		t.Fatal(err)
	}
	caps := NewCapabilities(CapRunsRead)
	for name, inRun := range inRunContexts(t, rs, "run-self", "run-other") {
		t.Run(name, func(t *testing.T) {
			raw, err := Call(inRun, rs, caps, "run_events", json.RawMessage(`{"run_id":"run-other"}`))
			if err != nil {
				t.Fatalf("run_events of another run from inside run-self: %v", err)
			}
			var got struct {
				Events []struct {
					Type   store.EventType `json:"type"`
					NodeID string          `json:"node_id"`
				} `json:"events"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if len(got.Events) != 1 || got.Events[0].Type != store.EventRunFailed || got.Events[0].NodeID != "seal_experience" {
				t.Fatalf("run_events of run-other from inside run-self = %s, want its failure event", raw)
			}
		})
	}
}

// TestTheInRunCallerKeepsItsBinding: the read of another run starts from a
// context without the caller's binding, and the caller's own context is
// untouched by it — still bound to the run it addresses.
func TestTheInRunCallerKeepsItsBinding(t *testing.T) {
	rs := lineagedStore(t)
	ctx := context.Background()
	if _, err := rs.CreateRun(ctx, "run-self", "wf", nil); err != nil {
		t.Fatal(err)
	}
	self, _, err := store.ObserveRun(ctx, rs, "run-self")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := store.RunDataBindingFrom(self)
	if before.Header().RunID != "run-self" {
		t.Fatalf("fixture: the caller's context is bound to %q, want run-self", before.Header().RunID)
	}
	caps := NewCapabilities(CapRunsRead)
	for _, tool := range []string{"run_get", "run_events"} {
		if _, err := Call(self, rs, caps, tool, json.RawMessage(`{"run_id":"run-other"}`)); err != nil {
			t.Fatalf("%s of another run under the caller's context: %v", tool, err)
		}
		after, ok := store.RunDataBindingFrom(self)
		if !ok || after.Header() != before.Header() {
			t.Fatalf("%s of another run changed the caller's binding: %+v (bound %v), want %+v", tool, after.Header(), ok, before.Header())
		}
		if _, _, err := store.ObserveRun(self, rs, "run-other"); err == nil {
			t.Fatalf("%s of another run left the caller's context able to read that run: the door's refusal under it is gone", tool)
		}
	}
}

// bornAgain removes run id and creates it again under the same ID, as failed
// with a failure event of its own: the successor a reader would mix with the
// run it observed. It returns the successor's birth.
func bornAgain(t *testing.T, s *store.FilesystemRunStore, id string) string {
	t.Helper()
	ctx := context.Background()
	if err := s.DeleteRun(ctx, id); err != nil {
		t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	successor, err := s.CreateRun(ctx, id, "wf-successor", nil)
	if err != nil {
		t.Fatalf("recreate %s: %v", id, err)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusFailed, "the successor's own failure"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventRunFailed, NodeID: "successor-node"}); err != nil {
		t.Fatal(err)
	}
	return successor.BirthID
}

// TestRunToolsFromInsideARunRefuseTheirOwnSuccessor: a run asking about
// itself under the context bound to it is refused once a successor holds its
// ID. The binding the caller carries is what tells the two apart: stripping
// it for the run's own read would diagnose the successor as the run.
func TestRunToolsFromInsideARunRefuseTheirOwnSuccessor(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := rs.CreateRun(ctx, "run-self", "wf", nil); err != nil {
		t.Fatal(err)
	}
	self, _, err := store.ObserveRun(ctx, rs, "run-self")
	if err != nil {
		t.Fatal(err)
	}
	if birth := bornAgain(t, rs, "run-self"); birth == "" {
		t.Fatal("fixture: the successor has no birth")
	}
	caps := NewCapabilities(CapRunsRead)
	for _, tool := range []string{"run_get", "run_events"} {
		raw, err := Call(self, rs, caps, tool, json.RawMessage(`{"run_id":"run-self"}`))
		if err == nil {
			t.Fatalf("%s of run-self under its own binding, a successor holding its ID, answered %s", tool, raw)
		}
		if strings.Contains(string(raw), "successor") {
			t.Fatalf("%s answered with the successor's facts: %s", tool, raw)
		}
	}
}

// rebirthPoint is when an interleaved store bears a run again under its ID
// during the door's read.
type rebirthPoint string

const (
	afterObservation rebirthPoint = "after the header observation, before the load"
	afterLoad        rebirthPoint = "after the load, before the reader's next read"
)

// interleavedStore is a filesystem store that bears one run again under its
// ID at point, once: the run a reader would mix with the header it observed.
// It holds the store as a store.RunStore, so the door observes the run's
// header through the witness's own ObserveRunDataHeader: that is where the
// rebirth after the header is made. That the tools observe a real store
// without its write lock is held by TestRunToolsObserveNoRunWriteLock.
type interleavedStore struct {
	store.RunStore
	t         *testing.T
	fs        *store.FilesystemRunStore
	id        string
	point     rebirthPoint
	done      bool
	successor string
}

func (s *interleavedStore) rebirth(id string, at rebirthPoint, bound bool) {
	if s.done || s.id != id || s.point != at || (at == afterLoad && !bound) {
		return
	}
	s.done = true
	s.successor = bornAgain(s.t, s.fs, id)
}

func (s *interleavedStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.fs.ObserveRunDataHeader(ctx, id)
	s.rebirth(id, afterObservation, true)
	return h, err
}

func (s *interleavedStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.fs.LoadRun(ctx, id)
	_, bound := store.RunDataBindingFrom(ctx)
	s.rebirth(id, afterLoad, bound)
	return r, err
}

// TestRunToolsRefuseARunBornAgainDuringTheirRead: the run is born again
// under its ID between the header and the load (the door's own refusal), and
// between the load and the events read (the binding's refusal on the delayed
// read). Each tool answers a refusal and no fact of the successor.
func TestRunToolsRefuseARunBornAgainDuringTheirRead(t *testing.T) {
	caps := NewCapabilities(CapRunsRead)
	for _, tool := range []string{"run_get", "run_events"} {
		for _, point := range []rebirthPoint{afterObservation, afterLoad} {
			t.Run(tool+" "+string(point), func(t *testing.T) {
				rs := lineagedStore(t)
				s := &interleavedStore{RunStore: rs, t: t, fs: rs, id: "run-other", point: point}
				raw, err := Call(context.Background(), s, caps, tool, json.RawMessage(`{"run_id":"run-other"}`))
				if err == nil {
					t.Fatalf("%s answered %s though the run was born again %s", tool, raw, point)
				}
				if strings.Contains(err.Error(), "successor") || strings.Contains(string(raw), "successor") {
					t.Fatalf("%s leaked the successor's facts: %v %s", tool, err, raw)
				}
				if !s.done || s.successor == "" {
					t.Fatalf("fixture: the run was never born again %s", point)
				}
			})
		}
	}
}

// TestRunGetRefusesARunWhoseAncestorIsBornAgain: the lineage walk reads each
// ancestor through the door too. An ancestor born again between its header
// and its load ends the walk there, as an unreadable ancestor does, and the
// diagnosis carries no fact of the ancestor's successor.
func TestRunGetRefusesARunWhoseAncestorIsBornAgain(t *testing.T) {
	rs := lineagedStore(t)
	if err := rs.UpdateRunStatus(context.Background(), "run-ancestor", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	s := &interleavedStore{RunStore: rs, t: t, fs: rs, id: "run-ancestor", point: afterObservation}
	raw, err := Call(context.Background(), s, NewCapabilities(CapRunsRead), "run_get", json.RawMessage(`{"run_id":"run-other"}`))
	if err != nil {
		t.Fatalf("run_get: %v (an ancestor that cannot be read degrades the lineage, it fails no diagnosis)", err)
	}
	var got runDiagnosis
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Ancestors) != 0 || got.Orphaned || got.RootID != "" || got.ParentRunID != "run-ancestor" {
		t.Fatalf("the lineage read a successor of the ancestor, or judged on it: %s", raw)
	}
	if !s.done || s.successor == "" {
		t.Fatal("fixture: the ancestor was never born again")
	}
}

// TestRunEventsAnswersWhatItAnswered pins the answers run_events keeps on
// the records a bare events read answered: a run's stream, an empty stream
// for a run without events and for a run the store never held (the
// filesystem store's answer), and the bounded refusal for a deleted run.
func TestRunEventsAnswersWhatItAnswered(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"with-events", "without-events", "deleted"} {
		if _, err := rs.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rs.AppendEvent(ctx, "with-events", store.Event{Type: store.EventRunStarted, RunID: "with-events"}); err != nil {
		t.Fatal(err)
	}
	if err := rs.DeleteRun(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	caps := NewCapabilities(CapRunsRead)
	raw, err := Call(ctx, rs, caps, "run_events", json.RawMessage(`{"run_id":"with-events"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Events []struct {
			Type store.EventType `json:"type"`
		} `json:"events"`
		Next int64 `json:"next_seq"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || got.Events[0].Type != store.EventRunStarted || got.Next != 1 {
		t.Fatalf("run_events of a run with events = %s", raw)
	}
	raw, err = Call(ctx, rs, caps, "run_events", json.RawMessage(`{"run_id":"without-events"}`))
	if err != nil || string(raw) != `{"events":[],"next_seq":0,"truncated":false}` {
		t.Fatalf("run_events of a run without events = %s, %v", raw, err)
	}
	// A run the store never held keeps the answer its bare events read gave.
	bare, bareErr := rs.LoadEventsRange(ctx, "never", 0, 0, 100)
	raw, err = Call(ctx, rs, caps, "run_events", json.RawMessage(`{"run_id":"never"}`))
	if bareErr != nil || len(bare) != 0 {
		t.Fatalf("fixture: the store's own events read of a run it never held = %d event(s), %v; the filesystem store answers an empty stream", len(bare), bareErr)
	}
	if err != nil || string(raw) != `{"events":[],"next_seq":0,"truncated":false}` {
		t.Fatalf("run_events of a run the store never held = %s, %v, want the empty stream it answered", raw, err)
	}
	_, err = Call(ctx, rs, caps, "run_events", json.RawMessage(`{"run_id":"deleted"}`))
	if err == nil || err.Error() != "run not found" {
		t.Fatalf("run_events of a deleted run = %v, want the bounded not-found refusal", err)
	}
}

// loadOverrideStore is a store decorator with the shape of the runs MCP
// route's own test decorator (pkg/server, tenantCheckingRunStore): it
// overrides LoadRun to judge the caller's context, then loads through the
// store it wraps under a context of its own, so the load drops the binding
// the door passed. It also unwraps (store.Unwrapper) unless noUnwrap is
// set: then it hides the wrapped store's header observation.
type loadOverrideStore struct {
	store.RunStore
	loads    int
	noUnwrap bool
}

func (s *loadOverrideStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	s.loads++
	return s.RunStore.LoadRun(context.Background(), id)
}

func (s *loadOverrideStore) Unwrap() store.RunStore {
	if s.noUnwrap {
		return nil
	}
	return s.RunStore
}

// TestRunToolsReadThroughADecoratorThatUnwraps: a decorator that overrides
// LoadRun and unwraps to the store it wraps is read through the door: the
// header is observed through the wrapped store and each record (the run's
// and its ancestor's) is loaded through the override; the door compares
// each loaded record with the header it observed.
func TestRunToolsReadThroughADecoratorThatUnwraps(t *testing.T) {
	s := &loadOverrideStore{RunStore: lineagedStore(t)}
	raw, err := Call(context.Background(), s, NewCapabilities(CapRunsRead), "run_get", json.RawMessage(`{"run_id":"run-other"}`))
	if err != nil {
		t.Fatalf("run_get through a decorator that unwraps: %v", err)
	}
	var got runDiagnosis
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "run-other" || got.FailingNode != "seal_experience" || len(got.Ancestors) != 1 || s.loads != 2 {
		t.Fatalf("run_get through the decorator = %s after %d load(s), want the run's diagnosis and lineage after two overridden loads (the run and its ancestor)", raw, s.loads)
	}
}

// TestRunToolsRefuseADecoratorThatHidesItsStore: a decorator that overrides
// LoadRun and neither observes headers nor unwraps hides the store it
// wraps. The door refuses it (a store that cannot observe a header is never
// read unbound); the override's load is never made. The runs MCP route's
// tenant-checking decorator in pkg/server has this shape.
func TestRunToolsRefuseADecoratorThatHidesItsStore(t *testing.T) {
	s := &loadOverrideStore{RunStore: lineagedStore(t), noUnwrap: true}
	if _, _, err := store.ObserveRun(context.Background(), s, "run-other"); !errors.Is(err, store.ErrRunDataCapability) {
		t.Fatalf("fixture: the door over a decorator that hides its store = %v, want ErrRunDataCapability", err)
	}
	for _, tool := range []string{"run_get", "run_events"} {
		raw, err := Call(context.Background(), s, NewCapabilities(CapRunsRead), tool, json.RawMessage(`{"run_id":"run-other"}`))
		if err == nil || strings.Contains(err.Error()+string(raw), "run-other") {
			t.Fatalf("%s through a decorator that hides its store = %s, %v; want a refusal that names no fact of the run", tool, raw, err)
		}
	}
	if s.loads != 0 {
		t.Fatalf("the decorator's load was reached %d time(s) behind a refusal, want none", s.loads)
	}
}

// TestRunToolsObserveNoRunWriteLock: each run tool reads the run, and the
// lineage walk each ancestor, with store.LockFreeObservation. Over a store
// that counts the header observations made through its write lock, no tool
// makes one.
func TestRunToolsObserveNoRunWriteLock(t *testing.T) {
	s := storetest.NewLockCountingStore(lineagedStore(t))
	caps := NewCapabilities(CapRunsRead)
	for _, tool := range []string{"run_get", "run_events"} {
		raw, err := Call(context.Background(), s, caps, tool, json.RawMessage(`{"run_id":"run-other"}`))
		if err != nil {
			t.Fatalf("%s of run-other: %v", tool, err)
		}
		if s.Locked != 0 {
			t.Fatalf("%s made %d header observation(s) through the run's write lock (%s): the run and each of its ancestors are observed without it", tool, s.Locked, raw)
		}
	}
}

// TestRunGetFromInsideARunRefusesItsOwnSuccessorInALineage: from inside a
// run, run_get of a child of that run walks the lineage up to the caller
// itself, under the caller's context, bound to the run. A successor holds the
// caller's ID since that context was bound: the walk keeps the caller's
// binding, the door refuses the successor, and the lineage ends there, as at
// an unreadable ancestor. With the caller's binding stripped, the walk would
// read the successor as the run's own ancestor.
func TestRunGetFromInsideARunRefusesItsOwnSuccessorInALineage(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := rs.CreateRun(ctx, "run-self", "wf-self", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.CreateChildRun(ctx, "run-child", "wf", "run-self", nil); err != nil {
		t.Fatal(err)
	}
	own, _, err := store.ObserveRun(ctx, rs, "run-self")
	if err != nil {
		t.Fatal(err)
	}
	if birth := bornAgain(t, rs, "run-self"); birth == "" {
		t.Fatal("fixture: the successor has no birth")
	}
	raw, err := Call(own, rs, NewCapabilities(CapRunsRead), "run_get", json.RawMessage(`{"run_id":"run-child"}`))
	if err != nil {
		t.Fatalf("run_get of the child from inside its parent: %v", err)
	}
	var got runDiagnosis
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "run-child" || got.ParentRunID != "run-self" {
		t.Fatalf("run_get of the child answered %s", raw)
	}
	if len(got.Ancestors) != 0 || got.Orphaned || got.RootID != "" {
		t.Fatalf("the lineage read the caller's successor as its ancestor: %s (ancestors %+v, root %q)", raw, got.Ancestors, got.RootID)
	}
}
