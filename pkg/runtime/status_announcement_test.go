package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

var errAnnouncementAppend = errors.New("event append unavailable")

type failedOutcomeEventStore struct {
	store.RunStore
	fail store.EventType
}

func (s failedOutcomeEventStore) Unwrap() store.RunStore { return s.RunStore }

func (s failedOutcomeEventStore) AppendEvent(ctx context.Context, id string, ev store.Event) (*store.Event, error) {
	if ev.Type == s.fail {
		return nil, errAnnouncementAppend
	}
	return s.RunStore.AppendEvent(ctx, id, ev)
}

func countOutcomeEvent(t *testing.T, s store.RunStore, id string, typ store.EventType) int {
	t.Helper()
	count := 0
	for _, ev := range timelineOf(t, s, id) {
		if ev.Type == typ {
			count++
		}
	}
	return count
}

// A failed pause announcement cannot convert the landed pause into a branch
// failure or a runner retry. The second announcement is still attempted.
func TestGrantedBranchPauseAnnouncementFailureKeepsPause(t *testing.T) {
	for _, failed := range []store.EventType{store.EventHumanInputRequested, store.EventRunPaused} {
		t.Run(string(failed), func(t *testing.T) {
			fs := tmpStore(t)
			const id = "branch-announcement-pause"
			if _, err := fs.CreateRun(context.Background(), id, "branch", nil); err != nil {
				t.Fatal(err)
			}
			wf, exec := parallelGateWorkflow()
			e := New(wf, failedOutcomeEventStore{RunStore: fs, fail: failed}, preparedAccountingExecutor{exec}, WithWorkDir(t.TempDir()))
			err := e.Run(context.Background(), id, nil)
			run, loadErr := fs.LoadRun(context.Background(), id)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if run.ExecutionGrantEpoch == "" {
				t.Fatal("GRANT_ABSENT: branch did not acquire execution")
			}
			if run.Status != store.RunStatusPausedWaitingHuman || !errors.Is(err, ErrRunPaused) {
				t.Fatalf("LANDED_BRANCH_PAUSE_REPLACED: status=%s error=%v", run.Status, err)
			}
			if got := countOutcomeEvent(t, fs, id, store.EventRunFailed); got != 0 {
				t.Fatalf("LANDED_BRANCH_PAUSE_FAILED_EVENT: %d", got)
			}
			other := store.EventRunPaused
			if failed == store.EventRunPaused {
				other = store.EventHumanInputRequested
			}
			if got := countOutcomeEvent(t, fs, id, other); got != 1 {
				t.Fatalf("SECOND_PAUSE_ANNOUNCEMENT_SKIPPED: %s=%d", other, got)
			}
		})
	}
}

func TestTrunkPauseAnnouncementFailureKeepsPause(t *testing.T) {
	f := newStatusWriterFixture(t)
	f.e.store = failedOutcomeEventStore{RunStore: f.s, fail: store.EventHumanInputRequested}
	err := f.e.doPause(f.rs, "step", map[string]any{"question": "continue?"}, nil, pauseInfo{})
	run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if run.Status != store.RunStatusPausedWaitingHuman || err != nil {
		t.Fatalf("LANDED_TRUNK_PAUSE_REOFFERED: status=%s error=%v", run.Status, err)
	}
	if got := countOutcomeEvent(t, f.fs, statusWriterRun, store.EventRunPaused); got != 1 {
		t.Fatalf("SECOND_PAUSE_ANNOUNCEMENT_SKIPPED: run_paused=%d", got)
	}
}

func TestGrantedTrunkPauseAnnouncementFailureKeepsRunnerClass(t *testing.T) {
	fs := tmpStore(t)
	const id = "trunk-announcement-pause"
	if _, err := fs.CreateRun(context.Background(), id, "trunk", nil); err != nil {
		t.Fatal(err)
	}
	e := New(gateReplayWorkflow(), failedOutcomeEventStore{RunStore: fs, fail: store.EventHumanInputRequested},
		preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir()))
	err := e.Run(context.Background(), id, nil)
	run, loadErr := fs.LoadRun(context.Background(), id)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if run.ExecutionGrantEpoch == "" || run.Status != store.RunStatusPausedWaitingHuman || !errors.Is(err, ErrRunPaused) {
		t.Fatalf("LANDED_TRUNK_PAUSE_REOFFERED: grant=%t status=%s error=%v", run.ExecutionGrantEpoch != "", run.Status, err)
	}
	if got := countOutcomeEvent(t, fs, id, store.EventRunPaused); got != 1 {
		t.Fatalf("SECOND_PAUSE_ANNOUNCEMENT_SKIPPED: run_paused=%d", got)
	}
}

