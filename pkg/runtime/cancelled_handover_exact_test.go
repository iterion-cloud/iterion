//go:build iterion_exact

package runtime

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type cancelAtExactClaim struct {
	*countingRunStore
	cancel func()
}

func (s *cancelAtExactClaim) Unwrap() store.RunStore { return s.countingRunStore }

func (s *cancelAtExactClaim) AcquireRunExecutionIf(ctx context.Context, id string, want store.RunExecutionExpectation, intent store.RunExecutionIntent) (store.RunExecutionAuthority, bool, error) {
	defer s.cancel()
	return s.countingRunStore.FilesystemRunStore.AcquireRunExecutionIf(ctx, id, want, intent)
}

// TestAnExactRunCancelledAtItsClaimIsHandedOver: the entry that born the run is
// refused before it is given the run's binding. The hand-over reads its own.
func TestAnExactRunCancelledAtItsClaimIsHandedOver(t *testing.T) {
	bg := context.Background()
	s, runs := exactCountingStore(t), &nodeRuns{}
	cancel := func() {
		bound, _, err := store.ObserveRun(bg, s.FilesystemRunStore, "run")
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := s.UpdateRunOutcome(bound, "run", store.RunStatusCancelled, "stop", store.RunOutcomeMeta{Code: store.FailureCancelled, PublisherCancel: true}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
			t.Fatalf("cancel: %v %v", ok, err)
		}
	}
	wf, exec := enginefixture.CompileBotText(t, handoverThreeBot), preparedAccountingExecutor{countedStub(runs, nil, "a", "b", "c")}
	err := New(wf, &cancelAtExactClaim{s, cancel}, exec, numericContractOptions(t)...).Run(bg, "run", nil)
	bound, r, oerr := store.ObserveRun(bg, s, "run")
	if oerr != nil {
		t.Fatal(oerr)
	}
	requireBornExact(t, r)
	if err == nil || r.CancelledActiveExecution || r.ExecutionGrantEpoch != "" {
		t.Fatalf("NOT_HANDED_OVER: %v mark=%v grant=%q", err, r.CancelledActiveExecution, r.ExecutionGrantEpoch)
	}
	if err := New(wf, s, exec, numericContractOptions(t)...).Resume(bound, "run", nil); err != nil || runs.of("a") != 1 {
		t.Fatalf("plain resume: %v a=%d", err, runs.of("a"))
	}
}
