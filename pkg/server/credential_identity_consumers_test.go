package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// Every reader that carries a run's Error out of the server — a forge
// comment or status, a board card, a schedule's record, an assistant's
// prompt — serves a stored park error without the capped key it named.

const consumerParkKey = "fpK9"

func consumerParkError() string {
	return "parked: the capacity place its admission reserved on " + consumerParkKey +
		" was taken while the queue redelivered it — the run resumes by itself once a slot frees"
}

func wantNoConsumerParkKey(t *testing.T, who, got string) {
	t.Helper()
	if strings.Contains(got, consumerParkKey) {
		t.Fatalf("%s carries the capped key %q: %q", who, consumerParkKey, got)
	}
	if !strings.Contains(got, "reserved on one of") {
		t.Fatalf("%s no longer carries the park's sentence: %q", who, got)
	}
}

func TestGateDeclineNotice_ParkErrorWithoutItsKey(t *testing.T) {
	wantNoConsumerParkKey(t, "the decline notice", gateDeclineNoticeBody(&store.Run{Error: consumerParkError()}))
}

func TestGatePauseCause_ParkErrorWithoutItsKey(t *testing.T) {
	wantNoConsumerParkKey(t, "the pause notice's cause", gatePauseCause(&store.Run{Error: consumerParkError()}))
}

func TestGateInterruptedDescription_ParkErrorWithoutItsKey(t *testing.T) {
	wantNoConsumerParkKey(t, "the interrupted commit status", gateInterruptedDescriptionFor(&store.Run{Error: consumerParkError()}))
}

// seedAssistantRun writes run runID with runError and events into a fresh
// filesystem store.
func seedAssistantRun(t *testing.T, runID, runError string, events ...store.Event) store.RunStore {
	t.Helper()
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run, err := rs.CreateRun(ctx, runID, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = store.RunStatusFailedResumable
	run.Error = runError
	if err := rs.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	for _, evt := range events {
		if _, err := rs.AppendEvent(ctx, runID, evt); err != nil {
			t.Fatal(err)
		}
	}
	return rs
}

// The run context stamped into an assistant's prompt: the run's own Error.
func TestAssistantRunContext_RunErrorWithoutItsKey(t *testing.T) {
	rs := seedAssistantRun(t, "run-assist", consumerParkError())
	got, err := loadAssistantRun(context.Background(), "run-assist", rs)
	if err != nil {
		t.Fatal(err)
	}
	wantNoConsumerParkKey(t, "the assistant's run context", got.Error)
}

// The same context read from the run_failed event when the run's Error is
// empty.
func TestAssistantRunContext_FailedEventErrorWithoutItsKey(t *testing.T) {
	rs := seedAssistantRun(t, "run-assist-evt", "", store.Event{
		Type: store.EventRunFailed, NodeID: "n1",
		Data: map[string]any{"code": string(store.FailureCredSlotWait), "error": consumerParkError()},
	})
	got, err := loadAssistantRun(context.Background(), "run-assist-evt", rs)
	if err != nil {
		t.Fatal(err)
	}
	wantNoConsumerParkKey(t, "the assistant's run context (run_failed)", got.Error)
}

// A run's outcome is stamped onto the record that launched it (a schedule,
// a trigger subscription, a webhook delivery, a board card), which its
// team's members read.
func TestRunOutcomeSpine_ParkErrorWithoutItsKey(t *testing.T) {
	f := newSpineFixture(t)
	const scheduleID, tenantID = "sched-parked", "tenant-A"
	f.seedSchedule(t, scheduleID, tenantID)
	now := time.Now().UTC()
	f.seedRun(t, "run-parked-outcome", tenantID, scheduleID,
		store.RunStatusFailed, consumerParkError(), store.FailureCredSlotWait, now.Add(-30*time.Minute))
	f.srv.stampRunOutcome(context.Background(), "run-parked-outcome", time.Time{})
	got, err := f.sched.Get(context.Background(), scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastRunID != "run-parked-outcome" {
		t.Fatalf("the schedule was not stamped: LastRunID=%q", got.LastRunID)
	}
	wantNoConsumerParkKey(t, "the schedule's last run error", got.LastRunError)
}

// A pipeline board card shows its run's failure to every reader of the board.
func TestPipelineBoardCard_ParkErrorWithoutItsKey(t *testing.T) {
	env := newPipelineBoardTestEnv(t)
	run := env.seedRun(t, "run-parked-card", "review", store.RunStatusFailedResumable, func(r *store.Run) {
		r.Error = consumerParkError()
	})
	card := findPipelineCard(t, env.projection(t).Cards, "run:"+run.ID)
	wantNoConsumerParkKey(t, "the pipeline board card", card.Error)
}
