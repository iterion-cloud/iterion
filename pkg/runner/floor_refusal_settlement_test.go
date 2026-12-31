package runner

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// floorSettlementRow is one state a cloud delivery refused on the engine
// floor can meet its run in, and how the refusal must settle it.
type floorSettlementRow struct {
	name string
	// arrange writes the run as the delivery meets it and returns the
	// instant its current attempt was queued, which the delivery is
	// published just after.
	arrange func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time
	// resume is the PriorStatus of a resume delivery; nil is a launch.
	resume *store.RunStatus
	// unread fails the refusal's own read of the run it settles
	// (floorRefusedRun): every other read and every write go through.
	unread bool

	wantStatus     store.RunStatus
	wantCheckpoint bool
	// wantRunFailed is the number of run_failed events the refusal writes;
	// wantSkipped says that a run_retry_skipped names where the run waits.
	wantRunFailed int
	wantSkipped   bool
}

func statusPtr(s store.RunStatus) *store.RunStatus { return &s }

// parkedWithCheckpoint is a run that executed and parked failed_resumable on
// its checkpoint, then was flipped to queued for its next attempt: the
// returned instant is that attempt's QueuedAt.
func parkedWithCheckpoint(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string, from store.RunStatus) time.Time {
	t.Helper()
	if err := st.SaveRun(ctx, &store.Run{ID: id, WorkflowName: "main", TenantID: "team-1", OwnerID: "u1", Status: from,
		Checkpoint: &store.Checkpoint{NodeID: "gate", InteractionID: id + "_gate"}}); err != nil {
		t.Fatal(err)
	}
	flip, ok, err := st.FlipToQueued(ctx, id, from, time.Now())
	if err != nil || !ok {
		t.Fatalf("the publisher's queued flip: ok=%v err=%v", ok, err)
	}
	return flip.At
}

