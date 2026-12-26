package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// An engine whose lease lapsed is still alive between its claim and its first
// node: a successor acquires the run's execution (a new epoch, `running`),
// then this engine is stopped. The stop it records must not land on the
// successor's document: every status change rotates the epoch, so a write
// over it would void the successor's grant. With an execution grant, each
// stop and park write expects the grant's epoch, declines on the successor's,
// and hands back errCorrectionOwnershipLost — the class the runner acks as a
// stopped attempt — never the stop's own outcome.

// epochFenceHookStore runs hook once: after run_started is appended (a
// launch's claim is behind it), or after the first event scan made once the
// run reads `running` (a resume's claim landed). It hands the store's
// capabilities through (Unwrap), so the engine holds a real execution grant.
type epochFenceHookStore struct {
	store.RunStore
	onScan bool
	// event is the appended event the hook follows; run_started when empty.
	event store.EventType
	hook  func()
	mu    sync.Mutex
	fired bool
}

func (s *epochFenceHookStore) Unwrap() store.RunStore { return s.RunStore }

func (s *epochFenceHookStore) fire() {
	s.mu.Lock()
	if s.fired {
		s.mu.Unlock()
		return
	}
	s.fired = true
	s.mu.Unlock()
	s.hook()
}

func (s *epochFenceHookStore) hasFired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fired
}

func (s *epochFenceHookStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	appended, err := s.RunStore.AppendEvent(ctx, id, e)
	want := s.event
	if want == "" {
		want = store.EventRunStarted
	}
	if err == nil && !s.onScan && e.Type == want {
		s.fire()
	}
	return appended, err
}

func (s *epochFenceHookStore) ScanEvents(ctx context.Context, id string, visit func(*store.Event) bool) error {
	err := s.RunStore.ScanEvents(ctx, id, visit)
	if err != nil || !s.onScan {
		return err
	}
	if r, lerr := s.LoadRun(context.Background(), id); lerr == nil && r.Status == store.RunStatusRunning {
		s.fire()
	}
	return err
}

// acquireSuccessor acquires runID's execution as a redelivery adopting its
// `running` document does, and returns the document the successor holds.
func acquireSuccessor(t *testing.T, s store.RunStore, runID string) (*store.Run, *correctionExecution) {
	t.Helper()
	fresh, err := s.LoadRun(context.Background(), runID)
	if err != nil {
		t.Errorf("load before the successor's acquisition: %v", err)
		return nil, nil
	}
	succ, err := acquireCorrectionExecution(context.Background(), s, fresh, store.ExecutionStart, time.Time{})
	if err != nil || succ == nil {
		t.Errorf("successor acquisition = %v, %v", succ, err)
		return nil, nil
	}
	held, err := s.LoadRun(context.Background(), runID)
	if err != nil || held.Status != store.RunStatusRunning || held.ExecutionEpoch != succ.authority.Epoch {
		t.Errorf("successor's document = %+v, %v: want running at the successor's epoch %s", held, err, succ.authority.Epoch)
		return nil, nil
	}
	return held, succ
}

// checkSuccessorIntact asserts the successor's document is as it left it —
// status, epoch, outcome and checkpoint — with no stop on the timeline, and
// that this engine handed back the ownership loss, not its stop's outcome.
func checkSuccessorIntact(t *testing.T, s store.RunStore, runID string, held *store.Run, err error) {
	t.Helper()
	checkSuccessorDocumentIntact(t, s, runID, held, 0)
	if !errors.Is(err, errCorrectionOwnershipLost) || errors.Is(err, ErrRunCancelled) || errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("err = %v, want the ownership loss: a newer execution holds the run, this attempt has no outcome of its own", err)
	}
}

// checkSuccessorDocumentIntact is checkSuccessorIntact's document half;
// prior stop events on the timeline predate the attempt under test.
func checkSuccessorDocumentIntact(t *testing.T, s store.RunStore, runID string, held *store.Run, prior int) {
	t.Helper()
	got, lerr := s.LoadRun(context.Background(), runID)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if got.Status != held.Status || got.ExecutionEpoch != held.ExecutionEpoch || got.FailureCode != held.FailureCode || got.Error != held.Error {
		t.Fatalf("WRONG_OWNER_WRITE: the successor's document (running, epoch %s) now reads %s/%q (%q) at epoch %s", held.ExecutionEpoch, got.Status, got.FailureCode, got.Error, got.ExecutionEpoch)
	}
	if checkpointNode(got) != checkpointNode(held) {
		t.Fatalf("WRONG_OWNER_WRITE: the successor's checkpoint %q became %q", checkpointNode(held), checkpointNode(got))
	}
	if stops := stopEvents(t, s, runID); len(stops) != prior {
		t.Fatalf("timeline carries %v, want only the %d stop event(s) before this attempt: the successor's document never recorded its stop", stops[prior:], prior)
	}
}

// stopEvents are the run_failed and run_cancelled events of runID's timeline.
func stopEvents(t *testing.T, s store.RunStore, runID string) []string {
	t.Helper()
	var out []string
	for _, ev := range timelineOf(t, s, runID) {
		if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
			out = append(out, fmt.Sprintf("%s%v", ev.Type, ev.Data))
		}
	}
	return out
}

func checkpointNode(r *store.Run) string {
	if r == nil || r.Checkpoint == nil {
		return ""
	}
	return r.Checkpoint.NodeID
}

func epochFenceLaunchWF() *ir.Workflow {
	return &ir.Workflow{Name: "epoch_fence_launch", Entry: "step",
		Nodes: map[string]ir.Node{"step": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step"}}, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
		Edges: []*ir.Edge{{From: "step", To: "done"}}}
}

// A correction-capable launch stopped after run_started, once a successor
// holds its run: the setup stop (markFailedBestEffort) leaves the successor's
// document alone.
func TestLaunchSetupStopOverASuccessorLeavesItsDocument(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-launch-stop-over-successor"
			if _, err := fs.CreateRun(context.Background(), runID, "epoch_fence_launch", nil); err != nil {
				t.Fatal(err)
			}
			ctx, stopRun := stop.start(t.Context())
			var held *store.Run
			s := &epochFenceHookStore{RunStore: fs}
			s.hook = func() {
				held, _ = acquireSuccessor(t, fs, runID)
				stopRun()
			}
			calls := 0
			stub := newStubExecutor()
			stub.on("step", func(map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"ok": true}, nil
			})
			e := New(epochFenceLaunchWF(), s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()))
			if !e.correctionProtocolCapable() {
				t.Fatal("fixture: the engine must hold an execution grant")
			}
			err := e.Run(ctx, runID, nil)
			if !s.hasFired() || held == nil {
				t.Fatal("fixture: the successor never acquired the run after run_started")
			}
			if calls != 0 {
				t.Fatalf("step ran %d times, want 0", calls)
			}
			checkSuccessorIntact(t, fs, runID, held, err)
		})
	}
}

// A correction-capable resume stopped between its claim and its first node,
// once a successor holds its run: the resume's stop (recordResumeStop) leaves
// the successor's document alone.
func TestResumeStopOverASuccessorLeavesItsDocument(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-resume-stop-over-successor"
			seedResumable(t, fs, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			var held *store.Run
			s := &epochFenceHookStore{RunStore: fs, onScan: true}
			s.hook = func() {
				held, _ = acquireSuccessor(t, fs, runID)
				stopRun()
			}
			calls := 0
			stub := newStubExecutor()
			stub.on("step_b", func(map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"result": "resumed"}, nil
			})
			e := New(charResumeWF(), s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()))
			err := e.Resume(ctx, runID, nil)
			if !s.hasFired() || held == nil {
				t.Fatal("fixture: the successor never acquired the run after the resume's claim")
			}
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			checkSuccessorIntact(t, fs, runID, held, err)
		})
	}
}

// grantOverRunningResume seeds a running resume and gives this engine an
// execution grant on it. It returns the claim's checkpoint and the context
// carrying the grant over parent.
func grantOverRunningResume(t *testing.T, s store.RunStore, runID string, parent context.Context) (*store.Checkpoint, context.Context) {
	t.Helper()
	cp := seedRunningResume(t, s, runID)
	running, err := s.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := acquireCorrectionExecution(context.Background(), s, running, store.ExecutionStart, time.Time{})
	if err != nil || mine == nil {
		t.Fatalf("this engine's acquisition = %v, %v", mine, err)
	}
	return cp, context.WithValue(parent, correctionExecutionKey{}, mine)
}

// takeOver lets a successor acquire runID and save its own checkpoint, and
// returns the document the successor holds.
func takeOver(t *testing.T, s store.RunStore, runID string) *store.Run {
	t.Helper()
	if _, succ := acquireSuccessor(t, s, runID); succ != nil {
		owned := store.WithModelCheckpointOwner(context.Background(), succ.authority)
		if err := s.SaveCheckpoint(owned, runID, &store.Checkpoint{NodeID: "successor-node"}); err != nil {
			t.Errorf("successor's checkpoint: %v", err)
		}
	}
	held, err := s.LoadRun(context.Background(), runID)
	if err != nil || checkpointNode(held) != "successor-node" {
		t.Errorf("successor's document = %+v, %v", held, err)
	}
	return held
}

// parkMoveStore moves the run once, at one point of the live park's
// checkpoint write — whichever write carries it: right before it
// (moveBeforeWrite), right after it (moveAfterWrite), or in its place, the
// write then refused with a store error so the park reaches its terminal
// fallback (moveAndRefuse). It hands the store's capabilities through.
type parkMoveStore struct {
	store.RunStore
	at   parkMove
	move func()
	once sync.Once
}

type parkMove int

const (
	moveBeforeWrite parkMove = iota
	moveAfterWrite
	moveAndRefuse
)

func (m parkMove) String() string {
	return [...]string{"before-the-park-write", "after-the-park-write", "park-write-fails"}[m]
}

var errParkWriteBlip = errors.New("park write blip")

func (s *parkMoveStore) Unwrap() store.RunStore { return s.RunStore }

func (s *parkMoveStore) around(write func() error) error {
	switch s.at {
	case moveBeforeWrite:
		s.once.Do(s.move)
		return write()
	case moveAfterWrite:
		err := write()
		s.once.Do(s.move)
		return err
	default:
		s.once.Do(s.move)
		return errParkWriteBlip
	}
}

func (s *parkMoveStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	return s.around(func() error { return s.RunStore.SaveCheckpoint(ctx, id, cp) })
}