// Every node-loop outcome keeps the class recorded on the run even when its
// event sink or the park observer fails after the write.
func TestStatusWritersKeepClassAfterAnnouncementFailure(t *testing.T) {
	for _, writer := range statusWriters() {
		t.Run(writer.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			typ := store.EventRunFailed
			switch writer.status {
			case store.RunStatusFinished:
				typ = store.EventRunFinished
			case store.RunStatusPausedOperator:
				typ = store.EventRunPaused
			}
			f.e.store = failedOutcomeEventStore{RunStore: f.s, fail: typ}
			if writer.hooked {
				f.e.onResumablePark = func(context.Context, store.FailureCode, error) {
					f.hooks++
					panic("park hook unavailable")
				}
			}
			err := writer.write(f.e, f.rs)
			run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if run.Status != writer.status {
				t.Fatalf("LANDED_OUTCOME_REPLACED: status=%s error=%v, want %s", run.Status, err, writer.status)
			}
			switch writer.status {
			case store.RunStatusFinished:
				if err != nil {
					t.Fatalf("LANDED_FINISH_REOFFERED: %v", err)
				}
			case store.RunStatusPausedOperator:
				if !errors.Is(err, ErrRunPausedOperator) {
					t.Fatalf("LANDED_OPERATOR_PAUSE_REOFFERED: %v", err)
				}
			default:
				var rt *RuntimeError
				if !errors.As(err, &rt) || rt.Code != writer.code {
					t.Fatalf("LANDED_FAILURE_RECLASSIFIED: %v, want %s", err, writer.code)
				}
			}
			if writer.hooked && f.hooks != 1 {
				t.Fatalf("PARK_HOOK_SKIPPED: %d calls", f.hooks)
			}
		})
	}
}

func TestSetupAndResumeParksKeepClassAfterAnnouncementFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*statusWriterFixture) error
	}{
		{"launch setup", func(f *statusWriterFixture) error {
			_, _, err := f.e.markFailedBestEffort(f.rs.ctx, statusWriterRun, "sandbox start", sandbox.ErrPhaseTimeout)
			return err
		}},
		{"resume sandbox", func(f *statusWriterFixture) error {
			return f.e.parkResumeSandboxFailure(f.rs.ctx, statusWriterRun, &store.Checkpoint{NodeID: "step"}, "step", sandbox.ErrPhaseTimeout)
		}},
		{"resume stop", func(f *statusWriterFixture) error {
			var writeErr error
			result, done := f.e.writeResumeStop(f.rs.ctx, statusWriterRun, "sandbox start", store.RunStatusFailedResumable,
				"sandbox unavailable", store.FailureInterrupted, Remedy{}, sandbox.ErrPhaseTimeout, sandbox.ErrPhaseTimeout, nil, &writeErr)
			if !done || writeErr != nil {
				t.Fatalf("resume stop did not settle: done=%t error=%v", done, writeErr)
			}
			return result
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			f.e.store = failedOutcomeEventStore{RunStore: f.s, fail: store.EventRunFailed}
			f.e.onResumablePark = func(context.Context, store.FailureCode, error) {
				f.hooks++
				panic("park hook unavailable")
			}
			err := tc.write(f)
			run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if run.Status != store.RunStatusFailedResumable || !errors.Is(err, sandbox.ErrPhaseTimeout) || f.hooks != 1 {
				t.Fatalf("LANDED_RESUME_PARK_RECLASSIFIED: status=%s error=%v hooks=%d", run.Status, err, f.hooks)
			}
		})
	}
}

