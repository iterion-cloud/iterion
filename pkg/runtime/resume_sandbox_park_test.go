package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Both resume arms park a sandbox-start failure through one helper. What
// the arms used to write was FailRunResumable(…, sbErr.Error(), ""): the
// checkpoint survived but the cause did not — a sandbox phase timeout on
// a RESUMED run carried no SANDBOX_SETUP_TIMEOUT, exactly the shape #669
// measured (a resumed review stalled in sandbox start). The typed code is
// what the runner's retry lane and the gate notice read.

func seedRunningResume(t *testing.T, s store.RunStore, runID string) *store.Checkpoint {
	t.Helper()
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	cp := &store.Checkpoint{
		NodeID:  "campaign",
		Outputs: map[string]map[string]any{"plan": {"steps": 3}},
	}
	if err := s.SaveCheckpoint(ctx, runID, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if err := s.UpdateRunStatus(ctx, runID, store.RunStatusRunning, ""); err != nil {
		t.Fatalf("UpdateRunStatus(running): %v", err)
	}
	return cp
}

// ctxHonouringStore refuses every write the park issues once the ctx it
// is handed is done, before the store sees it — what the Mongo driver
// does. The fs store refuses those writes on an ended ctx as well (it
// checks the ctx before it writes a run, an event or a value record); the
// double keeps the refusal independent of which fs path a write takes.
// The cancel and drain arms park on the very ctx that was just cancelled,
// so a park that does not detach its writes lands nowhere on either.
type ctxHonouringStore struct{ store.RunStore }

func (s ctxHonouringStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("save checkpoint %s: %w", id, err)
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

func (s ctxHonouringStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode, from []store.RunStatus) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("update status if %s: %w", id, err)
	}
	return s.RunStore.UpdateRunStatusIfCoded(ctx, id, status, runErr, code, from)
}

func (s ctxHonouringStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("fail resumable %s: %w", id, err)
	}
	return s.RunStore.FailRunResumable(ctx, id, cp, runErr, code)
}

func (s ctxHonouringStore) UpdateRunStatusCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("update status %s: %w", id, err)
	}
	return s.RunStore.UpdateRunStatusCoded(ctx, id, status, runErr, code)
}

// The operator-cancel arm on a ctx-honouring store: the ctx is the one
// that was just cancelled, so a park written on it lands nowhere — the
// run reads `running` with the park logged as "context canceled". The
// write must ride a detached ctx, and the error handed to the runner must
// carry ErrRunCancelled so the delivery is acked, not burnt.
func TestParkResumeSandboxFailure_OperatorCancelLandsOnACtxHonouringStore(t *testing.T) {
	fs := tmpStore(t)
	e := &Engine{store: ctxHonouringStore{fs}, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-cancel-mongo"
	cp := seedRunningResume(t, fs, runID)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: context canceled"))

	r, _ := fs.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusCancelled || r.FailureCode != store.FailureCancelled {
		t.Fatalf("status/code = %s/%q, want cancelled/CANCELLED — the park was written on the cancelled ctx and a ctx-honouring store refused it (the run reads running forever on Mongo)", r.Status, r.FailureCode)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "campaign" {
		t.Fatalf("checkpoint = %+v, want kept", r.Checkpoint)
	}
	if !errors.Is(err, ErrRunCancelled) {
		t.Fatalf("returned error = %v, want ErrRunCancelled — a bare wrap classifies as a generic failure and the runner naks an operator cancel", err)
	}
}

// The drain arm on a ctx-honouring store: same detached write, and the
// error carries ErrRunInterrupted so the runner naks it exempt from the
// DLQ park.
func TestParkResumeSandboxFailure_DrainLandsOnACtxHonouringStore(t *testing.T) {
	fs := tmpStore(t)
	e := &Engine{store: ctxHonouringStore{fs}, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-drain-mongo"
	cp := seedRunningResume(t, fs, runID)

	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(ErrRunInterrupted)
	err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("kubectl exec: signal: killed"))

	r, _ := fs.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureInterrupted {
		t.Fatalf("status/code = %s/%q, want failed_resumable/INTERRUPTED — the park was refused on the cancelled ctx", r.Status, r.FailureCode)
	}
	if !errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("returned error = %v, want ErrRunInterrupted — without it the drain misses the DLQ exemption", err)
	}
}

// wedgedStore consumes the whole write budget on the park's checkpoint
// write (a store that never answers) and refuses the fallback when the ctx
// it is handed is already dead — so a fallback sharing the park's budget is
// dead code on exactly the timeout it exists for.
type wedgedStore struct{ store.RunStore }

// lateFallbackStore lands the terminal fallback, then uses the rest of its
// write budget before answering. The timeline still needs its own budget.
type lateFallbackStore struct{ wedgedStore }

func (s lateFallbackStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode, from []store.RunStatus) (bool, error) {
	changed, err := s.wedgedStore.UpdateRunStatusIfCoded(ctx, id, status, runErr, code, from)
	if err != nil || !changed {
		return changed, err
	}
	<-ctx.Done()
	return changed, nil
}

func (s wedgedStore) SaveCheckpoint(ctx context.Context, id string, _ *store.Checkpoint) error {
	<-ctx.Done()
	return fmt.Errorf("save checkpoint %s: %w", id, ctx.Err())
}

func (s wedgedStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode, from []store.RunStatus) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("update status if %s: %w", id, err)
	}
	return s.RunStore.UpdateRunStatusIfCoded(ctx, id, status, runErr, code, from)
}

// A timeline write handed a spent budget is refused here before it reaches
// the store, as Mongo refuses it, so an emit riding the park's expired
// budget is visible in a test the way it is in production.
func (s wedgedStore) AppendEvent(ctx context.Context, runID string, evt store.Event) (*store.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("append event %s: %w", runID, err)
	}
	return s.RunStore.AppendEvent(ctx, runID, evt)
}

// When the park's own write times out, the terminal fallback must still
// get a chance: on its own budget it lands `failed`; on the park's spent
// budget it is dead code and the run stays `running`. The park writes the
// checkpoint, then the status, for a live-context failure — a stall the
// driver timed out — a stop records its status alone.
func TestParkResumeSandboxFailure_FallbackHasItsOwnBudget(t *testing.T) {
	prevWrite, prevFb := resumeParkWriteBudget, resumeParkFallbackBudget
	resumeParkWriteBudget, resumeParkFallbackBudget = 100*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { resumeParkWriteBudget, resumeParkFallbackBudget = prevWrite, prevFb })

	fs := tmpStore(t)
	e := &Engine{store: wedgedStore{fs}, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-wedged"
	cp := seedRunningResume(t, fs, runID)

	sbErr := fmt.Errorf("kubernetes: workspace copy phase timed out: %w", errors.Join(sandbox.ErrPhaseTimeout, errors.New("in-pod tar extract stalled")))
	err := e.parkResumeSandboxFailure(context.Background(), runID, cp, "entry", sbErr)
	if !errors.Is(err, sandbox.ErrPhaseTimeout) {
		t.Fatalf("returned error = %v, want the phase-timeout sentinel regardless of the store", err)
	}
	r, _ := fs.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusFailed {
		t.Fatalf("status = %s after the park's write timed out, want failed from the fallback — on the park's spent budget the fallback is dead code and the run sits running until the redelivery adopts it", r.Status)
	}
	// And the timeline write with it: the fallback branch is reached ONLY
	// because the park's budget expired, so an emit sharing that budget is
	// dead code on exactly the path it exists for — the run would go
	// terminal with nothing on its timeline saying why.
	events, err := fs.LoadEvents(context.Background(), runID)
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	for _, ev := range events {
		if ev.Type == store.EventRunFailed {
			return
		}
	}
	t.Fatal("no run_failed event after the terminal fallback — the emit rode the park's already-spent budget")
}