func claim(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) {
	t.Helper()
	if ok, err := st.UpdateRunStatusIf(ctx, id, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
}

// TestFloorRefusal_settlesEveryDeliveryTheWayItsRunCanBeCured drives a cloud
// delivery whose stored bundle declares an engine floor above this build
// through the runner's delivery seam — the admission (dispositionForStatus,
// under resolveDeliveryPreconditions), executeRun and its engine-floor guard,
// then processOne's tail in its order: the classification, the release of a
// refused resume, the outcome decision and the record of the delivery's end.
//
// A run that executed stays resumable, whatever state the delivery meets it
// in: failed_resumable with BOT_REQUIRES_NEWER_ENGINE, its checkpoint kept
// when it has one, so the resume after the cure (a deploy, a bot edit, the
// hatch) re-enters where its nodes stopped. A launch whose run carries a
// checkpoint is one, converted or not (the running row below meets no lease
// authority, so no adoption converts it). Only a launch with nothing behind
// it ends terminal failed, and only when the refusal reads its run: one that
// cannot read it cannot see whether it executed, and settles it
// failed_resumable. A resume still queued is released to the status it was
// resumed from either way. Every refusal is acked, and a redelivery of the
// same message is dropped instead of looping on the same arithmetic.
func TestFloorRefusal_settlesEveryDeliveryTheWayItsRunCanBeCured(t *testing.T) {
	rows := []floorSettlementRow{
		{
			name: "a launch redelivered after a drain parked its run failed_resumable",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				queuedAt := parkedWithCheckpoint(t, ctx, st, id, store.RunStatusFailedResumable)
				claim(t, ctx, st, id)
				if ok, err := st.UpdateRunOutcome(ctx, id, store.RunStatusFailedResumable, "drain",
					store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
					t.Fatalf("the drain's park: ok=%v err=%v", ok, err)
				}
				return queuedAt
			},
			wantStatus: store.RunStatusFailedResumable, wantCheckpoint: true, wantRunFailed: 1,
		},
		{
			name: "a launch redelivered after a drain parked its run failed_resumable before its first checkpoint",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				queuedAt := time.Now().UTC()
				if err := st.SaveRun(ctx, &store.Run{ID: id, WorkflowName: "main", TenantID: "team-1", OwnerID: "u1",
					Status: store.RunStatusQueued, QueuedAt: &queuedAt}); err != nil {
					t.Fatal(err)
				}
				claim(t, ctx, st, id)
				if ok, err := st.UpdateRunOutcome(ctx, id, store.RunStatusFailedResumable, "drain",
					store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
					t.Fatalf("the drain's park: ok=%v err=%v", ok, err)
				}
				return queuedAt
			},
			wantStatus: store.RunStatusFailedResumable, wantRunFailed: 1,
		},
		{
			name: "a launch meeting its run running with a checkpoint, unadopted",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				queuedAt := parkedWithCheckpoint(t, ctx, st, id, store.RunStatusFailedResumable)
				claim(t, ctx, st, id)
				return queuedAt
			},
			wantStatus: store.RunStatusFailedResumable, wantCheckpoint: true, wantRunFailed: 1,
		},
		{
			name: "a resume whose run already left queued",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				queuedAt := parkedWithCheckpoint(t, ctx, st, id, store.RunStatusFailedResumable)
				claim(t, ctx, st, id)
				return queuedAt
			},
			resume:     statusPtr(store.RunStatusFailedResumable),
			wantStatus: store.RunStatusFailedResumable, wantCheckpoint: true, wantRunFailed: 1,
		},
		{
			name: "a launch whose run is queued with a checkpoint",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				return parkedWithCheckpoint(t, ctx, st, id, store.RunStatusFailedResumable)
			},
			wantStatus: store.RunStatusFailedResumable, wantCheckpoint: true, wantSkipped: true,
		},
		{
			name: "a resume whose run is still queued",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				return parkedWithCheckpoint(t, ctx, st, id, store.RunStatusFailedResumable)
			},
			resume:     statusPtr(store.RunStatusFailedResumable),
			wantStatus: store.RunStatusFailedResumable, wantCheckpoint: true, wantSkipped: true,
		},
		{
			name: "a resume of a paused run still queued",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				return parkedWithCheckpoint(t, ctx, st, id, store.RunStatusPausedWaitingHuman)
			},
			resume:     statusPtr(store.RunStatusPausedWaitingHuman),
			wantStatus: store.RunStatusPausedWaitingHuman, wantCheckpoint: true, wantSkipped: true,
		},
		{
			name: "a first launch, nothing executed",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				queuedAt := time.Now().UTC()
				if err := st.SaveRun(ctx, &store.Run{ID: id, WorkflowName: "main", TenantID: "team-1", OwnerID: "u1",
					Status: store.RunStatusQueued, QueuedAt: &queuedAt}); err != nil {
					t.Fatal(err)
				}
				return queuedAt
			},
			wantStatus: store.RunStatusFailed, wantRunFailed: 1,
		},
		{
			name: "a first launch whose run the refusal cannot read",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				queuedAt := time.Now().UTC()
				if err := st.SaveRun(ctx, &store.Run{ID: id, WorkflowName: "main", TenantID: "team-1", OwnerID: "u1",
					Status: store.RunStatusQueued, QueuedAt: &queuedAt}); err != nil {
					t.Fatal(err)
				}
				return queuedAt
			},
			unread:     true,
			wantStatus: store.RunStatusFailedResumable, wantRunFailed: 1,
		},
		{
			name: "a resume of a paused run still queued, whose run the refusal cannot read",
			arrange: func(t *testing.T, ctx context.Context, st *store.FilesystemRunStore, id string) time.Time {
				return parkedWithCheckpoint(t, ctx, st, id, store.RunStatusPausedWaitingHuman)
			},
			resume:     statusPtr(store.RunStatusPausedWaitingHuman),
			unread:     true,
			wantStatus: store.RunStatusPausedWaitingHuman, wantCheckpoint: true, wantSkipped: true,
		},
	}
	builds := []struct {
		name, version string
		unorderable   bool
	}{
		{"on a build below the floor", "v3.112.7+abc123def456", false},
		{"on an unorderable build", "v8.0.0-rc.1+abc123def456", true},
	}
	for _, row := range rows {
		for _, build := range builds {
			t.Run(row.name+" "+build.name, func(t *testing.T) {
				settleFloorRefusal(t, row, build.version, build.unorderable)
			})
		}
	}
}

