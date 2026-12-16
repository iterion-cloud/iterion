//go:build iterion_exact

package runview

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestPipelineQueuedRootIsBornExactAndStartsOnItsBirth (ADR-181 D3, Exact
// P7a): on a store whose policy births exact, a root the concurrency cap
// parks is born queued, Exact × Incarnation, from the launch preimage of the
// engine the scheduler's start builds: it carries its launch facts from its
// birth. That start observes it through the read door, finds the birth equal
// to its stamp and runs it to its end, its launch facts the birth's.
func TestPipelineQueuedRootIsBornExactAndStartsOnItsBirth(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	svc, bot, state, _ := queuedBirthService(t)
	storetest.SetExactBirthsLedger(t, svc.store, store.ExactBirthsApplied)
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
	// Every field but what the execution writes is the birth's.
	storetest.RequireSameRunRecord(t, born, done, "Status", "ExecutionContext.Workspace", "Admission", "Attempts", "Checkpoint", "WorkDir", "OutcomeSeq")
}
