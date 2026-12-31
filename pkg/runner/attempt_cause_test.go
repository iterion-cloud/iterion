package runner

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A delivery's resume cause (ADR-184): the trigger's own wins; otherwise the
// status the publisher's claim moved the run from; an answer's is left to
// the claim, which names its gate.
func TestDeliveryResumeCause(t *testing.T) {
	for _, c := range []struct {
		name string
		spec *queue.ResumeSpec
		want store.AttemptCauseKind
	}{
		{"a launch", nil, ""},
		{"the trigger's cause", &queue.ResumeSpec{Cause: store.AttemptCapacityRetry, PriorStatus: store.RunStatusFailedResumable}, store.AttemptCapacityRetry},
		{"from an operator's pause", &queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator}, store.AttemptOperatorResume},
		{"from a cancel", &queue.ResumeSpec{PriorStatus: store.RunStatusCancelled}, store.AttemptOperatorResume},
		// A run that failed: the claim path decides (it may replay an answered
		// gate — #1435 — which is a resume after the answer).
		{"from a failure", &queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}, ""},
		{"an answer", &queue.ResumeSpec{PriorStatus: store.RunStatusPausedWaitingHuman}, ""},
		// A redelivery: the run named the cause, the trigger's is the earlier
		// attempt's — even an empty one leaves the claim to decide.
		{"a cause the run named", &queue.ResumeSpec{Cause: store.AttemptRecovered, CauseFromRun: true, PriorStatus: store.RunStatusPausedOperator}, store.AttemptRecovered},
		{"nothing the run named", &queue.ResumeSpec{CauseFromRun: true, PriorStatus: store.RunStatusPausedOperator}, ""},
	} {
		if got := deliveryResumeCause(c.spec); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A delivery redelivered to a run parked since resumes it as a capacity retry
// when a capacity park left it waiting, as a recovery only when the run's
// code says its runner was lost, and names nothing otherwise: a transient
// failure's redelivery is a resume after a failure, not a lost runner (Revi,
// Rc29f0d). Mutation: fall back to "recovered" for any park.
func TestRedeliveryCause(t *testing.T) {
	for code, want := range map[store.FailureCode]store.AttemptCauseKind{
		store.FailureUsageLimitBlocked: store.AttemptCapacityRetry,
		store.FailureCredSlotWait:      store.AttemptCapacityRetry,
		store.FailureRateLimited:       store.AttemptCapacityRetry,
		store.FailureSandboxCapacity:   store.AttemptCapacityRetry,
		// A runner was lost: its owner was found dead, or it was stopped.
		store.FailureProcessOrphaned: store.AttemptRecovered,
		store.FailureInterrupted:     store.AttemptRecovered,
		// A run that failed, its runner alive: the claim path names it.
		store.FailureExecutionFailed:     "",
		store.FailureNetworkTransient:    "",
		store.FailureTimeout:             "",
		store.FailureToolFailedTransient: "",
		store.FailureSchemaValidation:    "",
		store.FailureDLQParked:           "",
		"":                               "",
	} {
		if got := redeliveryCause(&store.Run{Status: store.RunStatusFailedResumable, FailureCode: code}); got != want {
			t.Errorf("failure %q: %q, want %q", code, got, want)
		}
	}
	if got := redeliveryCause(nil); got != "" {
		t.Errorf("no run read: %q, want nothing named", got)
	}
	// A launch delivered again to a run its operator paused: the runner that
	// ran it was lost before it acknowledged the pause. Nobody resumed it.
	if got := redeliveryCause(&store.Run{Status: store.RunStatusPausedOperator}); got != store.AttemptRecovered {
		t.Errorf("a launch redelivered to an operator's pause: %q, want %q", got, store.AttemptRecovered)
	}
}

// The site (ADR-184): a delivery's resume options, applied to the engine the
// delivery starts, are the cause the attempt opens with. A capacity retry the
// trigger named, an operator resume read from the status the publisher moved
// the run from; a run that failed is left to the claim path.
func TestDeliveryResumeOptions_reachTheAttemptsCause(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for i, c := range []struct {
		name string
		spec *queue.ResumeSpec
		kind store.AttemptCauseKind
	}{
		{"a capacity retry the trigger named", &queue.ResumeSpec{Cause: store.AttemptCapacityRetry}, store.AttemptCapacityRetry},
		{"a recovery after a lost runner", &queue.ResumeSpec{Cause: store.AttemptRecovered}, store.AttemptRecovered},
		{"from an operator's pause", &queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator}, store.AttemptOperatorResume},
		// From a failure the delivery names nothing: the claim path decides.
		// Here the run waits at its gate, so the answer's cause is the path's.
		{"from a failure: the claim path decides", &queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}, store.AttemptResumedAfterAnswer},
	} {
		base, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID := "run-cause-site-" + strconv.Itoa(i)
		wf := gateWorkflow()
		work := t.TempDir()
		mk := func(opts ...runtime.EngineOption) *runtime.Engine {
			return runtime.New(wf, base, nopExecutor{}, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}, opts...)...)
		}
		if err := mk().Run(context.Background(), runID, nil); !errors.Is(err, runtime.ErrRunPaused) {
			t.Fatalf("%s: Run: %v", c.name, err)
		}
		// The publisher moved the run from the status the delivery carries.
		if err := base.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
			t.Fatal(err)
		}
		opts := deliveryResumeOptions(c.spec, func() {})
		if err := mk(opts...).Resume(context.Background(), runID, map[string]any{"ok": true}); err != nil {
			t.Fatalf("%s: resume: %v", c.name, err)
		}
		r, err := base.LoadRun(context.Background(), runID)
		if err != nil || len(r.Attempts) != 2 {
			t.Fatalf("%s: run %v with %d attempt(s)", c.name, err, len(r.Attempts))
		}
		if got := r.Attempts[1].Cause; got == nil || got.Kind != c.kind {
			t.Errorf("%s: the attempt opened with %+v, want %s", c.name, got, c.kind)
		}
	}
}

