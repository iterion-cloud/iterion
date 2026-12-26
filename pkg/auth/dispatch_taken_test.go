package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func TestEffectTaken(t *testing.T)      { effectTakenContract(t, memoryActPods) }
func TestMongoEffectTaken(t *testing.T) { effectTakenContract(t, mongoActPods) }

// An act id admitted to a dispatch stays with it after a completed send
// and after an uncertain one, whichever replica is asked. Another effect
// and an unused id stay free.
func effectTakenContract(t *testing.T, pods atomicPods) {
	a, b, actor, _ := pods(t)
	proofClock(t, a, b)
	taken := func(s *Service, ctx context.Context, e Effect) bool {
		got, err := s.EffectTaken(ctx, e)
		checkRecord(t, err)
		return got
	}
	plan := func(ctx context.Context) Starter {
		start, err := a.PlanAction(ctx, actor, mfa.Action{Operation: LaunchRun.Operation(), Target: "run", Scope: mfa.PlatformScope(), Grant: mfa.RequirePlatform, Category: mfa.Platform})
		checkRecord(t, err)
		return start
	}
	for _, phase := range []DispatchPhase{DispatchComplete, DispatchUncertain} {
		ctx, err := WithActID(t.Context(), "")
		checkRecord(t, err)
		if taken(a, ctx, LaunchRun) || taken(b, ctx, LaunchRun) {
			t.Fatal("an unused act id is taken")
		}
		work := DispatchWork{Check: func(context.Context) error { return nil }, Send: func(context.Context) DispatchPhase { return phase }}
		got, again, err := a.DispatchEffect(ctx, plan(ctx), LaunchRun, "1", nil, work, func(DispatchPhase) {})
		if again || err != nil || got != phase {
			t.Fatalf("dispatch answered %q, replay %t, %v", got, again, err)
		}
		if !taken(a, ctx, LaunchRun) || !taken(b, ctx, LaunchRun) {
			t.Fatalf("the act id of a %s dispatch is free", phase)
		}
		if taken(a, ctx, ResumeRun) || taken(b, ctx, ResumeRun) {
			t.Fatal("the act id of a launch closes a resume")
		}
	}
	// Without an act id, and where no record is kept, nothing is taken.
	if taken(a, t.Context(), LaunchRun) {
		t.Fatal("a request without an act id is taken")
	}
	bare := newTestService(t, SignupOpen)
	if taken(bare, t.Context(), LaunchRun) {
		t.Fatal("a deployment without records holds an act id")
	}
}

type unreadableHistory struct{ actHistory }

func (h unreadableHistory) lookup(context.Context, string, bool) (actRecord, bool, error) {
	return actRecord{}, false, errors.New("history unreadable")
}

// The fence outlives the receipt of an attempted send: once that receipt
// has aged out, the fence alone still closes the act id. A history that
// cannot be read refuses as well.
func TestEffectTakenOutlivesTheReceipt(t *testing.T) {
	a, _, actor, _ := memoryActPods(t)
	proofClock(t, a, a)
	ctx, err := WithActID(t.Context(), "")
	checkRecord(t, err)
	start, err := a.PlanAction(ctx, actor, mfa.Action{Operation: LaunchRun.Operation(), Target: "run", Scope: mfa.PlatformScope(), Grant: mfa.RequirePlatform, Category: mfa.Platform})
	checkRecord(t, err)
	work := DispatchWork{Check: func(context.Context) error { return nil }, Send: func(context.Context) DispatchPhase { return DispatchUncertain }}
	if _, again, err := a.DispatchEffect(ctx, start, LaunchRun, "1", nil, work, func(DispatchPhase) {}); again || err != nil {
		t.Fatalf("uncertain dispatch: replay %t, %v", again, err)
	}
	history := a.records.acts.history.(*memoryHistory)
	id := ActID(ctx)
	row := history.rows[id]
	row.ExpiresAt = time.Now().Add(-time.Minute)
	history.rows[id] = row
	if _, ok, err := history.lookup(ctx, id, true); ok || err != nil {
		t.Fatalf("the receipt did not age out: %t, %v", ok, err)
	}
	if taken, err := a.EffectTaken(ctx, LaunchRun); err != nil || !taken {
		t.Fatalf("an uncertain act id was released with its receipt: %t, %v", taken, err)
	}
	saved := a.records.acts.history
	a.records.acts.history = unreadableHistory{saved}
	taken, err := a.EffectTaken(ctx, LaunchRun)
	a.records.acts.history = saved
	if err == nil || taken {
		t.Fatalf("an unreadable history answered %t, %v", taken, err)
	}
}
