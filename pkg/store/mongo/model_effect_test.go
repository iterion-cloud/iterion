package mongo

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A successful reservation authorizes immediate dispatch. The caller must
// not be able to roll it back with a later transaction abort.
func TestMongoModelEffectRefusesCallerTransaction(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	const id = "transaction"
	r, err := s.CreateRun(ctx, id, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.AcquireRunExecutionIf(ctx, id, mongoExecutionExpected(r), store.ExecutionStart)
	if err != nil || !ok {
		t.Fatalf("acquire execution: ok=%v err=%v", ok, err)
	}
	before, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	sc, session := callerTransaction(t, ctx, s.client)
	armed, armErr := s.ArmModelEffectIf(sc, id, a, "dispatch")
	if err := session.AbortTransaction(ctx); err != nil {
		t.Fatal(err)
	}
	if armed || armErr == nil {
		t.Fatalf("transactional reservation: armed=%v err=%v", armed, armErr)
	}
	r, err = s.LoadRun(ctx, id)
	if err != nil || !a.Matches(r) || r.CASVersion != before.CASVersion || len(r.PendingModelEffects) != 0 {
		t.Fatalf("transactional refusal changed the execution: %v", err)
	}
	// The same session outside a transaction can durably reserve a call.
	if ok, err = s.ArmModelEffectIf(sc, id, a, "dispatch"); err != nil || !ok {
		t.Fatalf("idle session reservation: ok=%v err=%v", ok, err)
	}
	r, err = s.LoadRun(ctx, id)
	if err != nil || !r.PendingModelEffects["dispatch"] {
		t.Fatalf("reservation not visible to a fresh reader: %v", err)
	}
}
