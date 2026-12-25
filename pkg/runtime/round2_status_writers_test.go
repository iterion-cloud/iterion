package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

type firstOutcomeErrorStore struct {
	store.RunStore
	calls int
}

func (s *firstOutcomeErrorStore) Unwrap() store.RunStore { return s.RunStore }

func (s *firstOutcomeErrorStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, msg string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	s.calls++
	if s.calls == 1 {
		return false, "", errReviewOutcomeStorage
	}
	return store.AsRunOutcomeCASStore(s.RunStore).UpdateRunOutcomeIf(ctx, id, expected, status, msg, meta, from)
}

func TestFirstCheckpointFailureOutcomeStorageErrorIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*statusWriterFixture) error
	}{
		{"budget-checkpoint", func(f *statusWriterFixture) error {
			return f.e.failRunErrWithCheckpoint(f.rs, "step", &RuntimeError{Code: ErrCodeBudgetExceeded, Message: "cap hit"})
		}},
		{"plain-checkpoint", func(f *statusWriterFixture) error {
			return f.e.failRunWithCheckpoint(f.rs, "step", "step failed")
		}},
		{"deliberate", func(f *statusWriterFixture) error {
			return f.e.failRunDeliberate(f.rs, "fail", failNodeOutcome{reason: "refused", code: store.FailureFailNode})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusWriterFixture(t)
			failure := &firstOutcomeErrorStore{RunStore: f.s}
			f.e.store = failure
			err := tc.write(f)
			if !errors.Is(err, errReviewOutcomeStorage) {
				t.Fatalf("STORAGE_ERROR_ACKED: returned %v, want the first outcome storage error", err)
			}
			if failure.calls != 1 {
				t.Fatalf("STORAGE_ERROR_FELL_BACK: %d outcome writes, want one", failure.calls)
			}
			run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if run.Status != store.RunStatusRunning {
				t.Fatalf("FAILED_OUTCOME_CHANGED_STATUS: %s/%s", run.Status, run.FailureCode)
			}
			if events := endEvents(t, f.fs, statusWriterRun); len(events) != 0 {
				t.Fatalf("FAILED_OUTCOME_ANNOUNCED: %v", events)
			}
			if f.hooks != 0 {
				t.Fatalf("FAILED_OUTCOME_HOOKED: %d", f.hooks)
			}
		})
	}
}

type checkpointErrorStore struct{ store.RunStore }

func (s checkpointErrorStore) Unwrap() store.RunStore { return s.RunStore }
func (s checkpointErrorStore) SaveCheckpoint(context.Context, string, *store.Checkpoint) error {
	return errReviewOutcomeStorage
}

func TestOperatorPauseCheckpointStorageErrorIsRetried(t *testing.T) {
	f := newStatusWriterFixture(t)
	f.e.store = checkpointErrorStore{RunStore: f.s}
	err := f.e.pauseOperatorWithCheckpoint(f.rs, "step", "operator", "", nil)
	if !errors.Is(err, errReviewOutcomeStorage) {
		t.Fatalf("CHECKPOINT_ERROR_ACKED: returned %v, want checkpoint storage error", err)
	}
	run, loadErr := f.fs.LoadRun(context.Background(), statusWriterRun)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if run.Status != store.RunStatusRunning || checkpointNode(run) != "campaign" {
		t.Fatalf("CHECKPOINT_ERROR_PAUSED: status=%s checkpoint=%s", run.Status, checkpointNode(run))
	}
	if events := endEvents(t, f.fs, statusWriterRun); len(events) != 0 {
		t.Fatalf("CHECKPOINT_ERROR_ANNOUNCED: %v", events)
	}
}
