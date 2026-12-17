//go:build iterion_exact

package runview

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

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

// TestRunviewReadersServeAnExactRun: the launch and export readers of the
// run service read an Exact run through the read door, where a bare read
// refuses it with store.ErrRunDataBindingRequired: the workflow export (of a
// run with no attempt, compiled from its file, and of a launched run, read
// from its attempt snapshot under the binding the door observed), the
// launch's taken-id lookup (an Exact run holds its ID as a legacy one does)
// and the run a keyed submission's key derives.
func TestRunviewReadersServeAnExactRun(t *testing.T) {
	storetest.RequireIncarnation(t)
	ctx := context.Background()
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
