package runview

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The run readers of this package that write nothing to the run they read
// observe its header without the run's write lock (store.LockFreeObservation):
// a launch's taken-id lookup, a keyed submission's lookup of the run its key
// derives, the launch-source reading of a parent and of a delegation source
// (launchSourceFacts), the workflow export, the run's read (LoadRunCtx), a
// snapshot (SnapshotCtx: its merge reconciliation's read and BuildSnapshot's),
// the pending async interactions, the merge conflicts listing and the staging
// of a conflict's resolution. On the filesystem store the
// read door's default observation takes that lock: it waits up to 10 s on a
// held one, then refuses, and it leaves its file under .run-write-locks, even
// for a run the store never held. Each witness runs on the service's own
// filesystem store, with no decorator between the service and the store, so a
// reader reaches the store's lock-free observation as it does in production.

// lockFreeReaderService is a service on its own filesystem store in a fresh
// directory, that directory, and a bot a launch on the service runs, written
// outside the store.
func lockFreeReaderService(t *testing.T) (svc *Service, dir, bot string) {
	t.Helper()
	dir = t.TempDir()
	bot = writeServiceBirthBot(t, t.TempDir())
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithWorkDir(gittest.SourceRepo(t)))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { stopService(t, svc) })
	storetest.RequireNoRunWriteLocks(t, dir)
	return svc, dir, bot
}

// TestRunReadersPlantNoLockFileForARunTheStoreNeverHeld: each reader asks the
// store about a run it never held and leaves no run write lock file behind.
func TestRunReadersPlantNoLockFileForARunTheStoreNeverHeld(t *testing.T) {
	ctx := store.WithIdentity(context.Background(), "team-a", "owner-1")
	t.Run("the workflow export", func(t *testing.T) {
		svc, dir, _ := lockFreeReaderService(t)
		if _, err := svc.LoadWireWorkflowCtx(ctx, "never-born"); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("the export of a run the store never held = %v, want ErrRunNotFound", err)
		}
		storetest.RequireNoRunWriteLocks(t, dir)
	})
	t.Run("a keyed submission's lookup", func(t *testing.T) {
		svc, dir, _ := lockFreeReaderService(t)
		spec := LaunchSpec{SubmissionKey: "never-submitted"}
		if res, err := svc.AnswerSubmission(ctx, &spec); err != nil || res != nil {
			t.Fatalf("AnswerSubmission over a key no run holds = %+v, %v; want the launch still owed (nil, nil)", res, err)
		}
		storetest.RequireNoRunWriteLocks(t, dir)
	})
	for _, src := range []struct{ role, parent, delegation string }{
		{role: "a parent", parent: "never-born"},
		{role: "a delegation source", delegation: "never-born"},
	} {
		t.Run("the launch-source reading of "+src.role, func(t *testing.T) {
			svc, dir, _ := lockFreeReaderService(t)
			_, err := svc.LaunchSourceAdmission(ctx, src.parent, src.delegation)
			if !errors.Is(err, store.ErrChildParentUnreadable) || !errors.Is(err, store.ErrRunNotFound) {
				t.Fatalf("the admission of a launch from a run the store never held = %v, want ErrChildParentUnreadable over ErrRunNotFound", err)
			}
			storetest.RequireNoRunWriteLocks(t, dir)
		})
	}
	for _, reader := range []struct {
		name string
		read func(svc *Service) error
	}{
		{"the run's read (LoadRunCtx)", func(svc *Service) error {
			_, err := svc.LoadRunCtx(ctx, "never-born")
			return err
		}},
		{"a snapshot (SnapshotCtx)", func(svc *Service) error {
			_, err := svc.SnapshotCtx(ctx, "never-born")
			return err
		}},
		{"the pending async interactions", func(svc *Service) error {
			_, err := svc.PendingAsyncInteractions(ctx, "never-born")
			return err
		}},
		{"the merge conflicts listing", func(svc *Service) error {
			_, err := svc.GetMergeConflicts(ctx, "never-born")
			return err
		}},
		{"the staging of a conflict's resolution", func(svc *Service) error {
			return svc.ResolveMergeConflictFile(ctx, "never-born", "f.txt", "resolved")
		}},
	} {
		t.Run(reader.name, func(t *testing.T) {
			svc, dir, _ := lockFreeReaderService(t)
			if err := reader.read(svc); !errors.Is(err, store.ErrRunNotFound) {
				t.Fatalf("%s of a run the store never held = %v, want ErrRunNotFound", reader.name, err)
			}
			storetest.RequireNoRunWriteLocks(t, dir)
		})
	}
	// The bot the launch names does not exist: the launch stops at its
	// compile, after the taken-id lookup and before anything writes a run.
	t.Run("a launch's taken-id lookup", func(t *testing.T) {
		svc, dir, _ := lockFreeReaderService(t)
		missing := filepath.Join(t.TempDir(), "missing.bot")
		res, err := svc.Launch(ctx, LaunchSpec{FilePath: missing, RunID: "never-born"})
		if res != nil && res.Done != nil {
			<-res.Done
		}
		if err == nil || errors.Is(err, ErrRunIDTaken) {
			t.Fatalf("the launch of a missing bot under an id no run holds = %v, want its compile refusal", err)
		}
		storetest.RequireNoRunWriteLocks(t, dir)
	})
}