func (s *parkMoveStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	return s.around(func() error { return s.RunStore.FailRunResumable(ctx, id, cp, runErr, code) })
}

// The resume park of a sandbox failure, once a successor holds the run: the
// live park (a failure under a live context, or a stop landing after the
// park read it), the stop arms and the terminal fallback all leave the
// successor's document — status, epoch and checkpoint — alone, write no
// event and fire no park hook. The successor acquires before the park, or
// at any point of its live write.
func TestParkResumeSandboxFailureOverASuccessorLeavesItsDocument(t *testing.T) {
	type arm struct {
		name string
		ctx  func() context.Context
		move *parkMove
	}
	arms := []arm{{name: "live", ctx: context.Background}}
	for _, m := range []parkMove{moveBeforeWrite, moveAfterWrite, moveAndRefuse} {
		arms = append(arms, arm{name: "live/successor-" + m.String(), ctx: context.Background, move: &m})
	}
	for _, stop := range runStops {
		arms = append(arms,
			arm{name: "stop/" + stop.name, ctx: func() context.Context {
				ctx, stopRun := stop.start(context.Background())
				stopRun()
				return ctx
			}},
			arm{name: "stop-after-the-read/" + stop.name, ctx: func() context.Context {
				inner, stopRun := stop.start(context.Background())
				stopRun()
				return &stopAfterReadsCtx{Context: inner, live: 1}
			}},
		)
	}
	for _, a := range arms {
		t.Run(a.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-park-over-successor"
			cp, ctx := grantOverRunningResume(t, fs, runID, a.ctx())
			s := fs
			var held *store.Run
			if a.move == nil {
				held = takeOver(t, fs, runID)
			} else {
				s = &parkMoveStore{RunStore: fs, at: *a.move, move: func() { held = takeOver(t, fs, runID) }}
			}
			e := &Engine{store: s, logger: iterlog.Nop()}
			hooks := 0
			e.onResumablePark = func(context.Context, store.FailureCode, error) { hooks++ }
			err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: exit status 125: invalid mount config"))
			if held == nil {
				t.Fatalf("fixture: the successor never acquired the run (err=%v)", err)
			}
			checkSuccessorIntact(t, fs, runID, held, err)
			if hooks != 0 {
				t.Fatalf("park hook fired %d times for a park the successor's document never recorded", hooks)
			}
		})
	}
}

// A writer that records its outcome — the publisher's cancel with the
// operator's reason, a drain's verdict — before a live sandbox failure's
// park, or at any point of its write: the park is a compare-and-set from
// `running`, so it writes nothing over the writer's record (status, reason,
// checkpoint), announces no park, fires no hook, and hands back the
// document's outcome. A stop landing after the park read the run's context
// changes none of it.
func TestParkResumeSandboxFailureAfterAWriterFirstWritesNothing(t *testing.T) {
	type writer struct {
		name     string
		status   store.RunStatus
		code     store.FailureCode
		reason   string
		returned func(error) bool
	}
	writers := []writer{
		{"publisher-cancel", store.RunStatusCancelled, store.FailureCancelled, "operator: stop it",
			func(err error) bool { return errors.Is(err, ErrRunCancelled) }},
		{"drain-verdict", store.RunStatusFailedResumable, store.FailureInterrupted, "server drained",
			func(err error) bool { return errors.Is(err, ErrRunInterrupted) && !errors.Is(err, ErrRunCancelled) }},
	}
	type ctxCase struct {
		name string
		ctx  func() context.Context
	}
	ctxs := []ctxCase{{"live", context.Background}}
	for _, stop := range runStops[:2] {
		for live := 1; live <= 3; live++ {
			ctxs = append(ctxs, ctxCase{fmt.Sprintf("%s-after-%d-reads", stop.name, live), func() context.Context {
				inner, stopRun := stop.start(context.Background())
				stopRun()
				return &stopAfterReadsCtx{Context: inner, live: live}
			}})
		}
	}
	moves := []*parkMove{nil}
	for _, m := range []parkMove{moveBeforeWrite, moveAfterWrite, moveAndRefuse} {
		moves = append(moves, &m)
	}
	for _, w := range writers {
		for _, c := range ctxs {
			for _, m := range moves {
				when := "first"
				if m != nil {
					when = m.String()
				}
				t.Run(fmt.Sprintf("%s/%s/%s", w.name, c.name, when), func(t *testing.T) {
					fs := tmpStore(t)
					const runID = "run-park-after-a-writer"
					cp := seedRunningResume(t, fs, runID)
					var before *store.Run
					write := func() {
						if changed, err := fs.UpdateRunStatusIfCoded(context.Background(), runID, w.status, w.reason, w.code, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
							t.Errorf("writer: changed=%t err=%v", changed, err)
						}
						if err := fs.SaveCheckpoint(context.Background(), runID, &store.Checkpoint{NodeID: "writer-node"}); err != nil {
							t.Error(err)
						}
						before, _ = fs.LoadRun(context.Background(), runID)
					}
					s := fs
					if m == nil {
						write()
					} else {
						s = &parkMoveStore{RunStore: fs, at: *m, move: write}
					}
					e := &Engine{store: s, logger: iterlog.Nop()}
					hooks := 0
					e.onResumablePark = func(context.Context, store.FailureCode, error) { hooks++ }
					err := e.parkResumeSandboxFailure(c.ctx(), runID, cp, "entry", errors.New("docker start: exit status 125: invalid mount config"))
					after, _ := fs.LoadRun(context.Background(), runID)
					if before == nil {
						t.Fatalf("fixture: the writer never ran; doc = %s/%q, err = %v", after.Status, after.FailureCode, err)
					}
					if after.Status != before.Status || after.FailureCode != before.FailureCode || after.Error != before.Error || checkpointNode(after) != "writer-node" {
						t.Fatalf("VERDICT_OVERWRITTEN: %s/%q (%q) cp=%q became %s/%q (%q) cp=%q", before.Status, before.FailureCode, before.Error, checkpointNode(before), after.Status, after.FailureCode, after.Error, checkpointNode(after))
					}
					for _, ev := range timelineOf(t, fs, runID) {
						if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
							t.Fatalf("timeline carries %s %v for a park that wrote nothing", ev.Type, ev.Data)
						}
					}
					if hooks != 0 {
						t.Fatalf("park hook fired %d times on a %s document", hooks, after.Status)
					}
					if !w.returned(err) {
						t.Fatalf("err = %v, want the document's outcome (%s/%q)", err, after.Status, after.FailureCode)
					}
				})
			}
		}
	}
}

// A run paused again at the interaction the park's checkpoint carries — the
// one status besides `running` the checkpoint's owner fence lets through for
// that interaction — before a live sandbox failure's park: the park reads it
// off `running` and writes nothing, checkpoint included.
func TestParkResumeSandboxFailureLeavesARePausedRunAlone(t *testing.T) {
	fs := tmpStore(t)
	const runID = "run-park-re-paused"
	seedRunningResume(t, fs, runID)
	if err := fs.PauseRun(context.Background(), runID, &store.Checkpoint{NodeID: "gate", InteractionID: "ask-1"}); err != nil {
		t.Fatal(err)
	}
	before, _ := fs.LoadRun(context.Background(), runID)
	e := &Engine{store: fs, logger: iterlog.Nop()}
	hooks := 0
	e.onResumablePark = func(context.Context, store.FailureCode, error) { hooks++ }
	_ = e.parkResumeSandboxFailure(context.Background(), runID, &store.Checkpoint{NodeID: "campaign", InteractionID: "ask-1"}, "entry", errors.New("docker start: exit status 125: invalid mount config"))
	after, _ := fs.LoadRun(context.Background(), runID)
	if after.Status != before.Status || checkpointNode(after) != "gate" || hooks != 0 {
		t.Fatalf("doc %s cp=%q became %s cp=%q (hooks=%d): the park wrote over a run paused again", before.Status, checkpointNode(before), after.Status, checkpointNode(after), hooks)
	}
}

// writerFirstDriver's Start records a writer's outcome on the run first —
// the publisher's cancel, a drain's verdict — then fails on its own: a live,
// unclassified driver error the engine has not been told about yet.
type writerFirstDriver struct {
	base   store.RunStore
	runID  string
	status store.RunStatus
	code   store.FailureCode
	reason string
	armed  func()
}

func (d *writerFirstDriver) Name() string { return "docker" }
func (d *writerFirstDriver) Capabilities() sandbox.Capabilities {
	return (&podDriver{}).Capabilities()
}
func (d *writerFirstDriver) Prepare(_ context.Context, spec sandbox.Spec) (sandbox.PreparedSpec, error) {
	return stallingPrepared{spec: spec}, nil
}
func (d *writerFirstDriver) Start(context.Context, sandbox.PreparedSpec, sandbox.RunInfo) (sandbox.Run, error) {
	if changed, err := d.base.UpdateRunStatusIfCoded(context.Background(), d.runID, d.status, d.reason, d.code, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
		return nil, fmt.Errorf("fixture: writer's CAS changed=%t err=%v", changed, err)
	}
	d.armed()
	return nil, errors.New("docker start: exit status 125: invalid mount config")
}

// stopAtTheParkStore stops the run on the first store call the park makes
// once armed — after the park read the run's context — whichever read or
// write that is.
type stopAtTheParkStore struct {
	store.RunStore
	mu    sync.Mutex
	armed bool
	stop  func()
}

func (s *stopAtTheParkStore) arm() {
	s.mu.Lock()
	s.armed = true
	s.mu.Unlock()
}

func (s *stopAtTheParkStore) fire() {
	s.mu.Lock()
	fire := s.armed
	s.armed = false
	s.mu.Unlock()
	if fire {
		s.stop()
	}
}

func (s *stopAtTheParkStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	s.fire()
	return s.RunStore.LoadRun(ctx, id)
}