func TestParkResumeSandboxFailure_LateFallbackStillAnnounces(t *testing.T) {
	prevWrite, prevFb := resumeParkWriteBudget, resumeParkFallbackBudget
	resumeParkWriteBudget, resumeParkFallbackBudget = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { resumeParkWriteBudget, resumeParkFallbackBudget = prevWrite, prevFb })

	fs := tmpStore(t)
	e := &Engine{store: lateFallbackStore{wedgedStore{fs}}, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-late-fallback"
	cp := seedRunningResume(t, fs, runID)
	_ = e.parkResumeSandboxFailure(context.Background(), runID, cp, "entry", sandbox.ErrPhaseTimeout)
	r, err := fs.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFailed {
		t.Fatalf("late fallback status = %s, want failed", r.Status)
	}
	for _, ev := range timelineOf(t, fs, runID) {
		if ev.Type == store.EventRunFailed {
			return
		}
	}
	t.Fatal("LATE_FALLBACK_EVENT_LOST: terminal status landed but run_failed shared its expired write budget")
}

// The nominal cloud cancel: the publisher CASes the doc to `cancelled`
// with the operator's reason BEFORE the cancel subject reaches the engine,
// so the park's own CAS from `running` is expected to decline. That is
// Info, not a warning — the recorded reason stands.
func TestParkResumeSandboxFailure_PublisherFirstCancelIsInfoNotWarn(t *testing.T) {
	fs := tmpStore(t)
	var logs bytes.Buffer
	e := &Engine{store: fs, logger: iterlog.New(iterlog.LevelInfo, &logs)}
	const runID = "run-resume-sandbox-cancel-first"
	cp := seedRunningResume(t, fs, runID)
	if err := fs.UpdateRunStatusCoded(context.Background(), runID, store.RunStatusCancelled, "cancelled by user", store.FailureCancelled); err != nil {
		t.Fatalf("publisher-first cancel: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: context canceled"))

	r, _ := fs.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusCancelled || r.Error != "cancelled by user" {
		t.Fatalf("doc = %s/%q, want the publisher's cancel and reason kept", r.Status, r.Error)
	}
	if strings.Contains(logs.String(), "⚠️") {
		t.Fatalf("a warning fired on the nominal publisher-first cancel:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "already recorded") {
		t.Fatalf("expected an Info line saying the cancel was already recorded, got:\n%s", logs.String())
	}
}

// A doc that left `running` for anything OTHER than cancelled is worth a
// warning: something else wrote the terminal status first.
func TestParkResumeSandboxFailure_DocMovedElsewhereIsWarn(t *testing.T) {
	fs := tmpStore(t)
	var logs bytes.Buffer
	e := &Engine{store: fs, logger: iterlog.New(iterlog.LevelInfo, &logs)}
	const runID = "run-resume-sandbox-cancel-moved"
	cp := seedRunningResume(t, fs, runID)
	if err := fs.UpdateRunStatus(context.Background(), runID, store.RunStatusFinished, ""); err != nil {
		t.Fatalf("peer write: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: context canceled"))

	if !strings.Contains(logs.String(), "⚠️") || !strings.Contains(logs.String(), "finished") {
		t.Fatalf("expected a warning naming the status the doc moved to, got:\n%s", logs.String())
	}
}

func TestParkResumeSandboxFailure_PhaseTimeoutIsTypedAndKeepsTheCheckpoint(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-timeout"
	cp := seedRunningResume(t, s, runID)

	sbErr := fmt.Errorf("kubernetes: workspace copy phase timed out: %w",
		errors.Join(sandbox.ErrPhaseTimeout, context.DeadlineExceeded, errors.New("in-pod tar extract stalled")))
	perr := e.parkResumeSandboxFailure(context.Background(), runID, cp, "entry", sbErr)
	if !errors.Is(perr, sandbox.ErrPhaseTimeout) || errors.Is(perr, ErrRunInterrupted) || errors.Is(perr, ErrRunCancelled) {
		t.Fatalf("returned error = %v, want the driver's phase-timeout sentinel kept and no interruption/cancel dressing (the runner classifies it as a delayed nak)", perr)
	}

	r, err := s.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if r.Status != store.RunStatusFailedResumable {
		t.Fatalf("status = %s, want failed_resumable (the documented resume-arm contract)", r.Status)
	}
	if r.FailureCode != store.FailureSandboxSetupTimeout {
		t.Fatalf("FailureCode = %q, want SANDBOX_SETUP_TIMEOUT — on a resumed run the phase timeout lands untyped, so the retry lane and the gate notice cannot tell it from a generic failure (#669's own shape)", r.FailureCode)
	}
	if !strings.Contains(r.Error, "sandbox setup phase timed out") || !strings.Contains(r.Error, "in-pod tar extract stalled") {
		t.Fatalf("Error = %q, want the classification's message with the cause kept", r.Error)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "campaign" || r.Checkpoint.Outputs["plan"] == nil {
		t.Fatalf("checkpoint after the park = %+v, want the rich checkpoint preserved (a stub would restart the next resume from the entry)", r.Checkpoint)
	}
}

func TestParkResumeSandboxFailure_DrainIsInterruptedAndResumable(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-drain"
	cp := seedRunningResume(t, s, runID)

	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(ErrRunInterrupted)
	e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("kubectl exec: signal: killed"))

	r, _ := s.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureInterrupted {
		t.Fatalf("status/code = %s/%q, want failed_resumable/INTERRUPTED", r.Status, r.FailureCode)
	}
}

func TestParkResumeSandboxFailure_OperatorCancelIsCancelledWithTheCheckpoint(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-cancel"
	cp := seedRunningResume(t, s, runID)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: context canceled"))

	r, _ := s.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusCancelled || r.FailureCode != store.FailureCancelled {
		t.Fatalf("status/code = %s/%q, want cancelled/CANCELLED (the launch path says who stopped it; the resume arm must too)", r.Status, r.FailureCode)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "campaign" {
		t.Fatalf("checkpoint after the cancel = %+v, want kept — cancelled is a resumable status", r.Checkpoint)
	}
}

func TestParkResumeSandboxFailure_PlainErrorStaysResumableAndUntyped(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-plain"
	cp := seedRunningResume(t, s, runID)

	e.parkResumeSandboxFailure(context.Background(), runID, cp, "entry", errors.New("docker: image pull: connection reset"))

	r, _ := s.LoadRun(context.Background(), runID)
	if r.Status != store.RunStatusFailedResumable {
		t.Fatalf("status = %s, want failed_resumable — a docker hiccup on resume must stay resumable, unlike the launch path", r.Status)
	}
	if r.FailureCode != "" {
		t.Fatalf("FailureCode = %q, want unknown (empty) for a cause the taxonomy does not name", r.FailureCode)
	}
	if !strings.Contains(r.Error, "sandbox start") || !strings.Contains(r.Error, "connection reset") {
		t.Fatalf("Error = %q, want the phase and the cause", r.Error)
	}
}

// ---------------------------------------------------------------------------
// #723: the composition, not the parts.
//
// Every arm above hands parkResumeSandboxFailure an outcome by hand, so
// they certify the consumer only. The failure #669 measured was a
// COMPOSITION failure — a setup-phase timeout landing untyped on a
// RESUMED run — and it stayed invisible because the driver came from the
// process-global registry and nothing could inject one. The engine's
// WithSandboxDrivers seam closes that: the test below drives a REAL
// resume through selectSandboxDriver → Prepare → Start against a driver
// whose setup phase stalls, and asserts what the operator and the runner
// then see.
// ---------------------------------------------------------------------------

// stallingSetupDriver is a sandbox driver whose Start never completes its
// setup phase. It bounds itself the way the real drivers bound theirs
// (runWithPhaseTimeout): a CHILD deadline strikes while the run ctx stays
// live, and the error carries sandbox.ErrPhaseTimeout +
// context.DeadlineExceeded + the callee's own cause. Shared with the
// post_create bound (#719) — the phase is a field, because both phases
// must land on the same code.
type stallingSetupDriver struct {
	phase    string
	budget   time.Duration
	prepared int
	started  int
}

func (d *stallingSetupDriver) Name() string { return "docker" }

func (d *stallingSetupDriver) Capabilities() sandbox.Capabilities {
	return sandbox.Capabilities{
		SupportsImage:          true,
		SupportsMounts:         true,
		SupportsHostBindMounts: true,
		SupportsPostCreate:     true,
		SupportsRemoteUser:     true,
	}
}

func (d *stallingSetupDriver) Prepare(_ context.Context, spec sandbox.Spec) (sandbox.PreparedSpec, error) {
	d.prepared++
	return stallingPrepared{spec: spec}, nil
}

func (d *stallingSetupDriver) Start(ctx context.Context, _ sandbox.PreparedSpec, _ sandbox.RunInfo) (sandbox.Run, error) {
	d.started++
	phaseCtx, cancel := context.WithTimeout(ctx, d.budget)
	defer cancel()
	start := time.Now()
	<-phaseCtx.Done()
	if ctx.Err() != nil {
		// An outer cancellation is a cooperative stop, not a stall.
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("fake: %s phase timed out after %s (deadline %s exceeded): %w",
		d.phase, time.Since(start).Round(time.Millisecond), d.budget,
		errors.Join(sandbox.ErrPhaseTimeout, context.DeadlineExceeded, errors.New("in-pod tar extract: signal: killed")))
}

type stallingPrepared struct{ spec sandbox.Spec }

func (stallingPrepared) DriverName() string   { return "docker" }
func (p stallingPrepared) Spec() sandbox.Spec { return p.spec }

// A resumed run whose sandbox setup stalls must park failed_resumable
// with the TYPED code — that code is what the gate notice reads and what
// keeps the runner's ack policy on the delayed-nak lane
// (pkg/runner/loop.go's sandbox.ErrPhaseTimeout arm) instead of burning
// the delivery. Driven end-to-end: the engine selects the driver, the
// driver stalls its setup, and the run's own status is the oracle.
func TestResume_StalledSandboxSetupParksTypedThroughTheRealDriverPath(t *testing.T) {
	t.Setenv("ITERION_MODE", "local") // pin the factory's preference order to docker,podman,noop
	s := tmpStore(t)
	ctx := context.Background()
	const runID = "run-resume-sandbox-composition"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	cp := &store.Checkpoint{NodeID: "campaign", Outputs: map[string]map[string]any{"plan": {"steps": 3}}}
	if err := s.FailRunResumable(ctx, runID, cp, "runner drained", store.FailureInterrupted); err != nil {
		t.Fatalf("FailRunResumable: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	r.WorkDir = t.TempDir()
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	wf := &ir.Workflow{
		Name:  "wf",
		Entry: "campaign",
		Nodes: map[string]ir.Node{
			"campaign": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "campaign"}},
			"done":     &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "campaign", To: "done"}},
		// An ACTIVE spec: the driver is selected and started for real.
		Sandbox: &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"},
	}
	driver := &stallingSetupDriver{phase: "workspace copy", budget: 50 * time.Millisecond}
	eng := New(wf, s, newStubExecutor(),
		WithLogger(iterlog.Nop()),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{
			"docker": func() (sandbox.Driver, error) { return driver, nil },
		}),
	)

	err = eng.Resume(ctx, runID, nil)
	if err == nil {
		t.Fatal("a stalled sandbox setup let the resume through — the run would execute nodes with no sandbox")
	}
	if driver.started == 0 {
		t.Fatal("the injected driver was never started — the resume did not go through selectSandboxDriver, so this test proves nothing")
	}
	// The shape the runner's ack policy keys on: a phase timeout NAKs for
	// redelivery (a fresh pod routinely clears the stall) and must not be
	// dressed up as an interruption or a cancel, which take other lanes.
	if !errors.Is(err, sandbox.ErrPhaseTimeout) {
		t.Fatalf("resume error = %v, want it to carry sandbox.ErrPhaseTimeout (the runner classifies the delivery on it)", err)
	}
	if errors.Is(err, ErrRunInterrupted) || errors.Is(err, ErrRunCancelled) {
		t.Fatalf("resume error = %v, want the phase-timeout shape alone — an interruption skips the DLQ park, a cancel acks", err)
	}

	got, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun after resume: %v", err)
	}
	if got.Status != store.RunStatusFailedResumable {
		t.Fatalf("status = %s, want failed_resumable — a stalled setup executed nothing and must come back", got.Status)
	}
	if got.FailureCode != store.FailureSandboxSetupTimeout {
		t.Fatalf("FailureCode = %q, want %s — this is the untyped landing #669 measured on a RESUMED run", got.FailureCode, store.FailureSandboxSetupTimeout)
	}
	if got.Checkpoint == nil || got.Checkpoint.NodeID != "campaign" {
		t.Fatalf("checkpoint = %+v, want the resumed run's own checkpoint kept", got.Checkpoint)
	}
}

