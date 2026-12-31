package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type phaseErrorStore struct {
	store.RunStore
	at       store.EventType
	stop     context.CancelCauseFunc
	cause    error
	failure  func(error) error
	original error
	fired    bool
}

func (s *phaseErrorStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if e.Type == s.at && !s.fired {
		s.fired = true
		s.stop(s.cause)
		s.original = s.failure(ctx.Err())
		return nil, s.original
	}
	return s.RunStore.AppendEvent(ctx, id, e)
}

func TestLoopPhaseCancellationPreservesPriorities(t *testing.T) {
	for _, at := range []store.EventType{store.EventNodeStarted, store.EventNodeFinished} {
		for _, kind := range []string{"cancel", "interrupt", "business", "ambiguous", "joined", "format", "ownership", "unrelated"} {
			t.Run(string(at)+"/"+kind, func(t *testing.T) {
				ctx, stop := context.WithCancelCause(t.Context())
				defer stop(nil)
				s := &phaseErrorStore{RunStore: tmpStore(t), at: at, stop: stop}
				switch kind {
				case "interrupt":
					s.cause = ErrRunInterrupted
					s.failure = func(e error) error { return fmt.Errorf("phase: %w", e) }
				case "cancel":
					s.failure = func(e error) error { return fmt.Errorf("phase: %w", e) }
				case "business":
					s.failure = func(e error) error { return &RuntimeError{Code: ErrCodeBudgetExceeded, Message: "business", Cause: e} }
				case "ambiguous":
					s.failure = func(e error) error {
						return &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "ambiguous", Cause: e}
					}
				case "joined":
					s.failure = func(e error) error { return errors.Join(e, errors.New("business sibling")) }
				case "format":
					s.failure = func(e error) error { return errors.Join(store.ErrValueFormatChanged, e) }
				case "ownership":
					s.failure = func(e error) error { return errors.Join(errCorrectionOwnershipLost, e) }
				case "unrelated":
					s.failure = func(error) error { return errors.New("ordinary I/O failure") }
				}
				wf := &ir.Workflow{Name: "phase", Entry: "step", Nodes: map[string]ir.Node{"step": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step"}}, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}}, Edges: []*ir.Edge{{From: "step", To: "done"}}}
				calls := 0
				x := newStubExecutor()
				x.on("step", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"ok": true}, nil })
				err := New(wf, s, x).Run(ctx, "phase", nil)
				r, readErr := s.LoadRun(t.Context(), "phase")
				if readErr != nil {
					t.Fatal(readErr)
				}
				if !s.fired {
					t.Fatal("fixture missed phase")
				}
				wantCalls := 0
				if at == store.EventNodeFinished {
					wantCalls = 1
				}
				if calls != wantCalls {
					t.Fatalf("nodes=%d want=%d", calls, wantCalls)
				}
				switch kind {
				case "cancel":
					if !errors.Is(err, ErrRunCancelled) || r.Status != store.RunStatusCancelled || r.Checkpoint == nil {
						t.Fatalf("PHASE_CANCELLATION_UNSETTLED: err=%v status=%s checkpoint=%v", err, r.Status, r.Checkpoint != nil)
					}
				case "interrupt":
					if !errors.Is(err, ErrRunInterrupted) || r.Status != store.RunStatusFailedResumable || r.Checkpoint == nil {
						t.Fatalf("PHASE_INTERRUPTION_UNSETTLED: err=%v status=%s checkpoint=%v", err, r.Status, r.Checkpoint != nil)
					}
				default:
					if !errors.Is(err, s.original) || errors.Is(err, ErrRunCancelled) || r.Status != store.RunStatusRunning {
						t.Fatalf("PHASE_ERROR_RECLASSIFIED: original=%v err=%v status=%s", s.original, err, r.Status)
					}
				}
				t.Logf("phase=%s class=%s nodes=%d err=%v status=%s", at, kind, calls, err, r.Status)
			})
		}
	}
}

// deadlineAtWill is a context whose deadline passes when the test says so.
// Its children are cancelled before expire returns: the context package
// hands them to AfterFunc, which expire runs in place, so every context the
// engine derived reads DeadlineExceeded at once — no timer, no race with the
// setup it stops.
type deadlineAtWill struct {
	context.Context
	mu      sync.Mutex
	done    chan struct{}
	funcs   map[*func()]struct{}
	expired bool
}

func newDeadlineAtWill() *deadlineAtWill {
	return &deadlineAtWill{Context: context.Background(), done: make(chan struct{}), funcs: map[*func()]struct{}{}}
}

func (c *deadlineAtWill) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *deadlineAtWill) Done() <-chan struct{}       { return c.done }

