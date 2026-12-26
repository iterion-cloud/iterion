package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The engine's status writers of the node loop and after it — a node's
// failure, a fail node, the run's finish, an operator's pause, a
// child-resource restore — reach a stale engine as late as its stops do: a
// successor acquired the run after this engine's lease lapsed. While the
// engine holds an execution grant each lands only on this execution's own
// document; on any other it writes nothing, announces nothing, fires no hook
// and hands back the outcome the document records.

// statusWriterStore runs afterSave once, right after the first checkpoint
// save that carries an owner lands — the operator pause's checkpoint, which
// goes before its status write. It hands the store's capabilities through.
type statusWriterStore struct {
	store.RunStore
	mu        sync.Mutex
	afterSave func()
	saved     bool
}

func (s *statusWriterStore) Unwrap() store.RunStore { return s.RunStore }

func (s *statusWriterStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	err := s.RunStore.SaveCheckpoint(ctx, id, cp)
	s.mu.Lock()
	run := err == nil && !s.saved && s.afterSave != nil
	if run {
		s.saved = true
	}
	s.mu.Unlock()
	if _, owned := store.ModelCheckpointOwner(ctx); run && owned {
		s.afterSave()
	}
	return err
}

// statusWriter is one of the engine's fenced status writers, driven on rs,
// whose context carries this engine's grant.
type statusWriter struct {
	name string
	// status and code are what the writer records on this execution's own
	// document; hooked, whether it fires the park hook there.
	status store.RunStatus
	code   store.FailureCode
	hooked bool
	// late moves the run after the writer's own checkpoint save, which the
	// operator pause makes before its status write.
	late  bool
	write func(e *Engine, rs *runState) error
}

func statusWriters() []statusWriter {
	nodeErr := func() error { return &RuntimeError{Code: ErrCodeExecutionFailed, Message: "boom"} }
	return []statusWriter{
		{name: "failRunErr", status: store.RunStatusFailed, code: ErrCodeExecutionFailed, write: func(e *Engine, rs *runState) error {
			return e.failRunErr(rs.ctx, rs.runID, "step", nodeErr())
		}},
		{name: "failRun", status: store.RunStatusFailed, code: ErrCodeExecutionFailed, write: func(e *Engine, rs *runState) error {
			return e.failRun(rs.ctx, rs.runID, "step", "boom")
		}},
		{name: "failRunWithCheckpoint", status: store.RunStatusFailedResumable, code: ErrCodeExecutionFailed, hooked: true, write: func(e *Engine, rs *runState) error {
			return e.failRunWithCheckpoint(rs, "step", "boom")
		}},
		{name: "failRunErrWithCheckpoint", status: store.RunStatusFailedResumable, code: ErrCodeExecutionFailed, hooked: true, write: func(e *Engine, rs *runState) error {
			return e.failRunErrWithCheckpoint(rs, "step", nodeErr())
		}},
		{name: "failRunDeliberate", status: store.RunStatusFailed, code: store.FailureFailNode, write: func(e *Engine, rs *runState) error {
			return e.failRunDeliberate(rs, "fail", failNodeOutcome{reason: deliberateFailReason, code: store.FailureFailNode})
		}},
		{name: "failRunDeliberate-resumable", status: store.RunStatusFailedResumable, code: store.FailureFailNode, hooked: true, write: func(e *Engine, rs *runState) error {
			rs.selectedIncoming["fail"] = []store.IncomingEdge{{From: "step"}}
			return e.failRunDeliberate(rs, "fail", failNodeOutcome{reason: deliberateFailReason, code: store.FailureFailNode, resumable: true})
		}},
		{name: "publishRunFinished", status: store.RunStatusFinished, write: func(e *Engine, rs *runState) error {
			return e.publishRunFinished(rs.ctx, rs.runID)
		}},
		{name: "recordResourceRestoreFailure", status: store.RunStatusFailedResumable, code: store.FailureResourceRestore, hooked: true, write: func(e *Engine, rs *runState) error {
			return e.recordResourceRestoreFailure(rs.ctx, rs.runID, nil, errors.New("restore: rename failed"))
		}},
		{name: "pauseOperatorWithCheckpoint", status: store.RunStatusPausedOperator, late: true, write: func(e *Engine, rs *runState) error {
			return e.pauseOperatorWithCheckpoint(rs, "step", "operator", "", nil)
		}},
	}
}

func statusWriterWF() *ir.Workflow {
	return &ir.Workflow{Name: "status_writers", Entry: "step",
		Nodes: map[string]ir.Node{
			"step": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step"}},
			"fail": &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "step", To: "done"}}}
}

// statusWriterFixture is a running run this engine holds an execution grant
// on, the engine and a runState whose context carries the grant.
type statusWriterFixture struct {
	fs    store.RunStore
	s     *statusWriterStore
	e     *Engine
	rs    *runState
	mine  *correctionExecution
	hooks int
}

const statusWriterRun = "run-status-writer"

func newStatusWriterFixture(t *testing.T) *statusWriterFixture {
	t.Helper()
	f := &statusWriterFixture{fs: tmpStore(t)}
	seedRunningResume(t, f.fs, statusWriterRun)
	var ctx context.Context
	f.mine, ctx = grantedRun(t, f.fs, statusWriterRun)
	f.s = &statusWriterStore{RunStore: f.fs}
	f.e = New(statusWriterWF(), f.s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir()),
		WithOnResumablePark(func(context.Context, store.FailureCode, error) { f.hooks++ }))
	f.rs = f.e.newRunState(statusWriterRun, nil)
	f.rs.ctx = ctx
	return f
}

// endEvents are the run_failed, run_cancelled, run_finished and run_paused
// events of runID's timeline.
func endEvents(t *testing.T, s store.RunStore, runID string) []string {
	t.Helper()
	var out []string
	for _, ev := range timelineOf(t, s, runID) {
		switch ev.Type {
		case store.EventRunFailed, store.EventRunCancelled, store.EventRunFinished, store.EventRunPaused:
			out = append(out, fmt.Sprintf("%s%v", ev.Type, ev.Data))
		}
	}
	return out
}