// The same seam on the post_create phase (#719's arm): a stall there must
// be indistinguishable, downstream, from a copy stall — same sentinel,
// same typed park, same delivery lane.
func TestResume_StalledPostCreateParksLikeAStalledCopy(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	s := tmpStore(t)
	ctx := context.Background()
	const runID = "run-resume-postcreate-composition"
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := s.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "campaign"}, "runner drained", store.FailureInterrupted); err != nil {
		t.Fatalf("FailRunResumable: %v", err)
	}
	r, err := s.LoadRun(ctx, runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	r.WorkDir = t.TempDir()
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	wf := &ir.Workflow{
		Name:    "wf",
		Entry:   "campaign",
		Nodes:   map[string]ir.Node{"campaign": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "campaign"}}},
		Sandbox: &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none", PostCreate: "apt-get install -y the-world"},
	}
	driver := &stallingSetupDriver{phase: "post_create", budget: 50 * time.Millisecond}
	eng := New(wf, s, newStubExecutor(), WithLogger(iterlog.Nop()),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{
			"docker": func() (sandbox.Driver, error) { return driver, nil },
		}))

	err = eng.Resume(ctx, runID, nil)
	if !errors.Is(err, sandbox.ErrPhaseTimeout) {
		t.Fatalf("resume error = %v, want sandbox.ErrPhaseTimeout for a post_create stall", err)
	}
	got, _ := s.LoadRun(ctx, runID)
	if got.FailureCode != store.FailureSandboxSetupTimeout {
		t.Fatalf("FailureCode = %q, want %s — a post_create stall must be classified like a copy stall", got.FailureCode, store.FailureSandboxSetupTimeout)
	}
}

