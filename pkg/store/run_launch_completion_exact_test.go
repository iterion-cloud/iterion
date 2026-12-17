//go:build iterion_exact

package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (GrantExactBirthsInTest).

// exactCompletionStore is a filesystem store whose birth policy is exact.
func exactCompletionStore(t *testing.T) *FilesystemRunStore {
	t.Helper()
	grantExactBirths(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	return s
}

// keyedLaunch freezes launch as a keyed launch's attempt: queued, recording
// its submission attempt (RecordSubmissionAttempt), as a cloud launch's
// phase 0 does.
func keyedLaunch(t *testing.T, ctx context.Context, launch Run) *RunLaunchPreimage {
	t.Helper()
	launch.Status = RunStatusQueued
	p, err := FreezeRunLaunch(ctx, &launch)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RecordSubmissionAttempt(); err != nil {
		t.Fatal(err)
	}
	return p
}

// bornKeyed births launch as a keyed launch on s and returns its run as
// ObserveRun reads it, Exact × Incarnation, with ctx bound to it.
func bornKeyed(t *testing.T, ctx context.Context, s RunStore, launch Run) (context.Context, *Run) {
	t.Helper()
	if _, err := PersistLaunchBirth(ctx, s, keyedLaunch(t, ctx, launch)); err != nil {
		t.Fatalf("birth of %s: %v", launch.ID, err)
	}
	bound, r, err := ObserveRun(ctx, s, launch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if format, protocol := ExactBirths.Binding(); ValueFormat(r.FormatVersion) != format || r.DataProtocol != protocol || r.BirthID == "" {
		t.Fatalf("run %s is born format %d × protocol %d, birth %q: want Exact × Incarnation", r.ID, r.FormatVersion, r.DataProtocol, r.BirthID)
	}
	pastBirth(t, r)
	return bound, r
}

// pastBirth returns once the wall clock reads a millisecond after r's queued
// instant: a completion sealed from then on is queued after it.
func pastBirth(t *testing.T, r *Run) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !time.Now().UTC().Truncate(time.Millisecond).After(*r.QueuedAt) {
		if time.Now().After(deadline) {
			t.Fatalf("the wall clock never passed %v", r.QueuedAt)
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// requireCompletionOf fails unless completed is a completion of born, as a
// store wrote it: what the birth minted kept, the next version, a new queued
// attempt recorded as its submission's.
func requireCompletionOf(t *testing.T, completed, born *Run) {
	t.Helper()
	if completed.BirthID != born.BirthID || completed.FormatVersion != born.FormatVersion || completed.DataProtocol != born.DataProtocol {
		t.Fatalf("the completion of %s is birth %q, format %d × protocol %d: want its birth's %q, %d × %d", born.ID, completed.BirthID, completed.FormatVersion, completed.DataProtocol, born.BirthID, born.FormatVersion, born.DataProtocol)
	}
	if completed.ExecutionEpoch != born.ExecutionEpoch || !completed.CreatedAt.Equal(born.CreatedAt) {
		t.Fatalf("the completion of %s holds epoch %q created %v: want its birth's %q, %v", born.ID, completed.ExecutionEpoch, completed.CreatedAt, born.ExecutionEpoch, born.CreatedAt)
	}
	if completed.CASVersion != born.CASVersion+1 || completed.Status != RunStatusQueued {
		t.Fatalf("the completion of %s is %s at version %d, want queued at version %d", born.ID, completed.Status, completed.CASVersion, born.CASVersion+1)
	}
	if completed.QueuedAt == nil || !completed.QueuedAt.After(*born.QueuedAt) || completed.SubmissionAttemptAt == nil || !completed.SubmissionAttemptAt.Equal(*completed.QueuedAt) {
		t.Fatalf("the completion of %s is queued %v, submission attempt %v: want a queued attempt after the birth's (%v), recorded as its submission's", born.ID, completed.QueuedAt, completed.SubmissionAttemptAt, born.QueuedAt)
	}
}

// TestALaunchCompletionKeepsWhatItsBirthMinted is ADR-181 D3's "a
// completion never mints" on the filesystem store: the completion of a keyed
// launch born Exact × Incarnation writes the new attempt's launch (its
// inputs) over the run, which keeps its birth identity, format, protocol,
// execution epoch and creation instant, at the next version, queued anew.
// The receipt is the run the store reads back.
func TestALaunchCompletionKeepsWhatItsBirthMinted(t *testing.T) {
	s := exactCompletionStore(t)
	ctx := t.Context()
	bound, born := bornKeyed(t, ctx, s, Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "first"}})
	receipt, err := PersistLaunchCompletion(bound, s, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "second"}}), born)
	if err != nil {
		t.Fatalf("the completion of a keyed launch born Exact × Incarnation: %v", err)
	}
	_, completed, err := ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireCompletionOf(t, completed, born)
	if completed.Inputs["attempt"] != "second" {
		t.Fatalf("the completed run holds inputs %v, want the new attempt's", completed.Inputs)
	}
	if receipt.BirthID != completed.BirthID || receipt.CASVersion != completed.CASVersion || !receipt.QueuedAt.Equal(*completed.QueuedAt) {
		t.Fatalf("the receipt is birth %q at version %d queued %v, the store reads birth %q at version %d queued %v", receipt.BirthID, receipt.CASVersion, receipt.QueuedAt, completed.BirthID, completed.CASVersion, completed.QueuedAt)
	}
}