// pauseAsSuccessor has the successor holding runID pause it for a human.
func pauseAsSuccessor(t *testing.T, s store.RunStore, runID string, succ store.RunExecutionAuthority) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Millisecond)
	cp := &store.Checkpoint{NodeID: "successor-gate", InteractionID: "successor-ix", PausedAt: &at}
	if err := s.PauseRun(store.WithModelCheckpointOwner(context.Background(), succ), runID, cp); err != nil {
		t.Fatalf("successor's pause: %v", err)
	}
}

// endAsSuccessor has the successor holding runID end it with status.
func endAsSuccessor(t *testing.T, s store.RunStore, runID string, status store.RunStatus) {
	t.Helper()
	cur, err := s.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.RunOutcomeExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch}
	if ok, _, err := store.AsRunOutcomeCASStore(s).UpdateRunOutcomeIf(context.Background(), runID, expected, status, "the successor's own end", store.RunOutcomeMeta{}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
		t.Fatalf("successor's end as %s = %t, %v", status, ok, err)
	}
}

// otherWriter is a document another writer leaves the run in before this
// engine's status write reaches it, and the class that write must hand back.
type otherWriter struct {
	name string
	move func(t *testing.T, s store.RunStore, runID string)
	want error
}

func otherWriters() []otherWriter {
	successor := func(then func(t *testing.T, s store.RunStore, runID string, succ store.RunExecutionAuthority)) func(t *testing.T, s store.RunStore, runID string) {
		return func(t *testing.T, s store.RunStore, runID string) {
			t.Helper()
			_, succ := acquireSuccessor(t, s, runID)
			if succ == nil {
				t.FailNow()
			}
			owned := store.WithModelCheckpointOwner(context.Background(), succ.authority)
			if err := s.SaveCheckpoint(owned, runID, &store.Checkpoint{NodeID: "successor-node"}); err != nil {
				t.Fatalf("successor's checkpoint: %v", err)
			}
			if then != nil {
				then(t, s, runID, succ.authority)
			}
		}
	}
	return []otherWriter{
		{name: "successor-running", move: successor(nil), want: errCorrectionOwnershipLost},
		{name: "successor-paused", move: successor(func(t *testing.T, s store.RunStore, runID string, succ store.RunExecutionAuthority) {
			pauseAsSuccessor(t, s, runID, succ)
		}), want: errCorrectionOwnershipLost},
		{name: "successor-finished", move: successor(func(t *testing.T, s store.RunStore, runID string, _ store.RunExecutionAuthority) {
			endAsSuccessor(t, s, runID, store.RunStatusFinished)
		}), want: errCorrectionOwnershipLost},
		{name: "successor-failed", move: successor(func(t *testing.T, s store.RunStore, runID string, _ store.RunExecutionAuthority) {
			endAsSuccessor(t, s, runID, store.RunStatusFailed)
		}), want: errCorrectionOwnershipLost},
		{name: "publisher-cancel", move: func(t *testing.T, s store.RunStore, runID string) {
			t.Helper()
			if ok, err := s.UpdateRunStatusIf(context.Background(), runID, store.RunStatusCancelled, "cancelled by its operator", []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
				t.Fatalf("publisher's cancel = %t, %v", ok, err)
			}
		}, want: ErrRunCancelled},
		{name: "drain-verdict", move: func(t *testing.T, s store.RunStore, runID string) {
			t.Helper()
			if ok, err := s.UpdateRunStatusIfCoded(context.Background(), runID, store.RunStatusFailedResumable, "server drained", store.FailureInterrupted, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
				t.Fatalf("drain verdict = %t, %v", ok, err)
			}
		}, want: ErrRunInterrupted},
	}
}

// Each fenced status writer over a document another writer left: the
// document stands — status, epoch, outcome, checkpoint — no end is
// announced, no park hook fires, and the error is the document's class: the
// ownership loss for a successor that holds or ended the run, the cancel for
// the publisher's, the interruption for a drain's verdict, which the runner
// re-offers.
func TestStatusWritersLeaveAnotherWritersDocument(t *testing.T) {
	for _, w := range statusWriters() {
		for _, other := range otherWriters() {
			t.Run(w.name+"/"+other.name, func(t *testing.T) {
				f := newStatusWriterFixture(t)
				if w.late {
					f.s.afterSave = func() { other.move(t, f.fs, statusWriterRun) }
				} else {
					other.move(t, f.fs, statusWriterRun)
				}
				var held *store.Run
				before := 0
				if !w.late {
					var err error
					if held, err = f.fs.LoadRun(context.Background(), statusWriterRun); err != nil {
						t.Fatal(err)
					}
					before = len(endEvents(t, f.fs, statusWriterRun))
				}
				err := w.write(f.e, f.rs)
				if w.late {
					if !f.s.saved {
						t.Fatal("fixture: the writer saved no owned checkpoint before its status")
					}
					var lerr error
					if held, lerr = f.fs.LoadRun(context.Background(), statusWriterRun); lerr != nil {
						t.Fatal(lerr)
					}
				}
				got, lerr := f.fs.LoadRun(context.Background(), statusWriterRun)
				if lerr != nil {
					t.Fatal(lerr)
				}
				if got.Status != held.Status || got.ExecutionEpoch != held.ExecutionEpoch || got.FailureCode != held.FailureCode || got.Error != held.Error || checkpointNode(got) != checkpointNode(held) {
					t.Fatalf("WRONG_OWNER_WRITE: %s wrote over %s's document: %s/%q (%q) at %s, checkpoint %q — want %s/%q at %s, checkpoint %q",
						w.name, other.name, got.Status, got.FailureCode, got.Error, got.ExecutionEpoch, checkpointNode(got), held.Status, held.FailureCode, held.ExecutionEpoch, checkpointNode(held))
				}
				if ends := endEvents(t, f.fs, statusWriterRun); !w.late && len(ends) != before {
					t.Fatalf("ANNOUNCED_OVER_ANOTHER: %s announced %v over %s's document", w.name, ends[before:], other.name)
				} else if w.late && len(ends) != 0 {
					t.Fatalf("ANNOUNCED_OVER_ANOTHER: %s announced %v over %s's document", w.name, ends, other.name)
				}
				if f.hooks != 0 {
					t.Fatalf("HOOK_OVER_ANOTHER: %s fired the park hook %d time(s) over %s's document", w.name, f.hooks, other.name)
				}
				if !errors.Is(err, other.want) {
					t.Fatalf("WRONG_CLASS: %s over %s's document returned %v, want %v", w.name, other.name, err, other.want)
				}
				if other.want != errCorrectionOwnershipLost && errors.Is(err, errCorrectionOwnershipLost) {
					t.Fatalf("WRONG_CLASS: %s over %s's document returned the ownership loss %v: the runner would drop what it must %v", w.name, other.name, err, other.want)
				}
			})
		}
	}
}