func (s *stopAtTheParkStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.fire()
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

func (s *stopAtTheParkStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode, from []store.RunStatus) (bool, error) {
	s.fire()
	return s.RunStore.UpdateRunStatusIfCoded(ctx, id, status, runErr, code, from)
}

func (s *stopAtTheParkStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	s.fire()
	return s.RunStore.FailRunResumable(ctx, id, cp, runErr, code)
}

// The real caller (Resume → resumeFromFailure → parkResumeSandboxFailure →
// recordResumeStop): a writer records its outcome while the sandbox starts,
// the sandbox then fails on its own, and the stop subject reaches the engine
// right after the park read the run's context. The run keeps the writer's
// record, the timeline no park, the hook stays silent, and Resume hands the
// runner the document's class: ErrRunCancelled (acked), ErrRunInterrupted
// (re-offered) — never a generic failure.
func TestResumeLiveParkAfterAWriterFirstReturnsTheDocumentsOutcome(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for _, w := range []struct {
		name     string
		status   store.RunStatus
		code     store.FailureCode
		reason   string
		returned func(error) bool
	}{
		{"publisher-cancel", store.RunStatusCancelled, store.FailureCancelled, "operator: stop it",
			func(err error) bool { return errors.Is(err, ErrRunCancelled) }},
		{"drain-verdict", store.RunStatusFailedResumable, store.FailureInterrupted, "server drained",
			func(err error) bool { return errors.Is(err, ErrRunInterrupted) && !errors.Is(err, ErrRunCancelled) }},
	} {
		t.Run(w.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-resume-live-park-writer-first"
			if _, err := base.CreateRun(context.Background(), runID, "wf", nil); err != nil {
				t.Fatal(err)
			}
			cp := &store.Checkpoint{NodeID: "campaign", Outputs: map[string]map[string]any{"plan": {"steps": 3}}}
			if err := base.FailRunResumable(context.Background(), runID, cp, "runner drained", store.FailureInterrupted); err != nil {
				t.Fatal(err)
			}
			wf := &ir.Workflow{Name: "wf", Entry: "campaign",
				Nodes:   map[string]ir.Node{"campaign": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "campaign"}}, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
				Edges:   []*ir.Edge{{From: "campaign", To: "done"}},
				Sandbox: &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			s := &stopAtTheParkStore{RunStore: base, stop: func() { cancel(nil) }}
			d := &writerFirstDriver{base: base, runID: runID, status: w.status, code: w.code, reason: w.reason, armed: s.arm}
			hooks := 0
			e := New(wf, s, newStubExecutor(), WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()),
				WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}),
				WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
			err := e.Resume(ctx, runID, nil)
			if ctx.Err() == nil {
				t.Fatal("fixture: the stop never reached the park")
			}
			r, _ := base.LoadRun(context.Background(), runID)
			if r.Status != w.status || r.FailureCode != w.code || r.Error != w.reason || checkpointNode(r) != "campaign" {
				t.Fatalf("doc = %s/%q (%q) cp=%q, want the %s's record kept", r.Status, r.FailureCode, r.Error, checkpointNode(r), w.name)
			}
			for _, ev := range timelineOf(t, base, runID) {
				if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
					t.Fatalf("timeline carries %s %v for a park the document never recorded", ev.Type, ev.Data)
				}
			}
			if hooks != 0 {
				t.Fatalf("park hook fired %d times on a %s document", hooks, r.Status)
			}
			if !w.returned(err) {
				t.Fatalf("Resume err = %v, want the document's outcome (%s/%q)", err, r.Status, r.FailureCode)
			}
		})
	}
}

// successorFirstDriver's Start lets a successor acquire the run, then fails:
// on its own (a live, unclassified driver error), or on a stop that reached
// the run right after the acquisition.
type successorFirstDriver struct {
	t     *testing.T
	base  store.RunStore
	runID string
	stop  func()
	held  *store.Run
}

func (d *successorFirstDriver) Name() string { return "docker" }
func (d *successorFirstDriver) Capabilities() sandbox.Capabilities {
	return (&podDriver{}).Capabilities()
}
func (d *successorFirstDriver) Prepare(_ context.Context, spec sandbox.Spec) (sandbox.PreparedSpec, error) {
	return stallingPrepared{spec: spec}, nil
}
func (d *successorFirstDriver) Start(ctx context.Context, _ sandbox.PreparedSpec, _ sandbox.RunInfo) (sandbox.Run, error) {
	d.held, _ = acquireSuccessor(d.t, d.base, d.runID)
	if d.stop != nil {
		d.stop()
		return nil, fmt.Errorf("docker start: %w", ctx.Err())
	}
	return nil, errors.New("docker start: exit status 125: invalid mount config")
}

// A correction-capable launch whose sandbox start fails once a successor
// holds its run: the setup outcome — a plain terminal failure under a live
// context as much as a stop's — leaves the successor's document alone.
func TestLaunchSandboxFailureOverASuccessorLeavesItsDocument(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	cases := []struct {
		name string
		stop *runStop
	}{{name: "live"}}
	for i := range runStops {
		cases = append(cases, struct {
			name string
			stop *runStop
		}{name: runStops[i].name, stop: &runStops[i]})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-launch-sandbox-over-successor"
			if _, err := fs.CreateRun(context.Background(), runID, "epoch_fence_launch", nil); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			d := &successorFirstDriver{t: t, base: fs, runID: runID}
			if tc.stop != nil {
				var stopRun func()
				ctx, stopRun = tc.stop.start(ctx)
				d.stop = stopRun
			}
			wf := epochFenceLaunchWF()
			wf.Sandbox = &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}
			e := New(wf, &epochFenceHookStore{RunStore: fs, hook: func() {}}, preparedAccountingExecutor{newStubExecutor()}, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()),
				WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}))
			err := e.Run(ctx, runID, nil)
			if d.held == nil {
				t.Fatalf("fixture: the sandbox start never ran (err=%v)", err)
			}
			checkSuccessorIntact(t, fs, runID, d.held, err)
		})
	}
}

// A correction-capable resume of a run whose reclaimed worktree cannot be
// rebuilt, once a successor holds the run: the cancel the failed restoration
// records leaves the successor's document alone, and Resume hands back the
// ownership loss.
func TestResumeWorktreeRestoreFailureOverASuccessorLeavesItsDocument(t *testing.T) {
	ctx := context.Background()
	repo, _ := initBareishRepo(t)
	fs := tmpStore(t)
	wf := resumableFailWorkflow(t, "guard")
	wf.Worktree = "auto"
	wf.Nodes["refuse"].(*ir.FailNode).Resumable = false
	const runID = "refused-then-taken-over"
	if err := New(wf, fs, newStubExecutor(), WithWorkDir(repo)).Run(ctx, runID, nil); err == nil {
		t.Fatal("expected refusal")
	}
	run, err := fs.LoadRun(ctx, runID)
	if err != nil || !run.WorktreeReclaimed {
		t.Fatalf("missing recovery marker: run=%+v err=%v", run, err)
	}
	// A rewind claimed the refusal and stopped before reconstructing; the
	// baseline it would rebuild from is gone.
	run.Status = store.RunStatusCancelled
	run.Checkpoint.NodeID = "guard"
	if err := fs.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "update-ref", "-d", pristineWorktreeRef(runID))
	stop, err := expr.Parse("false")
	if err != nil {
		t.Fatal(err)
	}
	wf.Nodes["guard"].(*ir.ComputeNode).Exprs[0].AST = stop
	prior := len(stopEvents(t, fs, runID))
	var held *store.Run
	s := &epochFenceHookStore{RunStore: fs, event: store.EventRunResumed}
	s.hook = func() { held, _ = acquireSuccessor(t, fs, runID) }
	resumeErr := New(wf, s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(repo)).Resume(ctx, runID, nil)
	if !s.hasFired() || held == nil {
		t.Fatalf("fixture: the successor never acquired the run after run_resumed (err=%v)", resumeErr)
	}
	checkSuccessorDocumentIntact(t, fs, runID, held, prior)
	if !errors.Is(resumeErr, errCorrectionOwnershipLost) {
		t.Fatalf("Resume err = %v, want the ownership loss: a newer execution holds the run — a generic error makes the runner nak it, bank its work and record git meta for a superseded attempt", resumeErr)
	}
}

// preflightStore acts at the preflight's status write or checkpoint write,
// before any outcome announcement. It hands the store's capabilities through.
type preflightStore struct {
	store.RunStore
	at    *parkMove
	move  func()
	mu    sync.Mutex
	armed bool
	park  *parkMoveStore
}

func (s *preflightStore) Unwrap() store.RunStore { return s.RunStore }

func (s *preflightStore) beforeWrite() *parkMoveStore {
	if s.at == nil {
		s.mu.Lock()
		fire := !s.armed
		s.armed = true
		s.mu.Unlock()
		if fire {
			s.move()
		}
		return nil
	}
	s.mu.Lock()
	if !s.armed {
		s.armed = true
		s.park = &parkMoveStore{RunStore: s.RunStore, at: *s.at, move: s.move}
	}
	p := s.park
	s.mu.Unlock()
	return p
}

func (s *preflightStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, msg string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	s.beforeWrite()
	return store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, msg, meta, from)
}

func (s *preflightStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, msg string, code store.FailureCode, from []store.RunStatus) (bool, error) {
	s.beforeWrite()
	return s.RunStore.UpdateRunStatusIfCoded(ctx, id, status, msg, code, from)
}

