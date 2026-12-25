//go:build iterion_exact

package runview

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestPipelineQueuedRootIsBornExactAndStartsOnItsBirth (ADR-181 D3, Exact
// P7a): on a store whose policy births exact, a root the concurrency cap
// parks is born queued, Exact × Incarnation, from the launch preimage of the
// engine the scheduler's start builds: it carries its launch facts from its
// birth. That start observes it through the read door, saves none of the
// launch facts the birth carries, finds the birth equal to its stamp and runs
// it to its end, its launch facts the birth's.
func TestPipelineQueuedRootIsBornExactAndStartsOnItsBirth(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	dir, workDir := t.TempDir(), t.TempDir()
	bot := writeServiceBirthBot(t, dir)
	state := filepath.Join(dir, "state")
	base, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	counted := &saveCountingStore{FilesystemRunStore: base, runID: "queued"}
	svc, err := NewService(state, WithStore(counted), WithLogger(iterlog.Nop()), WithWorkDir(workDir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopService(t, svc) })
	svc.pipelineQueue = newPipelineQueue(1)
	if admitted, _ := svc.pipelineQueue.admitOrEnqueue("holder", LaunchSpec{FilePath: bot}); !admitted {
		t.Fatal("the holder did not take the pipeline slot")
	}
	storetest.SetExactBirthsLedger(t, base, store.ExactBirthsApplied)
	storetest.SetExactBirthsLedger(t, counted, store.ExactBirthsApplied)
	res, err := svc.Launch(context.Background(), serviceBirthSpec(bot, "queued", ""))
	if err != nil {
		t.Fatalf("Launch over the pipeline cap: %v", err)
	}
	if res.QueuePosition != 1 {
		t.Fatalf("the launch reads queue position %d, want 1", res.QueuePosition)
	}
	format, protocol := store.ExactBirths.Binding()
	born := observeServiceRun(t, state, "queued")
	if store.ValueFormat(born.FormatVersion) != format || born.DataProtocol != protocol || born.Status != store.RunStatusQueued || born.CASVersion != 1 || born.BirthBudget == nil || born.LLMRoutePolicy == nil || born.PoolAttachment == nil || born.WorkflowHash == "" {
		t.Fatalf("the parked root reads format %d × protocol %d, status %s, version %d, birth budget %+v, route policy %+v, pool %+v, hash %q; want a queued Exact × Incarnation birth carrying its launch facts", born.FormatVersion, born.DataProtocol, born.Status, born.CASVersion, born.BirthBudget, born.LLMRoutePolicy, born.PoolAttachment, born.WorkflowHash)
	}
	done := startParkedRoot(t, svc, "queued", func() *store.Run { return observeServiceRun(t, state, "queued") })
	if done.Status != store.RunStatusFinished {
		t.Fatalf("the parked root ends %s: %s, want finished on its birth", done.Status, done.Error)
	}
	if born.ExecutionGrantEpoch != "" || done.ExecutionGrantEpoch == "" {
		t.Fatalf("the queued birth grant=%q and completed run grant=%q, want acquisition to stamp the grant", born.ExecutionGrantEpoch, done.ExecutionGrantEpoch)
	}
	if saves := counted.count(); saves != 0 {
		t.Fatalf("the parked root's start saved its whole document %d times before its pickup, want none: its birth carries its launch facts", saves)
	}
	// Every field but what the execution writes is the birth's.
	storetest.RequireSameRunRecord(t, born, done, "Status", "ExecutionContext.Workspace", "Admission", "Attempts", "Checkpoint", "WorkDir", "OutcomeSeq")
}

// saveCountingStore counts the whole-document saves (SaveRun) made through
// it of run runID while it is still queued: a start's writes before its
// pickup, never its execution's.
type saveCountingStore struct {
	*store.FilesystemRunStore
	runID string
	mu    sync.Mutex
	saves int
}

func (s *saveCountingStore) SaveRun(ctx context.Context, r *store.Run) error {
	if r != nil && r.ID == s.runID && r.Status == store.RunStatusQueued {
		s.mu.Lock()
		s.saves++
		s.mu.Unlock()
	}
	return s.FilesystemRunStore.SaveRun(ctx, r)
}

func (s *saveCountingStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves
}
