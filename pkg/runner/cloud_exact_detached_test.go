//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/eventbus"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/notify"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// pickedExactDelivery is a delivery of a run the real publisher births Exact ×
// Incarnation, picked up by the real runner: its run, its message, the
// pickup's outcome and processOne's context past its pickup
// (bindPickedDelivery).
type pickedExactDelivery struct {
	st     stampWritesStore
	r      *Runner
	msg    *queue.RunMessage
	pre    preconditionOutcome
	runCtx context.Context
}

// pickExactDelivery births a run through the real publisher on st (spec
// edits the launch) and picks it up through the real runner.
func pickExactDelivery(t *testing.T, st stampWritesStore, spec func(*runview.LaunchSpec)) *pickedExactDelivery {
	t.Helper()
	const source = "workflow main:\n  entry: done\n"
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	var delivery queue.RunMessage
	publisher := cloudpublisher.NewForTesting(cloudpublisher.Config{Store: st, Logger: iterlog.Nop()}, func(_ context.Context, msg *queue.RunMessage) error {
		if err := msg.Validate(); err != nil {
			return err
		}
		body, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		return json.Unmarshal(body, &delivery)
	})
	wf, _ := transportWorkflow(t, source)
	launch := runview.LaunchSpec{FilePath: "main.bot", Source: source}
	if spec != nil {
		spec(&launch)
	}
	if _, err := publisher.SubmitLaunch(ctx, "cloud-exact", launch, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), HeartbeatInterval: time.Minute, Logger: iterlog.Nop()}}
	pre := r.resolveDeliveryPreconditions(context.Background(), &delivery)
	if !pre.proceed {
		t.Fatalf("the pickup did not proceed: %+v", pre)
	}
	if pre.picked.Header().Protocol != store.IncarnationRunData {
		t.Fatalf("fixture: the pickup observed protocol %d, want a run born under the incarnation data protocol", pre.picked.Header().Protocol)
	}
	runCtx, err := bindPickedDelivery(store.WithIdentity(context.Background(), delivery.TenantID, delivery.OwnerID), pre)
	if err != nil {
		t.Fatalf("processOne's binding of the delivery: %v", err)
	}
	return &pickedExactDelivery{st: st, r: r, msg: &delivery, pre: pre, runCtx: runCtx}
}

// observe reads the delivery's run as a fresh reader does, and the context
// that read bound to it.
func (d *pickedExactDelivery) observe(t *testing.T) (context.Context, *store.Run) {
	t.Helper()
	bctx, run, err := store.ObserveRun(store.WithIdentity(context.Background(), d.msg.TenantID, d.msg.OwnerID), d.st, d.msg.RunID)
	if err != nil {
		t.Fatalf("read the run: %v", err)
	}
	return bctx, run
}