// A run that never earned a checkpoint parks on the fallback node.
func TestParkResumeSandboxFailure_NoCheckpointParksOnTheFallbackNode(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-nocp"
	if _, err := s.CreateRun(context.Background(), runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(context.Background(), runID, store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}

	e.parkResumeSandboxFailure(context.Background(), runID, nil, "plan", errors.New("boom"))

	r, _ := s.LoadRun(context.Background(), runID)
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "plan" {
		t.Fatalf("checkpoint = %+v, want a stub on the fallback node", r.Checkpoint)
	}
}

// stopAfterClaimedScanStore stops the resume's context once the first event
// scan made after the resume claimed its run returns: the scratch restore's
// read, the last store call before the resume reads the run's vars.
type stopAfterClaimedScanStore struct {
	store.RunStore
	stop  func()
	fired bool
}

func (s *stopAfterClaimedScanStore) ScanEvents(ctx context.Context, id string, visit func(*store.Event) bool) error {
	err := s.RunStore.ScanEvents(ctx, id, visit)
	if err != nil || s.fired {
		return err
	}
	if r, loadErr := s.LoadRun(context.Background(), id); loadErr == nil && r.Status == store.RunStatusRunning {
		s.fired = true
		s.stop()
	}
	return err
}

// timelineOf is runID's event log.
func timelineOf(t *testing.T, s store.RunStore, runID string) []*store.Event {
	t.Helper()
	events, err := s.LoadEvents(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// seedResumable leaves runID in from — failed_resumable or paused_operator,
// the two statuses Resume routes to resumeFromFailure — with a checkpoint at
// step_b carrying step_a's output.
func seedResumable(t *testing.T, s store.RunStore, runID string, from store.RunStatus) {
	t.Helper()
	if _, err := s.CreateRun(t.Context(), runID, "resume_char", nil); err != nil {
		t.Fatal(err)
	}
	cp := &store.Checkpoint{NodeID: "step_b", Outputs: map[string]map[string]any{"step_a": {"result": "ok"}}, LoopCounters: map[string]int{}, ArtifactVersions: map[string]int{}}
	if from == store.RunStatusFailedResumable {
		if err := s.FailRunResumable(t.Context(), runID, cp, "boom", ""); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := s.SaveCheckpoint(t.Context(), runID, cp); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(t.Context(), runID, from, ""); err != nil {
		t.Fatal(err)
	}
}

func checkResumedCheckpointKept(t *testing.T, s store.RunStore, runID string) {
	t.Helper()
	r, err := s.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Checkpoint == nil || r.Checkpoint.NodeID != "step_b" || r.Checkpoint.Outputs["step_a"]["result"] != "ok" {
		t.Fatalf("checkpoint = %+v, want the resumed run's own", r.Checkpoint)
	}
}

// pauseHumanRun launches humanWorkflow to its gate and returns the paused
// run's checkpoint node.
func pauseHumanRun(t *testing.T, s store.RunStore, runID string, exec *stubExecutor) string {
	t.Helper()
	if err := New(humanWorkflow(), s, exec, WithWorkDir(t.TempDir())).Run(t.Context(), runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("launch = %v, want ErrRunPaused", err)
	}
	paused, err := s.LoadRun(t.Context(), runID)
	if err != nil || paused.Checkpoint == nil {
		t.Fatalf("paused run = %+v, %v: want a checkpoint", paused, err)
	}
	return paused.Checkpoint.NodeID
}

func humanExec(integrated *int) *stubExecutor {
	exec := newStubExecutor()
	exec.on("analyze", func(map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "needs review"}, nil
	})
	exec.on("integrate", func(map[string]any) (map[string]any, error) {
		*integrated++
		return map[string]any{"result": "integrated"}, nil
	})
	return exec
}

// A stop that reaches a resumed run between its claim and the first node,
// at the read of the run's vars, is recorded by the resume's one choke
// point (recordResumeStop): cancelled, failed_resumable INTERRUPTED or
// failed_resumable TIMEOUT, the phase named, the checkpoint the claim left
// kept — never `running` with no owner. Both statuses Resume routes to
// resumeFromFailure: failed_resumable and paused_operator.
func TestResumeStopBeforeTheFirstNodeIsRecorded(t *testing.T) {
	for _, stop := range runStops {
		for _, from := range []store.RunStatus{store.RunStatusFailedResumable, store.RunStatusPausedOperator} {
			for _, ctxHonouring := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/from=%s/ctx-honouring=%t", stop.name, from, ctxHonouring), func(t *testing.T) {
					base := tmpStore(t)
					const runID = "run-resume-stop"
					seedResumable(t, base, runID, from)
					if ctxHonouring {
						base = ctxHonouringStore{base}
					}
					ctx, stopRun := stop.start(t.Context())
					s := &stopAfterClaimedScanStore{RunStore: base, stop: stopRun}
					calls := 0
					exec := newStubExecutor()
					exec.on("step_b", func(map[string]any) (map[string]any, error) {
						calls++
						return map[string]any{"result": "resumed"}, nil
					})
					err := New(charResumeWF(), s, exec, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
					if !s.fired {
						t.Fatal("fixture never saw a scan after the claim")
					}
					if calls != 0 {
						t.Fatalf("step_b ran %d times, want 0: the stop landed before the first node", calls)
					}
					checkStopRecord(t, base, runID, stop, "read the run's vars", err)
					checkResumedCheckpointKept(t, base, runID)
				})
			}
		}
	}
}

// The human-gate arm (resumeRebuildState): a stop that reaches the answered
// resume between its claim and the node after the gate is recorded as the
// failure arm's is, its checkpoint kept, and the gate's successor never
// runs.
func TestHumanResumeStopBeforeTheNextNodeIsRecorded(t *testing.T) {
	for _, stop := range runStops {
		for _, ctxHonouring := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ctx-honouring=%t", stop.name, ctxHonouring), func(t *testing.T) {
				integrated := 0
				exec := humanExec(&integrated)
				base := tmpStore(t)
				const runID = "run-human-resume-stop"
				gate := pauseHumanRun(t, base, runID, exec)
				if ctxHonouring {
					base = ctxHonouringStore{base}
				}
				ctx, stopRun := stop.start(t.Context())
				s := &stopAfterClaimedScanStore{RunStore: base, stop: stopRun}
				err := New(humanWorkflow(), s, exec, WithWorkDir(t.TempDir())).Resume(ctx, runID, map[string]any{"approve": true, "comment": "Ship it!"})
				if !s.fired {
					t.Fatal("fixture never saw a scan after the claim")
				}
				if integrated != 0 {
					t.Fatalf("integrate ran %d times, want 0: the stop landed before it", integrated)
				}
				checkStopRecord(t, base, runID, stop, "read the run's vars", err)
				if r, _ := base.LoadRun(t.Context(), runID); r.Checkpoint == nil || r.Checkpoint.NodeID != gate {
					t.Fatalf("checkpoint = %+v, want the paused run's own at %q", r.Checkpoint, gate)
				}
			})
		}
	}
}

// A stop issued the moment the claim lands (WithOnResumeClaimed, the hook
// runview's Resume returns on) reaches the resume before run_resumed: the
// claim's own tail (the attempt's provenance, run_resumed) is the step that
// meets it, and returns it bare. The choke point records it on every arm —
// the failure arm from failed_resumable and from paused_operator, the
// human gate, and a claim made by the execution acquisition of an engine
// that runs the correction protocol — under the phase "resume".
func TestResumeStopAtTheClaimIsRecorded(t *testing.T) {
	for _, stop := range runStops {
		t.Run("correction/"+stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-correction-claim-stop"
			seedResumable(t, base, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			calls := 0
			exec := newStubExecutor()
			exec.on("step_b", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"result": "resumed"}, nil })
			e := New(charResumeWF(), base, preparedAccountingExecutor{exec}, WithWorkDir(t.TempDir()), WithOnResumeClaimed(stopRun))
			if !e.correctionProtocolCapable() {
				t.Fatal("the engine does not run the correction protocol: its claim is not the execution acquisition")
			}
			err := e.Resume(ctx, runID, nil)
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			checkStopRecord(t, base, runID, stop, "resume", err)
			checkResumedCheckpointKept(t, base, runID)
		})
		for _, from := range []store.RunStatus{store.RunStatusFailedResumable, store.RunStatusPausedOperator} {
			for _, ctxHonouring := range []bool{false, true} {
				t.Run(fmt.Sprintf("failure/%s/from=%s/ctx-honouring=%t", stop.name, from, ctxHonouring), func(t *testing.T) {
					base := tmpStore(t)
					const runID = "run-claim-stop"
					seedResumable(t, base, runID, from)
					s := base
					if ctxHonouring {
						s = ctxHonouringStore{base}
					}
					ctx, stopRun := stop.start(t.Context())
					calls := 0
					exec := newStubExecutor()
					exec.on("step_b", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"result": "resumed"}, nil })
					err := New(charResumeWF(), s, exec, WithWorkDir(t.TempDir()), WithOnResumeClaimed(stopRun)).Resume(ctx, runID, nil)
					if calls != 0 {
						t.Fatalf("step_b ran %d times, want 0", calls)
					}
					checkStopRecord(t, base, runID, stop, "resume", err)
					checkResumedCheckpointKept(t, base, runID)
				})
			}
		}
		t.Run("human/"+stop.name, func(t *testing.T) {
			integrated := 0
			exec := humanExec(&integrated)
			base := tmpStore(t)
			const runID = "run-human-claim-stop"
			gate := pauseHumanRun(t, base, runID, exec)
			ctx, stopRun := stop.start(t.Context())
			err := New(humanWorkflow(), base, exec, WithWorkDir(t.TempDir()), WithOnResumeClaimed(stopRun)).Resume(ctx, runID, map[string]any{"approve": true})
			if integrated != 0 {
				t.Fatalf("integrate ran %d times, want 0", integrated)
			}
			checkStopRecord(t, base, runID, stop, "resume", err)
			if r, _ := base.LoadRun(t.Context(), runID); r.Checkpoint == nil || r.Checkpoint.NodeID != gate {
				t.Fatalf("checkpoint = %+v, want the paused run's own at %q", r.Checkpoint, gate)
			}
		})
	}
}