func TestContextStopKeepClassAfterAnnouncementFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stop  error
		want  store.RunStatus
		class error
		event store.EventType
		hook  bool
	}{
		{"drain", ErrRunInterrupted, store.RunStatusFailedResumable, ErrRunInterrupted, store.EventRunFailed, true},
		{"operator cancel", nil, store.RunStatusCancelled, ErrRunCancelled, store.EventRunCancelled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			f.e.store = failedOutcomeEventStore{RunStore: f.s, fail: tc.event}
			ctx, cancel := context.WithCancelCause(f.rs.ctx)
			cancel(tc.stop)
			f.rs.ctx = ctx
			f.e.onResumablePark = func(context.Context, store.FailureCode, error) {
				f.hooks++
				panic("park hook unavailable")
			}
			err := f.e.handleContextDoneWithCheckpoint(f.rs, "step", context.Canceled)
			run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			wantHooks := 0
			if tc.hook {
				wantHooks = 1
			}
			if run.Status != tc.want || !errors.Is(err, tc.class) || f.hooks != wantHooks {
				t.Fatalf("LANDED_CONTEXT_STOP_RECLASSIFIED: status=%s error=%v hooks=%d", run.Status, err, f.hooks)
			}
		})
	}
}

func TestResumePauseHandoffKeepsClassAfterAnnouncementFailure(t *testing.T) {
	fs := tmpStore(t)
	run := claimedPauseHandoffRun(t, fs)
	mine, err := acquireCorrectionExecution(context.Background(), fs, run, store.ExecutionStart, time.Time{})
	if err != nil || mine == nil {
		t.Fatalf("acquire handoff run: %v, %v", mine, err)
	}
	ctx := context.WithValue(context.Background(), correctionExecutionKey{}, mine)
	hooks := 0
	e := &Engine{store: failedOutcomeEventStore{RunStore: fs, fail: store.EventRunFailed}, logger: iterlog.Nop(),
		onResumablePark: func(context.Context, store.FailureCode, error) {
			hooks++
			panic("park hook unavailable")
		}}
	cause := errors.New("handoff incomplete")
	err = e.parkResumePauseHandoff(ctx, run, cause)
	got, loadErr := fs.LoadRun(context.Background(), run.ID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if got.Status != store.RunStatusFailedResumable || !errors.Is(err, cause) || hooks != 1 {
		t.Fatalf("LANDED_HANDOFF_PARK_RECLASSIFIED: status=%s error=%v hooks=%d", got.Status, err, hooks)
	}
}

func TestPreparedRetirementKeepsClassAfterHookFailure(t *testing.T) {
	s, p := preparedFixture(t)
	hooks := 0
	err := RetirePreparedRun(p.Context, s, p, sandbox.ErrPhaseTimeout, PreparedStopOptions{
		recorder: failureRecorder{engine: true, logger: iterlog.Nop()},
		onResumablePark: func(context.Context, store.FailureCode, error) {
			hooks++
			panic("park hook unavailable")
		},
	})
	run, loadErr := s.LoadRun(context.Background(), p.Run.ID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if run.Status != store.RunStatusFailedResumable || !errors.Is(err, sandbox.ErrPhaseTimeout) || hooks != 1 {
		t.Fatalf("LANDED_PREPARED_PARK_RECLASSIFIED: status=%s error=%v hooks=%d", run.Status, err, hooks)
	}
}

func TestBudgetPreflightKeepsClassAfterAnnouncementFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy string
		failed store.EventType
		status store.RunStatus
		class  error
		other  store.EventType
		hook   bool
	}{
		{"pause budget event", "pause", store.EventBudgetExceeded, store.RunStatusPausedOperator, ErrRunPausedOperator, store.EventRunPaused, false},
		{"pause status event", "pause", store.EventRunPaused, store.RunStatusPausedOperator, ErrRunPausedOperator, store.EventBudgetExceeded, false},
		{"failure budget event", "", store.EventBudgetExceeded, store.RunStatusFailedResumable, ErrBudgetExceeded, store.EventRunFailed, true},
		{"failure status event", "", store.EventRunFailed, store.RunStatusFailedResumable, ErrBudgetExceeded, store.EventBudgetExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const id = "budget-announcement"
			wf := overBudgetResume(t, fs, id, tc.policy)
			hooks := 0
			e := New(wf, failedOutcomeEventStore{RunStore: fs, fail: tc.failed}, preparedAccountingExecutor{newStubExecutor()},
				WithWorkDir(t.TempDir()), WithOnResumablePark(func(context.Context, store.FailureCode, error) {
					hooks++
					panic("park hook unavailable")
				}))
			err := e.Resume(context.Background(), id, nil)
			run, loadErr := fs.LoadRun(context.Background(), id)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			wantHooks := 0
			if tc.hook {
				wantHooks = 1
			}
			if run.Status != tc.status || !errors.Is(err, tc.class) || hooks != wantHooks {
				t.Fatalf("LANDED_BUDGET_OUTCOME_RECLASSIFIED: status=%s error=%v hooks=%d", run.Status, err, hooks)
			}
			if got := countOutcomeEvent(t, fs, id, tc.other); got != 1 {
				t.Fatalf("SECOND_BUDGET_ANNOUNCEMENT_SKIPPED: %s=%d", tc.other, got)
			}
		})
	}
}

