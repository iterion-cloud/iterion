//go:build iterion_exact

package runview

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// bornExact births run id on svc's store Exact × Incarnation through the
// invocation port, in status (the store's default when ""), and returns the
// prepared run. A bare read refuses it: the readers under test serve it only
// through the read door.
func bornExact(t *testing.T, svc *Service, id string, status store.RunStatus) *store.Run {
	t.Helper()
	return bornExactSpec(t, svc, store.RunCreateSpec{ID: id, WorkflowName: "wf", Status: status})
}

// bornExactSpec is bornExact for a creation spec of the test's own.
func bornExactSpec(t *testing.T, svc *Service, spec store.RunCreateSpec) *store.Run {
	t.Helper()
	id := spec.ID
	p, err := store.PrepareRunInvocation(context.Background(), svc.store, store.NewRunInvocation{Spec: spec})
	if err != nil {
		t.Fatalf("fixture: birth of %s: %v", id, err)
	}
	if p.Run.DataProtocol != store.IncarnationRunData {
		t.Fatalf("fixture: run %s is born protocol %d, want an Exact birth", id, p.Run.DataProtocol)
	}
	if _, err := svc.store.LoadRun(context.Background(), id); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare read of the Exact run %s = %v, want ErrRunDataBindingRequired", id, err)
	}
	return p.Run
}

// exactReaderService is a service on a fresh filesystem store whose policy
// births exact, and the bot a launch on it runs.
func exactReaderService(t *testing.T) (svc *Service, state, bot string) {
	t.Helper()
	storetest.GrantExactBirths(t)
	dir := t.TempDir()
	bot = writeServiceBirthBot(t, dir)
	state = filepath.Join(dir, "state")
	svc = newBirthService(t, state, t.TempDir())
	t.Cleanup(func() { stopService(t, svc) })
	storetest.SetExactBirthsLedger(t, svc.store, store.ExactBirthsApplied)
	return svc, state, bot
}

// TestALaunchFromAnExactRunIsBornExact: a launch built from an Exact run (a
// child of an Exact parent, a run delegated from an Exact run) reads its
// source's trust, author and pool through the read door (launchSourceFacts)
// and is born Exact × Incarnation; a bare read of the source refused it
// before its birth with store.ErrChildParentUnreadable.
func TestALaunchFromAnExactRunIsBornExact(t *testing.T) {
	storetest.RequireIncarnation(t)
	for _, row := range []struct {
		name   string
		from   func(spec *LaunchSpec)
		parent string
	}{
		{name: "a child of an Exact parent", from: func(s *LaunchSpec) { s.ParentRunID = "source" }, parent: "source"},
		{name: "a run delegated from an Exact run", from: func(s *LaunchSpec) {
			s.Delegation = &store.RunDelegation{SourceRunID: "source", Kind: "run_failure"}
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			svc, state, bot := exactReaderService(t)
			bornExact(t, svc, "source", "")
			spec := serviceBirthSpec(bot, "run", "")
			row.from(&spec)
			res, err := svc.Launch(context.Background(), spec)
			if err != nil {
				t.Fatalf("Launch from an Exact run: %v", err)
			}
			awaitRunCompletion(t, res.Done, "the launched run did not finish")
			got := observeServiceRun(t, state, "run")
			format, protocol := store.ExactBirths.Binding()
			if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.Status != store.RunStatusFinished || got.ParentRunID != row.parent {
				t.Fatalf("the run reads format %d × protocol %d, status %s, parent %q; want a finished Exact × Incarnation birth with parent %q", got.FormatVersion, got.DataProtocol, got.Status, got.ParentRunID, row.parent)
			}
		})
	}
}