func (s *preflightStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if p := s.beforeWrite(); p != nil {
		return p.SaveCheckpoint(ctx, id, cp)
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

func (s *preflightStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	if p := s.beforeWrite(); p != nil {
		return p.FailRunResumable(ctx, id, cp, runErr, code)
	}
	return s.RunStore.FailRunResumable(ctx, id, cp, runErr, code)
}

// overBudgetResume seeds runID failed_resumable with a checkpoint whose
// spend is past the workflow's $1 cap, under policy ("pause" or the fail
// default), and returns that workflow.
func overBudgetResume(t *testing.T, s store.RunStore, runID, policy string) *ir.Workflow {
	t.Helper()
	wf := charResumeWF()
	wf.Budget = &ir.Budget{MaxCostUSD: 1.0, OnExceeded: policy}
	if _, err := s.CreateRun(context.Background(), runID, "resume_char", nil); err != nil {
		t.Fatal(err)
	}
	cp := &store.Checkpoint{NodeID: "step_b", Outputs: map[string]map[string]any{"step_a": {"result": "ok"}}, BudgetCostUSD: 5.0}
	if err := s.FailRunResumable(context.Background(), runID, cp, "boom", ""); err != nil {
		t.Fatal(err)
	}
	return wf
}

func eventCount(t *testing.T, s store.RunStore, runID string, typ store.EventType) int {
	t.Helper()
	n := 0
	for _, ev := range timelineOf(t, s, runID) {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// The budget preflight of a correction-capable resume, once a successor
// holds the run: the policy pause's re-park, the failure's park and that
// park's terminal fallback each leave the successor's document alone,
// announce nothing and fire no park hook.
func TestResumeBudgetPreflightOverASuccessorLeavesItsDocument(t *testing.T) {
	refuse := moveAndRefuse
	for _, tc := range []struct {
		name   string
		policy string
		at     *parkMove
	}{
		{name: "pause-re-park", policy: "pause"},
		{name: "failure-park", policy: ""},
		{name: "failure-park-fallback", policy: "", at: &refuse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-budget-preflight-over-successor"
			wf := overBudgetResume(t, fs, runID, tc.policy)
			var held *store.Run
			s := &preflightStore{RunStore: fs, at: tc.at, move: func() { held = takeOver(t, fs, runID) }}
			hooks := 0
			calls := 0
			stub := newStubExecutor()
			stub.on("step_b", func(map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"result": "resumed"}, nil
			})
			e := New(wf, s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()),
				WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
			err := e.Resume(t.Context(), runID, nil)
			if held == nil {
				t.Fatalf("fixture: the successor never acquired the run at the preflight (err=%v)", err)
			}
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			checkSuccessorIntact(t, fs, runID, held, err)
			if n, budget := eventCount(t, fs, runID, store.EventRunPaused), eventCount(t, fs, runID, store.EventBudgetExceeded); n != 0 || budget != 0 || hooks != 0 {
				t.Fatalf("run_paused=%d budget_exceeded=%d park hooks=%d for a preflight the successor's document never recorded", n, budget, hooks)
			}
		})
	}
}

// A writer that records its outcome — the publisher's cancel, a drain's
// verdict — while the budget preflight announces the cap: the preflight's
// re-park or park writes nothing over it, announces nothing, fires no hook,
// and Resume hands back the document's outcome.
func TestResumeBudgetPreflightAfterAWriterFirstWritesNothing(t *testing.T) {
	for _, policy := range []string{"pause", ""} {
		for _, w := range []struct {
			name     string
			status   store.RunStatus
			code     store.FailureCode
			reason   string
			returned func(error) bool
		}{
			{"publisher-cancel", store.RunStatusCancelled, store.FailureCancelled, "operator: stop it",
				func(err error) bool { return errors.Is(err, ErrRunCancelled) }},
			{"drain-verdict", store.RunStatusFailedResumable, store.FailureInterrupted, "server drained",
				func(err error) bool { return errors.Is(err, ErrRunInterrupted) && !errors.Is(err, ErrRunCancelled) }},
		} {
			t.Run(fmt.Sprintf("policy=%q/%s", policy, w.name), func(t *testing.T) {
				fs := tmpStore(t)
				const runID = "run-budget-preflight-writer-first"
				wf := overBudgetResume(t, fs, runID, policy)
				var before *store.Run
				s := &preflightStore{RunStore: fs, move: func() {
					if changed, err := fs.UpdateRunStatusIfCoded(context.Background(), runID, w.status, w.reason, w.code, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
						t.Errorf("writer: changed=%t err=%v", changed, err)
					}
					before, _ = fs.LoadRun(context.Background(), runID)
				}}
				hooks := 0
				e := New(wf, s, newStubExecutor(), WithWorkDir(t.TempDir()),
					WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
				err := e.Resume(t.Context(), runID, nil)
				if before == nil {
					t.Fatalf("fixture: the writer never ran at the preflight (err=%v)", err)
				}
				after, _ := fs.LoadRun(context.Background(), runID)
				if after.Status != before.Status || after.FailureCode != before.FailureCode || after.Error != before.Error {
					t.Fatalf("VERDICT_OVERWRITTEN: %s/%q (%q) became %s/%q (%q)", before.Status, before.FailureCode, before.Error, after.Status, after.FailureCode, after.Error)
				}
				if n, p, budget := len(stopEvents(t, fs, runID)), eventCount(t, fs, runID, store.EventRunPaused), eventCount(t, fs, runID, store.EventBudgetExceeded); n != 0 || p != 0 || budget != 0 || hooks != 0 {
					t.Fatalf("stop events=%v run_paused=%d budget_exceeded=%d park hooks=%d for a preflight that wrote nothing", stopEvents(t, fs, runID), p, budget, hooks)
				}
				if !w.returned(err) {
					t.Fatalf("Resume err = %v, want the document's outcome (%s/%q)", err, after.Status, after.FailureCode)
				}
			})
		}
	}
}

// A resume whose pause handoff did not complete, once a successor holds the
// run: the successor's acquisition keeps the handoff (its ID is the same),
// so the handoff park — compare-and-set from `running` and that ID — is
// fenced by the grant's epoch and leaves the successor's document alone.
func TestParkResumePauseHandoffOverASuccessorLeavesItsDocument(t *testing.T) {
	fs := tmpStore(t)
	run := claimedPauseHandoffRun(t, fs)
	mine, err := acquireCorrectionExecution(context.Background(), fs, run, store.ExecutionStart, time.Time{})
	if err != nil || mine == nil {
		t.Fatalf("this engine's acquisition = %v, %v", mine, err)
	}
	held := takeOver(t, fs, run.ID)
	if held.ResumePauseHandoff == nil || held.ResumePauseHandoff.ID != run.ResumePauseHandoff.ID {
		t.Fatalf("successor's handoff = %+v, want %q kept by its acquisition", held.ResumePauseHandoff, run.ResumePauseHandoff.ID)
	}
	hooks := 0
	e := &Engine{store: fs, logger: iterlog.Nop(), onResumablePark: func(context.Context, store.FailureCode, error) { hooks++ }}
	ctx := context.WithValue(context.Background(), correctionExecutionKey{}, mine)
	err = e.parkResumePauseHandoff(ctx, run, errors.New("runtime: load interaction: store blip"))
	checkSuccessorIntact(t, fs, run.ID, held, err)
	if hooks != 0 {
		t.Fatalf("park hook fired %d times for a handoff park the successor's document never recorded", hooks)
	}
}

// grantedRun gives this engine an execution grant on runID, which is
// running, and returns it with a context carrying it.
func grantedRun(t *testing.T, s store.RunStore, runID string) (*correctionExecution, context.Context) {
	t.Helper()
	running, err := s.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := acquireCorrectionExecution(context.Background(), s, running, store.ExecutionStart, time.Time{})
	if err != nil || mine == nil {
		t.Fatalf("this engine's acquisition = %v, %v", mine, err)
	}
	return mine, context.WithValue(context.Background(), correctionExecutionKey{}, mine)
}

// outcomeCASHookStore runs before(call) right before each outcome
// compare-and-set reaches the store — after recordOwnedOutcome read the run
// for that attempt.
type outcomeCASHookStore struct {
	store.RunStore
	mu     sync.Mutex
	calls  int
	before func(call int)
}

func (s *outcomeCASHookStore) Unwrap() store.RunStore { return s.RunStore }

func (s *outcomeCASHookStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if s.before != nil {
		s.before(call)
	}
	return store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, runErr, meta, from)
}

func (s *outcomeCASHookStore) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// The epoch-fenced stop's retry never adopts an epoch it reads again: a
// successor that acquires before the stop's read, or between that read and
// its compare-and-set, keeps its document. The retry exists for the owner's
// own same-epoch writes: a version that moved under the grant's epoch is
// read again and the stop lands.
func TestOwnedStopNeverAdoptsAReReadEpoch(t *testing.T) {
	for _, order := range []string{"successor-before-the-read", "successor-between-the-read-and-the-CAS", "own-write-between-the-read-and-the-CAS"} {
		t.Run(order, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-owned-stop-retry"
			seedRunningResume(t, fs, runID)
			mine, ctx := grantedRun(t, fs, runID)
			var held *store.Run
			hook := &outcomeCASHookStore{RunStore: fs}
			switch order {
			case "successor-before-the-read":
				held, _ = acquireSuccessor(t, fs, runID)
			case "successor-between-the-read-and-the-CAS":
				hook.before = func(call int) {
					if call == 1 {
						held, _ = acquireSuccessor(t, fs, runID)
					}
				}
			default:
				hook.before = func(call int) {
					if call == 1 {
						owned := store.WithModelCheckpointOwner(context.Background(), mine.authority)
						if err := fs.SaveCheckpoint(owned, runID, &store.Checkpoint{NodeID: "own-write"}); err != nil {
							t.Errorf("own same-epoch write: %v", err)
						}
					}
				}
			}
			e := &Engine{store: hook, logger: iterlog.Nop()}
			changed, err := e.recordStopIf(ctx, runID, store.RunStatusCancelled, "operator stop", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning})
			got, _ := fs.LoadRun(context.Background(), runID)
			if order == "own-write-between-the-read-and-the-CAS" {
				if err != nil || !changed || got.Status != store.RunStatusCancelled || hook.callCount() != 2 {
					t.Fatalf("LOST_STOP: the owner's stop after its own same-epoch write: changed=%t err=%v compare-and-sets=%d doc=%s", changed, err, hook.callCount(), got.Status)
				}
				return
			}
			if held == nil {
				t.Fatal("fixture: the successor never acquired the run")
			}
			if err != nil || changed || got.Status != store.RunStatusRunning || got.ExecutionEpoch != held.ExecutionEpoch {
				t.Fatalf("WRONG_OWNER_WRITE: changed=%t err=%v, the successor's document now reads %s at epoch %s (successor's %s)", changed, err, got.Status, got.ExecutionEpoch, held.ExecutionEpoch)
			}
		})
	}
}