func (c *deadlineAtWill) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expired {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *deadlineAtWill) AfterFunc(f func()) func() bool {
	c.mu.Lock()
	if c.expired {
		c.mu.Unlock()
		f()
		return func() bool { return false }
	}
	key := &f
	c.funcs[key] = struct{}{}
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, pending := c.funcs[key]
		delete(c.funcs, key)
		return pending
	}
}

func (c *deadlineAtWill) expire() {
	c.mu.Lock()
	if c.expired {
		c.mu.Unlock()
		return
	}
	c.expired = true
	close(c.done)
	funcs := c.funcs
	c.funcs = nil
	c.mu.Unlock()
	for f := range funcs {
		(*f)()
	}
}

// runStop is one way a run's context ends — an operator's cancel, a drain,
// the deadline — and what the engine records for it.
type runStop struct {
	name       string
	start      func(parent context.Context) (context.Context, func())
	wantStatus store.RunStatus
	wantCode   store.FailureCode
	wantEvent  store.EventType
	// returned reports whether the error a stopped entry returns is the
	// one the runner classifies this stop by.
	returned func(error) bool
}

var runStops = []runStop{
	{
		name: "cancel",
		start: func(parent context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(parent)
			return ctx, func() { cancel(nil) }
		},
		wantStatus: store.RunStatusCancelled, wantCode: store.FailureCancelled, wantEvent: store.EventRunCancelled,
		returned: func(err error) bool { return errors.Is(err, ErrRunCancelled) },
	},
	{
		name: "interrupt",
		start: func(parent context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(parent)
			return ctx, func() { cancel(ErrRunInterrupted) }
		},
		wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureInterrupted, wantEvent: store.EventRunFailed,
		returned: func(err error) bool { return errors.Is(err, ErrRunInterrupted) },
	},
	{
		name: "deadline",
		start: func(context.Context) (context.Context, func()) {
			ctx := newDeadlineAtWill()
			return ctx, ctx.expire
		},
		wantStatus: store.RunStatusFailedResumable, wantCode: ErrCodeTimeout, wantEvent: store.EventRunFailed,
		returned: func(err error) bool {
			var rt *RuntimeError
			return errors.As(err, &rt) && rt.Code == ErrCodeTimeout
		},
	},
}

// checkStopRecord asserts what a stop before the first node leaves on the run:
// the status and code of its kind, a reason naming phase, and exactly one
// timeline event that agrees with the document — run_failed for a resumable
// park carries resumable:true and the code.
func checkStopRecord(t *testing.T, s store.RunStore, runID string, stop runStop, phase string, err error) {
	t.Helper()
	r, loadErr := s.LoadRun(t.Context(), runID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if r.Status != stop.wantStatus || r.FailureCode != stop.wantCode || !stop.returned(err) {
		t.Fatalf("STOP_UNRECORDED: status=%s/%q want %s/%q, err=%v (want the %s's)", r.Status, r.FailureCode, stop.wantStatus, stop.wantCode, err, stop.name)
	}
	if !strings.HasPrefix(r.Error, phase+" ") {
		t.Fatalf("reason = %q, want it to name the phase %q", r.Error, phase)
	}
	events, evErr := s.LoadEvents(t.Context(), runID)
	if evErr != nil {
		t.Fatal(evErr)
	}
	var stops []*store.Event
	for _, ev := range events {
		if ev.Type == store.EventRunCancelled || ev.Type == store.EventRunFailed {
			stops = append(stops, ev)
		}
	}
	if len(stops) != 1 || stops[0].Type != stop.wantEvent || stops[0].Data["phase"] != phase {
		t.Fatalf("stop events = %v, want one %s for phase %q: the record and the timeline must agree", stops, stop.wantEvent, phase)
	}
	if stop.wantEvent == store.EventRunFailed && (stops[0].Data["resumable"] != (stop.wantStatus == store.RunStatusFailedResumable) || stops[0].Data["code"] != string(stop.wantCode)) {
		t.Fatalf("run_failed = %v, want resumable=%t code=%s like the document", stops[0].Data, stop.wantStatus == store.RunStatusFailedResumable, stop.wantCode)
	}
}

// stopAfterRunStartedStore lets run_started land, then stops the run's
// context before the append returns: the stop arrives after the last setup
// step that records its own failure and before the node loop that would
// observe it.
type stopAfterRunStartedStore struct {
	store.RunStore
	stop  func()
	fired bool
}

func (s *stopAfterRunStartedStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	appended, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == store.EventRunStarted && !s.fired {
		s.fired = true
		s.stop()
	}
	return appended, err
}

func setupStopWorkflow() *ir.Workflow {
	return &ir.Workflow{Name: "setup_stop", Entry: "step", Nodes: map[string]ir.Node{"step": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step"}}, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}}, Edges: []*ir.Edge{{From: "step", To: "done"}}}
}

// A stop that lands between run_started and the first node is recorded on
// the run by the read of its vars, the step that meets it: an operator's
// cancel ends the run cancelled, a drain parks it failed_resumable
// INTERRUPTED, the deadline failed_resumable TIMEOUT as the node loop parks
// a deadline, and none leaves it `running` with no owner for the orphan
// reconcile to reap as failed. Both stores refuse a write issued on the
// stopped context — the fs store checks the context before it writes a run
// or a value record (store_run.go, value_records_fs.go), the double at each
// status and checkpoint write, as the Mongo driver does — so the record
// rides a detached context on either.
func TestStopBetweenRunStartedAndTheFirstNodeIsRecorded(t *testing.T) {
	t.Parallel()
	for _, stop := range runStops {
		for _, ctxHonouring := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ctx-honouring=%t", stop.name, ctxHonouring), func(t *testing.T) {
				t.Parallel()
				ctx, stopRun := stop.start(t.Context())
				base := tmpStore(t)
				if ctxHonouring {
					base = ctxHonouringStore{base}
				}
				s := &stopAfterRunStartedStore{RunStore: base, stop: stopRun}
				calls := 0
				x := newStubExecutor()
				x.on("step", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"ok": true}, nil })
				err := New(setupStopWorkflow(), s, x).Run(ctx, "setup-stop", nil)
				if !s.fired {
					t.Fatal("fixture never saw run_started")
				}
				if calls != 0 {
					t.Fatalf("nodes=%d, want 0: the stop landed before the first node", calls)
				}
				checkStopRecord(t, s, "setup-stop", stop, "read the run's vars", err)
			})
		}
	}
}