// Each fenced status writer on this execution's own document lands: its
// status and code, its end announced, the park hook where it parks, and the
// writer's own error — never the ownership loss.
func TestStatusWritersLandOnTheirOwnDocument(t *testing.T) {
	for _, w := range statusWriters() {
		t.Run(w.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			err := w.write(f.e, f.rs)
			got, lerr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if got.Status != w.status || got.FailureCode != w.code {
				t.Fatalf("OWN_WRITE_LOST: %s left %s/%q (%q), want %s/%q", w.name, got.Status, got.FailureCode, got.Error, w.status, w.code)
			}
			if len(endEvents(t, f.fs, statusWriterRun)) != 1 {
				t.Fatalf("OWN_WRITE_UNANNOUNCED: %s's timeline carries %v, want its one end", w.name, endEvents(t, f.fs, statusWriterRun))
			}
			if want := map[bool]int{true: 1, false: 0}[w.hooked]; f.hooks != want {
				t.Fatalf("%s fired the park hook %d time(s), want %d", w.name, f.hooks, want)
			}
			if errors.Is(err, errCorrectionOwnershipLost) {
				t.Fatalf("%s on its own document returned the ownership loss: %v", w.name, err)
			}
			if !f.mine.ownsEpoch(got.ExecutionEpoch) {
				t.Fatalf("OWN_EPOCH_UNNOTED: %s left the run at %s, which this execution does not hold as its own", w.name, got.ExecutionEpoch)
			}
		})
	}
}

// branchPauseOwn pauses the run as a branch of this execution does, at the
// epoch it nominates, and records that epoch as this execution's own.
func branchPauseOwn(t *testing.T, f *statusWriterFixture) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Millisecond)
	cp := &store.Checkpoint{NodeID: "fan", InteractionID: "gate-ix", PausedAt: &at}
	pauseCtx, owner := store.WithModelBranchPause(context.Background(), f.mine.authority)
	if err := f.fs.PauseRun(pauseCtx, statusWriterRun, cp); err != nil {
		t.Fatalf("branch pause: %v", err)
	}
	f.mine.noteOwnEpoch(owner.Epoch)
}

// An undecided effect is recorded over what the run says unless a newer
// execution holds or ended it: over this execution's own branch pause (the
// sibling's pause must not stand over a branch that may run again), over the
// publisher's cancel and over a drain's verdict — status and code alone,
// the document's checkpoint kept — but never over a successor that runs,
// waits paused or finished.
func TestAnUndecidedEffectIsRecordedOverAStoppedRunOnly(t *testing.T) {
	undecided := func() error {
		return &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "the command may still run"}
	}
	for _, tc := range []struct {
		name    string
		move    func(t *testing.T, f *statusWriterFixture)
		lands   bool
		keepsCP bool
	}{
		{name: "own-branch-pause", move: branchPauseOwn, lands: true},
		{name: "publisher-cancel", move: func(t *testing.T, f *statusWriterFixture) { otherWriters()[4].move(t, f.fs, statusWriterRun) }, lands: true, keepsCP: true},
		{name: "drain-verdict", move: func(t *testing.T, f *statusWriterFixture) { otherWriters()[5].move(t, f.fs, statusWriterRun) }, lands: true, keepsCP: true},
		{name: "successor-running", move: func(t *testing.T, f *statusWriterFixture) { otherWriters()[0].move(t, f.fs, statusWriterRun) }},
		{name: "successor-paused", move: func(t *testing.T, f *statusWriterFixture) { otherWriters()[1].move(t, f.fs, statusWriterRun) }},
		{name: "successor-finished", move: func(t *testing.T, f *statusWriterFixture) { otherWriters()[2].move(t, f.fs, statusWriterRun) }},
	} {
		for _, writer := range []string{"failRunErrWithCheckpoint", "failRunErr"} {
			t.Run(writer+"/"+tc.name, func(t *testing.T) {
				f := newStatusWriterFixture(t)
				tc.move(t, f)
				held, err := f.fs.LoadRun(context.Background(), statusWriterRun)
				if err != nil {
					t.Fatal(err)
				}
				var werr error
				want := store.RunStatusFailedResumable
				if writer == "failRunErr" {
					werr = f.e.failRunErr(f.rs.ctx, statusWriterRun, "tool", undecided())
					want = store.RunStatusFailed
				} else {
					werr = f.e.failRunErrWithCheckpoint(f.rs, "tool", undecided())
				}
				got, lerr := f.fs.LoadRun(context.Background(), statusWriterRun)
				if lerr != nil {
					t.Fatal(lerr)
				}
				if !tc.lands {
					if got.Status != held.Status || got.ExecutionEpoch != held.ExecutionEpoch || got.FailureCode != held.FailureCode {
						t.Fatalf("WRONG_OWNER_WRITE: the undecided effect replaced %s's %s/%q with %s/%q", tc.name, held.Status, held.FailureCode, got.Status, got.FailureCode)
					}
					if !errors.Is(werr, errCorrectionOwnershipLost) {
						t.Fatalf("err = %v, want the ownership loss", werr)
					}
					return
				}
				if got.Status != want || got.FailureCode != ErrCodeAmbiguousEffect {
					t.Fatalf("UNDECIDED_DROPPED: over %s the run reads %s/%q, want %s/%q: a resume may run the command again", tc.name, got.Status, got.FailureCode, want, ErrCodeAmbiguousEffect)
				}
				if tc.keepsCP && checkpointNode(got) != checkpointNode(held) {
					t.Fatalf("the undecided effect over %s replaced its checkpoint %q with %q", tc.name, checkpointNode(held), checkpointNode(got))
				}
			})
		}
	}
}

