package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A launch restores a checkpoint with no node twice, on either side of
// run_started. Refuse the second read with the run's context still live.
type refusingLaunchLedger struct {
	store.SpendStore
	reads int
	fail  func() error
}

func (s *refusingLaunchLedger) LoadDailySpend(ctx context.Context, date string) (*store.DailySpend, error) {
	s.reads++
	if s.reads == 2 {
		return nil, s.fail()
	}
	return s.SpendStore.LoadDailySpend(ctx, date)
}

func TestLaunchRecordsCorrectionAccountingFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		iterations int
		started    int
		superseded bool
	}{
		{"invalid checkpoint before run_started", -1, 0, false},
		{"ledger refusal after run_started", 0, 1, false},
		{"successor owns the run", 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "launch-refusal"
			wf := setupStopWorkflow()
			if _, err := fs.CreateRun(ctx, id, wf.Name, nil); err != nil {
				t.Fatal(err)
			}
			if err := fs.SaveCheckpoint(ctx, id, &store.Checkpoint{BudgetIterationsUsed: tc.iterations}); err != nil {
				t.Fatal(err)
			}
			refusal := errors.New("daily ledger unavailable")
			var held *store.Run
			ledger := &refusingLaunchLedger{SpendStore: fs, fail: func() error {
				if tc.superseded {
					held, _ = acquireSuccessor(t, fs, id)
				}
				return refusal
			}}
			e := New(wf, fs, preparedAccountingExecutor{newStubExecutor()},
				WithDailyCap(NewDailyCapGuard(ledger, nil, DailyCapConfig{MaxCostPerDayUSD: 20})))
			err = e.Run(ctx, id, nil)
			got := loadEndedRun(t, fs, id)
			starts, failures, nodes := countEvents(got, store.EventRunStarted), countEvents(got, store.EventRunFailed), countEvents(got, store.EventNodeStarted)
			t.Logf("status=%s run_started=%d run_failed=%d node_started=%d", got.status, starts, failures, nodes)
			if starts != tc.started || nodes != 0 {
				t.Fatalf("want %d run_started and no nodes, got %v, Run = %v", tc.started, got.events, err)
			}
			if tc.superseded {
				if held == nil {
					t.Fatal("the ledger read did not install a successor")
				}
				checkSuccessorIntact(t, fs, id, held, err)
				return
			}
			if tc.started == 0 {
				if err == nil || err.Error() != "output correction: invalid checkpoint accounting" {
					t.Fatalf("want the checkpoint refusal, got %v", err)
				}
			} else if !errors.Is(err, refusal) {
				t.Fatalf("want the ledger refusal, got %v", err)
			}
			if got.status != store.RunStatusFailed || got.run.Error != "correction accounting: "+err.Error() ||
				failures != 1 || got.runFailed["phase"] != "correction accounting" || got.runFailed["error"] != got.run.Error {
				t.Fatalf("want one recorded setup failure, got %s %q, run_failed = %v", got.status, got.run.Error, got.runFailed)
			}
		})
	}
}