// attemptClaimSpy counts the per-attempt queued claim and the plain
// compare-and-set to running, so a test proves which claim moved the run.
type attemptClaimSpy struct {
	store.RunStore
	attemptCalls, attemptWins int
	runningWins               int
}

func (s *attemptClaimSpy) ClaimQueuedRunIfAttempt(ctx context.Context, id string, publishedAt time.Time) (bool, error) {
	claimed, err := store.AsQueuedAttemptClaimer(s.RunStore).ClaimQueuedRunIfAttempt(ctx, id, publishedAt)
	s.attemptCalls++
	if claimed {
		s.attemptWins++
	}
	return claimed, err
}

func (s *attemptClaimSpy) UpdateRunStatusIf(ctx context.Context, id string, status store.RunStatus, runErr string, from []store.RunStatus) (bool, error) {
	changed, err := s.RunStore.UpdateRunStatusIf(ctx, id, status, runErr, from)
	if changed && status == store.RunStatusRunning {
		s.runningWins++
	}
	return changed, err
}

// A runner delivery (WithQueuedAttempt, which every resume message carries)
// of a run that is not queued — failed_resumable, as the orphan adoption and
// a nak'd park leave it — claims through casResumeClaim's fallback
// compare-and-set once the per-attempt claim declines. A stop issued the
// moment that claim lands is recorded by the choke point.
func TestDeliveryResumeStopAtTheFallbackClaimIsRecorded(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-delivery-fallback-claim-stop"
			seedResumable(t, base, runID, store.RunStatusFailedResumable)
			spy := &attemptClaimSpy{RunStore: base}
			ctx, stopRun := stop.start(t.Context())
			calls := 0
			exec := newStubExecutor()
			exec.on("step_b", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"result": "resumed"}, nil })
			published := time.Now().UTC().Add(-time.Minute)
			err := New(charResumeWF(), spy, exec, WithWorkDir(t.TempDir()), WithQueuedAttempt(published), WithOnResumeClaimed(stopRun)).Resume(ctx, runID, nil)
			if spy.attemptCalls != 1 || spy.attemptWins != 0 || spy.runningWins != 1 {
				t.Fatalf("per-attempt claims=%d (won %d), running CAS won=%d: want the per-attempt claim declined and the fallback CAS landing", spy.attemptCalls, spy.attemptWins, spy.runningWins)
			}
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			checkStopRecord(t, base, runID, stop, "resume", err)
			checkResumedCheckpointKept(t, base, runID)
		})
	}
}

// codemodeQuotaClaimSpy counts the codemode quota claims that land.
type codemodeQuotaClaimSpy struct {
	store.RunStore
	wins int
}

// Unwrap hands the store's other capabilities (the execution ledger) through.
func (s *codemodeQuotaClaimSpy) Unwrap() store.RunStore { return s.RunStore }

func (s *codemodeQuotaClaimSpy) ClaimResumeWithCodemodeQuota(ctx context.Context, id string, claim store.CodemodeQuotaResumeClaim, quota store.CodemodeScratchLimits) (*scripthost.Limits, error) {
	bounds, err := store.AsCodemodeQuotaResumeClaimer(s.RunStore).ClaimResumeWithCodemodeQuota(ctx, id, claim, quota)
	if bounds != nil && err == nil {
		s.wins++
	}
	return bounds, err
}

// An engine that runs the correction protocol and restates a codemode quota
// claims through casSpecializedResumeClaim's fenced compare-and-set. A stop
// issued the moment that claim lands is recorded by the choke point.
func TestCorrectionQuotaResumeStopAtTheClaimIsRecorded(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-correction-quota-claim-stop"
			seedResumable(t, base, runID, store.RunStatusFailedResumable)
			r, err := base.LoadRun(t.Context(), runID)
			if err != nil {
				t.Fatal(err)
			}
			r.CodemodeBoundsOverride = &scripthost.Limits{StoreEntries: 2, StoreBytes: 60, ToolCalls: 17}
			if err := base.SaveRun(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			spy := &codemodeQuotaClaimSpy{RunStore: base}
			ctx, stopRun := stop.start(t.Context())
			calls := 0
			exec := newStubExecutor()
			exec.on("step_b", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"result": "resumed"}, nil })
			e := New(charResumeWF(), spy, preparedAccountingExecutor{exec}, WithWorkDir(t.TempDir()),
				WithCodemodeOverride("", &scripthost.Limits{StoreEntries: 8, StoreBytes: 999, ToolCalls: 99}),
				WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7}),
				WithOnResumeClaimed(stopRun))
			if !e.correctionProtocolCapable() {
				t.Fatal("the engine does not run the correction protocol: its quota claim is not the fenced one")
			}
			err = e.Resume(ctx, runID, nil)
			if spy.wins != 1 {
				t.Fatalf("codemode quota claims landed = %d, want 1 (err = %v)", spy.wins, err)
			}
			if calls != 0 {
				t.Fatalf("step_b ran %d times, want 0", calls)
			}
			checkStopRecord(t, base, runID, stop, "resume", err)
			checkResumedCheckpointKept(t, base, runID)
		})
	}
}

// mongoLikeStore refuses each call the resume makes once the context it is
// handed has ended, as the Mongo driver does, and ends the resume's context
// itself right after the stopOn event lands.
type mongoLikeStore struct {
	store.RunStore
	stop   func()
	stopOn store.EventType
	fired  bool
}

// Unwrap hands the store's capabilities (the queued-attempt claim) through.
func (s *mongoLikeStore) Unwrap() store.RunStore { return s.RunStore }

func refuseEnded(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mongo-like %s: %w", op, err)
	}
	return nil
}

func (s *mongoLikeStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if err := refuseEnded(ctx, "append event"); err != nil {
		return nil, err
	}
	ev, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == s.stopOn && !s.fired {
		s.fired = true
		s.stop()
	}
	return ev, err
}

func (s *mongoLikeStore) WriteInteraction(ctx context.Context, i *store.Interaction) error {
	if err := refuseEnded(ctx, "write interaction"); err != nil {
		return err
	}
	return s.RunStore.WriteInteraction(ctx, i)
}

func (s *mongoLikeStore) LoadInteraction(ctx context.Context, runID, id string) (*store.Interaction, error) {
	if err := refuseEnded(ctx, "load interaction"); err != nil {
		return nil, err
	}
	return s.RunStore.LoadInteraction(ctx, runID, id)
}