// events counts the run's events of type typ.
func (d *pickedExactDelivery) events(t *testing.T, typ store.EventType) int {
	t.Helper()
	bctx, _ := d.observe(t)
	evs, err := d.st.LoadEvents(bctx, d.msg.RunID)
	if err != nil {
		t.Fatalf("read the run's events: %v", err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// park writes the run failed_resumable under a binding of its own, the
// continuation and its instant as given: a fixture for the writers that
// act on a run past its engine.
func (d *pickedExactDelivery) park(t *testing.T, continuation store.ContinuationState, until time.Time) {
	t.Helper()
	bctx, _ := d.observe(t)
	changed, err := d.st.UpdateRunOutcome(bctx, d.msg.RunID, store.RunStatusFailedResumable, "parked by the fixture",
		store.RunOutcomeMeta{Continuation: continuation, ContinuationUntil: until}, []store.RunStatus{store.RunStatusQueued})
	if err != nil || !changed {
		t.Fatalf("fixture: park the run: changed=%v err=%v", changed, err)
	}
}

// capturedOutcome is an event bus that keeps the events it is handed.
type capturedOutcome struct {
	eventbus.Bus
	mu     sync.Mutex
	events []trigger.Event
}

func (b *capturedOutcome) Publish(_ context.Context, ev trigger.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, ev)
	return nil
}

// detachedCase drives one detached store call of a delivery's run.
type detachedCase struct {
	name string
	// spec edits the launch.
	spec func(t *testing.T, s *runview.LaunchSpec)
	// call makes the delivery's store call under ctx, processOne's context
	// (or the context the call site hands it), and judges its effect.
	call func(t *testing.T, d *pickedExactDelivery)
}

// TestADetachedStoreCallOfACloudBornExactDeliveryIsBound is ADR-181 D3 past
// the runner's pickup (Exact P8d): a run born Exact × Incarnation refuses
// every unbound read and write of its data, and the store calls the runner's
// delivery makes on it detached from its cancellation — a timeline event, the
// release of a refused resume, the DLQ park, the bank's record, the
// checkpoint's, the git snapshot, the outcome's announcements, the end of a
// capacity transit — carry the binding its pickup observed
// (detachedRunContext): each lands on the run. Each case runs on the
// filesystem store and on Mongo.
func TestADetachedStoreCallOfACloudBornExactDeliveryIsBound(t *testing.T) {
	cases := []detachedCase{
		{name: "a deferred redelivery's event", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.recordRedeliveryDeferred(d.runCtx, d.msg, execOutcome{finalStatus: "transient", delay: time.Minute}, errors.New("provider 503"), 2, 8)
			if n := d.events(t, store.EventRunRedeliveryDeferred); n != 1 {
				t.Fatalf("%d run_redelivery_deferred events on the run, want 1", n)
			}
		}},
		{name: "a skipped retry's event", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.recordDeliveryEnd(d.runCtx, d.msg, errors.New("a deterministic refusal"), "deterministic_failure", "")
			if n := d.events(t, store.EventRunRetrySkipped); n != 1 {
				t.Fatalf("%d run_retry_skipped events on the run, want 1", n)
			}
		}},
		{name: "a redelivery dropped at its pickup", call: func(t *testing.T, d *pickedExactDelivery) {
			// processOne's call on a delivery that does not proceed: its
			// context carries the run the pickup observed, not yet bound.
			unbound := withPickedRun(store.WithIdentity(context.Background(), d.msg.TenantID, d.msg.OwnerID), d.pre.picked)
			d.r.recordRetrySkipped(unbound, d.msg, store.FailureExpressionFailed, "the document's words", nil, "")
			if n := d.events(t, store.EventRunRetrySkipped); n != 1 {
				t.Fatalf("%d run_retry_skipped events on the run, want 1", n)
			}
		}},
		{name: "a refused resume put back", call: func(t *testing.T, d *pickedExactDelivery) {
			resume := *d.msg
			resume.Resume = &queue.ResumeSpec{PriorStatus: store.RunStatusFailedResumable}
			if got := d.r.releaseRefusedResume(d.runCtx, &resume, errors.New("refused before its claim"), iterlog.Nop()); got != store.RunStatusFailedResumable {
				t.Fatalf("the refused resume was put back to %q, want failed_resumable", got)
			}
			if _, run := d.observe(t); run.Status != store.RunStatusFailedResumable {
				t.Fatalf("the run reads %s, want failed_resumable", run.Status)
			}
		}},
		{name: "a DLQ park", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.markDLQParked(d.runCtx, d.msg, errors.New("provider 500"), time.Now().Add(10*time.Second), iterlog.Nop())
			if _, run := d.observe(t); run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureDLQParked {
				t.Fatalf("the run reads %s (%s), want failed_resumable on DLQ_PARKED", run.Status, run.FailureCode)
			}
		}},
		{name: "a bank attempt's event", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.recordBankAttempt(d.runCtx, d.msg, map[string]any{"cause": "interrupted", "ref": "iterion/run-cloud-exact-parked-0123456789ab"})
			if n := d.events(t, store.EventRunBankAttempt); n != 1 {
				t.Fatalf("%d run_bank_attempt events on the run, want 1", n)
			}
		}},
		{name: "a superseded bank's event", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.recordBankSuperseded(d.runCtx, d.msg, "iterion/run-cloud-exact", "old", "new", "iterion/archive", "")
			if n := d.events(t, store.EventRunBankSuperseded); n != 1 {
				t.Fatalf("%d run_bank_superseded events on the run, want 1", n)
			}
		}},
		{name: "the bank's doc pair", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.recordBankFailure(d.runCtx, d.msg, "the export lost the pod's commits")
			if _, run := d.observe(t); run.FinalBranchError != "the export lost the pod's commits" {
				t.Fatalf("the run's FinalBranchError reads %q, want the bank's refusal", run.FinalBranchError)
			}
			if n := d.events(t, store.EventRunBankFailed); n != 1 {
				t.Fatalf("%d run_bank_failed events on the run, want 1", n)
			}
		}},
		{name: "a checkpoint's event", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.recordCheckpoint(d.runCtx, sandboxObserverOpts{runID: d.msg.RunID, tenantID: d.msg.TenantID, ownerID: d.msg.OwnerID}, map[string]any{"ref": "iterion/run-cloud-exact-checkpoint", "commit": "0123456789ab"})
			if n := d.events(t, store.EventRunWorkspaceCheckpoint); n != 1 {
				t.Fatalf("%d run_workspace_checkpoint events on the run, want 1", n)
			}
		}},
		{name: "an exhausted lock's audit", call: func(t *testing.T, d *pickedExactDelivery) {
			d.r.dlqArchive = func(context.Context, jsDelivery, string) error { return nil }
			d.r.archiveLockFailure(d.runCtx, d.msg, &fakeDelivery{delivered: 8}, iterlog.Nop(), natsq.ErrLockHeld, true)
			if n := d.events(t, store.EventRunDeliveryExhausted); n != 1 {
				t.Fatalf("%d run_delivery_exhausted events on the run, want 1", n)
			}
		}},
		{name: "the git snapshot", call: func(t *testing.T, d *pickedExactDelivery) {
			// The fixture's commits read no configuration of the host's.
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			dir := t.TempDir()
			if err := d.r.runGit(context.Background(), dir, "", "init", "-q"); err != nil {
				t.Fatalf("git init: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitCommitAll(t, d.r, dir, "c1")
			base, err := gitlib.RevParseHead(dir)
			if err != nil {
				t.Fatalf("rev-parse base: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("two\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitCommitAll(t, d.r, dir, "c2")
			d.r.recordRunGitMeta(d.runCtx, d.msg, dir, base, runtime.WorkspaceIntegrity{})
			bctx, _ := d.observe(t)
			meta, err := store.AsRunGitMetaStore(d.st).LoadRunGitMeta(bctx, d.msg.RunID)
			if err != nil || meta == nil || len(meta.Commits) != 1 {
				t.Fatalf("the run's git snapshot reads %+v (%v), want the one commit past the baseline", meta, err)
			}
		}},
		{name: "the outcome's trigger event", call: func(t *testing.T, d *pickedExactDelivery) {
			bus := &capturedOutcome{}
			d.r.cfg.Events = bus
			d.r.fireOutcomeEvent(d.runCtx, d.msg, nil)
			bus.mu.Lock()
			defer bus.mu.Unlock()
			if len(bus.events) != 1 || bus.events[0].Payload["status"] != string(store.RunStatusQueued) {
				t.Fatalf("published %+v, want one outcome event carrying the status it read on the run, queued", bus.events)
			}
		}},
		{name: "the completion webhook", spec: func(t *testing.T, s *runview.LaunchSpec) {
			webhookPosts.Store(0)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				webhookPosts.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			s.CallbackURL = server.URL
		}, call: func(t *testing.T, d *pickedExactDelivery) {
			d.park(t, store.ContinuationFinal, time.Time{})
			d.r.completionNotifier = notify.New(iterlog.Nop(), time.Second, notify.WithAllowPrivate(true))
			d.r.fireCompletionNotifier(d.runCtx, d.msg)
			if n := webhookPosts.Load(); n != 1 {
				t.Fatalf("%d completion webhooks posted, want 1: the notifier reads the run it announces", n)
			}
		}},
		{name: "the end of a capacity transit", call: func(t *testing.T, d *pickedExactDelivery) {
			until := store.TransitInstant(time.Now().Add(time.Hour))
			d.park(t, store.ContinuationRedeliveryPending, until)
			g := d.r.bareCapacityGuard(d.msg, d.pre.preRun, 1, iterlog.Nop())
			g.own(until, nil)
			g.endUnlessRedelivered(d.runCtx, false)
			if _, run := d.observe(t); run.InCapacityTransit(time.Now()) {
				t.Fatalf("the run is still in its capacity transit (continuation %q until %v): the transit's end did not land", run.ContinuationState, run.ContinuationUntil)
			}
		}},
	}
	for backend, open := range exactStampStores(t) {
		for _, tc := range cases {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				storetest.RequireIncarnation(t)
				var spec func(*runview.LaunchSpec)
				if tc.spec != nil {
					spec = func(s *runview.LaunchSpec) { tc.spec(t, s) }
				}
				tc.call(t, pickExactDelivery(t, open(t), spec))
			})
		}
	}
}