// TestALaunchCompletionIsConditionalOnTheVersionItRead: two completions of
// the run read at one version, sealed before either writes; the first
// written wins and the second is refused, typed (ErrRunConflict), the run
// left as the first wrote it. Through PersistLaunchCompletion a third,
// sealed on the same stale read, is refused and hands out no receipt.
func TestALaunchCompletionIsConditionalOnTheVersionItRead(t *testing.T) {
	s := exactCompletionStore(t)
	ctx := t.Context()
	bound, born := bornKeyed(t, ctx, s, Run{ID: "keyed", WorkflowName: "wf"})
	first, err := s.ResolveRunLaunchCompletion(ctx, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "first"}}), born)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.ResolveRunLaunchCompletion(ctx, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"attempt": "second"}}), born)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Write(bound); err != nil {
		t.Fatalf("the first completion: %v", err)
	}
	won, err := os.ReadFile(s.runJSONPath("keyed"))
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Write(bound); !errors.Is(err, ErrRunConflict) {
		t.Fatalf("a second completion of the run read at version %d, written after the first: %v, want ErrRunConflict", born.CASVersion, err)
	}
	if receipt, err := PersistLaunchCompletion(bound, s, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf"}), born); !errors.Is(err, ErrRunConflict) || receipt != nil {
		t.Fatalf("a completion on a stale read through PersistLaunchCompletion: receipt %v, %v: want ErrRunConflict and no receipt", receipt, err)
	}
	after, err := os.ReadFile(s.runJSONPath("keyed"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, won) || !bytes.Equal(after, first.Encoding()) {
		t.Fatalf("the refused completions moved the run the first wrote:\n%s\nwant:\n%s", after, won)
	}
	_, completed, err := ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireCompletionOf(t, completed, born)
	if completed.Inputs["attempt"] != "first" {
		t.Fatalf("the run holds inputs %v, want the first completion's", completed.Inputs)
	}
}

// TestALaunchCompletionRefusesAnotherWriteOnceValue: a completion whose
// launch states another value than the run holds of a launch field a
// whole-document save never changes once written (the lane's forge
// provider here, or none) is refused by CheckLaunchCompletion on its frozen,
// unadmitted launch, then before it is sealed, and the run is left as its
// birth wrote it; a launch that restates the run's value passes the check
// and completes it.
func TestALaunchCompletionRefusesAnotherWriteOnceValue(t *testing.T) {
	s := exactCompletionStore(t)
	ctx := t.Context()
	bound, born := bornKeyed(t, ctx, s, Run{ID: "keyed", WorkflowName: "wf", CloneForgeProvider: "github"})
	before, err := os.ReadFile(s.runJSONPath("keyed"))
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"gitlab", ""} {
		if err := CheckLaunchCompletion(keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", CloneForgeProvider: other}), born); !errors.Is(err, ErrRunLaunchPreimage) {
			t.Fatalf("the check, at phase 0, of a completion stating the forge provider %q over a run born with %q: %v, want ErrRunLaunchPreimage", other, born.CloneForgeProvider, err)
		}
		if _, err := PersistLaunchCompletion(bound, s, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", CloneForgeProvider: other}), born); !errors.Is(err, ErrRunLaunchPreimage) {
			t.Fatalf("a completion stating the forge provider %q over a run born with %q: %v, want ErrRunLaunchPreimage", other, born.CloneForgeProvider, err)
		}
	}
	if after, err := os.ReadFile(s.runJSONPath("keyed")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the refused completions moved the run (%v):\n%s\nwant:\n%s", err, after, before)
	}
	if err := CheckLaunchCompletion(keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", CloneForgeProvider: "github"}), born); err != nil {
		t.Fatalf("the check, at phase 0, of a completion restating the run's forge provider: %v", err)
	}
	if _, err := PersistLaunchCompletion(bound, s, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf", CloneForgeProvider: "github"}), born); err != nil {
		t.Fatalf("a completion restating the run's forge provider: %v", err)
	}
	_, completed, err := ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatal(err)
	}
	requireCompletionOf(t, completed, born)
}