// settleFloorRefusal drives one row of the table above on one build.
func settleFloorRefusal(t *testing.T, row floorSettlementRow, build string, unorderable bool) {
	t.Helper()
	pinEngineBuild(t, build)
	t.Setenv(AllowUnorderedBuildEnv, "")
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "run-floor-refused"
	queuedAt := row.arrange(t, ctx, fs, id)
	var st store.RunStore = fs
	floorRead := &floorReadFailingStore{FilesystemRunStore: fs}
	if row.unread {
		st = floorRead
	}
	wire := floorRefusedMessage(t, id, queuedAt.Add(time.Millisecond), row.resume)
	msg := *wire
	if wire.Resume != nil {
		spec := *wire.Resume
		msg.Resume = &spec
	}

	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
	pre := r.resolveDeliveryPreconditions(context.Background(), &msg)
	if !pre.proceed {
		t.Fatalf("the delivery was not admitted: %s", pre.op)
	}
	runCtx, err := store.BindRunValueFormat(store.WithIdentity(withPickedRun(context.Background(), pre.picked), "team-1", "u1"), pre.preRun)
	if err != nil {
		t.Fatal(err)
	}
	execErr := r.executeRun(runCtx, &msg, nil, nil)
	if !errors.Is(execErr, ErrBotRequiresNewerEngine) {
		t.Fatalf("executeRun err = %v, want the engine-floor refusal", execErr)
	}
	if row.unread && floorRead.failed == 0 {
		t.Fatal("fixture: the refusal's read of its run was never failed")
	}

	// processOne's tail, in its order.
	outcome := classifyExecResult(execErr, id)
	if outcome.action != actionAck || outcome.finalStatus != "bot_requires_newer_engine" {
		t.Fatalf("classified as %s/%v, want bot_requires_newer_engine/ack: a redelivery reaches the same arithmetic", outcome.finalStatus, outcome.action)
	}
	released := r.releaseRefusedResume(context.Background(), &msg, execErr, iterlog.Nop())
	fires := releasedOutcomeFires(execErr, outcome.action, released)
	r.recordDeliveryEnd(context.Background(), &msg, execErr, outcome.finalStatus, released)

	doc, err := fs.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("status=%s code=%s continuation=%q run_failed_events=%d released=%q", doc.Status, doc.FailureCode, doc.ContinuationState, runFailedEvents(t, st, id), released)
	if doc.Status != row.wantStatus {
		t.Fatalf("run is %s, want %s: a run with a checkpoint to resume from, or one the refusal cannot read, is never written terminal failed by a floor refusal, and a first launch it reads has nothing to resume", doc.Status, row.wantStatus)
	}
	if doc.Status.CarriesFailureCode() && doc.FailureCode != store.FailureBotRequiresNewerEngine {
		t.Fatalf("failure code = %q, want BOT_REQUIRES_NEWER_ENGINE", doc.FailureCode)
	}
	if doc.Status == store.RunStatusFailedResumable && doc.ContinuationState != store.ContinuationFinal {
		t.Fatalf("continuation = %q, want final: no machinery may resume a run onto the fleet that refused it", doc.ContinuationState)
	}
	if got := doc.Checkpoint != nil && doc.Checkpoint.NodeID == "gate"; got != row.wantCheckpoint {
		t.Fatalf("checkpoint kept = %v, want %v", got, row.wantCheckpoint)
	}
	if n := runFailedEvents(t, st, id); n != row.wantRunFailed {
		t.Fatalf("%d run_failed event(s), want %d", n, row.wantRunFailed)
	}
	if failed := lastEventOf(t, st, id, store.EventRunFailed); failed != nil {
		if failed.Data["code"] != string(store.FailureBotRequiresNewerEngine) || failed.Data["status"] != string(row.wantStatus) {
			t.Fatalf("run_failed = %v, want {code: BOT_REQUIRES_NEWER_ENGINE, status: %s}", failed.Data, row.wantStatus)
		}
		// The remedy follows the settlement: a resumable run is
		// resumed after the cure, a first launch re-launched.
		hint, _ := failed.Data["hint"].(string)
		resumable := row.wantStatus == store.RunStatusFailedResumable
		if resumable && (!strings.Contains(hint, "resume") || strings.Contains(hint, "RE-LAUNCH")) {
			t.Fatalf("run_failed hint = %q on a run left resumable: the cure ends with the resume, not a re-launch", hint)
		}
		if !resumable && !strings.Contains(hint, "RE-LAUNCH") {
			t.Fatalf("run_failed hint = %q on a terminal launch: the cure ends with a re-launch", hint)
		}
		if strings.Contains(hint, "checkpoint is kept") != row.wantCheckpoint {
			t.Fatalf("run_failed hint = %q: says the checkpoint is kept on a run whose checkpoint is %v", hint, row.wantCheckpoint)
		}
		if strings.Contains(hint, AllowUnorderedBuildEnv) != unorderable {
			t.Fatalf("run_failed hint = %q: names the escape hatch %v, want %v", hint, !unorderable, unorderable)
		}
	}
	skipped := lastEventOf(t, st, id, store.EventRunRetrySkipped)
	if (skipped != nil) != row.wantSkipped {
		t.Fatalf("run_retry_skipped present = %v, want %v", skipped != nil, row.wantSkipped)
	}
	if skipped != nil && (skipped.Data["code"] != string(store.FailureBotRequiresNewerEngine) || skipped.Data["status"] != string(row.wantStatus)) {
		t.Fatalf("run_retry_skipped = %v, want {code: BOT_REQUIRES_NEWER_ENGINE, status: %s}", skipped.Data, row.wantStatus)
	}
	if fires == row.wantStatus.IsPaused() {
		t.Fatalf("outcome fires = %v for a run settled %s: only a run waiting again on its pause announces nothing", fires, row.wantStatus)
	}

	// The settlement holds: a redelivery of the same message meets a
	// run no admission resumes, and is dropped.
	again := *wire
	if wire.Resume != nil {
		spec := *wire.Resume
		again.Resume = &spec
	}
	if out := r.resolveDeliveryPreconditions(context.Background(), &again); out.proceed || out.action != actionAck {
		t.Fatalf("a redelivery of the refused message is %s (proceed=%v): the refusal would loop", out.op, out.proceed)
	}
}