// TestAProbeAnswerOfACloudBornExactDeliveryIsBound is the probe answer's case
// of TestADetachedStoreCallOfACloudBornExactDeliveryIsBound, on the store that
// records probe answers (Mongo): the answer a served call writes on a run
// born Exact × Incarnation carries the binding its delivery picked up, and
// reaches the run. The run follows no probe, so the store takes no answer;
// an unbound write is refused before its filter is read.
func TestAProbeAnswerOfACloudBornExactDeliveryIsBound(t *testing.T) {
	storetest.RequireIncarnation(t)
	d := pickExactDelivery(t, exactStampStores(t)["mongo"](t), nil)
	answerer := store.AsRunProbeAnswerStore(d.st)
	if answerer == nil {
		t.Fatal("fixture: the Mongo store records no probe answer")
	}
	if answered, err := answerProbe(d.runCtx, answerer, d.msg, time.Now()); err != nil || answered {
		t.Fatalf("the probe's answer on a run that follows no probe: answered=%v err=%v, want not taken and no error", answered, err)
	}
}

// webhookPosts counts the completion webhooks the receiver of
// TestADetachedStoreCallOfACloudBornExactDeliveryIsBound's webhook case was
// posted; the case resets it at each launch.
var webhookPosts atomic.Int64

// TestADetachedRunContextBindsTheProtocol1PickedRunOnly pins
// detachedRunContext: a store call on the protocol-1 run the delivery picked
// up carries its binding and its value format, and neither the deadline nor
// the cancellation of its delivery; a call on another run, or on a run under
// the historical data protocol, carries no store binding and no value format;
// every call carries the picked binding its reads compare.
func TestADetachedRunContextBindsTheProtocol1PickedRunOnly(t *testing.T) {
	storetest.RequireIncarnation(t)
	open := exactStampStores(t)["filesystem"]
	d := pickExactDelivery(t, open(t), nil)

	// The delivery's context is cancelled past its deadline: a detached
	// call keeps neither.
	cancelled, cancel := context.WithDeadline(d.runCtx, time.Now().Add(-time.Second))
	cancel()
	exact, err := detachedRunContext(cancelled, d.msg.RunID)
	if err != nil {
		t.Fatalf("the detached context of the picked run: %v", err)
	}
	if _, has := exact.Deadline(); has || exact.Err() != nil {
		t.Fatalf("the detached context keeps its delivery's deadline or cancellation (err %v)", exact.Err())
	}
	if b, ok := store.RunDataBindingFrom(exact); !ok || b.Header() != d.pre.picked.Header() {
		t.Fatalf("the detached context of the protocol-1 picked run carries binding %+v (%v), want the picked one %+v", b.Header(), ok, d.pre.picked.Header())
	}
	if f, err := store.ValueFormatForWrite(exact, d.msg.RunID); err != nil || f != store.ValueFormat(d.pre.preRun.FormatVersion) {
		t.Fatalf("the detached context of the protocol-1 picked run writes in format %d (%v), want the run's %d", f, err, d.pre.preRun.FormatVersion)
	}

	other, err := detachedRunContext(d.runCtx, "another-run")
	if err != nil {
		t.Fatalf("the detached context of another run: %v", err)
	}
	if b, ok := store.RunDataBindingFrom(other); ok {
		t.Fatalf("the detached context of another run carries the binding %+v, want none", b.Header())
	}
	if p, ok := pickedRunFrom(other); !ok || p.Header() != d.pre.picked.Header() {
		t.Fatal("the detached context of another run lost the picked binding its reads compare")
	}

	// A protocol-0 run of the exact value format: the detached call carries
	// neither its binding nor its format.
	legacy, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: "legacy-run", Format: store.ExactValueFormat, Protocol: store.HistoricalRunData})
	if err != nil {
		t.Fatal(err)
	}
	historical, err := detachedRunContext(withPickedRun(context.Background(), legacy), "legacy-run")
	if err != nil {
		t.Fatalf("the detached context of a protocol-0 run: %v", err)
	}
	if b, ok := store.RunDataBindingFrom(historical); ok {
		t.Fatalf("the detached context of a protocol-0 run carries the binding %+v, want none: its writes stay unbound", b.Header())
	}
	if f, err := store.ValueFormatForWrite(historical, "legacy-run"); err != nil || f != store.LegacyValueFormat {
		t.Fatalf("the detached context of a protocol-0 run writes in format %d (%v), want no format intent (legacy)", f, err)
	}
}
