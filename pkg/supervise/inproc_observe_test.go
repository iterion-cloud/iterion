package supervise

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// writeWitness shows the writes StoreInjector makes on a run: under the
// binding of the header the door observed, or bare.
type writeWitness struct {
	*store.FilesystemRunStore
	messagesBound []bool
	eventsBound   []bool
}

func (w *writeWitness) AppendQueuedMessage(ctx context.Context, runID string, msg store.QueuedUserMessage) error {
	_, bound := store.RunDataBindingFrom(ctx)
	w.messagesBound = append(w.messagesBound, bound)
	return w.FilesystemRunStore.AppendQueuedMessage(ctx, runID, msg)
}

func (w *writeWitness) AppendEvent(ctx context.Context, runID string, evt store.Event) (*store.Event, error) {
	_, bound := store.RunDataBindingFrom(ctx)
	w.eventsBound = append(w.eventsBound, bound)
	return w.FilesystemRunStore.AppendEvent(ctx, runID, evt)
}

// bearAgain removes run id and creates it again under the same ID: the
// successor a message meant for the run would otherwise reach.
func bearAgain(t *testing.T, s *store.FilesystemRunStore, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.DeleteRun(ctx, id); err != nil {
		t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	if _, err := s.CreateRun(ctx, id, "wf-successor", nil); err != nil {
		t.Fatalf("recreate %s: %v", id, err)
	}
}

// rebirthStore bears the run again under its ID right after the door
// observed its header, before the load under that binding.
type rebirthStore struct {
	*store.FilesystemRunStore
	t      *testing.T
	reborn bool
}

func (s *rebirthStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
	if err == nil && !s.reborn {
		s.reborn = true
		bearAgain(s.t, s.FilesystemRunStore, id)
	}
	return h, err
}

// runningRun is a running run "run-live" in its own store.
func runningRun(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "run-live", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "run-live", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestStoreInjectorWritesUnderTheObservedBinding: the message and its inbox
// event are appended under the binding of the header the door observed, and
// the run's inbox holds the message.
func TestStoreInjectorWritesUnderTheObservedBinding(t *testing.T) {
	w := &writeWitness{FilesystemRunStore: runningRun(t)}
	if err := (&StoreInjector{Store: w}).Inject(context.Background(), "run-live", "agent", "keep going"); err != nil {
		t.Fatalf("Inject into a running run: %v", err)
	}
	if len(w.messagesBound) != 1 || !w.messagesBound[0] || len(w.eventsBound) != 1 || !w.eventsBound[0] {
		t.Fatalf("the store saw the message appended under a binding %v and the event under %v, want both under the observed one", w.messagesBound, w.eventsBound)
	}
	pending, err := w.LoadPendingQueuedMessages(context.Background(), "run-live")
	if err != nil || len(pending) != 1 {
		t.Fatalf("the inbox of the run holds %d message(s) (%v), want the one injected", len(pending), err)
	}
}

// TestStoreInjectorRefusesARunBornAgainDuringItsRead: the run is born again
// under its ID between the header the injector observed and the load under
// that binding. The message is refused: an append made without the binding
// would reach the successor, whose status nobody judged.
func TestStoreInjectorRefusesARunBornAgainDuringItsRead(t *testing.T) {
	s := &rebirthStore{FilesystemRunStore: runningRun(t), t: t}
	err := (&StoreInjector{Store: s}).Inject(context.Background(), "run-live", "agent", "keep going")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("Inject into a run born again during its read = %v, want ErrRunDataIdentityChanged", err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
	pending, err := s.LoadPendingQueuedMessages(context.Background(), "run-live")
	if err != nil || len(pending) != 0 {
		t.Fatalf("the successor's inbox holds %d message(s) (%v), want none", len(pending), err)
	}
}

// parentFormat returns ctx carrying the format intent of another run: what
// a context inherits from the run that launched it.
func parentFormat(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	bound, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "run-parent", Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

// TestStoreInjectorReadsTheRunUnderAContextBoundToAnotherRun: a context
// that carries another run's format intent does not refuse the read of the
// supervisor's own run. The door alone refuses it; the read from the
// supervisor's context drops it.
func TestStoreInjectorReadsTheRunUnderAContextBoundToAnotherRun(t *testing.T) {
	w := &writeWitness{FilesystemRunStore: runningRun(t)}
	ctx := parentFormat(t, context.Background())
	if _, _, err := store.ObserveRun(ctx, w, "run-live"); err == nil {
		t.Fatal("fixture: the door reads the run under another run's format intent")
	}
	if err := (&StoreInjector{Store: w}).Inject(ctx, "run-live", "agent", "keep going"); err != nil {
		t.Fatalf("Inject into the run under a context bound to another run: %v", err)
	}
	if len(w.messagesBound) != 1 || !w.messagesBound[0] {
		t.Fatalf("the store saw the message appended under a binding %v, want the observed one", w.messagesBound)
	}
}

// TestStoreInjectorKeepsTheBindingOfTheRunItReads: the supervisor speaks
// under the context of its own run, bound to it, and a successor holds the
// run's ID since. The read keeps that binding: the door refuses the successor
// at its observation, and the message is refused.
func TestStoreInjectorKeepsTheBindingOfTheRunItReads(t *testing.T) {
	base := runningRun(t)
	ctx := context.Background()
	own, _, err := store.ObserveRun(ctx, base, "run-live")
	if err != nil {
		t.Fatal(err)
	}
	bearAgain(t, base, "run-live")
	err = (&StoreInjector{Store: base}).Inject(own, "run-live", "agent", "keep going")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("Inject under the run's own binding, a successor holding its ID = %v, want ErrRunDataIdentityChanged", err)
	}
	pending, err := base.LoadPendingQueuedMessages(context.Background(), "run-live")
	if err != nil || len(pending) != 0 {
		t.Fatalf("the successor's inbox holds %d message(s) (%v), want none", len(pending), err)
	}
}

// TestCoordinatorRestoresItsCursorUnderAContextBoundToAnotherRun: a
// restarted watcher whose context carries another run's format intent
// reads its own run's cursor all the same: the intervention count the watch
// before the restart persisted is the one it resumes from.
func TestCoordinatorRestoresItsCursorUnderAContextBoundToAnotherRun(t *testing.T) {
	base, cursor := watchedRun(t)
	restarted := New(NewEventHub(), &StoreInjector{Store: base}, "child-run", Spec{Name: "watch", MaxEvals: 5}, cursor.eval, nil)
	restarted.ctx = parentFormat(t, context.Background())
	if !restarted.restoreCursor() {
		t.Fatal("cursor restoration failed under a context bound to another run")
	}
	if !restarted.cursorReady || restarted.cursor.InterventionSequence != 1 {
		t.Fatalf("the cursor was not restored: ready %v, %d intervention(s) resumed from, want 1", restarted.cursorReady, restarted.cursor.InterventionSequence)
	}
}

// TestCoordinatorRestoresNoCursorOfASuccessorUnderTheRunsOwnBinding: the
// watcher's context is bound to its run, and a successor holds the run's ID
// since. The read keeps that binding: the door refuses the successor, and
// no cursor is restored from its record (fail-closed, as any unreadable
// cursor), where a stripped read would have resumed the successor's count.
func TestCoordinatorRestoresNoCursorOfASuccessorUnderTheRunsOwnBinding(t *testing.T) {
	base, cursor := watchedRun(t)
	own, _, err := store.ObserveRun(context.Background(), base, "child-run")
	if err != nil {
		t.Fatal(err)
	}
	bearAgain(t, base, "child-run")
	restarted := New(NewEventHub(), &StoreInjector{Store: base}, "child-run", Spec{Name: "watch", MaxEvals: 5}, cursor.eval, nil)
	restarted.ctx = own
	if restarted.restoreCursor() {
		t.Fatalf("a cursor was restored under the binding of the run that was replaced: ready %v, %d intervention(s)", restarted.cursorReady, restarted.cursor.InterventionSequence)
	}
	if restarted.cursorReady {
		t.Fatal("the watcher is cursor-ready though its cursor was not restored: an intervention could replay from an unknown cursor")
	}
}

// TestCoordinatorRestoresNoCursorOfARunWhoseDeletionBegan: a run whose
// deletion began (its marker beside its record, the one record a bare read
// served and the door refuses on the filesystem store) has no cursor to
// restore: the watcher stays fail-closed instead of resuming the count of a
// record being deleted.
func TestCoordinatorRestoresNoCursorOfARunWhoseDeletionBegan(t *testing.T) {
	base, cursor := watchedRun(t)
	if err := os.WriteFile(filepath.Join(base.Root(), "runs", "child-run", ".deleted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := base.LoadRun(context.Background(), "child-run"); err != nil || r == nil || r.WatcherCursors == nil {
		t.Fatalf("fixture: a bare read of the run beside its marker = %+v, %v; the witness needs the record and its cursor a bare read served", r, err)
	}
	restarted := New(NewEventHub(), &StoreInjector{Store: base}, "child-run", Spec{Name: "watch", MaxEvals: 5}, cursor.eval, nil)
	restarted.ctx = context.Background()
	if restarted.restoreCursor() {
		t.Fatalf("a cursor was restored from a run whose deletion began: ready %v, %d intervention(s)", restarted.cursorReady, restarted.cursor.InterventionSequence)
	}
}

// watchedRun is a store whose run "child-run" was watched once: the watch
// intervened once and persisted its cursor. It returns the store and the
// watch's evaluator, for a restarted watcher.
type watchedCursor struct{ eval *scriptedEval }

func watchedRun(t *testing.T) (*store.FilesystemRunStore, watchedCursor) {
	t.Helper()
	base, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.CreateRun(context.Background(), "child-run", "wf", nil); err != nil {
		t.Fatal(err)
	}
	eval := &scriptedEval{decisions: []*Decision{{Intervene: true, Message: "fix it"}}}
	trigger := &store.Event{Type: store.EventToolError, NodeID: "agent", Data: map[string]any{"error": "stuck"}}
	first := New(NewEventHub(), &StoreInjector{Store: base}, "child-run", Spec{Name: "watch", MaxEvals: 5}, eval, nil)
	first.ctx = context.Background()
	first.ingest(&store.Event{Type: store.EventNodeStarted, NodeID: "agent"})
	first.ingest(trigger)
	first.evaluate("monitor matched: "+RenderEvent(trigger), true)
	if first.cursor.InterventionSequence != 1 {
		t.Fatalf("fixture: the first watch recorded %d intervention(s), want 1", first.cursor.InterventionSequence)
	}
	return base, watchedCursor{eval: eval}
}
