package storetest

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// RunOutcomeEpochCAS checks that the CAS reports the epoch of its own atomic
// write, including when a metadata writer advances the version afterwards.
func RunOutcomeEpochCAS(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := store.WithTenant(context.Background(), "outcome-epoch")
	const id = "outcome-epoch-cas"
	r, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.LegacyValueFormat, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = store.BindRunValueFormat(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	owner := store.AsObservedExecutionStore(s)
	cas := store.AsRunOutcomeCASStore(s)
	if owner == nil || cas == nil {
		t.Fatalf("store %T lacks execution grant or outcome CAS", s)
	}
	authority, acquired, err := owner.AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Version: r.CASVersion, Epoch: r.ExecutionEpoch, Status: r.Status}, store.ExecutionStart)
	if err != nil || !acquired {
		t.Fatalf("acquire = %t, %v", acquired, err)
	}
	r, err = s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.ExecutionGrantEpoch != authority.Epoch {
		t.Fatalf("grant epoch = %q, want %q", r.ExecutionGrantEpoch, authority.Epoch)
	}
	expected := store.RunOutcomeExpectation{Version: r.CASVersion, Epoch: r.ExecutionEpoch}
	changed, epoch, err := cas.UpdateRunOutcomeIf(ctx, id, expected, store.RunStatusFailed, "failed", store.RunOutcomeMeta{Code: store.FailureExecutionFailed}, []store.RunStatus{store.RunStatusRunning})
	if err != nil || !changed || epoch == "" || epoch == authority.Epoch {
		t.Fatalf("outcome = %t, %q, %v", changed, epoch, err)
	}
	r, err = s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.ExecutionEpoch != epoch || r.ExecutionGrantEpoch != authority.Epoch {
		t.Fatalf("stored epoch/grant = %q/%q, returned %q/%q", r.ExecutionEpoch, r.ExecutionGrantEpoch, epoch, authority.Epoch)
	}
	r.Name = "metadata between outcome and owner note"
	if err := s.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	after, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.ExecutionEpoch != epoch || after.ExecutionGrantEpoch != authority.Epoch {
		t.Fatalf("metadata changed epoch/grant to %q/%q", after.ExecutionEpoch, after.ExecutionGrantEpoch)
	}
	changed, declinedEpoch, err := cas.UpdateRunOutcomeIf(ctx, id, expected, store.RunStatusFinished, "", store.RunOutcomeMeta{}, []store.RunStatus{store.RunStatusRunning})
	if err != nil || changed || declinedEpoch != "" {
		t.Fatalf("stale outcome = %t, %q, %v", changed, declinedEpoch, err)
	}
}