// A child-resource restore that fails after this execution ended its run —
// a failure, a park, an operator's pause, its trunk's or a branch's pause —
// is recorded over that end: the run as this execution's own writes left
// it.
func TestARestoreFailureLandsOverTheExecutionsOwnEnd(t *testing.T) {
	for _, end := range []struct {
		name string
		do   func(t *testing.T, f *statusWriterFixture)
	}{
		{"own-failure", func(t *testing.T, f *statusWriterFixture) {
			_ = f.e.failRunErr(f.rs.ctx, statusWriterRun, "step", &RuntimeError{Code: ErrCodeExecutionFailed, Message: "boom"})
		}},
		{"own-park", func(t *testing.T, f *statusWriterFixture) { _ = f.e.failRunWithCheckpoint(f.rs, "step", "boom") }},
		{"own-operator-pause", func(t *testing.T, f *statusWriterFixture) {
			_ = f.e.pauseOperatorWithCheckpoint(f.rs, "step", "operator", "", nil)
		}},
		{"own-trunk-pause", func(t *testing.T, f *statusWriterFixture) {
			at := time.Now().UTC().Truncate(time.Millisecond)
			cp := &store.Checkpoint{NodeID: "gate", InteractionID: "gate-ix", PausedAt: &at}
			pauseCtx := checkpointOwnerContext(f.rs.ctx, statusWriterRun)
			if err := f.fs.PauseRun(pauseCtx, statusWriterRun, cp); err != nil {
				t.Fatal(err)
			}
			f.e.noteOwnPause(pauseCtx, statusWriterRun, cp)
		}},
		{"own-branch-pause", branchPauseOwn},
		{"own-cancel", func(t *testing.T, f *statusWriterFixture) {
			if ok, err := f.e.recordFailureStatusIf(f.rs.ctx, statusWriterRun, store.RunStatusCancelled, "run cancelled", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
				t.Fatalf("own cancel = %t, %v", ok, err)
			}
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			end.do(t, f)
			prior, err := f.fs.LoadRun(context.Background(), statusWriterRun)
			if err != nil || prior.Status == store.RunStatusRunning {
				t.Fatalf("fixture: the execution's own end did not land: %+v, %v", prior, err)
			}
			hooks := f.hooks
			rerr := f.e.recordResourceRestoreFailure(f.rs.ctx, statusWriterRun, nil, errors.New("restore: rename failed"))
			got, lerr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if got.Status != store.RunStatusFailedResumable || got.FailureCode != store.FailureResourceRestore {
				t.Fatalf("RESTORE_FAILURE_LOST: over this execution's %s (%s) the run reads %s/%q, want failed_resumable/%q", end.name, prior.Status, got.Status, got.FailureCode, store.FailureResourceRestore)
			}
			var rt *RuntimeError
			if !errors.As(rerr, &rt) || rt.Code != ErrCodeResourceRestore || f.hooks != hooks+1 {
				t.Fatalf("err = %v, hooks %d→%d: want the restore failure and its park hook", rerr, hooks, f.hooks)
			}
		})
	}
}

// The operator's cancel ends the run whatever execution holds it: a stale
// engine's cancel lands over a successor's running document, as the
// status compare-and-set it is, and the epoch it left the run at is this
// execution's own.
func TestTheOperatorsCancelEndsTheRunWhateverExecutionHoldsIt(t *testing.T) {
	f := newStatusWriterFixture(t)
	otherWriters()[0].move(t, f.fs, statusWriterRun)
	cancellable := []store.RunStatus{store.RunStatusRunning, store.RunStatusPausedWaitingHuman, store.RunStatusPausedOperator, store.RunStatusFailedResumable}
	ok, err := f.e.recordFailureStatusIf(f.rs.ctx, statusWriterRun, store.RunStatusCancelled, "run cancelled", store.FailureCancelled, cancellable)
	got, lerr := f.fs.LoadRun(context.Background(), statusWriterRun)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if err != nil || !ok || got.Status != store.RunStatusCancelled {
		t.Fatalf("the operator's cancel over a successor = %t, %v, run %s: want it recorded", ok, err, got.Status)
	}
	if !f.mine.ownsEpoch(got.ExecutionEpoch) {
		t.Fatalf("OWN_EPOCH_UNNOTED: the cancel this execution recorded left the run at %s, not held as its own", got.ExecutionEpoch)
	}
}

// stopOutcomeOf, for an engine that holds the run's execution grant, reads a
// document at another epoch than the grant's: this execution's own record
// by its class; a run another execution holds or ended as the ownership
// loss; a run another writer stopped resumable — the publisher's cancel, a
// drain's verdict — by setupErrFrom, so the cancel stays acked and the
// interruption re-offered.
func TestStopOutcomeOfReadsWhoseDocumentItIs(t *testing.T) {
	cause := errors.New("this engine's stop")
	const foreign, own = "epoch-foreign", "epoch-own"
	for _, tc := range []struct {
		status store.RunStatus
		code   store.FailureCode
		epoch  string
		want   error
		loss   bool
	}{
		{store.RunStatusPausedWaitingHuman, "", own, ErrRunPaused, false},
		{store.RunStatusPausedOperator, "", own, ErrRunPausedOperator, false},
		{store.RunStatusFailed, ErrCodeExecutionFailed, own, cause, false},
		{store.RunStatusFailedResumable, store.FailureInterrupted, own, ErrRunInterrupted, false},
		{store.RunStatusRunning, "", foreign, errCorrectionOwnershipLost, true},
		{store.RunStatusPausedWaitingHuman, "", foreign, errCorrectionOwnershipLost, true},
		{store.RunStatusPausedOperator, "", foreign, errCorrectionOwnershipLost, true},
		{store.RunStatusFinished, "", foreign, errCorrectionOwnershipLost, true},
		{store.RunStatusFailed, ErrCodeExecutionFailed, foreign, errCorrectionOwnershipLost, true},
		{store.RunStatusFailedResumable, store.FailureInterrupted, foreign, ErrRunInterrupted, false},
		{store.RunStatusCancelled, store.FailureCancelled, foreign, ErrRunCancelled, false},
	} {
		t.Run(string(tc.status)+"/"+tc.epoch, func(t *testing.T) {
			x := &correctionExecution{authority: store.RunExecutionAuthority{RunID: "r", Epoch: "epoch-grant"}}
			x.noteOwnEpoch(own)
			ctx := context.WithValue(context.Background(), correctionExecutionKey{}, x)
			got := stopOutcomeOf(ctx, &store.Run{ID: "r", Status: tc.status, FailureCode: tc.code, ExecutionEpoch: tc.epoch}, cause)
			if !errors.Is(got, tc.want) || errors.Is(got, errCorrectionOwnershipLost) != tc.loss {
				t.Fatalf("stopOutcomeOf(%s at %s) = %v, want %v (ownership loss: %t)", tc.status, tc.epoch, got, tc.want, tc.loss)
			}
		})
	}
}