// floorRefusedMessage is the wire message of a run whose stored bundle
// declares `requires.iterion: >= 3.112.14`: a launch when prior is nil, else
// a resume from *prior.
func floorRefusedMessage(t *testing.T, id string, publishedAt time.Time, prior *store.RunStatus) *queue.RunMessage {
	t.Helper()
	snap := &bundle.Snapshot{Root: "needy", Files: map[string]bundle.SnapshotFile{
		"needy/" + botsource.MainBotFile: {Content: []byte("workflow main:\n  entry: done\n")},
		"needy/manifest.yaml":            {Content: []byte("name: needy\nversion: 1.6.0\nrequires:\n  iterion: \">= 3.112.14\"\n")},
	}}
	snapBody, snapDigest, err := snap.Encode()
	if err != nil {
		t.Fatalf("encode snapshot: %v", err)
	}
	body, err := ast.MarshalFile(parsertest.Parse("main.bot", "workflow main:\n  entry: done\n").File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	msg := &queue.RunMessage{V: queue.SchemaVersion, RunID: id, TenantID: "team-1", OwnerID: "u1", WorkflowName: "main", BotID: "needy", IRCompiled: body,
		PublishedAtRFC: publishedAt.UTC().Format(time.RFC3339Nano),
		BotBundle:      &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: 1, Snapshot: snapBody, SnapshotDigest: snapDigest}}
	if prior != nil {
		msg.Resume = &queue.ResumeSpec{PriorStatus: *prior}
	}
	return msg
}

// floorReadFailingStore fails LoadRun when the engine-floor refusal reads the
// run it settles — (*Runner).floorRefusedRun on the caller's stack — and
// counts those reads; every other read goes through.
type floorReadFailingStore struct {
	*store.FilesystemRunStore
	failed int
}

func (s *floorReadFailingStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*Runner).floorRefusedRun") {
			s.failed++
			return nil, errors.New("injected: store outage on the floor refusal's read of its run")
		}
		if !more {
			return s.FilesystemRunStore.LoadRun(ctx, id)
		}
	}
}

// casFailingStore fails the next UpdateRunOutcomeIf with a store error: the
// adoption's promote CAS meeting an outage.
type casFailingStore struct {
	*store.FilesystemRunStore
	fail bool
}

func (s *casFailingStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, expectedFrom []store.RunStatus) (bool, string, error) {
	if s.fail {
		s.fail = false
		return false, "", errors.New("injected: store outage on the adoption's promote")
	}
	return s.FilesystemRunStore.UpdateRunOutcomeIf(ctx, id, expected, status, runErr, meta, expectedFrom)
}