// The owner's own writes between its claim and a stop keep the stop: a
// checkpoint, a metadata save and a same-status compare-and-set leave the
// epoch where the grant left it. A status round trip rotates it — the
// condition under which a later setup write would cost the owner its stop.
func TestOwnersOwnWritesKeepItsStop(t *testing.T) {
	for _, own := range []string{"none", "checkpoint", "metadata-save", "same-status-CAS", "status-round-trip"} {
		t.Run(own, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-own-writes-then-stop"
			seedRunningResume(t, fs, runID)
			mine, ctx := grantedRun(t, fs, runID)
			bg := context.Background()
			switch own {
			case "checkpoint":
				if err := fs.SaveCheckpoint(store.WithModelCheckpointOwner(bg, mine.authority), runID, &store.Checkpoint{NodeID: "own"}); err != nil {
					t.Fatal(err)
				}
			case "metadata-save":
				r, err := fs.LoadRun(bg, runID)
				if err != nil {
					t.Fatal(err)
				}
				r.Name = "renamed"
				if err := fs.SaveRun(bg, r); err != nil {
					t.Fatal(err)
				}
			case "same-status-CAS":
				if ok, err := fs.UpdateRunStatusIf(bg, runID, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
					t.Fatalf("same-status compare-and-set: %t %v", ok, err)
				}
			case "status-round-trip":
				for _, step := range [][2]store.RunStatus{{store.RunStatusPausedOperator, store.RunStatusRunning}, {store.RunStatusRunning, store.RunStatusPausedOperator}} {
					if ok, err := fs.UpdateRunStatusIf(bg, runID, step[0], "", []store.RunStatus{step[1]}); err != nil || !ok {
						t.Fatalf("round trip to %s: %t %v", step[0], ok, err)
					}
				}
			}
			before, _ := fs.LoadRun(bg, runID)
			e := &Engine{store: fs, logger: iterlog.Nop()}
			changed, err := e.recordStopIf(ctx, runID, store.RunStatusCancelled, "operator stop", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning})
			after, _ := fs.LoadRun(bg, runID)
			if own == "status-round-trip" {
				if changed || before.ExecutionEpoch == mine.authority.Epoch {
					t.Fatalf("a status round trip kept the grant's epoch (%t) or the stop landed (%t)", before.ExecutionEpoch == mine.authority.Epoch, changed)
				}
				if out := stopOutcomeOf(ctx, after, context.Canceled); !errors.Is(out, errCorrectionOwnershipLost) {
					t.Fatalf("stopOutcomeOf = %v, want the ownership loss", out)
				}
				return
			}
			if err != nil || !changed || after.Status != store.RunStatusCancelled {
				t.Fatalf("LOST_STOP after the owner's own %s: changed=%t err=%v doc=%s", own, changed, err, after.Status)
			}
		})
	}
}

// scrubbingAccountingExecutor runs the correction protocol (the engine holds
// a grant) and redacts "hunter2" from every string it is handed.
type scrubbingAccountingExecutor struct{ NodeExecutor }

func (scrubbingAccountingExecutor) ExecutionAccountingVersion() int {
	return model.ExecutionAccountingProtocol
}

func (scrubbingAccountingExecutor) ScrubOutput(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		if s, ok := v.(string); ok {
			v = strings.ReplaceAll(s, "hunter2", "[REDACTED]")
		}
		out[k] = v
	}
	return out
}

// The epoch-fenced writes record the scrubbed text: the owner's stop and
// its live park land with the secret replaced by its placeholder.
func TestFencedWritesScrubTheRecordedText(t *testing.T) {
	for _, path := range []string{"stop", "live-park"} {
		t.Run(path, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-fenced-scrub"
			cp := seedRunningResume(t, fs, runID)
			_, ctx := grantedRun(t, fs, runID)
			e := &Engine{store: fs, executor: scrubbingAccountingExecutor{newStubExecutor()}, logger: iterlog.Nop()}
			const msg = "sandbox start: token=hunter2 leaked"
			var changed bool
			var err error
			if path == "stop" {
				changed, err = e.recordStopIf(ctx, runID, store.RunStatusFailed, msg, "", []store.RunStatus{store.RunStatusRunning})
			} else {
				changed, err = e.writeResumableParkIf(ctx, runID, cp, msg, "")
			}
			got, _ := fs.LoadRun(context.Background(), runID)
			if err != nil || !changed {
				t.Fatalf("the owner's fenced %s did not land: changed=%t err=%v doc=%s", path, changed, err, got.Status)
			}
			if strings.Contains(got.Error, "hunter2") || !strings.Contains(got.Error, "[REDACTED]") {
				t.Fatalf("SECRET_PERSISTED: the fenced %s recorded %q", path, got.Error)
			}
		})
	}
}

// failingStartDriver's Start fails on its own: a live, unclassified driver
// error.
type failingStartDriver struct{}

func (failingStartDriver) Name() string { return "docker" }
func (failingStartDriver) Capabilities() sandbox.Capabilities {
	return (&podDriver{}).Capabilities()
}
func (failingStartDriver) Prepare(_ context.Context, spec sandbox.Spec) (sandbox.PreparedSpec, error) {
	return stallingPrepared{spec: spec}, nil
}
func (failingStartDriver) Start(context.Context, sandbox.PreparedSpec, sandbox.RunInfo) (sandbox.Run, error) {
	return nil, errors.New("docker start: exit status 125: invalid mount config")
}

// The production path holds a grant: a correction-capable resume whose
// sandbox fails on its own parks the run — failed_resumable with its
// checkpoint, one resumable run_failed, the park hook fired once — and hands
// back the sandbox's own error, not an ownership loss.
func TestGrantedLiveParkLands(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	base := tmpStore(t)
	const runID = "run-granted-live-park"
	if _, err := base.CreateRun(context.Background(), runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	cp := &store.Checkpoint{NodeID: "campaign", Outputs: map[string]map[string]any{"plan": {"steps": 3}}}
	if err := base.FailRunResumable(context.Background(), runID, cp, "runner drained", store.FailureInterrupted); err != nil {
		t.Fatal(err)
	}
	wf := &ir.Workflow{Name: "wf", Entry: "campaign",
		Nodes:   map[string]ir.Node{"campaign": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "campaign"}}, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
		Edges:   []*ir.Edge{{From: "campaign", To: "done"}},
		Sandbox: &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}}
	var codes []store.FailureCode
	e := New(wf, base, preparedAccountingExecutor{newStubExecutor()}, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return failingStartDriver{}, nil }}),
		WithOnResumablePark(func(_ context.Context, code store.FailureCode, _ error) { codes = append(codes, code) }))
	if !e.correctionProtocolCapable() {
		t.Fatal("fixture: the engine must hold an execution grant")
	}
	err := e.Resume(t.Context(), runID, nil)
	got, _ := base.LoadRun(context.Background(), runID)
	if got.Status != store.RunStatusFailedResumable || got.FailureCode != "" || checkpointNode(got) != "campaign" {
		t.Fatalf("LOST_PARK: the owner's live park left %s/%q cp=%q (err=%v), want failed_resumable with its checkpoint", got.Status, got.FailureCode, checkpointNode(got), err)
	}
	if len(codes) != 1 {
		t.Fatalf("park hook heard %v, want one park", codes)
	}
	if stops := stopEvents(t, base, runID); len(stops) != 1 || !strings.Contains(stops[0], "resumable:true") {
		t.Fatalf("timeline stops = %v, want one resumable run_failed", stops)
	}
	if err == nil || errors.Is(err, errCorrectionOwnershipLost) || errors.Is(err, ErrRunCancelled) || errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("Resume err = %v, want the sandbox's own failure", err)
	}
}

// The production path holds a grant: a correction-capable resume over its
// budget re-parks a policy-pause run paused_operator (run_paused, no park
// hook, ErrRunPausedOperator) and parks a failing one failed_resumable
// BUDGET_EXCEEDED (one resumable run_failed, the park hook once,
// ErrBudgetExceeded).
func TestGrantedBudgetPreflightLands(t *testing.T) {
	for _, policy := range []string{"pause", ""} {
		t.Run(fmt.Sprintf("policy=%q", policy), func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-granted-budget-preflight"
			wf := overBudgetResume(t, fs, runID, policy)
			var codes []store.FailureCode
			calls := 0
			stub := newStubExecutor()
			stub.on("step_b", func(map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"result": "resumed"}, nil
			})
			e := New(wf, fs, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()),
				WithOnResumablePark(func(_ context.Context, code store.FailureCode, _ error) { codes = append(codes, code) }))
			if !e.correctionProtocolCapable() {
				t.Fatal("fixture: the engine must hold an execution grant")
			}
			err := e.Resume(t.Context(), runID, nil)
			got, _ := fs.LoadRun(context.Background(), runID)
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			if policy == "pause" {
				if got.Status != store.RunStatusPausedOperator || len(codes) != 0 || eventCount(t, fs, runID, store.EventRunPaused) != 1 || !errors.Is(err, ErrRunPausedOperator) {
					t.Fatalf("LOST_PAUSE: the owner's re-park left %s, hooks %v, run_paused %d, err %v; want paused_operator, no hook, one run_paused, ErrRunPausedOperator", got.Status, codes, eventCount(t, fs, runID, store.EventRunPaused), err)
				}
				return
			}
			if got.Status != store.RunStatusFailedResumable || got.FailureCode != ErrCodeBudgetExceeded || len(codes) != 1 || codes[0] != ErrCodeBudgetExceeded || !errors.Is(err, ErrBudgetExceeded) {
				t.Fatalf("LOST_PARK: the owner's budget park left %s/%q, hooks %v, err %v; want failed_resumable BUDGET_EXCEEDED, one hook, ErrBudgetExceeded", got.Status, got.FailureCode, codes, err)
			}
			if stops := stopEvents(t, fs, runID); len(stops) != 1 || !strings.Contains(stops[0], "resumable:true") {
				t.Fatalf("timeline stops = %v, want one resumable run_failed", stops)
			}
		})
	}
}

// A live park by an engine without a grant: a successor acquires the run
// after the park read it and wrote its checkpoint, before the status write.
// The park's status write is fenced on the epoch it read, so the
// successor's running document keeps its status and epoch, as it does under
// a grant.
func TestLiveParkDeclinesASuccessorAfterItsRead(t *testing.T) {
	for _, granted := range []bool{false, true} {
		t.Run(fmt.Sprintf("granted=%t", granted), func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-live-park-successor-after-read"
			cp := seedRunningResume(t, fs, runID)
			ctx := context.Background()
			if granted {
				_, ctx = grantedRun(t, fs, runID)
			}
			var held *store.Run
			s := &parkMoveStore{RunStore: fs, at: moveAfterWrite, move: func() { held = takeOver(t, fs, runID) }}
			hooks := 0
			e := &Engine{store: s, logger: iterlog.Nop(), onResumablePark: func(context.Context, store.FailureCode, error) { hooks++ }}
			err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: exit status 125: invalid mount config"))
			if held == nil {
				t.Fatalf("fixture: the successor never acquired the run (err=%v)", err)
			}
			checkSuccessorDocumentIntact(t, fs, runID, held, 0)
			if hooks != 0 {
				t.Fatalf("park hook fired %d times for a park the successor's document never recorded", hooks)
			}
		})
	}
}