// stopAfterEvent runs hook once, right after the event typ of node (any node
// when empty) lands.
type stopAfterEvent struct {
	store.RunStore
	typ  store.EventType
	node string
	hook func()
	once sync.Once
}

func (s *stopAfterEvent) Unwrap() store.RunStore { return s.RunStore }

func (s *stopAfterEvent) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	appended, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == s.typ && (s.node == "" || e.NodeID == s.node) {
		s.once.Do(s.hook)
	}
	return appended, err
}

// computeFailureWF fails at its entry, a compute node whose expression cannot
// evaluate: a node failure no executor's accounting sees first.
func computeFailureWF(t *testing.T) func() *ir.Workflow {
	return func() *ir.Workflow {
		bad, err := expr.Parse("sum('not an array')")
		if err != nil {
			t.Fatalf("parse compute expr: %v", err)
		}
		return &ir.Workflow{Name: "epoch_fence_launch", Entry: "derive",
			Nodes: map[string]ir.Node{
				"derive": &ir.ComputeNode{BaseNode: ir.BaseNode{ID: "derive"}, Exprs: []*ir.ComputeExpr{{Key: "total", AST: bad, Raw: "sum('not an array')"}}},
				"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			},
			Edges: []*ir.Edge{{From: "derive", To: "done"}}}
	}
}

// A correction-capable launch whose lease lapsed while it reached its done
// node, its fail node or a node's failure, once a successor holds the run:
// the run's finish, the fail node's record and the node's failure leave the
// successor's document alone, and the launch hands back the ownership loss.
func TestALaunchOverASuccessorLeavesItsDocumentAtItsEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		wf   func() *ir.Workflow
		typ  store.EventType
		node string
	}{
		{name: "done-node", wf: epochFenceLaunchWF, typ: store.EventNodeFinished, node: "done"},
		{name: "fail-node", wf: func() *ir.Workflow {
			wf := epochFenceLaunchWF()
			wf.Nodes["done"] = &ir.FailNode{BaseNode: ir.BaseNode{ID: "done"}}
			return wf
		}, typ: store.EventNodeFinished, node: "done"},
		{name: "node-failure", wf: computeFailureWF(t), typ: store.EventRunStarted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-launch-end-over-successor"
			if _, err := fs.CreateRun(context.Background(), runID, "epoch_fence_launch", nil); err != nil {
				t.Fatal(err)
			}
			var held *store.Run
			s := &stopAfterEvent{RunStore: fs, typ: tc.typ, node: tc.node}
			s.hook = func() { held = takeOver(t, fs, runID) }
			stub := newStubExecutor()
			stub.on("step", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
			e := New(tc.wf(), s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()), WithLogger(iterlog.Nop()))
			err := e.Run(t.Context(), runID, nil)
			if held == nil {
				t.Fatal("fixture: the successor never acquired the run")
			}
			checkSuccessorIntact(t, fs, runID, held, err)
			for _, ev := range timelineOf(t, fs, runID) {
				if ev.Type == store.EventRunFinished {
					t.Fatalf("ANNOUNCED_OVER_ANOTHER: run_finished over the successor's document: %v", ev.Data)
				}
			}
		})
	}
}

// A prepared birth's stop records its failure text through the engine's
// scrubber: a secret the cause carried reaches the run document as its
// placeholder.
func TestAPreparedStopRecordsTheScrubbedText(t *testing.T) {
	fs := tmpStore(t)
	const runID = "run-prepared-stop-scrub"
	seedRunningResume(t, fs, runID)
	_, granted := grantedRun(t, fs, runID)
	ctx, cancel := context.WithCancel(granted)
	cancel()
	e := &Engine{store: fs, executor: scrubbingAccountingExecutor{newStubExecutor()}, logger: iterlog.Nop()}
	cause := fmt.Errorf("publish: token=hunter2: %w", context.Canceled)
	opts, err := preparedStopOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	stopErr := e.stopPreparedEntry(ctx, runID, &store.PreparedRunInvocation{}, cause, opts)
	got, lerr := fs.LoadRun(context.Background(), runID)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if got.Status != store.RunStatusCancelled {
		t.Fatalf("fixture: the prepared stop left %s (%v), want cancelled", got.Status, stopErr)
	}
	if strings.Contains(got.Error, "hunter2") || !strings.Contains(got.Error, "[REDACTED]") {
		t.Fatalf("SECRET_PERSISTED: the prepared stop recorded %q", got.Error)
	}
}

// beforeSaveStore runs before once, right before the engine's first
// checkpoint save reaches the store.
type beforeSaveStore struct {
	store.RunStore
	before func()
	once   sync.Once
}

func (s *beforeSaveStore) Unwrap() store.RunStore { return s.RunStore }

