package cloudsched

import (
	"strings"
	"testing"
	"time"
)

// scheduleParkError is a run Error a runner wrote when a capacity park lost
// its place, in the form that named the capped key; a schedule row keeps a
// copy of it until its next run settles.
const scheduleParkError = "parked: the capacity place its admission reserved on fp-sched-capped was taken while the queue redelivered it — the run resumes by itself once a slot frees"

func TestScheduleForRead_UnnamesTheKeyAndLeavesTheRow(t *testing.T) {
	rows := []ScheduledBot{{ID: "sb-1", LastRunError: scheduleParkError}, {ID: "sb-2", LastRunError: "provider 401"}}
	got := SchedulesForRead(rows)
	if strings.Contains(got[0].LastRunError, "fp-sched-capped") || !strings.Contains(got[0].LastRunError, "one of its capped credentials") {
		t.Fatalf("SchedulesForRead[0].LastRunError = %q, want the sentence with its key unnamed", got[0].LastRunError)
	}
	if got[1].LastRunError != "provider 401" {
		t.Fatalf("an error naming no key changed: %q", got[1].LastRunError)
	}
	if rows[0].LastRunError != scheduleParkError {
		t.Fatalf("the caller's row was edited: %q", rows[0].LastRunError)
	}
}

// The stall alert leaves the server for the operator's channel: the copied
// run Error it quotes names no key.
func TestAssessScheduleStall_TheAlertNamesNoKey(t *testing.T) {
	now := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	sb := ScheduledBot{ID: "sb-1", BotID: "feed-watch", Cron: "0 7 * * *", NextFireAt: now.Add(22 * time.Hour),
		LastRunID: "run-park", LastRunStatus: "failed_resumable", LastRunError: scheduleParkError, LastRunErrorCode: "CRED_SLOT_WAIT"}
	stall := AssessScheduleStall(sb, now, 2*time.Hour)
	if stall == nil || stall.Cause != StallRunFailed {
		t.Fatalf("stall = %+v, want a run_failed stall", stall)
	}
	if strings.Contains(stall.Reason, "fp-sched-capped") {
		t.Fatalf("the stall alert quotes the capped key: %q", stall.Reason)
	}
	if !strings.Contains(stall.Reason, "one of its capped credentials") {
		t.Fatalf("the stall alert lost the park's sentence: %q", stall.Reason)
	}
}