// A resume's pause handoff FINISH, between the claim and the first node,
// once a successor holds the run: the successor's acquisition keeps the
// handoff, so the finish is bound to the grant. It leaves the successor's
// checkpoint and handoff as they are and reports the ownership loss.
func TestStaleHandoffFinishOverASuccessorLeavesItsDocument(t *testing.T) {
	fs := tmpStore(t)
	run := claimedPauseHandoffRun(t, fs)
	mine, err := acquireCorrectionExecution(context.Background(), fs, run, store.ExecutionStart, time.Time{})
	if err != nil || mine == nil {
		t.Fatalf("this engine's acquisition = %v, %v", mine, err)
	}
	held := takeOver(t, fs, run.ID)
	if held.ResumePauseHandoff == nil || held.ResumePauseHandoff.ID != run.ResumePauseHandoff.ID {
		t.Fatalf("successor's handoff = %+v, want %q kept by its acquisition", held.ResumePauseHandoff, run.ResumePauseHandoff.ID)
	}
	ctx := context.WithValue(context.Background(), correctionExecutionKey{}, mine)
	e := &Engine{store: fs, logger: iterlog.Nop()}
	r := *run
	err = e.finishResumePauseHandoff(ctx, &r, &store.Checkpoint{NodeID: "stale-next"})
	checkSuccessorDocumentIntact(t, fs, run.ID, held, 0)
	if got, _ := fs.LoadRun(context.Background(), run.ID); got.ResumePauseHandoff == nil || got.ResumePauseHandoff.ID != held.ResumePauseHandoff.ID {
		t.Fatalf("WRONG_OWNER_WRITE: the stale finish retired the successor's handoff (now %+v)", got.ResumePauseHandoff)
	}
	if !errors.Is(err, errCorrectionOwnershipLost) || !errors.Is(err, store.ErrRunConflict) {
		t.Fatalf("finish err = %v, want the ownership loss joined with the run conflict", err)
	}
}

// loopEntryStopStore runs hook once, the first time the engine lists the
// run's attachments while the run reads `running`: loadAttachmentInfos, the
// last store call of a launch's and a resume's setup before execLoop's
// first check of the run's context. It hands the store's capabilities
// through (Unwrap), so the engine holds a real execution grant.
type loopEntryStopStore struct {
	store.RunStore
	hook  func()
	once  sync.Once
	mu    sync.Mutex
	fired bool
}

func (s *loopEntryStopStore) Unwrap() store.RunStore { return s.RunStore }

func (s *loopEntryStopStore) ListAttachments(ctx context.Context, runID string) ([]store.AttachmentRecord, error) {
	if r, err := s.LoadRun(context.Background(), runID); err == nil && r.Status == store.RunStatusRunning {
		s.once.Do(func() {
			s.mu.Lock()
			s.fired = true
			s.mu.Unlock()
			s.hook()
		})
	}
	return s.RunStore.ListAttachments(ctx, runID)
}

func (s *loopEntryStopStore) hasFired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fired
}

// A correction-capable resume stopped after its last setup step, once a
// successor holds its run: execLoop's first check of the run's context
// records the stop (handleContextDoneWithDetail) before the first node, and
// that park leaves the successor's document alone.
func TestResumeStopAtLoopEntryOverASuccessorLeavesItsDocument(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-resume-loop-entry-stop"
			seedResumable(t, fs, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			var held *store.Run
			s := &loopEntryStopStore{RunStore: fs}
			s.hook = func() {
				held, _ = acquireSuccessor(t, fs, runID)
				stopRun()
			}
			calls := 0
			stub := newStubExecutor()
			stub.on("step_b", func(map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"result": "resumed"}, nil
			})
			e := New(charResumeWF(), s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()))
			err := e.Resume(ctx, runID, nil)
			if !s.hasFired() || held == nil {
				t.Fatal("fixture: the successor never acquired the run at the resume's last setup step")
			}
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			checkSuccessorIntact(t, fs, runID, held, err)
		})
	}
}

// The launch twin: a correction-capable launch stopped at its last setup
// step, once a successor holds its run, leaves the successor's document
// alone at execLoop's first check.
func TestLaunchStopAtLoopEntryOverASuccessorLeavesItsDocument(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-launch-loop-entry-stop"
			if _, err := fs.CreateRun(context.Background(), runID, "epoch_fence_launch", nil); err != nil {
				t.Fatal(err)
			}
			ctx, stopRun := stop.start(t.Context())
			var held *store.Run
			s := &loopEntryStopStore{RunStore: fs}
			s.hook = func() {
				held, _ = acquireSuccessor(t, fs, runID)
				stopRun()
			}
			calls := 0
			stub := newStubExecutor()
			stub.on("step", func(map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"ok": true}, nil
			})
			e := New(epochFenceLaunchWF(), s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()))
			err := e.Run(ctx, runID, nil)
			if !s.hasFired() || held == nil {
				t.Fatal("fixture: the successor never acquired the run at the launch's last setup step")
			}
			if calls != 0 {
				t.Fatalf("step ran %d times, want 0", calls)
			}
			checkSuccessorIntact(t, fs, runID, held, err)
		})
	}
}

// A successor that already advanced its checkpoint keeps it: the stale
// resume's stop at execLoop's first check does not put its own restart
// point back over the successor's progress.
func TestLoopEntryStopOverAnAdvancedSuccessorKeepsItsCheckpoint(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-loop-entry-advanced-successor"
			seedResumable(t, fs, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			var held *store.Run
			s := &loopEntryStopStore{RunStore: fs}
			s.hook = func() {
				held = takeOver(t, fs, runID)
				stopRun()
			}
			stub := newStubExecutor()
			stub.on("step_b", func(map[string]any) (map[string]any, error) { return map[string]any{"result": "resumed"}, nil })
			e := New(charResumeWF(), s, preparedAccountingExecutor{stub}, WithWorkDir(t.TempDir()))
			err := e.Resume(ctx, runID, nil)
			if !s.hasFired() || held == nil {
				t.Fatal("fixture: the successor never took over")
			}
			checkSuccessorIntact(t, fs, runID, held, err)
		})
	}
}

// The publisher's cancel recorded first, then a drain or the deadline reaches
// the engine at execLoop's first check: the park declines, the run stays
// cancelled with the operator's reason, nothing is announced, no hook fires,
// and the engine hands back the cancel the runner acks.
func TestLoopEntryStopAfterThePublishersCancelKeepsTheCancel(t *testing.T) {
	for _, stop := range runStops[1:] {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-loop-entry-after-cancel"
			seedResumable(t, fs, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			s := &loopEntryStopStore{RunStore: fs}
			s.hook = func() {
				if changed, err := fs.UpdateRunStatusIfCoded(context.Background(), runID, store.RunStatusCancelled, "operator: stop it", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
					t.Errorf("publisher cancel: changed=%t err=%v", changed, err)
				}
				stopRun()
			}
			hooks := 0
			e := New(charResumeWF(), s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir()),
				WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
			err := e.Resume(ctx, runID, nil)
			if !s.hasFired() {
				t.Fatal("fixture: the publisher's cancel never ran at the resume's last setup step")
			}
			got, _ := fs.LoadRun(context.Background(), runID)
			if got.Status != store.RunStatusCancelled || got.Error != "operator: stop it" {
				t.Fatalf("VERDICT_OVERWRITTEN: doc %s/%q (%q), want the publisher's cancel", got.Status, got.FailureCode, got.Error)
			}
			if stops := stopEvents(t, fs, runID); len(stops) != 0 || hooks != 0 {
				t.Fatalf("stop events %v, park hooks %d for a park that wrote nothing", stops, hooks)
			}
			if !errors.Is(err, ErrRunCancelled) {
				t.Fatalf("err = %v, want the cancel the document records", err)
			}
		})
	}
}

// delayedNodeExecutor's node sleeps for delay before it answers.
type delayedNodeExecutor struct {
	*stubExecutor
	node  string
	delay time.Duration
}

func (x delayedNodeExecutor) Execute(ctx context.Context, node ir.Node, input map[string]any) (map[string]any, error) {
	if node.NodeID() == x.node {
		time.Sleep(x.delay)
	}
	return x.stubExecutor.Execute(ctx, node, input)
}

// branchPauseStore stops the run right after a branch's pause is durable,
// then holds the pausing branch until every other goroutine of the bubble
// waits (synctest: the sleep ends only then): the fan-out's collector has
// taken the stop by that time, before the pausing branch's result.
type branchPauseStore struct {
	store.RunStore
	stop  func()
	once  sync.Once
	fired bool
}

func (s *branchPauseStore) Unwrap() store.RunStore { return s.RunStore }

func (s *branchPauseStore) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	err := s.RunStore.PauseRun(ctx, id, cp)
	if err == nil {
		s.once.Do(func() {
			s.fired = true
			s.stop()
			time.Sleep(time.Second)
		})
	}
	return err
}

