package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// releaseFault fails the write of a release while down.
type releaseFault struct {
	store.ModelEffectStore
	down bool
}

func (s *releaseFault) ReleaseModelEffectIf(ctx context.Context, id string, a store.RunExecutionAuthority, effectID string) (bool, error) {
	if s.down {
		return false, errors.New("store down")
	}
	return s.ModelEffectStore.ReleaseModelEffectIf(ctx, id, a, effectID)
}

// TestARefusedInvocationHoldsNoReservation follows the reservation of a node
// through the calls it makes, some at the same time. It goes when every call was
// refused and that is recorded, also after the node was stopped, and stays in
// any other case.
func TestARefusedInvocationHoldsNoReservation(t *testing.T) {
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(ctx, "run", "w", nil)
	if err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.AcquireRunExecutionIf(ctx, r.ID, store.RunExecutionExpectation{Version: r.CASVersion, Epoch: r.ExecutionEpoch, Status: r.Status, QueuedAt: r.QueuedAt}, store.ExecutionStart)
	if err != nil || !ok {
		t.Fatalf("no execution grant: %v", err)
	}
	bank := &releaseFault{ModelEffectStore: s}
	rs := &runState{modelEffect: &modelEffect{authority: a, bank: bank}}
	holds := func(step string, want bool) {
		t.Helper()
		r, err := s.LoadRun(ctx, "run")
		if err != nil || (len(r.PendingModelEffects) != 0) != want || rs.modelEffectPending() != want {
			t.Fatalf("%s: %d reservations on the run, pending=%t, %v; want %t", step, len(r.PendingModelEffects), rs.modelEffectPending(), err, want)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	m := rs.modelEffect
	must(m.release(ctx)) // nothing armed
	holds("no call", false)
	must(m.arm(ctx))
	must(m.arm(ctx))
	must(m.release(ctx))
	holds("one of two calls refused", true)
	stopped, stop := context.WithCancel(ctx)
	stop()
	must(m.release(stopped))
	holds("both refused, the node stopped", false)
	must(m.arm(ctx))
	holds("another call", true)
	bank.down = true
	if m.release(ctx) == nil {
		t.Fatal("a release that is not recorded succeeds")
	}
	holds("a release that is not recorded", true)
	bank.down = false
	must(m.arm(ctx))
	must(m.release(ctx))
	holds("the next refusal", false)
	must(m.arm(ctx))
	_ = rs.modelContinuation(ctx)
	must(m.release(ctx))
	holds("a release after the node's end", true)
	m.sealed, m.authority.Epoch = false, "earlier"
	if err := m.release(ctx); !errors.Is(err, errCorrectionOwnershipLost) {
		t.Fatalf("another execution's reservation: %v", err)
	}
	holds("a lost grant", true)
}