func (s *mongoLikeStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if err := refuseEnded(ctx, "save checkpoint"); err != nil {
		return err
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

func (s *mongoLikeStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode, from []store.RunStatus) (bool, error) {
	if err := refuseEnded(ctx, "update status if"); err != nil {
		return false, err
	}
	return s.RunStore.UpdateRunStatusIfCoded(ctx, id, status, runErr, code, from)
}

func (s *mongoLikeStore) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, runErr string, code store.FailureCode) error {
	if err := refuseEnded(ctx, "fail resumable"); err != nil {
		return err
	}
	return s.RunStore.FailRunResumable(ctx, id, cp, runErr, code)
}

func (s *mongoLikeStore) UpdateRunStatusCoded(ctx context.Context, id string, status store.RunStatus, runErr string, code store.FailureCode) error {
	if err := refuseEnded(ctx, "update status"); err != nil {
		return err
	}
	return s.RunStore.UpdateRunStatusCoded(ctx, id, status, runErr, code)
}

// A cloud resume of a human gate claims first (the run is queued): the
// claim, then the answer's writes — the interaction, the gate's artifact —
// on the run's context. A stop right after run_resumed lands makes the
// first of those writes refuse, and the resume returns that refusal bare.
// The choke point records the stop on a store that refuses every call on
// the ended context, whether the claim was the plain CAS from queued or the
// delivery's own attempt (WithQueuedAttempt).
func TestClaimFirstHumanResumeStopAfterRunResumedIsRecorded(t *testing.T) {
	for _, stop := range runStops {
		for _, delivery := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/delivery=%t", stop.name, delivery), func(t *testing.T) {
				integrated := 0
				exec := humanExec(&integrated)
				base := tmpStore(t)
				const runID = "run-claim-first-stop"
				pauseHumanRun(t, base, runID, exec)
				// The cloud publisher flips the paused run to queued before the
				// message reaches a runner (SubmitResume).
				if err := base.UpdateRunStatus(t.Context(), runID, store.RunStatusQueued, ""); err != nil {
					t.Fatal(err)
				}
				opts := []EngineOption{WithWorkDir(t.TempDir())}
				if delivery {
					queued, err := base.LoadRun(t.Context(), runID)
					if err != nil || queued.QueuedAt == nil {
						t.Fatalf("queued run = %+v, %v: want its queued marker", queued, err)
					}
					opts = append(opts, WithQueuedAttempt(*queued.QueuedAt))
				}
				ctx, stopRun := stop.start(t.Context())
				s := &mongoLikeStore{RunStore: base, stop: stopRun, stopOn: store.EventRunResumed}
				err := New(humanWorkflow(), s, exec, opts...).Resume(ctx, runID, map[string]any{"approve": true})
				if !s.fired {
					t.Fatalf("run_resumed never landed: %v", err)
				}
				if integrated != 0 {
					t.Fatalf("integrate ran %d times, want 0", integrated)
				}
				checkStopRecord(t, base, runID, stop, "resume", err)
			})
		}
	}
}

// Another writer moved the claimed run off `running` — queued it again for
// another delivery — before this attempt's stop reached it. The stop's
// record is a compare-and-set from `running`: the document stays queued and
// the timeline carries no stop of this attempt's.
func TestResumeStopLeavesADocAnotherWriterMovedAlone(t *testing.T) {
	for _, stop := range runStops[1:] {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-resume-stop-moved"
			seedResumable(t, base, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			s := &stopAfterClaimedScanStore{RunStore: base, stop: func() {
				if err := base.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
					t.Errorf("requeue: %v", err)
				}
				stopRun()
			}}
			exec := newStubExecutor()
			exec.on("step_b", func(map[string]any) (map[string]any, error) { return map[string]any{"result": "resumed"}, nil })
			err := New(charResumeWF(), s, exec, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
			if !s.fired || err == nil {
				t.Fatalf("fired=%t err=%v: want the stop to reach the resume", s.fired, err)
			}
			r, _ := base.LoadRun(t.Context(), runID)
			if r.Status != store.RunStatusQueued {
				t.Fatalf("status = %s/%q, want queued: the stop's record overwrote a document another writer moved", r.Status, r.FailureCode)
			}
			for _, ev := range timelineOf(t, base, runID) {
				if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
					t.Fatalf("timeline carries %s %v for a stop that recorded nothing", ev.Type, ev.Data)
				}
			}
		})
	}
}

// peerClaimsFirstStore lets another attempt claim the run (`running`) right
// before this attempt's claim, which then declines, and ends this
// attempt's context as it does.
type peerClaimsFirstStore struct {
	store.RunStore
	stop  func()
	fired bool
}

func (s *peerClaimsFirstStore) UpdateRunStatusIf(ctx context.Context, id string, status store.RunStatus, runErr string, from []store.RunStatus) (bool, error) {
	if status != store.RunStatusRunning || s.fired {
		return s.RunStore.UpdateRunStatusIf(ctx, id, status, runErr, from)
	}
	s.fired = true
	if err := s.UpdateRunStatus(context.Background(), id, store.RunStatusRunning, ""); err != nil {
		return false, err
	}
	changed, err := s.RunStore.UpdateRunStatusIf(ctx, id, status, runErr, from)
	s.stop()
	return changed, err
}

// A resume whose claim did not land writes nothing, even stopped: the
// `running` run belongs to the attempt that claimed it.
func TestResumeStopWithoutItsClaimWritesNothing(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-resume-claim-lost"
			seedResumable(t, base, runID, store.RunStatusFailedResumable)
			ctx, stopRun := stop.start(t.Context())
			s := &peerClaimsFirstStore{RunStore: base, stop: stopRun}
			err := New(charResumeWF(), s, newStubExecutor(), WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
			if !s.fired || err == nil {
				t.Fatalf("fired=%t err=%v: want the claim to lose to the peer", s.fired, err)
			}
			r, _ := base.LoadRun(t.Context(), runID)
			if r.Status != store.RunStatusRunning {
				t.Fatalf("status = %s/%q, want running: the stop of an attempt that never held the run recorded over the one that does", r.Status, r.FailureCode)
			}
		})
	}
}

// A resume whose claim landed meets an authority refusal — its execution
// grant superseded (errCorrectionOwnershipLost), its approval claim taken by
// a successor (ErrResumeSuperseded), or the run's value format changed under
// it — once its context has ended. The `running` document is the
// successor's: the choke point hands the refusal back unchanged and writes
// nothing, whatever the stop.
func TestResumeStopOnAnAuthorityRefusalWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ownership-lost", fmt.Errorf("runtime: claim run for resume: %w", errCorrectionOwnershipLost)},
		{"superseded", fmt.Errorf("%w: approval failure lost its resume claim", ErrResumeSuperseded)},
		{"value-format", fmt.Errorf("read the run's vars: %w", store.ErrValueFormatChanged)},
	} {
		for _, stop := range runStops {
			t.Run(tc.name+"/"+stop.name, func(t *testing.T) {
				s := tmpStore(t)
				const runID = "run-resume-stop-refused"
				seedRunningResume(t, s, runID)
				e := &Engine{store: s, logger: iterlog.Nop()}
				e.resumeClaimLanded = true
				ctx, stopRun := stop.start(context.Background())
				stopRun()
				if got := e.recordResumeStop(ctx, runID, tc.err); got != tc.err {
					t.Fatalf("err = %v, want the refusal unchanged", got)
				}
				r, err := s.LoadRun(context.Background(), runID)
				if err != nil {
					t.Fatal(err)
				}
				if r.Status != store.RunStatusRunning {
					t.Fatalf("doc = %s/%q, want running: an authority refusal was recorded as a stop over the successor's document", r.Status, r.FailureCode)
				}
				for _, ev := range timelineOf(t, s, runID) {
					if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
						t.Fatalf("timeline carries %s %v for a refusal that records nothing", ev.Type, ev.Data)
					}
				}
			})
		}
	}
}