// TestRunviewReadersServeAnExactRun: the API, control, snapshot, launch and
// export readers of the run service read an Exact run through the read door
// (LoadRunCtx and a sample of its callers, the snapshots a run socket and an
// HTTP read build), where a bare read refuses it with
// store.ErrRunDataBindingRequired, and the control actions write it under the
// binding they observed, where a write without its binding is refused the
// same way. The export reads a run with no attempt from its file, and a
// launched run from its attempt snapshot under the binding the door
// observed; the launch's taken-id lookup sees an Exact run hold its ID as a
// legacy one does; a keyed submission judges the Exact run its key derives.
func TestRunviewReadersServeAnExactRun(t *testing.T) {
	storetest.RequireIncarnation(t)
	ctx := context.Background()
	observe := func(t *testing.T, svc *Service, id string) (context.Context, *store.Run) {
		t.Helper()
		bound, r, err := store.ObserveRun(ctx, svc.store, id)
		if err != nil {
			t.Fatalf("ObserveRun(%s): %v", id, err)
		}
		return bound, r
	}
	t.Run("an API read (LoadRunCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		r, err := svc.LoadRunCtx(ctx, "exact")
		if err != nil || r.ID != "exact" || r.DataProtocol != store.IncarnationRunData {
			t.Fatalf("LoadRunCtx = %+v, %v; want the Exact run", r, err)
		}
	})
	t.Run("a control action's pre-check (BumpLoopCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		if _, err := svc.BumpLoopCtx(ctx, "exact", BumpLoopRequest{LoopName: "l", Delta: 1}); !errors.Is(err, ErrRunNotHeld) {
			t.Fatalf("BumpLoopCtx on the Exact run no engine holds = %v, want its pre-check to read the run and the steer to answer %v", err, ErrRunNotHeld)
		}
	})
	t.Run("a snapshot (SnapshotCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		born := bornExact(t, svc, "exact", "")
		snap, err := svc.SnapshotCtx(ctx, "exact")
		if err != nil || snap.Run.ID != "exact" || snap.Run.BirthID != born.BirthID {
			t.Fatalf("SnapshotCtx = %+v, %v; want the Exact run's snapshot", snap, err)
		}
	})
	t.Run("an observation's snapshot (SnapshotWithoutReconcileCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		born := bornExact(t, svc, "exact", "")
		snap, err := svc.SnapshotWithoutReconcileCtx(ctx, "exact")
		if err != nil || snap.Run.ID != "exact" || snap.Run.BirthID != born.BirthID {
			t.Fatalf("SnapshotWithoutReconcileCtx = %+v, %v; want the Exact run's snapshot", snap, err)
		}
	})
	t.Run("a queued message (QueueMessage)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		msg, err := svc.QueueMessage(ctx, "exact", "hello")
		if err != nil {
			t.Fatalf("QueueMessage on the Exact run: %v", err)
		}
		bound, _ := observe(t, svc, "exact")
		queued, err := svc.store.ListQueuedMessages(bound, "exact")
		if err != nil || len(queued) != 1 || queued[0].ID != msg.ID || queued[0].Text != "hello" {
			t.Fatalf("the Exact run's queued messages = %+v, %v; want the one queued", queued, err)
		}
	})
	t.Run("an operator cancel (CancelInactiveCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", store.RunStatusQueued)
		flipped, err := svc.CancelInactiveCtx(ctx, "exact")
		if err != nil || !flipped {
			t.Fatalf("CancelInactiveCtx on the queued Exact run = %t, %v; want it cancelled", flipped, err)
		}
		if _, r := observe(t, svc, "exact"); r.Status != store.RunStatusCancelled {
			t.Fatalf("the Exact run is %s after the cancel, want %s", r.Status, store.RunStatusCancelled)
		}
	})
	t.Run("a rename (RenameRunCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		if _, err := svc.RenameRunCtx(ctx, "exact", "renamed"); err != nil {
			t.Fatalf("RenameRunCtx on the Exact run: %v", err)
		}
		if _, r := observe(t, svc, "exact"); r.Name != "renamed" {
			t.Fatalf("the Exact run is named %q after the rename, want %q", r.Name, "renamed")
		}
	})
	t.Run("a delete (DeleteRunCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		bound, _ := observe(t, svc, "exact")
		if err := svc.store.UpdateRunStatus(bound, "exact", store.RunStatusCancelled, ""); err != nil {
			t.Fatalf("fixture: end the Exact run: %v", err)
		}
		if err := svc.DeleteRunCtx(ctx, "exact"); err != nil {
			t.Fatalf("DeleteRunCtx on the ended Exact run: %v", err)
		}
		if _, _, err := store.ObserveRun(ctx, svc.store, "exact"); !errors.Is(err, store.ErrRunDeleted) && !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("ObserveRun after the delete = %v, want the run gone", err)
		}
	})
	t.Run("a merge (PerformMergeCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		_, err := svc.PerformMergeCtx(ctx, "exact", MergeRequest{})
		if err == nil || errors.Is(err, store.ErrRunDataBindingRequired) || !strings.Contains(err.Error(), "nothing to merge") {
			t.Fatalf("PerformMergeCtx on the Exact run without a storage branch = %v; want the run read and refused for its missing branch", err)
		}
	})
	t.Run("the merge preamble (GetMergeConflicts)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		_, err := svc.GetMergeConflicts(ctx, "exact")
		if err == nil || errors.Is(err, store.ErrRunDataBindingRequired) || !strings.Contains(err.Error(), "no resolvable repo root") {
			t.Fatalf("GetMergeConflicts on the Exact run without a repository = %v; want the run read and refused for its missing repository", err)
		}
	})
	t.Run("an async question's answer (AnswerInteractionCtx)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		bound, _ := observe(t, svc, "exact")
		if err := svc.store.WriteInteraction(bound, &store.Interaction{ID: "q1", RunID: "exact", NodeID: "ask", Kind: store.InteractionKindAsync, RequestedAt: time.Now().UTC()}); err != nil {
			t.Fatalf("fixture: ask the Exact run an async question: %v", err)
		}
		res, err := svc.AnswerInteractionCtx(ctx, "exact", "q1", "blue")
		if err != nil || res == nil || !res.Queued {
			t.Fatalf("AnswerInteractionCtx on the Exact run = %+v, %v; want the answer recorded and queued", res, err)
		}
		queued, err := svc.store.ListQueuedMessages(bound, "exact")
		if err != nil || len(queued) != 1 || queued[0].Text == "" {
			t.Fatalf("the Exact run's queued messages = %+v, %v; want the answer's delivery", queued, err)
		}
	})
	t.Run("the pending interactions (PendingAsyncInteractions)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		if pending, err := svc.PendingAsyncInteractions(ctx, "exact"); err != nil || len(pending) != 0 {
			t.Fatalf("PendingAsyncInteractions on the Exact run = %v, %v; want none pending", pending, err)
		}
	})
	t.Run("a workflow export (LoadWireWorkflowCtx)", func(t *testing.T) {
		svc, _, bot := exactReaderService(t)
		bornExactSpec(t, svc, store.RunCreateSpec{ID: "exact", WorkflowName: "birth", FilePath: bot})
		wf, err := svc.LoadWireWorkflowCtx(ctx, "exact")
		if err != nil || wf.Name != "service_birth" || wf.Provenance != "filesystem_legacy" {
			t.Fatalf("LoadWireWorkflowCtx on the Exact run = %+v, %v; want its workflow compiled from its file", wf, err)
		}
	})
	t.Run("a launched run's workflow export (LoadWireWorkflowCtx)", func(t *testing.T) {
		svc, state, bot := exactReaderService(t)
		res, err := svc.Launch(ctx, serviceBirthSpec(bot, "run", ""))
		if err != nil {
			t.Fatalf("Launch under an exact policy: %v", err)
		}
		awaitRunCompletion(t, res.Done, "the launched run did not finish")
		if got := observeServiceRun(t, state, "run"); got.DataProtocol != store.IncarnationRunData || len(got.Attempts) == 0 {
			t.Fatalf("the launched run reads protocol %d with %d attempts, want an Exact birth with an attempt — the export below would not read a snapshot under a binding", got.DataProtocol, len(got.Attempts))
		}
		wf, err := svc.LoadWireWorkflowCtx(ctx, "run")
		if err != nil || wf.Provenance != "attempt_snapshot" || wf.Attempt == nil || wf.Name != "service_birth" {
			t.Fatalf("LoadWireWorkflowCtx on the launched Exact run = %+v, %v; want its workflow read from its attempt snapshot", wf, err)
		}
	})
	t.Run("a launch naming an Exact run's ID (Launch)", func(t *testing.T) {
		svc, _, bot := exactReaderService(t)
		bornExact(t, svc, "exact", "")
		if _, err := svc.Launch(ctx, LaunchSpec{RunID: "exact", FilePath: bot}); !errors.Is(err, ErrRunIDTaken) {
			t.Fatalf("Launch under the Exact run's ID = %v, want %v", err, ErrRunIDTaken)
		}
	})
	t.Run("a keyed submission's run (AnswerSubmission)", func(t *testing.T) {
		svc, _, _ := exactReaderService(t)
		spec := LaunchSpec{SubmissionKey: "key"}
		id := SubmissionRunID("", spec.SubmissionKey)
		bornExact(t, svc, id, "")
		res, err := svc.AnswerSubmission(ctx, &spec)
		if err != nil || res == nil || !res.AlreadySubmitted || res.RunID != id {
			t.Fatalf("AnswerSubmission over the Exact run its key derives = %+v, %v; want the run answered as already submitted", res, err)
		}
	})
}