func TestOwnedApprovalFailureKeepsClassAfterAnnouncementFailure(t *testing.T) {
	fs := tmpStore(t)
	x := newStubExecutor()
	calls := 0
	x.on("worker", func(map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID: "worker", Questions: map[string]any{"approval": "approve?"},
				SessionID: "session-approval", Backend: delegate.BackendClaw,
				PermissionInput: json.RawMessage(`{"tool":"bash"}`),
			}
		}
		return nil, errors.New("approved invocation failed")
	})
	const id = "approval-announcement"
	wf := interactionWorkflow(ir.InteractionHuman)
	if err := New(wf, fs, x).Run(context.Background(), id, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("initial approval pause: %v", err)
	}
	hooks := 0
	e := New(wf, failedOutcomeEventStore{RunStore: fs, fail: store.EventRunFailed}, x,
		WithOnResumablePark(func(context.Context, store.FailureCode, error) {
			hooks++
			panic("park hook unavailable")
		}))
	err := e.Resume(context.Background(), id, map[string]any{delegate.AskUserQuestionKey: "no"})
	run, loadErr := fs.LoadRun(context.Background(), id)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	var rt *RuntimeError
	if run.Status != store.RunStatusFailedResumable || !errors.As(err, &rt) || rt.Code != run.FailureCode || hooks != 1 {
		t.Fatalf("LANDED_APPROVAL_PARK_RECLASSIFIED: status=%s code=%s error=%v hooks=%d", run.Status, run.FailureCode, err, hooks)
	}
}

func TestBudgetTerminalFallbackKeepsClassAfterAnnouncementFailure(t *testing.T) {
	for _, failed := range []store.EventType{store.EventBudgetExceeded, store.EventRunFailed} {
		t.Run(string(failed), func(t *testing.T) {
			f := newStatusWriterFixture(t)
			f.e.store = failedOutcomeEventStore{RunStore: f.s, fail: failed}
			want := &RuntimeError{Code: ErrCodeBudgetExceeded, Message: "budget exceeded", Cause: ErrBudgetExceeded}
			err := f.e.failSpentBudgetTerminal(f.rs.ctx, statusWriterRun, &store.Checkpoint{NodeID: "step"}, want, Remedy{}, map[string]any{"dimension": "cost_usd"})
			run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if run.Status != store.RunStatusFailed || err != want {
				t.Fatalf("LANDED_BUDGET_TERMINAL_RECLASSIFIED: status=%s error=%v", run.Status, err)
			}
			other := store.EventRunFailed
			if failed == store.EventRunFailed {
				other = store.EventBudgetExceeded
			}
			if got := countOutcomeEvent(t, f.fs, statusWriterRun, other); got != 1 {
				t.Fatalf("SECOND_BUDGET_ANNOUNCEMENT_SKIPPED: %s=%d", other, got)
			}
		})
	}
}

func TestSandboxTerminalFallbackKeepsClassAfterAnnouncementFailure(t *testing.T) {
	f := newStatusWriterFixture(t)
	events := failedOutcomeEventStore{RunStore: f.s, fail: store.EventRunFailed}
	storeFailure := &firstOutcomeErrorStore{RunStore: events}
	f.e.store = storeFailure
	err := f.e.parkResumeSandboxFailure(f.rs.ctx, statusWriterRun, &store.Checkpoint{NodeID: "step"}, "step", sandbox.ErrPhaseTimeout)
	run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if storeFailure.calls != 2 || run.Status != store.RunStatusFailed || !errors.Is(err, sandbox.ErrPhaseTimeout) {
		t.Fatalf("LANDED_SANDBOX_TERMINAL_RECLASSIFIED: writes=%d status=%s error=%v", storeFailure.calls, run.Status, err)
	}
}