// failingRunResumedStore refuses run_resumed with a store blip under a live
// context.
type failingRunResumedStore struct{ store.RunStore }

var errRunResumedBlip = errors.New("event log blip")

func (s failingRunResumedStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if e.Type == store.EventRunResumed {
		return nil, errRunResumedBlip
	}
	return s.RunStore.AppendEvent(ctx, id, e)
}

// A failure after the claim under a live context is the step's own, not a
// stop: the choke point records nothing, so a store blip never becomes a
// terminal `failed` the runner's redelivery, which adopts a `running`
// document, could not recover.
func TestResumeLiveFailureAfterTheClaimIsNotRecordedAsAStop(t *testing.T) {
	base := tmpStore(t)
	const runID = "run-resume-live-failure"
	seedResumable(t, base, runID, store.RunStatusFailedResumable)
	err := New(charResumeWF(), failingRunResumedStore{base}, newStubExecutor(), WithWorkDir(t.TempDir())).Resume(t.Context(), runID, nil)
	if !errors.Is(err, errRunResumedBlip) {
		t.Fatalf("err = %v, want the blip", err)
	}
	r, _ := base.LoadRun(t.Context(), runID)
	if r.Status != store.RunStatusRunning {
		t.Fatalf("status = %s/%q, want running: a live failure was recorded as a stop", r.Status, r.FailureCode)
	}
	for _, ev := range timelineOf(t, base, runID) {
		if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
			t.Fatalf("timeline carries %s %v for a live failure", ev.Type, ev.Data)
		}
	}
}

// A stop that reaches the resumed run inside its first node is the node
// loop's to record (handleContextDoneWithDetail). The choke point, reached
// on the way out, declines: the loop's reason, checkpoint and single stop
// event stand, and so does the error it returned — a handled stop
// (terminationSettledError) never enters a second stop writer.
func TestResumeStopInTheNodeLoopKeepsTheLoopsRecord(t *testing.T) {
	for _, tc := range []struct {
		stop       runStop
		nodeErr    error
		wantReason string
	}{
		{runStops[0], context.Canceled, "run cancelled"},
		{runStops[1], context.Canceled, "interrupted at node step_b (resumable)"},
		{runStops[2], context.DeadlineExceeded, "timeout: context deadline exceeded"},
	} {
		t.Run(tc.stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-resume-loop-stop"
			seedResumable(t, base, runID, store.RunStatusFailedResumable)
			ctx, stopRun := tc.stop.start(t.Context())
			exec := newStubExecutor()
			exec.on("step_b", func(map[string]any) (map[string]any, error) {
				stopRun()
				return nil, tc.nodeErr
			})
			err := New(charResumeWF(), base, exec, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
			r, _ := base.LoadRun(t.Context(), runID)
			if r.Status != tc.stop.wantStatus || r.Error != tc.wantReason {
				t.Fatalf("doc = %s/%q, want the node loop's %s/%q", r.Status, r.Error, tc.stop.wantStatus, tc.wantReason)
			}
			if r.Checkpoint == nil || r.Checkpoint.NodeID != "step_b" {
				t.Fatalf("checkpoint = %+v, want the node loop's at step_b", r.Checkpoint)
			}
			var stops int
			for _, ev := range timelineOf(t, base, runID) {
				if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
					stops++
				}
			}
			if stops != 1 {
				t.Fatalf("stop events = %d, want the node loop's one", stops)
			}
			var settled *terminationSettledError
			if !errors.As(err, &settled) || !tc.stop.returned(err) {
				t.Fatalf("err = %v (%T), want the node loop's settled %s error", err, err, tc.stop.name)
			}
		})
	}
}

// A drain's verdict (runview's markInterrupted: a CAS from running or
// cancelled to failed_resumable) lands before its plain cancel reaches the
// resume. The stop's CAS declines and the bare context failure the resume
// met takes the outcome the DOCUMENT records, as the launch path returns
// it: ErrRunInterrupted, which the runner re-offers — not a cancel it acks.
func TestResumeStopAfterADrainVerdictReturnsTheDocumentsOutcome(t *testing.T) {
	base := tmpStore(t)
	const runID = "run-resume-drain-first"
	seedResumable(t, base, runID, store.RunStatusFailedResumable)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &stopAfterClaimedScanStore{RunStore: base, stop: func() {
		if changed, err := base.UpdateRunStatusIfCoded(context.Background(), runID, store.RunStatusFailedResumable, "server drained", store.FailureInterrupted, []store.RunStatus{store.RunStatusRunning, store.RunStatusCancelled}); err != nil || !changed {
			t.Errorf("drain verdict: changed=%t err=%v", changed, err)
		}
		cancel()
	}}
	err := New(charResumeWF(), s, newStubExecutor(), WithWorkDir(t.TempDir())).Resume(ctx, runID, nil)
	if !errors.Is(err, ErrRunInterrupted) || errors.Is(err, ErrRunCancelled) {
		t.Fatalf("err = %v, want ErrRunInterrupted, the document's outcome", err)
	}
	r, _ := base.LoadRun(t.Context(), runID)
	if r.Status != store.RunStatusFailedResumable || r.Error != "server drained" {
		t.Fatalf("doc = %s/%q, want the drain's verdict kept", r.Status, r.Error)
	}
}

// A run whose stop the choke point recorded resumes again: the status alone
// was written, so the next resume finds the checkpoint the claim left — the
// failure arm runs step_b once and finishes, the human arm replays the
// answer the stopped attempt recorded into the gate's successor.
func TestResumeAfterARecordedStopFinishes(t *testing.T) {
	t.Run("failure-arm", func(t *testing.T) {
		base := tmpStore(t)
		const runID = "run-resume-next-failure"
		seedResumable(t, base, runID, store.RunStatusFailedResumable)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		exec := newStubExecutor()
		exec.on("step_b", func(map[string]any) (map[string]any, error) { calls++; return map[string]any{"result": "resumed"}, nil })
		s := &stopAfterClaimedScanStore{RunStore: base, stop: cancel}
		if err := New(charResumeWF(), s, exec, WithWorkDir(t.TempDir())).Resume(ctx, runID, nil); !errors.Is(err, ErrRunCancelled) {
			t.Fatalf("stopped resume = %v, want ErrRunCancelled", err)
		}
		if err := New(charResumeWF(), base, exec, WithWorkDir(t.TempDir())).Resume(t.Context(), runID, nil); err != nil {
			t.Fatalf("next resume = %v", err)
		}
		if r, _ := base.LoadRun(t.Context(), runID); r.Status != store.RunStatusFinished || calls != 1 {
			t.Fatalf("status=%s step_b=%d, want finished after one step_b", r.Status, calls)
		}
	})
	t.Run("human-arm", func(t *testing.T) {
		integrated := 0
		var decisions any
		exec := humanExec(&integrated)
		exec.on("integrate", func(in map[string]any) (map[string]any, error) {
			integrated++
			decisions = in["decisions"]
			return map[string]any{"result": "integrated"}, nil
		})
		base := tmpStore(t)
		const runID = "run-resume-next-human"
		pauseHumanRun(t, base, runID, exec)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &stopAfterClaimedScanStore{RunStore: base, stop: cancel}
		if err := New(humanWorkflow(), s, exec, WithWorkDir(t.TempDir())).Resume(ctx, runID, map[string]any{"approve": true, "comment": "Ship it!"}); !errors.Is(err, ErrRunCancelled) {
			t.Fatalf("stopped resume = %v, want ErrRunCancelled", err)
		}
		if err := New(humanWorkflow(), base, exec, WithWorkDir(t.TempDir())).Resume(t.Context(), runID, nil); err != nil {
			t.Fatalf("next resume = %v", err)
		}
		got, _ := decisions.(map[string]any)
		if r, _ := base.LoadRun(t.Context(), runID); r.Status != store.RunStatusFinished || integrated != 1 || got["comment"] != "Ship it!" {
			t.Fatalf("status=%s integrate=%d decisions=%v, want finished after one integrate on the recorded answer", r.Status, integrated, decisions)
		}
	})
}