func (s *beforeSaveStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.once.Do(s.before)
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

// A checkpointed failure that read the run as its own, then met a successor
// that acquired it before the checkpoint reached the store: the checkpoint is
// owned by the epoch the failure read, so it lands nowhere, and the status
// declines after it.
func TestAFailureCheckpointDeclinesASuccessorAfterItsRead(t *testing.T) {
	f := newStatusWriterFixture(t)
	var held *store.Run
	racing := &beforeSaveStore{RunStore: f.fs, before: func() { held = takeOver(t, f.fs, statusWriterRun) }}
	f.e.store = racing
	err := f.e.failRunWithCheckpoint(f.rs, "step", "boom")
	if held == nil {
		t.Fatal("fixture: the successor never acquired the run between the read and the checkpoint")
	}
	checkSuccessorIntact(t, f.fs, statusWriterRun, held, err)
}

// afterOutcomeStore runs after once, right after the first outcome
// compare-and-set lands.
type afterOutcomeStore struct {
	store.RunStore
	after func()
	once  sync.Once
}

func (s *afterOutcomeStore) Unwrap() store.RunStore { return s.RunStore }

func (s *afterOutcomeStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	changed, epoch, err := store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, runErr, meta, from)
	if changed && err == nil {
		s.once.Do(s.after)
	}
	return changed, epoch, err
}

// An outcome write notes only the epoch its atomic CAS returns. A following
// operator cancel has another epoch, so a later write declines over it.
func TestAnOutcomeReadBackAfterAnotherWriterNotesNothing(t *testing.T) {
	f := newStatusWriterFixture(t)
	f.e.store = &afterOutcomeStore{RunStore: f.fs, after: func() {
		if ok, err := f.fs.UpdateRunStatusIf(context.Background(), statusWriterRun, store.RunStatusCancelled, "cancelled by its operator", []store.RunStatus{store.RunStatusFailedResumable}); err != nil || !ok {
			t.Errorf("operator's cancel of the park = %t, %v", ok, err)
		}
	}}
	_ = f.e.failRunWithCheckpoint(f.rs, "step", "boom")
	cancelled, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil || cancelled.Status != store.RunStatusCancelled {
		t.Fatalf("fixture: the operator's cancel did not follow the park: %+v, %v", cancelled, err)
	}
	if f.mine.ownsEpoch(cancelled.ExecutionEpoch) {
		t.Fatalf("WRONG_EPOCH_NOTED: the operator's cancel at %s reads as this execution's own", cancelled.ExecutionEpoch)
	}
	rerr := f.e.recordResourceRestoreFailure(f.rs.ctx, statusWriterRun, nil, errors.New("restore: rename failed"))
	got, lerr := f.fs.LoadRun(context.Background(), statusWriterRun)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if got.Status != store.RunStatusCancelled || !errors.Is(rerr, ErrRunCancelled) {
		t.Fatalf("WRONG_OWNER_WRITE: the restore failure over the operator's cancel left %s (%v)", got.Status, rerr)
	}
}

// The trunk's pause is read back as this execution's own only for the very
// pause it wrote: that interaction, at that instant, still paused.
func TestAPauseReadBackOfAnotherPauseNotesNothing(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	later := at.Add(time.Second)
	for _, tc := range []struct {
		name  string
		wrote *store.Checkpoint
		own   bool
	}{
		{"its-own-pause", &store.Checkpoint{NodeID: "gate", InteractionID: "gate-ix", PausedAt: &at}, true},
		{"another-interaction", &store.Checkpoint{NodeID: "gate", InteractionID: "other-ix", PausedAt: &at}, false},
		{"another-instant", &store.Checkpoint{NodeID: "gate", InteractionID: "gate-ix", PausedAt: &later}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			cp := &store.Checkpoint{NodeID: "gate", InteractionID: "gate-ix", PausedAt: &at}
			if err := f.fs.PauseRun(checkpointOwnerContext(f.rs.ctx, statusWriterRun), statusWriterRun, cp); err != nil {
				t.Fatal(err)
			}
			f.e.noteOwnPause(f.rs.ctx, statusWriterRun, tc.wrote)
			got, err := f.fs.LoadRun(context.Background(), statusWriterRun)
			if err != nil {
				t.Fatal(err)
			}
			if f.mine.ownsEpoch(got.ExecutionEpoch) != tc.own {
				t.Fatalf("noteOwnPause(%s) noted the pause as own: %t, want %t", tc.name, !tc.own, tc.own)
			}
		})
	}
	// A resume queued over the pause keeps its pointer (CarriesPausePointer):
	// the queued run is the resume's, not this execution's pause.
	t.Run("queued-over-the-pause", func(t *testing.T) {
		f := newStatusWriterFixture(t)
		cp := &store.Checkpoint{NodeID: "gate", InteractionID: "gate-ix", PausedAt: &at}
		if err := f.fs.PauseRun(checkpointOwnerContext(f.rs.ctx, statusWriterRun), statusWriterRun, cp); err != nil {
			t.Fatal(err)
		}
		if ok, err := f.fs.UpdateRunStatusIf(context.Background(), statusWriterRun, store.RunStatusQueued, "", []store.RunStatus{store.RunStatusPausedWaitingHuman}); err != nil || !ok {
			t.Fatalf("resume's queued flip = %t, %v", ok, err)
		}
		f.e.noteOwnPause(f.rs.ctx, statusWriterRun, cp)
		got, err := f.fs.LoadRun(context.Background(), statusWriterRun)
		if err != nil {
			t.Fatal(err)
		}
		if got.Checkpoint == nil || got.Checkpoint.InteractionID != cp.InteractionID {
			t.Fatalf("fixture: the queued run lost the pause pointer: %+v", got.Checkpoint)
		}
		if f.mine.ownsEpoch(got.ExecutionEpoch) {
			t.Fatal("WRONG_EPOCH_NOTED: noteOwnPause noted a resume's queued run as a pause of its own")
		}
	})
}

// The node loop's human pause is this execution's own: the epoch it left the
// run at reads as such, so a write that follows it — a child-resource
// restore — lands there.
func TestATrunkPauseIsTheExecutionsOwn(t *testing.T) {
	f := newStatusWriterFixture(t)
	if err := f.e.doPause(f.rs, "step", map[string]any{"question": "proceed?"}, nil, pauseInfo{}); err != nil {
		t.Fatalf("doPause: %v", err)
	}
	got, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil || got.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("fixture: the pause did not land: %+v, %v", got, err)
	}
	if !f.mine.ownsEpoch(got.ExecutionEpoch) {
		t.Fatalf("OWN_EPOCH_UNNOTED: the trunk's pause left the run at %s, not held as this execution's own", got.ExecutionEpoch)
	}
}