// The scenario of Revi's Rc29f0d, end to end: a launch whose engine failed
// is left failed_resumable and redelivered. The redelivery names nothing, and
// the claim path records a resume after a failure — never a lost runner. A
// run whose owner a liveness probe found dead is a recovery.
func TestDeliveryResumeOptions_aTransientFailureRedeliveryIsNoLostRunner(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_redelivered",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "step1", To: "done"}},
	}
	for i, c := range []struct {
		code store.FailureCode
		kind store.AttemptCauseKind
	}{
		{store.FailureNetworkTransient, store.AttemptResumedAfterFailure},
		{store.FailureExecutionFailed, store.AttemptResumedAfterFailure},
		{store.FailureTimeout, store.AttemptResumedAfterFailure},
		{store.FailureProcessOrphaned, store.AttemptRecovered},
		{store.FailureInterrupted, store.AttemptRecovered},
	} {
		base, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID := "run-cause-redelivered-" + strconv.Itoa(i)
		work := t.TempDir()
		// The launch's node fails: the engine parks the run. The redelivery's
		// node succeeds.
		failing := true
		x := execFunc(func(_ context.Context, node ir.Node, in map[string]any) (map[string]any, error) {
			if failing {
				return nil, errors.New("the node failed")
			}
			return map[string]any{}, nil
		})
		mk := func(opts ...runtime.EngineOption) *runtime.Engine {
			return runtime.New(wf, base, x, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}, opts...)...)
		}
		if err := mk().Run(context.Background(), runID, nil); err == nil {
			t.Fatalf("%s: Run: want the node's failure", c.code)
		}
		failing = false
		r, err := base.LoadRun(context.Background(), runID)
		if err != nil || r.Status != store.RunStatusFailedResumable {
			t.Fatalf("%s: the launch did not leave a failed_resumable run: %v %+v", c.code, err, r)
		}
		// The queue redelivers the launch while the run still reads failed
		// with its code: the runner names the cause from THAT read, before
		// anyone moves the run. (A queued run carries no failure code.)
		parked := *r
		parked.FailureCode = c.code
		spec := &queue.ResumeSpec{Cause: redeliveryCause(&parked), CauseFromRun: true}
		opts := deliveryResumeOptions(spec, func() {})
		queued := parked
		queued.Status = store.RunStatusQueued
		if err := base.SaveRun(context.Background(), &queued); err != nil {
			t.Fatal(err)
		}
		if err := mk(opts...).Resume(context.Background(), runID, nil); err != nil {
			t.Fatalf("%s: redelivered resume: %v", c.code, err)
		}
		after, err := base.LoadRun(context.Background(), runID)
		if err != nil || len(after.Attempts) != 2 {
			t.Fatalf("%s: run %v with %d attempt(s)", c.code, err, len(after.Attempts))
		}
		if got := after.Attempts[1].Cause; got == nil || got.Kind != c.kind {
			t.Errorf("%s: the redelivery's attempt opened with %+v, want %s", c.code, got, c.kind)
		}
	}
}