// A branch's pause for a human is durable — the run paused at the pause's
// own epoch (WithModelBranchPause) — its sibling already done, and a drain
// or the deadline then reaches the fan-out before it collected the pausing
// branch: collectBranches hands back the run's context error ahead of the
// pause, and execLoop routes it to the context-stop handler, which parks.
// The park declines on the pause's epoch, so the run stays paused for its
// human with its checkpoint, nothing is announced, no hook fires, and the
// engine hands back the pause the runner acks.
func TestContextStopAfterABranchPauseKeepsThePause(t *testing.T) {
	for _, stop := range runStops[1:] {
		t.Run(stop.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wf := &ir.Workflow{
					Name:  "branch_pause_then_stop",
					Entry: "entry",
					Nodes: map[string]ir.Node{
						"entry": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "entry"}, LLMFields: ir.LLMFields{Readonly: true}},
						"fan":   &ir.RouterNode{BaseNode: ir.BaseNode{ID: "fan"}, RouterMode: ir.RouterFanOutAll},
						"quick": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "quick"}, LLMFields: ir.LLMFields{Readonly: true}},
						"pre":   &ir.AgentNode{BaseNode: ir.BaseNode{ID: "pre"}, LLMFields: ir.LLMFields{Readonly: true}},
						"gate":  &ir.HumanNode{BaseNode: ir.BaseNode{ID: "gate"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
						"b":     &ir.AgentNode{BaseNode: ir.BaseNode{ID: "b"}, LLMFields: ir.LLMFields{Readonly: true}},
						"merge": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "merge"}, AwaitMode: ir.AwaitWaitAll},
						"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
					},
					Edges: []*ir.Edge{
						{From: "entry", To: "fan"},
						{From: "fan", To: "quick"},
						{From: "fan", To: "pre"},
						{From: "pre", To: "gate"},
						{From: "gate", To: "b"},
						{From: "quick", To: "merge"},
						{From: "b", To: "merge"},
						{From: "merge", To: "done"},
					},
					Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{},
					Loops: map[string]*ir.Loop{}, Foreaches: map[string]*ir.Foreach{},
				}
				fs := tmpStore(t)
				const runID = "run-branch-pause-then-stop"
				ctx, stopRun := stop.start(t.Context())
				s := &branchPauseStore{RunStore: fs, stop: stopRun}
				stub := newStubExecutor()
				stub.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
				// The gate's branch reaches its pause a second after its sibling
				// is done and collected.
				x := delayedNodeExecutor{stubExecutor: stub, node: "pre", delay: time.Second}
				hooks := 0
				e := New(wf, s, preparedAccountingExecutor{x}, WithWorkDir(t.TempDir()),
					WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
				if !e.correctionProtocolCapable() {
					t.Fatal("fixture: the engine must hold an execution grant")
				}
				err := e.Run(ctx, runID, nil)
				if !s.fired {
					t.Fatalf("fixture: the branch never paused (err=%v)", err)
				}
				got, _ := fs.LoadRun(context.Background(), runID)
				if got.Status != store.RunStatusPausedWaitingHuman || got.Checkpoint == nil || got.Checkpoint.InteractionID == "" {
					t.Fatalf("PAUSE_OVERWRITTEN: doc %s/%q cp=%+v, want the branch's pause kept", got.Status, got.FailureCode, got.Checkpoint)
				}
				if stops := stopEvents(t, fs, runID); len(stops) != 0 || hooks != 0 {
					t.Fatalf("stop events %v, park hooks %d for a park that wrote nothing", stops, hooks)
				}
				if !errors.Is(err, ErrRunPaused) {
					t.Fatalf("err = %v, want the pause the document records", err)
				}
			})
		})
	}
}

// preflightCancelStore plays the nominal cloud cancel around the budget
// preflight's write: the publisher CASes the run `cancelled` right before the
// write reaches the store (so it declines), and the cancel subject ends the
// engine's context right after the write returns — before the preflight
// re-reads the run. onSave picks the failure park's checkpoint write, else
// the pause re-park's outcome write.
type preflightCancelStore struct {
	store.RunStore
	t      *testing.T
	runID  string
	cancel context.CancelFunc
	onSave bool
	once   sync.Once
	fired  bool
}

func (s *preflightCancelStore) Unwrap() store.RunStore { return s.RunStore }

func (s *preflightCancelStore) publisherCancel() {
	if changed, err := s.UpdateRunStatusIfCoded(context.Background(), s.runID, store.RunStatusCancelled, "operator: stop it", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
		s.t.Errorf("publisher cancel: changed=%t err=%v", changed, err)
	}
	s.fired = true
}

func (s *preflightCancelStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	first := false
	if !s.onSave {
		s.once.Do(func() { first = true; s.publisherCancel() })
	}
	changed, epoch, err := store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, runErr, meta, from)
	if first {
		s.cancel()
	}
	return changed, epoch, err
}

func (s *preflightCancelStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	first := false
	if s.onSave {
		if r, err := s.LoadRun(context.Background(), id); err == nil && r.Status == store.RunStatusRunning {
			s.once.Do(func() { first = true; s.publisherCancel() })
		}
	}
	err := s.RunStore.SaveCheckpoint(ctx, id, cp)
	if first {
		s.cancel()
	}
	return err
}

// The publisher's cancel declines the budget preflight's write, and the
// cancel subject ends the resume's context before the preflight re-reads the
// run: the re-read rides a detached context, so Resume hands back the cancel
// the document records, not the preflight's own decision.
func TestBudgetPreflightDeclineReadsTheDocumentAfterTheStop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy string
		onSave bool
	}{{"pause-policy", "pause", false}, {"fail-policy", "", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-preflight-decline-after-stop"
			wf := overBudgetResume(t, fs, runID, tc.policy)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &preflightCancelStore{RunStore: fs, t: t, runID: runID, cancel: cancel, onSave: tc.onSave}
			err := New(wf, s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
			if !s.fired {
				t.Fatal("fixture: the publisher's cancel never ran at the preflight")
			}
			if got, _ := fs.LoadRun(context.Background(), runID); got.Status != store.RunStatusCancelled {
				t.Fatalf("VERDICT_OVERWRITTEN: doc %s", got.Status)
			}
			if !errors.Is(err, ErrRunCancelled) {
				t.Fatalf("Resume err = %v, want the cancel the document records", err)
			}
		})
	}
}

// preflightSuccessorStore lets a successor acquire the run right before the
// budget preflight's park checkpoint write (which then declines), and drains
// the stale engine right after — before the preflight re-reads the run.
type preflightSuccessorStore struct {
	store.RunStore
	t      *testing.T
	runID  string
	cancel context.CancelCauseFunc
	once   sync.Once
	held   *store.Run
}

func (s *preflightSuccessorStore) Unwrap() store.RunStore { return s.RunStore }

func (s *preflightSuccessorStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	first := false
	if r, err := s.LoadRun(context.Background(), id); err == nil && r.Status == store.RunStatusRunning {
		s.once.Do(func() { first = true; s.held, _ = acquireSuccessor(s.t, s.RunStore, s.runID) })
	}
	err := s.RunStore.SaveCheckpoint(ctx, id, cp)
	if first {
		s.cancel(ErrRunInterrupted)
	}
	return err
}

// A successor acquires the run at the budget preflight's park, and a drain
// ends the stale resume's context before the preflight re-reads the run: the
// successor's document is intact and Resume hands back the ownership loss,
// not the preflight's BUDGET_EXCEEDED.
func TestBudgetPreflightOverASuccessorThenDrainedReturnsTheOwnershipLoss(t *testing.T) {
	fs := tmpStore(t)
	const runID = "run-preflight-successor-drain"
	wf := overBudgetResume(t, fs, runID, "")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	s := &preflightSuccessorStore{RunStore: fs, t: t, runID: runID, cancel: cancel}
	err := New(wf, s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
	if s.held == nil {
		t.Fatalf("fixture: the successor never acquired at the park (err=%v)", err)
	}
	checkSuccessorIntact(t, fs, runID, s.held, err)
}

// supersededParkStore answers the park's checkpoint write with an
// authority refusal: the engine's execution was superseded while it parked.
type supersededParkStore struct{ store.RunStore }

func (s supersededParkStore) Unwrap() store.RunStore { return s.RunStore }

func (s supersededParkStore) SaveCheckpoint(context.Context, string, *store.Checkpoint) error {
	return fmt.Errorf("save checkpoint: %w", errCorrectionOwnershipLost)
}

// An authority refusal of the drain's or the deadline's park is the
// handler's answer as it is: no "failed to persist" error, no terminal
// fallback written over the run, the ownership loss handed back.
func TestContextStopParkRefusalSkipsTheFallback(t *testing.T) {
	for _, stop := range runStops[1:] {
		t.Run(stop.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-context-stop-refusal"
			seedRunningResume(t, fs, runID)
			mine, _ := grantedRun(t, fs, runID)
			ended, stopRun := stop.start(context.Background())
			stopRun()
			var logs bytes.Buffer
			e := New(charResumeWF(), supersededParkStore{fs}, preparedAccountingExecutor{newStubExecutor()}, WithLogger(iterlog.New(iterlog.LevelInfo, &logs)))
			rs := e.newRunState(runID, nil)
			rs.ctx = context.WithValue(ended, correctionExecutionKey{}, mine)
			err := e.handleContextDoneWithDetail(rs, "step_b", ended.Err(), "")
			if !errors.Is(err, errCorrectionOwnershipLost) {
				t.Fatalf("err = %v, want the ownership loss", err)
			}
			if strings.Contains(logs.String(), "failed to persist") {
				t.Fatalf("an authority refusal was logged as a persistence failure:\n%s", logs.String())
			}
			if got, _ := fs.LoadRun(context.Background(), runID); got.Status != store.RunStatusRunning {
				t.Fatalf("doc = %s/%q, want running: a fallback wrote over a run this engine no longer owns", got.Status, got.FailureCode)
			}
		})
	}
}

// preflightReReadStore records the publisher's cancel at one point of the
// budget preflight, and ends the resume's context as the declined write
// re-reads the document. at is "event" (before the status write) or "save"
// (the park's checkpoint write, which then fails with a store error and
// leaves the terminal fallback to decline).
type preflightReReadStore struct {
	store.RunStore
	t             *testing.T
	runID         string
	at            string
	cancel        context.CancelFunc
	mu            sync.Mutex
	moved         bool
	reads         int
	readsToCancel int
	ended         bool
}

func (s *preflightReReadStore) Unwrap() store.RunStore { return s.RunStore }

func (s *preflightReReadStore) publisherCancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moved {
		return
	}
	if changed, err := s.UpdateRunStatusIfCoded(context.Background(), s.runID, store.RunStatusCancelled, "operator: stop it", store.FailureCancelled, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
		s.t.Errorf("publisher cancel: changed=%t err=%v", changed, err)
	}
	s.moved = true
}

func (s *preflightReReadStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, msg string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	if s.at == "event" {
		s.publisherCancel()
	}
	return store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, msg, meta, from)
}