var errReviewOutcomeStorage = errors.New("outcome storage unavailable")

type reviewOutcomeErrorStore struct{ store.RunStore }

func (s reviewOutcomeErrorStore) Unwrap() store.RunStore { return s.RunStore }
func (s reviewOutcomeErrorStore) UpdateRunOutcomeIf(context.Context, string, store.RunOutcomeExpectation, store.RunStatus, string, store.RunOutcomeMeta, []store.RunStatus) (bool, string, error) {
	return false, "", errReviewOutcomeStorage
}

func TestExecutionGrantRequiresOutcomeCAS(t *testing.T) {
	fs := tmpStore(t)
	seedRunningResume(t, fs, statusWriterRun)
	without := noOutcomeCASStore{RunStore: fs, inner: store.AsObservedExecutionStore(fs)}
	observed, err := fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := acquireCorrectionExecution(context.Background(), without, observed, store.ExecutionStart, time.Time{})
	if !errors.Is(err, ErrExecutionOutcomeCASUnavailable) || grant != nil {
		t.Fatalf("GRANT_WITHOUT_OUTCOME_CAS: grant=%v err=%v", grant, err)
	}
	got, err := fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecutionEpoch != observed.ExecutionEpoch || got.CASVersion != observed.CASVersion {
		t.Fatalf("GRANT_WITHOUT_OUTCOME_CAS: run changed from %s/%d to %s/%d", observed.ExecutionEpoch, observed.CASVersion, got.ExecutionEpoch, got.CASVersion)
	}
}

func TestOutcomeStoreErrorIsRetriedWithoutAnnouncement(t *testing.T) {
	for _, w := range statusWriters() {
		t.Run(w.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			f.e.store = reviewOutcomeErrorStore{RunStore: f.s}
			err := w.write(f.e, f.rs)
			if !errors.Is(err, errReviewOutcomeStorage) {
				t.Fatalf("STORAGE_ERROR_ACKED: returned %v, want storage error", err)
			}
			got, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if got.Status != store.RunStatusRunning {
				t.Fatalf("FAILED_CAS_CHANGED_STATUS: %s", got.Status)
			}
			if events := endEvents(t, f.fs, statusWriterRun); len(events) != 0 {
				t.Fatalf("FAILED_CAS_ANNOUNCED: %v", events)
			}
			if f.hooks != 0 {
				t.Fatalf("FAILED_CAS_HOOKED: %d", f.hooks)
			}
		})
	}
}

func TestUndecidedFailureLeavesSuccessorPark(t *testing.T) {
	f := newStatusWriterFixture(t)
	_, successor := acquireSuccessor(t, f.fs, statusWriterRun)
	if successor == nil {
		t.Fatal("successor did not acquire")
	}
	owned, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	ok, _, err := store.AsRunOutcomeCASStore(f.fs).UpdateRunOutcomeIf(context.Background(), statusWriterRun,
		store.RunOutcomeExpectation{Version: owned.CASVersion, Epoch: owned.ExecutionEpoch},
		store.RunStatusFailedResumable, "successor failure", store.RunOutcomeMeta{Code: store.FailureExecutionFailed}, []store.RunStatus{store.RunStatusRunning})
	if err != nil || !ok {
		t.Fatalf("successor park = %t, %v", ok, err)
	}
	before, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	stale := f.e.failRunErr(f.rs.ctx, statusWriterRun, "step", &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "undecided effect"})
	after, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.ExecutionEpoch != before.ExecutionEpoch || after.FailureCode != before.FailureCode || !errors.Is(stale, errCorrectionOwnershipLost) {
		t.Fatalf("SUCCESSOR_PARK_REPLACED: before=%s/%s/%s after=%s/%s/%s err=%v", before.Status, before.ExecutionEpoch, before.FailureCode, after.Status, after.ExecutionEpoch, after.FailureCode, stale)
	}
	if events := endEvents(t, f.fs, statusWriterRun); len(events) != 0 {
		t.Fatalf("STALE_FAILURE_ANNOUNCED: %v", events)
	}
}

func TestOwnOutcomeEpochSurvivesMetadataInterleave(t *testing.T) {
	f := newStatusWriterFixture(t)
	f.e.store = &afterOutcomeStore{RunStore: f.s, after: func() {
		r, err := f.fs.LoadRun(context.Background(), statusWriterRun)
		if err != nil {
			t.Fatal(err)
		}
		r.Name = "concurrent descriptive metadata"
		if err := f.fs.SaveRun(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}}
	_ = f.e.failRunErr(f.rs.ctx, statusWriterRun, "step", &RuntimeError{Code: ErrCodeExecutionFailed, Message: "first failure"})
	before, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	if !f.mine.ownsEpoch(before.ExecutionEpoch) {
		t.Fatalf("OWN_EPOCH_NOT_NOTED: %s", before.ExecutionEpoch)
	}
	_ = f.e.recordResourceRestoreFailure(f.rs.ctx, statusWriterRun, nil, errors.New("restore failed"))
	after, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.RunStatusFailedResumable || after.FailureCode != store.FailureResourceRestore {
		t.Fatalf("OWN_RESTORE_LOST: %s/%s", after.Status, after.FailureCode)
	}
}

type reviewBeforePauseStore struct {
	store.RunStore
	before func()
	once   sync.Once
}

func (s *reviewBeforePauseStore) Unwrap() store.RunStore { return s.RunStore }
func (s *reviewBeforePauseStore) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.once.Do(s.before)
	return s.RunStore.PauseRun(ctx, id, cp)
}