// TestFloorRefusal_keepsAnOrphanResumableWhenItsAdoptionWriteFails drives a
// launch that meets its run running with a checkpoint, under a lease
// authority, and whose adoption's promote fails on a store error: the
// adoption falls through without converting the launch. The floor refusal
// then reads the checkpoint on the run, and leaves it failed_resumable — not
// terminal failed over the nodes it executed.
func TestFloorRefusal_keepsAnOrphanResumableWhenItsAdoptionWriteFails(t *testing.T) {
	pinEngineBuild(t, "v3.112.7+abc123def456")
	t.Setenv(AllowUnorderedBuildEnv, "")
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "run-orphan-floor-refused"
	queuedAt := parkedWithCheckpoint(t, ctx, fs, id, store.RunStatusFailedResumable)
	claim(t, ctx, fs, id)
	st := &casFailingStore{FilesystemRunStore: fs, fail: true}
	msg := floorRefusedMessage(t, id, queuedAt.Add(time.Millisecond), nil)
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}, lockLivenessOverride: true}

	pre := r.resolveDeliveryPreconditions(context.Background(), msg)
	if !pre.proceed || pre.preRun.Status != store.RunStatusRunning {
		t.Fatalf("the delivery was not admitted on a running run: %s", pre.op)
	}
	runCtx, err := store.BindRunValueFormat(store.WithIdentity(withPickedRun(context.Background(), pre.picked), "team-1", "u1"), pre.preRun)
	if err != nil {
		t.Fatal(err)
	}
	adopt := r.adoptRunningUnderLock(runCtx, msg, pre.preRun, &fakeDelivery{delivered: 2}, time.Now().Add(runningAdoptionFloor+time.Hour))
	if !adopt.proceed || msg.Resume != nil || st.fail {
		t.Fatalf("fixture: the adoption must fall through on its failed promote, the launch unconverted (proceed=%v resume=%v cas pending=%v)", adopt.proceed, msg.Resume != nil, st.fail)
	}
	if execErr := r.executeRun(runCtx, msg, nil, nil); !errors.Is(execErr, ErrBotRequiresNewerEngine) {
		t.Fatalf("executeRun err = %v, want the engine-floor refusal", execErr)
	}

	doc, err := fs.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Status != store.RunStatusFailedResumable || doc.FailureCode != store.FailureBotRequiresNewerEngine || doc.ContinuationState != store.ContinuationFinal {
		t.Fatalf("run is %s/%s/%q, want failed_resumable/BOT_REQUIRES_NEWER_ENGINE/final: an orphan that executed is never written terminal failed by a floor refusal", doc.Status, doc.FailureCode, doc.ContinuationState)
	}
	if doc.Checkpoint == nil || doc.Checkpoint.NodeID != "gate" {
		t.Fatalf("checkpoint = %+v, want the one at gate kept", doc.Checkpoint)
	}
	failed := lastEventOf(t, st, id, store.EventRunFailed)
	if failed == nil {
		t.Fatal("no run_failed event")
	}
	if hint, _ := failed.Data["hint"].(string); !strings.Contains(hint, "then resume: the checkpoint is kept") {
		t.Fatalf("run_failed hint = %q, want the resume after the cure, the checkpoint kept", hint)
	}
}

// A refusal that could not read its run cannot see whether the run executed:
// it settles failed_resumable, the status that loses no checkpoint, whatever
// shape the delivery has.
func TestFloorRefusalStatus_settlesAnUnreadRunResumable(t *testing.T) {
	launch := &queue.RunMessage{RunID: "r"}
	if got := floorRefusalStatus(launch, nil); got != store.RunStatusFailedResumable {
		t.Fatalf("an unread run settles %s, want failed_resumable", got)
	}
	if got := floorRefusalStatus(launch, &store.Run{ID: "r"}); got != store.RunStatusFailed {
		t.Fatalf("a launch whose run carries no checkpoint settles %s, want failed", got)
	}
}

func TestOutcomeWriteStorageErrorsAreReoffered(t *testing.T) {
	storageErr := errors.New("outcome store unavailable")
	for _, phase := range []string{"finish", "operator pause", "operator pause checkpoint", "checkpointed budget failure", "deliberate failure", "resource restoration"} {
		t.Run(phase, func(t *testing.T) {
			out := classifyExecResult(fmt.Errorf("runtime: persist %s: %w", phase, storageErr), "review-run")
			if out.action != actionNak || out.finalStatus != "failed" {
				t.Fatalf("STORAGE_ERROR_ACKED: action=%v status=%s", out.action, out.finalStatus)
			}
		})
	}
}