// execFunc adapts a function to the executor interface.
type execFunc func(context.Context, ir.Node, map[string]any) (map[string]any, error)

func (f execFunc) Execute(ctx context.Context, node ir.Node, in map[string]any) (map[string]any, error) {
	return f(ctx, node, in)
}

// A RESUME delivery cut short after its claim — a drain, a lost lease, a
// sandbox it could not place — is redelivered with the same message. The
// attempt that delivery opened carries the trigger's cause; the next one's
// is what the run's park code says happened since, through the real
// disposition: a lost runner is a recovery, a capacity park a capacity
// retry, any other park left to the claim path — whatever the trigger was
// (review round 3, F1). Mutation: keep the message's cause at the
// disposition.
func TestDispositionForStatus_aRedeliveredResumeIsNamedByItsRun(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "cause_redelivered_resume",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "step1", To: "done"}},
	}
	triggers := []struct {
		name  string
		spec  queue.ResumeSpec
		prior store.RunStatus // where the operator, the sweeper or the failure left the run
	}{
		{"an operator's resume of a pause", queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator}, store.RunStatusPausedOperator},
		{"an operator's resume of a cancel", queue.ResumeSpec{PriorStatus: store.RunStatusCancelled}, store.RunStatusCancelled},
		{"the sweeper's capacity retry", queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable, Cause: store.AttemptCapacityRetry}, store.RunStatusFailedResumable},
		{"a resume of a failure", queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}, store.RunStatusFailedResumable},
	}
	parks := []struct {
		code store.FailureCode
		want store.AttemptCauseKind
	}{
		{store.FailureInterrupted, store.AttemptRecovered},
		{store.FailureSandboxCapacity, store.AttemptCapacityRetry},
		// A park that proves nothing: the claim path names it.
		{store.FailureExecutionFailed, store.AttemptResumedAfterFailure},
	}
	n := 0
	for _, trig := range triggers {
		for _, park := range parks {
			n++
			base, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runID := "run-cause-redelivered-resume-" + strconv.Itoa(n)
			work := t.TempDir()
			x := execFunc(func(context.Context, ir.Node, map[string]any) (map[string]any, error) {
				return nil, errors.New("the node failed")
			})
			mk := func(opts ...runtime.EngineOption) *runtime.Engine {
				return runtime.New(wf, base, x, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}, opts...)...)
			}
			// The launch fails; the trigger leaves the run in its prior status,
			// and the publisher moves it to queued before it publishes.
			if err := mk().Run(context.Background(), runID, nil); err == nil {
				t.Fatalf("%s: the launch did not fail", trig.name)
			}
			if trig.prior != store.RunStatusFailedResumable {
				if err := base.UpdateRunStatus(context.Background(), runID, trig.prior, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := base.UpdateRunStatus(context.Background(), runID, store.RunStatusQueued, ""); err != nil {
				t.Fatal(err)
			}
			// The first delivery claims the run and opens the trigger's attempt,
			// then is cut short: the run parks with the park's code.
			first := trig.spec
			if err := mk(deliveryResumeOptions(&first, func() {})...).Resume(context.Background(), runID, nil); err == nil {
				t.Fatalf("%s: the first delivery's node did not fail", trig.name)
			}
			parked, err := base.LoadRun(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			if err := base.FailRunResumable(context.Background(), runID, parked.Checkpoint, "cut short", park.code); err != nil {
				t.Fatal(err)
			}
			parked, err = base.LoadRun(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			before := len(parked.Attempts)
			// The queue redelivers the same message.
			again := trig.spec
			msg := &queue.RunMessage{RunID: runID, Resume: &again}
			if out := dispositionForStatus(msg, parked); !out.proceed {
				t.Fatalf("%s / %s: the redelivery was not admitted: %+v", trig.name, park.code, out)
			}
			if again.Cause != trig.spec.Cause || again.CauseFromRun {
				t.Fatalf("%s / %s: the disposition wrote on the queue's message", trig.name, park.code)
			}
			x = execFunc(func(context.Context, ir.Node, map[string]any) (map[string]any, error) { return map[string]any{}, nil })
			if err := mk(deliveryResumeOptions(msg.Resume, func() {})...).Resume(context.Background(), runID, nil); err != nil {
				t.Fatalf("%s / %s: the redelivery's resume: %v", trig.name, park.code, err)
			}
			after, err := base.LoadRun(context.Background(), runID)
			if err != nil || len(after.Attempts) != before+1 {
				t.Fatalf("%s / %s: %v, %d attempt(s), want %d", trig.name, park.code, err, len(after.Attempts), before+1)
			}
			if got := after.Attempts[len(after.Attempts)-1].Cause; got == nil || got.Kind != park.want {
				t.Errorf("%s / %s: the redelivery's attempt opened with %+v, want %s", trig.name, park.code, got, park.want)
			}
		}
	}
}

// An orphan the runner adopts lost the runner that executed it: a recovery,
// whatever the message's trigger was — that trigger's attempt is the one the
// lost runner opened. The message's other terms stay. Mutation: name the
// recovery for a launch only.
func TestAdoptRunningUnderLock_aResumeMessagesOrphanIsARecovery(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	const id = "run-orphan-resume"
	doc := seedRunningRun(t, st, id)
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}, lockLivenessOverride: true}
	spec := &queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator, Cause: store.AttemptCapacityRetry, Force: true}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", Resume: spec}

	out := r.adoptRunningUnderLock(context.Background(), msg, doc, &fakeDelivery{delivered: 2}, doc.UpdatedAt.Add(10*time.Minute))
	if !out.proceed {
		t.Fatalf("an orphan older than the floor was not adopted: %+v", out)
	}
	if got := deliveryResumeCause(msg.Resume); got != store.AttemptRecovered {
		t.Fatalf("the adopted resume message names %q, want %q", got, store.AttemptRecovered)
	}
	if !msg.Resume.Force {
		t.Fatal("the adoption dropped the message's own terms")
	}
	if spec.Cause != store.AttemptCapacityRetry {
		t.Fatal("the adoption wrote on the queue's message")
	}
}