// ctxHonouringSpendStore is a SpendStore that refuses a read on an ended
// context, as a Mongo-backed one would; the fs store's ignores its context.
// It ends the run's context itself on its stopAt-th read, then refuses it.
type ctxHonouringSpendStore struct {
	store.SpendStore
	stopAt int32
	stop   func()
	reads  atomic.Int32
}

func (s *ctxHonouringSpendStore) LoadDailySpend(ctx context.Context, date string) (*store.DailySpend, error) {
	if s.reads.Add(1) == s.stopAt {
		s.stop()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("load daily spend: %w", err)
	}
	return s.SpendStore.LoadDailySpend(ctx, date)
}

// The correction accounting reads the daily ledger twice on a launch that
// carries an initial-usage reservation under a daily cap: before the sandbox
// and again after run_started. A stop that reaches either read on a
// SpendStore that honours its context is recorded on the run, the phase
// named, instead of leaving it `running` with no owner.
func TestStopDuringCorrectionAccountingIsRecorded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		stopAt int32
	}{{"first read, before the sandbox", 1}, {"second read, after run_started", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const runID = "acct-stop"
			r, err := fs.CreateRun(t.Context(), runID, "setup_stop", nil)
			if err != nil {
				t.Fatal(err)
			}
			x, err := acquireCorrectionExecution(t.Context(), fs, r, store.ExecutionStart, time.Time{})
			if err != nil || x == nil {
				t.Fatalf("acquire: %v %v", x, err)
			}
			res := store.OutputCorrectionReservation{ID: store.NewExecutionEpoch(), ExecutionEpoch: x.authority.Epoch, ScopeKey: "acct.scope", StartedAt: time.Now().UTC()}
			res.InitialUsageID = res.ID
			if ok, err := store.AsObservedExecutionStore(fs).ReserveInitialUsageIf(t.Context(), runID, x.authority, res); err != nil || !ok {
				t.Fatalf("reserve: %v %v", ok, err)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			spend := &ctxHonouringSpendStore{SpendStore: fs, stopAt: tc.stopAt, stop: func() { cancel(nil) }}
			calls := 0
			stub := newStubExecutor()
			stub.on("step", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"ok": true}, nil })
			e := New(setupStopWorkflow(), fs, preparedAccountingExecutor{stub}, WithDailyCap(NewDailyCapGuard(spend, nil, DailyCapConfig{MaxCostPerDayUSD: 20})))
			if !e.correctionProtocolCapable() {
				t.Fatal("the engine does not run the correction protocol: the accounting reads nothing")
			}
			runErr := e.Run(ctx, runID, nil)
			if got := spend.reads.Load(); got != tc.stopAt {
				t.Fatalf("daily reads = %d, want %d: the stop did not land on the read under test", got, tc.stopAt)
			}
			if calls != 0 {
				t.Fatalf("nodes=%d, want 0", calls)
			}
			checkStopRecord(t, fs, runID, runStops[0], "correction accounting", runErr)
		})
	}
}