// TestALaunchCompletionRefusesInexactInputsOfAnExactRun: a run born Exact ×
// Incarnation records its inputs exactly, so a completion whose launch holds
// an input the exact codec refused at phase 0 (a time.Time) is refused by
// CheckLaunchCompletion on its frozen, unadmitted launch, then before it is
// sealed, with the codec's refusal, and the run is left as its birth wrote it.
func TestALaunchCompletionRefusesInexactInputsOfAnExactRun(t *testing.T) {
	s := exactCompletionStore(t)
	ctx := t.Context()
	bound, born := bornKeyed(t, ctx, s, Run{ID: "keyed", WorkflowName: "wf"})
	before, err := os.ReadFile(s.runJSONPath("keyed"))
	if err != nil {
		t.Fatal(err)
	}
	inexact := Run{ID: "keyed", WorkflowName: "wf", Inputs: map[string]any{"at": time.Now()}}
	if err := CheckLaunchCompletion(keyedLaunch(t, ctx, inexact), born); !errors.Is(err, valuecodec.ErrUnsupportedValue) {
		t.Fatalf("the check, at phase 0, of a completion with an input the exact codec refused: %v, want valuecodec.ErrUnsupportedValue", err)
	}
	if _, err := PersistLaunchCompletion(bound, s, keyedLaunch(t, ctx, inexact), born); !errors.Is(err, valuecodec.ErrUnsupportedValue) {
		t.Fatalf("a completion with an input the exact codec refused: %v, want valuecodec.ErrUnsupportedValue", err)
	}
	if after, err := os.ReadFile(s.runJSONPath("keyed")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the refused completions moved the run (%v)", err)
	}
}

// TestAFilesystemLaunchCompletionRefusesAPark: the filesystem store hosts no
// capacity park, so a completion its admission parked is refused at the
// seal, as its birth would be, and nothing is written: the caller completes
// the run queued, then parks it through the granular writers.
func TestAFilesystemLaunchCompletionRefusesAPark(t *testing.T) {
	s := exactCompletionStore(t)
	ctx := t.Context()
	bound, born := bornKeyed(t, ctx, s, Run{ID: "keyed", WorkflowName: "wf"})
	before, err := os.ReadFile(s.runJSONPath("keyed"))
	if err != nil {
		t.Fatal(err)
	}
	p := keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf"})
	park := CapacityPark{Code: FailureCredSlotWait, Error: "parked", Reason: RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 2}
	if err := p.Admit(ctx, RunLaunchAdmission{Park: &park}); err != nil {
		t.Fatal(err)
	}
	if _, err := PersistLaunchCompletion(bound, s, p, born); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("a parked completion on the filesystem store: %v, want ErrRunLaunchPreimage", err)
	}
	if after, err := os.ReadFile(s.runJSONPath("keyed")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the refused completion moved the run (%v)", err)
	}
}

// TestAnUnboundLaunchCompletionIsRefusedByTheProtocolFence: a completion's
// write of a run born Exact × Incarnation is a protocol-1 write, and the
// fence of the store's metadata lock refuses it without the binding of the
// incarnation it completes (ErrRunDataBindingRequired), and under the binding
// of another run (ErrRunDataIdentityChanged). Nothing is written either way.
func TestAnUnboundLaunchCompletionIsRefusedByTheProtocolFence(t *testing.T) {
	s := exactCompletionStore(t)
	ctx := t.Context()
	_, born := bornKeyed(t, ctx, s, Run{ID: "keyed", WorkflowName: "wf"})
	other, _ := bornKeyed(t, ctx, s, Run{ID: "other", WorkflowName: "wf"})
	before, err := os.ReadFile(s.runJSONPath("keyed"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		ctx  context.Context
		want error
	}{{"unbound", ctx, ErrRunDataBindingRequired}, {"bound to another run", other, ErrRunDataIdentityChanged}} {
		if _, err := PersistLaunchCompletion(c.ctx, s, keyedLaunch(t, ctx, Run{ID: "keyed", WorkflowName: "wf"}), born); !errors.Is(err, c.want) {
			t.Fatalf("a completion of a protocol-1 run %s: %v, want %v", c.name, err, c.want)
		}
	}
	if after, err := os.ReadFile(s.runJSONPath("keyed")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the refused completions moved the run (%v)", err)
	}
}
