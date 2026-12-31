package runview

import (
	"context"
	"reflect"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Let the real store decide the cancel after a transition races the initial read.
type transitionBeforeCancelStore struct {
	*store.FilesystemRunStore
	transition func()
}

func (s transitionBeforeCancelStore) UpdateRunOutcome(ctx context.Context, id string, status store.RunStatus, msg string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, error) {
	s.transition()
	return s.FilesystemRunStore.UpdateRunOutcome(ctx, id, status, msg, meta, from)
}

func TestCancelInactive_DoesNotCancelAfterStatusChanged(t *testing.T) {
	for _, next := range []store.RunStatus{store.RunStatusFinished, store.RunStatusRunning} {
		t.Run(string(next), func(t *testing.T) {
			ctx := t.Context()
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fs.CreateRun(ctx, "r", "wf", nil); err != nil {
				t.Fatal(err)
			}
			set := func(status store.RunStatus) {
				t.Helper()
				if err := fs.UpdateRunStatus(ctx, "r", status, ""); err != nil {
					t.Fatal(err)
				}
			}
			set(store.RunStatusPausedOperator)
			svc := &Service{store: transitionBeforeCancelStore{fs, func() { set(next) }}, logger: iterlog.Nop()}
			ok, err := svc.CancelInactive("r")
			if ok || err == nil || runtime.IsAmbiguousEffect(err) {
				t.Errorf("CancelInactive = %t, %v, want a refusal after status changed", ok, err)
			}
			after, err := fs.LoadRun(ctx, "r")
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != next {
				t.Errorf("cancel overwrote %s with %s", next, after.Status)
			}
		})
	}
}

func TestCancelInactive_ReportsAmbiguousEffect(t *testing.T) {
	for _, when := range []string{"before read", "between read and write"} {
		t.Run(when, func(t *testing.T) {
			ctx := t.Context()
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fs.CreateRun(ctx, "r", "wf", nil); err != nil {
				t.Fatal(err)
			}
			load := func() *store.Run {
				t.Helper()
				r, err := fs.LoadRun(ctx, "r")
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			const detail = "private command detail"
			var before *store.Run
			fail := func() {
				t.Helper()
				if err := fs.FailRunResumable(ctx, "r", &store.Checkpoint{NodeID: "effect"}, detail, store.FailureAmbiguousEffect); err != nil {
					t.Fatal(err)
				}
				before = load()
			}
			svc := &Service{store: fs, logger: iterlog.Nop()}
			if when == "before read" {
				fail()
			} else {
				if err := fs.UpdateRunStatus(ctx, "r", store.RunStatusPausedOperator, ""); err != nil {
					t.Fatal(err)
				}
				svc.store = transitionBeforeCancelStore{fs, fail}
			}

			ok, err := svc.CancelInactive("r")
			if ok || !runtime.IsAmbiguousEffect(err) {
				t.Errorf("CancelInactive = %t, %v, want false and AMBIGUOUS_EFFECT", ok, err)
			}
			if err != nil && strings.Contains(err.Error(), detail) {
				t.Error("cancel refusal echoed the run's failure detail")
			}
			after := load()
			if after.Status != store.RunStatusFailedResumable || after.FailureCode != store.FailureAmbiguousEffect || !reflect.DeepEqual(before, after) {
				t.Errorf("cancel changed the run (status=%s, code=%s)", after.Status, after.FailureCode)
			}
		})
	}
}