// The delivery's other options survive the refactor that added its cause
// (review round 3, F5): its --force reaches the engine's hash guard — a
// workflow edited since the launch resumes with it, is refused without it —
// and the claim callback fires once, and only for a delivery that carries a
// codemode quota. Mutations: drop the force, drop the callback.
func TestDeliveryResumeOptions_keepTheForceAndTheClaimCallback(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	wf := &ir.Workflow{
		Name:  "delivery_options",
		Entry: "step1",
		Nodes: map[string]ir.Node{
			"step1": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step1"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{{From: "step1", To: "done"}},
	}
	for _, c := range []struct {
		name    string
		spec    queue.ResumeSpec
		refused bool
		claimed int
	}{
		{"no force", queue.ResumeSpec{}, true, 0},
		{"force", queue.ResumeSpec{Force: true}, false, 0},
		{"force and a codemode quota", queue.ResumeSpec{Force: true, CodemodeQuota: &queue.CodemodeQuotaPatch{Entries: 3}}, false, 1},
	} {
		base, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const runID = "run-delivery-options"
		work := t.TempDir()
		failing := true
		x := execFunc(func(context.Context, ir.Node, map[string]any) (map[string]any, error) {
			if failing {
				return nil, errors.New("the node failed")
			}
			return map[string]any{}, nil
		})
		mk := func(hash string, opts ...runtime.EngineOption) *runtime.Engine {
			return runtime.New(wf, base, x, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none"), runtime.WithWorkflowHash(hash)}, opts...)...)
		}
		if err := mk("hash-at-launch").Run(context.Background(), runID, nil); err == nil {
			t.Fatalf("%s: the launch did not fail", c.name)
		}
		failing = false
		claimed := 0
		spec := c.spec
		err = mk("hash-edited", deliveryResumeOptions(&spec, func() { claimed++ })...).Resume(context.Background(), runID, nil)
		if (err != nil) != c.refused {
			t.Fatalf("%s: resume of an edited workflow: %v, want refused = %v", c.name, err, c.refused)
		}
		if claimed != c.claimed {
			t.Fatalf("%s: the claim callback fired %d time(s), want %d", c.name, claimed, c.claimed)
		}
	}
}

// A resume message redelivered to a run its operator paused since — the
// operator paused the resumed run, and its runner was lost before the ack:
// the next attempt is a recovery, not the trigger's cause again nor an
// operator's resume nobody made (review round 3, bounded round F3).
// Mutation: name the cause from the run only when it reads failed.
func TestDispositionForStatus_aResumeRedeliveredToAnOperatorsPauseIsARecovery(t *testing.T) {
	for _, spec := range []queue.ResumeSpec{
		{PriorStatus: store.RunStatusFailedResumable},
		{PriorStatus: store.RunStatusFailedResumable, Cause: store.AttemptCapacityRetry},
		{PriorStatus: store.RunStatusPausedOperator},
	} {
		run := &store.Run{ID: "run-operator-paused", Status: store.RunStatusPausedOperator, Checkpoint: &store.Checkpoint{NodeID: "step1"}}
		again := spec
		msg := &queue.RunMessage{RunID: run.ID, Resume: &again}
		if out := dispositionForStatus(msg, run); !out.proceed {
			t.Fatalf("%+v: the redelivery was not admitted: %+v", spec, out)
		}
		if got := deliveryResumeCause(msg.Resume); got != store.AttemptRecovered {
			t.Errorf("%+v: the redelivery names %q, want %q", spec, got, store.AttemptRecovered)
		}
	}
}

// A run put back where it was before a resume's publication without an
// attempt — the publisher reverted its queued flip after a publish that
// landed anyway, or a refused resume was released — meets the message's
// first delivery: its cause is the trigger's, not a recovery nobody needed.
// A delivery after an attempt the run opened since the publication is a
// redelivery, named by the run (bounded round 2, F1). Mutation: name every
// delivery that reads its run stopped from the run.
func TestDispositionForStatus_aFirstDeliveryKeepsItsTriggersCause(t *testing.T) {
	published := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	for _, status := range []store.RunStatus{store.RunStatusPausedOperator, store.RunStatusFailedResumable} {
		for _, c := range []struct {
			name    string
			started time.Time
			want    store.AttemptCauseKind
		}{
			{"no attempt since the publication: the first delivery", published.Add(-time.Hour), store.AttemptOperatorResume},
			{"an attempt since the publication: a redelivery", published.Add(time.Minute), store.AttemptRecovered},
		} {
			run := &store.Run{ID: "run-first-delivery", Status: status, FailureCode: store.FailureInterrupted,
				Checkpoint: &store.Checkpoint{NodeID: "step1"},
				Attempts:   []store.RunAttempt{{ID: "a1", StartedAt: c.started}}}
			msg := &queue.RunMessage{RunID: run.ID, PublishedAtRFC: published.Format(time.RFC3339Nano),
				Resume: &queue.ResumeSpec{PriorStatus: store.RunStatusPausedOperator}}
			if out := dispositionForStatus(msg, run); !out.proceed {
				t.Fatalf("%s / %s: not admitted: %+v", status, c.name, out)
			}
			if got := deliveryResumeCause(msg.Resume); got != c.want {
				t.Errorf("%s / %s: the delivery names %q, want %q", status, c.name, got, c.want)
			}
		}
	}
}