func TestHumanPauseAnnouncesOnlyAfterStatusLands(t *testing.T) {
	t.Run("trunk", func(t *testing.T) {
		f := newStatusWriterFixture(t)
		otherWriters()[0].move(t, f.fs, statusWriterRun)
		err := f.e.doPause(f.rs, "step", map[string]any{"question": "continue?"}, nil, pauseInfo{})
		if !errors.Is(err, errCorrectionOwnershipLost) {
			t.Fatalf("pause = %v, want ownership loss", err)
		}
		if events := endEvents(t, f.fs, statusWriterRun); len(events) != 0 {
			t.Fatalf("REFUSED_TRUNK_PAUSE_ANNOUNCED: %v", events)
		}
		for _, ev := range timelineOf(t, f.fs, statusWriterRun) {
			if ev.Type == store.EventHumanInputRequested || ev.Type == store.EventRunPaused {
				t.Fatalf("REFUSED_TRUNK_PAUSE_REQUESTED: %s", ev.Type)
			}
		}
	})
	t.Run("branch", func(t *testing.T) {
		fs := tmpStore(t)
		const runID = "review-branch-pause"
		if _, err := fs.CreateRun(context.Background(), runID, "review", nil); err != nil {
			t.Fatal(err)
		}
		var held *store.Run
		s := &reviewBeforePauseStore{RunStore: fs, before: func() { held = takeOver(t, fs, runID) }}
		wf, stub := parallelGateWorkflow()
		e := New(wf, s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()), WithLogger(iterlog.Nop()))
		_ = e.Run(t.Context(), runID, nil)
		if held == nil {
			t.Fatal("branch did not reach pause write")
		}
		got, err := fs.LoadRun(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != held.Status || got.ExecutionEpoch != held.ExecutionEpoch {
			t.Fatalf("branch changed successor: %s/%s", got.Status, got.ExecutionEpoch)
		}
		if events := endEvents(t, fs, runID); len(events) != 0 {
			t.Fatalf("REFUSED_BRANCH_PAUSE_ANNOUNCED: %v", events)
		}
		for _, ev := range timelineOf(t, fs, runID) {
			if ev.Type == store.EventHumanInputRequested || ev.Type == store.EventRunPaused {
				t.Fatalf("REFUSED_BRANCH_PAUSE_REQUESTED: %s", ev.Type)
			}
		}
	})
}

func TestPublicLaunchRefusesGrantWithoutOutcomeCAS(t *testing.T) {
	for _, tc := range []struct {
		name string
		wf   func() *ir.Workflow
	}{
		{"done", epochFenceLaunchWF},
		{"compute-error", computeFailureWF(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "review-public-launch"
			if _, err := fs.CreateRun(context.Background(), runID, "review", nil); err != nil {
				t.Fatal(err)
			}
			s := reviewGrantWithoutOutcomeCAS{RunStore: fs, ObservedExecutionStore: store.AsObservedExecutionStore(fs), RunDataHeaderStore: store.AsRunDataHeaderStore(fs)}
			e := New(tc.wf(), s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir()), WithLogger(iterlog.Nop()))
			err := e.Run(t.Context(), runID, nil)
			if !errors.Is(err, ErrExecutionOutcomeCASUnavailable) {
				t.Fatalf("GRANT_WITHOUT_CAS_LAUNCHED: err=%v", err)
			}
			if events := endEvents(t, fs, runID); len(events) != 0 {
				t.Fatalf("REFUSED_LAUNCH_ANNOUNCED: %v", events)
			}
			for _, ev := range timelineOf(t, fs, runID) {
				if ev.Type == store.EventNodeStarted || ev.Type == store.EventNodeFinished {
					t.Fatalf("REFUSED_LAUNCH_EXECUTED: %s", ev.Type)
				}
			}
		})
	}
}

type reviewGrantWithoutOutcomeCAS struct {
	store.RunStore
	store.ObservedExecutionStore
	store.RunDataHeaderStore
}

func TestPreparedQueuedGrantRequiresOutcomeCAS(t *testing.T) {
	fs := tmpStore(t)
	const id = "prepared-queued-without-outcome-cas"
	if _, err := fs.CreateRun(context.Background(), id, "review", nil); err != nil {
		t.Fatal(err)
	}
	observed, err := fs.LoadRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	without := noOutcomeCASStore{RunStore: fs, inner: store.AsObservedExecutionStore(fs)}
	e := &Engine{store: without}
	start := &preparedQueuedStart{runID: id, original: store.RunExecutionExpectation{Version: observed.CASVersion, Epoch: observed.ExecutionEpoch, Status: observed.Status, QueuedAt: observed.QueuedAt}}
	_, err = e.acquirePreparedQueuedStart(context.Background(), observed, start)
	if !errors.Is(err, ErrExecutionOutcomeCASUnavailable) || start.grant != nil {
		t.Fatalf("PREPARED_GRANT_WITHOUT_CAS: grant=%v err=%v", start.grant, err)
	}
}

func TestSpecializedResumeGrantRequiresOutcomeCAS(t *testing.T) {
	fs := tmpStore(t)
	seedRunningResume(t, fs, statusWriterRun)
	r, err := fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	without := noOutcomeCASStore{RunStore: fs, inner: store.AsObservedExecutionStore(fs)}
	e := New(statusWriterWF(), without, preparedAccountingExecutor{newStubExecutor()})
	ctx := e.beginCorrectionEntry(context.Background(), r)
	called := false
	_, err = e.casSpecializedResumeClaim(ctx, r, []store.RunStatus{r.Status}, func(context.Context, *store.Run) (bool, error) {
		called = true
		return true, nil
	})
	if !errors.Is(err, ErrExecutionOutcomeCASUnavailable) || called {
		t.Fatalf("SPECIALIZED_GRANT_WITHOUT_CAS: claim_called=%t err=%v", called, err)
	}
}

func TestUndecidedFailureLeavesNonResumableOutcome(t *testing.T) {
	f := newStatusWriterFixture(t)
	changed, err := f.fs.UpdateRunStatusIf(context.Background(), statusWriterRun, store.RunStatusFinished, "publisher finished", []store.RunStatus{store.RunStatusRunning})
	if err != nil || !changed {
		t.Fatalf("publisher finish = %t, %v", changed, err)
	}
	before, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	stale := f.e.failRunErr(f.rs.ctx, statusWriterRun, "step", &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "undecided effect"})
	after, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.ExecutionEpoch != before.ExecutionEpoch || after.FailureCode != before.FailureCode || !errors.Is(stale, errCorrectionOwnershipLost) {
		t.Fatalf("NONRESUMABLE_OUTCOME_REPLACED: before=%s/%s/%s after=%s/%s/%s err=%v", before.Status, before.ExecutionEpoch, before.FailureCode, after.Status, after.ExecutionEpoch, after.FailureCode, stale)
	}
}