// holdRunWriteLock creates run id on svc's store under ctx, which records the
// tenant ctx carries, and holds the run's write lock until t ends.
func holdRunWriteLock(t *testing.T, ctx context.Context, svc *Service, dir, id string) {
	t.Helper()
	if _, err := svc.store.CreateRun(ctx, id, "seeded", nil); err != nil {
		t.Fatalf("create run %s: %v", id, err)
	}
	lock, err := store.AcquireFileLock(filepath.Join(dir, ".run-write-locks", id), "the test holds the run's write lock")
	if err != nil {
		t.Fatalf("hold run %s's write lock: %v", id, err)
	}
	t.Cleanup(func() {
		if err := lock.Unlock(); err != nil {
			t.Errorf("release run %s's write lock: %v", id, err)
		}
	})
}

// TestRunReadersAnswerPastAHeldRunWriteLock: each reader reads a run whose
// write lock another writer holds, and answers from the run's record. The
// default observation would refuse the read once its 10 s wait on the lock
// ran out.
func TestRunReadersAnswerPastAHeldRunWriteLock(t *testing.T) {
	ctx := store.WithIdentity(context.Background(), "team-a", "owner-1")
	t.Run("the workflow export", func(t *testing.T) {
		svc, dir, _ := lockFreeReaderService(t)
		holdRunWriteLock(t, ctx, svc, dir, "held")
		start := time.Now()
		_, err := svc.LoadWireWorkflowCtx(ctx, "held")
		var unavailable *WorkflowUnavailable
		if !errors.As(err, &unavailable) || unavailable.Code != "workflow_source_missing" {
			t.Fatalf("the export of a run whose write lock is held = %v after %s, want the record's answer (workflow_source_missing: the run records no source)", err, time.Since(start))
		}
	})
	// The key's run was created under the caller's tenant: it is handed back
	// as already submitted (ClassifySubmission).
	t.Run("a keyed submission's lookup", func(t *testing.T) {
		svc, dir, _ := lockFreeReaderService(t)
		const key = "held-key"
		runID := SubmissionRunID("team-a", key)
		holdRunWriteLock(t, ctx, svc, dir, runID)
		spec := LaunchSpec{SubmissionKey: key}
		start := time.Now()
		res, err := svc.AnswerSubmission(ctx, &spec)
		if err != nil || res == nil || !res.AlreadySubmitted || res.RunID != runID {
			t.Fatalf("AnswerSubmission over the key of a run whose write lock is held = %+v, %v after %s; want run %s handed back as already submitted", res, err, time.Since(start), runID)
		}
	})
	for _, src := range []struct{ role, parent, delegation string }{
		{role: "a parent", parent: "held"},
		{role: "a delegation source", delegation: "held"},
	} {
		t.Run("the launch-source reading of "+src.role, func(t *testing.T) {
			svc, dir, _ := lockFreeReaderService(t)
			holdRunWriteLock(t, ctx, svc, dir, "held")
			start := time.Now()
			adm, err := svc.LaunchSourceAdmission(ctx, src.parent, src.delegation)
			if err != nil || !adm.Trust.Trusted() {
				t.Fatalf("the admission of a launch from a run whose write lock is held = %+v, %v after %s; want the run's trusted record", adm, err, time.Since(start))
			}
		})
	}
	t.Run("a launch's taken-id lookup", func(t *testing.T) {
		svc, dir, bot := lockFreeReaderService(t)
		holdRunWriteLock(t, ctx, svc, dir, "held")
		start := time.Now()
		res, err := svc.Launch(ctx, LaunchSpec{FilePath: bot, RunID: "held"})
		if res != nil && res.Done != nil {
			<-res.Done
		}
		if !errors.Is(err, ErrRunIDTaken) {
			t.Fatalf("a launch naming a run whose write lock is held = %v after %s, want ErrRunIDTaken", err, time.Since(start))
		}
	})
}