func (s *preflightReReadStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if s.at == "event" {
		s.publisherCancel()
	}
	if s.at == "save" {
		if r, err := s.RunStore.LoadRun(context.Background(), id); err == nil && r.Status == store.RunStatusRunning {
			s.publisherCancel()
			return errors.New("park checkpoint: disk blip")
		}
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

// LoadRun ends the resume's context at the selected read of the cancelled
// run, after the store has supplied the document to that read.
func (s *preflightReReadStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.RunStore.LoadRun(ctx, id)
	s.mu.Lock()
	if s.moved && !s.ended {
		if s.reads++; s.reads == s.readsToCancel {
			s.ended = true
			s.cancel()
		}
	}
	s.mu.Unlock()
	return r, err
}

// Each budget preflight write that declines — the policy pause's re-park,
// the failure's park, the park's terminal fallback — re-reads the run on a
// detached context: the cancel subject ending the resume right after the
// declining read leaves Resume the cancel the document records.
func TestBudgetPreflightDeclinesReadTheDocumentOnADetachedContext(t *testing.T) {
	for _, tc := range []struct {
		name, policy, at string
	}{
		{"pause-re-park", "pause", "event"},
		{"failure-park", "", "event"},
		{"failure-park-fallback", "", "save"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := tmpStore(t)
			const runID = "run-preflight-detached-reread"
			wf := overBudgetResume(t, fs, runID, tc.policy)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			readsToCancel := 2
			if tc.name == "failure-park" {
				readsToCancel = 1
			}
			s := &preflightReReadStore{RunStore: fs, t: t, runID: runID, at: tc.at, cancel: cancel, readsToCancel: readsToCancel}
			err := New(wf, s, preparedAccountingExecutor{newStubExecutor()}, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
			if !s.ended {
				t.Fatalf("fixture: the stop never landed after the declining read (err=%v)", err)
			}
			if got, _ := fs.LoadRun(context.Background(), runID); got.Status != store.RunStatusCancelled || got.Error != "operator: stop it" {
				t.Fatalf("VERDICT_OVERWRITTEN: doc %s/%q (%q)", got.Status, got.FailureCode, got.Error)
			}
			if !errors.Is(err, ErrRunCancelled) {
				t.Fatalf("Resume err = %v, want the cancel the document records", err)
			}
		})
	}
}

// A stale engine — its grant superseded — whose drain or deadline reaches
// the context-stop handler once another execution holds the run: a successor
// running it, a successor that paused it at its own human gate, or an
// operator pause at an epoch other than the grant's (only an execution
// writes paused_operator on a live run, and that pause ends it). The park
// declines and leaves the document as it is, announces nothing, fires no
// hook, and the stale engine hands back the ownership loss — never the
// other execution's pause as its own outcome.
func TestStaleEngineOverAnotherExecutionsRunReportsTheOwnershipLoss(t *testing.T) {
	for _, tc := range []struct {
		name string
		take func(t *testing.T, s store.RunStore, runID string)
	}{
		{"successor-running", func(t *testing.T, s store.RunStore, runID string) {
			if _, succ := acquireSuccessor(t, s, runID); succ == nil {
				t.Fatal("fixture: no successor")
			}
		}},
		{"successor-paused-for-a-human", func(t *testing.T, s store.RunStore, runID string) {
			_, succ := acquireSuccessor(t, s, runID)
			if succ == nil {
				t.Fatal("fixture: no successor")
			}
			owned := store.WithModelCheckpointOwner(context.Background(), succ.authority)
			if err := s.PauseRun(owned, runID, &store.Checkpoint{NodeID: "gate", InteractionID: "successor-ask"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"successor-paused-by-its-operator", func(t *testing.T, s store.RunStore, runID string) {
			if _, succ := acquireSuccessor(t, s, runID); succ == nil {
				t.Fatal("fixture: no successor")
			}
			if changed, err := s.UpdateRunStatusIf(context.Background(), runID, store.RunStatusPausedOperator, "", []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
				t.Fatalf("successor's operator pause: %t %v", changed, err)
			}
		}},
		{"operator-pause-at-a-foreign-epoch", func(t *testing.T, s store.RunStore, runID string) {
			if err := s.UpdateRunStatus(context.Background(), runID, store.RunStatusPausedOperator, ""); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, stop := range runStops[1:] {
			t.Run(tc.name+"/"+stop.name, func(t *testing.T) {
				fs := tmpStore(t)
				const runID = "run-stale-over-another-execution"
				seedRunningResume(t, fs, runID)
				mine, _ := grantedRun(t, fs, runID)
				tc.take(t, fs, runID)
				before, _ := fs.LoadRun(context.Background(), runID)
				ended, stopRun := stop.start(context.Background())
				stopRun()
				hooks := 0
				e := New(charResumeWF(), fs, preparedAccountingExecutor{newStubExecutor()}, WithLogger(iterlog.Nop()),
					WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
				rs := e.newRunState(runID, nil)
				rs.ctx = context.WithValue(ended, correctionExecutionKey{}, mine)
				err := e.handleContextDoneWithDetail(rs, "step_b", ended.Err(), "")
				after, _ := fs.LoadRun(context.Background(), runID)
				if after.Status != before.Status || after.ExecutionEpoch != before.ExecutionEpoch || checkpointNode(after) != checkpointNode(before) {
					t.Fatalf("WRONG_OWNER_WRITE: %s at %s became %s at %s", before.Status, before.ExecutionEpoch, after.Status, after.ExecutionEpoch)
				}
				if stops := stopEvents(t, fs, runID); len(stops) != 0 || hooks != 0 {
					t.Fatalf("stop events %v, park hooks %d for a park that wrote nothing", stops, hooks)
				}
				if !errors.Is(err, errCorrectionOwnershipLost) || errors.Is(err, ErrRunPaused) || errors.Is(err, ErrRunPausedOperator) {
					t.Fatalf("STALE_CLAIMS_ANOTHER_EXECUTIONS_OUTCOME: err = %v on a %s run, want the ownership loss", err, after.Status)
				}
			})
		}
	}
}

// outcomeMoveStore moves the run's version at the engine's own epoch — a
// checkpoint save under its grant, as a sibling's spend booking would — right
// before each of the first n outcome compare-and-sets reaches the store.
type outcomeMoveStore struct {
	store.RunStore
	mu    sync.Mutex
	n     int
	calls int
	owner store.RunExecutionAuthority
}

func (s *outcomeMoveStore) Unwrap() store.RunStore { return s.RunStore }

func (s *outcomeMoveStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	s.mu.Lock()
	s.calls++
	move := s.calls <= s.n
	s.mu.Unlock()
	if move {
		owned := store.WithModelCheckpointOwner(context.Background(), s.owner)
		if err := s.SaveCheckpoint(owned, id, &store.Checkpoint{NodeID: "sibling-spend"}); err != nil {
			return false, "", err
		}
	}
	return store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, runErr, meta, from)
}

// noOutcomeCASStore holds the execution grant's capability without the
// outcome compare-and-set, and no Unwrap: a backend that implements the
// correction ledger and not RunOutcomeCASStore.
type noOutcomeCASStore struct {
	store.RunStore
	inner store.ObservedExecutionStore
}

func (s noOutcomeCASStore) AcquireRunExecutionIf(ctx context.Context, id string, e store.RunExecutionExpectation, i store.RunExecutionIntent) (store.RunExecutionAuthority, bool, error) {
	return s.inner.AcquireRunExecutionIf(ctx, id, e, i)
}
func (s noOutcomeCASStore) SetRunOutputCorrectionIf(ctx context.Context, id string, a store.RunExecutionAuthority, k string, x store.OutputCorrectionExpected, ep store.OutputCorrectionEpisode) (bool, error) {
	return s.inner.SetRunOutputCorrectionIf(ctx, id, a, k, x, ep)
}
func (s noOutcomeCASStore) RecordOutputCorrectionReceipt(ctx context.Context, id string, t store.OutputCorrectionReceiptTarget, r store.OutputCorrectionReceipt) (bool, error) {
	return s.inner.RecordOutputCorrectionReceipt(ctx, id, t, r)
}
func (s noOutcomeCASStore) ReserveInitialUsageIf(ctx context.Context, id string, a store.RunExecutionAuthority, r store.OutputCorrectionReservation) (bool, error) {
	return s.inner.ReserveInitialUsageIf(ctx, id, a, r)
}

// The owner's drain or deadline park, granted: it lands after same-epoch
// moves its retry absorbs (failed_resumable, one hook, one run_failed). One
// that fails with an ordinary store error — the version moving under every
// attempt, a store without the outcome compare-and-set — leaves the run
// `running` for its redelivery to adopt and hands back the storage error:
// never the stop's outcome class or a terminal unfenced fallback.
func TestGrantedContextStopParkFailureLeavesTheRunForAdoption(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moves int
		noCAS bool
		lands bool
	}{
		{name: "lands", lands: true},
		{name: "lands-after-a-move", moves: 1, lands: true},
		{name: "version-moves-under-every-attempt", moves: ownedOutcomeAttempts},
		{name: "store-without-the-outcome-cas", noCAS: true},
	} {
		for _, stop := range runStops[1:] {
			t.Run(tc.name+"/"+stop.name, func(t *testing.T) {
				fs := tmpStore(t)
				const runID = "run-granted-context-stop-park-failure"
				seedRunningResume(t, fs, runID)
				mine, _ := grantedRun(t, fs, runID)
				var s store.RunStore = &outcomeMoveStore{RunStore: fs, n: tc.moves, owner: mine.authority}
				if tc.noCAS {
					s = noOutcomeCASStore{RunStore: fs, inner: store.AsObservedExecutionStore(fs)}
				}
				ended, stopRun := stop.start(context.Background())
				stopRun()
				hooks := 0
				e := New(charResumeWF(), s, preparedAccountingExecutor{newStubExecutor()}, WithLogger(iterlog.Nop()),
					WithOnResumablePark(func(context.Context, store.FailureCode, error) { hooks++ }))
				rs := e.newRunState(runID, nil)
				rs.ctx = context.WithValue(ended, correctionExecutionKey{}, mine)
				err := e.handleContextDoneWithDetail(rs, "step_b", ended.Err(), "")
				got, _ := fs.LoadRun(context.Background(), runID)
				if tc.lands {
					if got.Status != store.RunStatusFailedResumable || hooks != 1 || len(stopEvents(t, fs, runID)) != 1 || !stop.returned(err) {
						t.Fatalf("LOST_PARK: the owner's park left %s/%q, hooks %d, stops %v, err %v", got.Status, got.FailureCode, hooks, stopEvents(t, fs, runID), err)
					}
					return
				}
				if got.Status != store.RunStatusRunning || got.FailureCode != "" {
					t.Fatalf("TERMINAL_FALLBACK: a failed park left %s/%q (%q), want the run running for adoption", got.Status, got.FailureCode, got.Error)
				}
				if stops := stopEvents(t, fs, runID); len(stops) != 0 || hooks != 0 {
					t.Fatalf("stop events %v, park hooks %d for a park that did not land", stops, hooks)
				}
				if err == nil || stop.returned(err) {
					t.Fatalf("STORAGE_ERROR_ACKED: err = %v, want a storage error without the %s outcome class", err, stop.name)
				}
			})
		}
	}
}