// A stop met by the sandbox start — the driver's call killed by the run's
// context — while another writer had moved the document: the park's stop
// record is a compare-and-set from `running`, so the queued document stays
// queued and no stop event is written.
func TestParkResumeSandboxFailure_StopLeavesAMovedDocAlone(t *testing.T) {
	for _, stop := range runStops[1:] {
		t.Run(stop.name, func(t *testing.T) {
			s := tmpStore(t)
			e := &Engine{store: s, logger: iterlog.Nop()}
			const runID = "run-resume-sandbox-stop-moved"
			cp := seedRunningResume(t, s, runID)
			if err := s.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
				t.Fatal(err)
			}
			ctx, stopRun := stop.start(t.Context())
			stopRun()
			_ = e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("kubectl exec: signal: killed"))
			r, _ := s.LoadRun(context.Background(), runID)
			if r.Status != store.RunStatusQueued {
				t.Fatalf("status = %s/%q, want queued: the park overwrote a document another writer moved", r.Status, r.FailureCode)
			}
			for _, ev := range timelineOf(t, s, runID) {
				if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
					t.Fatalf("timeline carries %s %v for a park that recorded nothing", ev.Type, ev.Data)
				}
			}
		})
	}
}

// The run's deadline met by the sandbox start parks the run as the node loop
// parks a deadline: failed_resumable TIMEOUT, the checkpoint kept, run_failed
// saying resumable with the code, and a TIMEOUT error.
func TestParkResumeSandboxFailure_DeadlineIsTimeoutAndResumable(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-deadline"
	cp := seedRunningResume(t, s, runID)
	ctx := newDeadlineAtWill()
	ctx.expire()
	err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: context deadline exceeded"))
	checkStopRecord(t, s, runID, runStops[2], "sandbox start", err)
	if r, _ := s.LoadRun(context.Background(), runID); r.Checkpoint == nil || r.Checkpoint.NodeID != "campaign" {
		t.Fatalf("checkpoint = %+v, want kept", r.Checkpoint)
	}
}

// A drain's verdict recorded before its plain cancel reaches the sandbox
// start: the park's cancel CAS declines, and the error handed back is the
// document's outcome — ErrRunInterrupted, the runner's re-offer — not the
// cancel this attempt's read decided.
func TestParkResumeSandboxFailure_DeclinedCancelReturnsTheDocumentsOutcome(t *testing.T) {
	s := tmpStore(t)
	e := &Engine{store: s, logger: iterlog.Nop()}
	const runID = "run-resume-sandbox-drain-first"
	cp := seedRunningResume(t, s, runID)
	if _, err := s.UpdateRunStatusIfCoded(context.Background(), runID, store.RunStatusFailedResumable, "server drained", store.FailureInterrupted, []store.RunStatus{store.RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: context canceled"))
	if !errors.Is(err, ErrRunInterrupted) || errors.Is(err, ErrRunCancelled) {
		t.Fatalf("err = %v, want ErrRunInterrupted, the document's outcome", err)
	}
	if r, _ := s.LoadRun(context.Background(), runID); r.Status != store.RunStatusFailedResumable || r.Error != "server drained" {
		t.Fatalf("doc = %s/%q, want the drain's verdict kept", r.Status, r.Error)
	}
}

// stopAfterReadsCtx wraps a context that has ALREADY ended and hides that
// end from its first `live` calls to Err: a stop (an operator's cancel, a
// drain, the deadline) that lands between the reads a decision makes of the
// run's context. context.Cause reads Err first, so it is hidden along with
// it for those calls.
type stopAfterReadsCtx struct {
	context.Context
	mu    sync.Mutex
	live  int
	reads int
}

func (c *stopAfterReadsCtx) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

func (c *stopAfterReadsCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	if c.reads <= c.live {
		return nil
	}
	return c.Context.Err()
}

func (c *stopAfterReadsCtx) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reads < c.live {
		return nil
	}
	return c.Context.Done()
}

// A live, unclassified sandbox failure met by a stop that lands at any
// point of the park's reads of the run's context: the run is either the
// stop's record or the live park — failed_resumable with the checkpoint —
// and the error handed back agrees with the document. Never a terminal
// `failed`: an outcome decided under the live context must not reach the
// stop arm's compare-and-set. A stop visible before the park reads the
// context is the stop's record; one never visible during the park is the
// live park.
func TestParkResumeSandboxFailure_StopLandingMidDecisionNeverEndsTheRunFailed(t *testing.T) {
	const never = 1 << 20
	const runID = "run-resume-sandbox-stop-mid-decision"
	park := func(t *testing.T, stop runStop, live int) (*store.Run, int, store.RunStore, error) {
		t.Helper()
		s := tmpStore(t)
		e := &Engine{store: s, logger: iterlog.Nop()}
		cp := seedRunningResume(t, s, runID)
		inner, stopRun := stop.start(context.Background())
		stopRun()
		ctx := &stopAfterReadsCtx{Context: inner, live: live}
		err := e.parkResumeSandboxFailure(ctx, runID, cp, "entry", errors.New("docker start: exit status 125: invalid mount config"))
		r, loadErr := s.LoadRun(context.Background(), runID)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		return r, ctx.readCount(), s, err
	}
	for _, stop := range runStops {
		// The sweep lands the stop after every read the park makes, however
		// many it makes: count them on a park that never sees the stop.
		_, reads, _, _ := park(t, stop, never)
		for live := 0; live <= reads; live++ {
			t.Run(fmt.Sprintf("%s/live-reads=%d", stop.name, live), func(t *testing.T) {
				r, _, s, err := park(t, stop, live)
				stopRecord := r.Status == stop.wantStatus && r.FailureCode == stop.wantCode && stop.returned(err)
				livePark := r.Status == store.RunStatusFailedResumable && r.FailureCode == "" && !stop.returned(err) &&
					r.Checkpoint != nil && r.Checkpoint.NodeID == "campaign"
				switch {
				case r.Status == store.RunStatusFailed:
					t.Fatalf("doc = failed/%q, err = %v: a live sandbox failure met by the %s stop after %d live reads ended the run terminal", r.FailureCode, err, stop.name, live)
				case live == 0:
					checkStopRecord(t, s, runID, stop, "sandbox start", err)
				case live == reads && !livePark:
					t.Fatalf("doc = %s/%q, err = %v: want the live park (failed_resumable, no code, the checkpoint kept)", r.Status, r.FailureCode, err)
				case !stopRecord && !livePark:
					t.Fatalf("doc = %s/%q, err = %v: want the %s's record or the live park, the document and the error agreeing", r.Status, r.FailureCode, err, stop.name)
				}
			})
		}
	}
}

// The specialized resume claims — the exact tool approval's, the pause
// handoff's, the codemode quota's — all land through
// casSpecializedResumeClaim: a claim it reports won is noted as this
// attempt's, a declined one is not.
func TestSpecializedResumeClaimNotesItsLanding(t *testing.T) {
	for _, won := range []bool{true, false} {
		e := &Engine{store: tmpStore(t), logger: iterlog.Nop()}
		run := &store.Run{ID: "run-specialized-claim", Status: store.RunStatusFailedResumable}
		claimed, err := e.casSpecializedResumeClaim(t.Context(), run, []store.RunStatus{run.Status}, func(context.Context, *store.Run) (bool, error) { return won, nil })
		if err != nil || claimed != won || e.resumeClaimLanded != won {
			t.Fatalf("won=%t: claimed=%t err=%v noted=%t, want the note to follow the claim", won, claimed, err, e.resumeClaimLanded)
		}
	}
}
