package main

import (
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
)

// TestIdPTrustObserver: the idp-trust observer function reads the step's
// first apply claim and keeps it once armed; it is installed nowhere until
// the step is registered.
func TestIdPTrustObserver(t *testing.T) {
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond)
	claim := func(id string, at time.Time) migrate.Entry {
		return migrate.Entry{StepID: id, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{ClaimAcknowledgedAt: at.Add(time.Second)}, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: at}}}
	}
	t.Run("Dormant", func(t *testing.T) {
		arm, observe := idpTrustArm(&observerFleet{}, time.Minute)
		if err := arm.poll(ctx, splitLedger{committed: &migrate.Entry{}}, iterlog.Nop(), true); err != nil {
			t.Fatal(err)
		}
		if c, a, known := observe(); !c.IsZero() || !a.IsZero() || !known {
			t.Fatalf("a dormant step reads %v %v %v", c, a, known)
		}
	})
	t.Run("Armed", func(t *testing.T) {
		arm, observe := idpTrustArm(&observerFleet{}, time.Minute)
		ledger := resetFixture{entries: []migrate.Entry{claim(epoch.IdPTrustStepID, at)}}
		if err := arm.poll(ctx, ledger, iterlog.Nop(), true); err != nil {
			t.Fatal(err)
		}
		if c, a, known := observe(); !c.Equal(at) || !a.Equal(at) || !known {
			t.Fatalf("an applied claim reads %v %v %v", c, a, known)
		}
	})
	t.Run("IncompleteClaim", func(t *testing.T) {
		arm, _ := idpTrustArm(&observerFleet{}, time.Minute)
		for name, e := range map[string]migrate.Entry{
			"OtherStep": claim("mfa-step-up-armed", at),
			"NoApply":   {StepID: epoch.IdPTrustStepID, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: at}}},
			"NoClaim":   {StepID: epoch.IdPTrustStepID, Apply: &migrate.ApplyRecord{}},
		} {
			if err := arm.arm(ctx, e); err == nil {
				t.Errorf("%s armed", name)
			}
		}
	})
	t.Run("ClaimFixedOnceArmed", func(t *testing.T) {
		arm, _ := idpTrustArm(&observerFleet{}, time.Minute)
		if err := arm.arm(ctx, claim(epoch.IdPTrustStepID, at)); err != nil {
			t.Fatal(err)
		}
		if err := arm.arm(ctx, claim(epoch.IdPTrustStepID, at.Add(time.Hour))); err == nil {
			t.Fatal("a changed claim re-armed")
		}
	})
	t.Run("Unknown", func(t *testing.T) {
		// Each case breaks one condition of a known answer.
		started := migrationObservation{started: true, committed: true, entry: claim(epoch.IdPTrustStepID, at)}
		for name, c := range map[string]struct {
			do   func(s *sealingArming, now *time.Time)
			want bool
		}{
			"JustRead":  {func(s *sealingArming, _ *time.Time) { s.observe(migrationObservation{committed: true}) }, true},
			"NeverRead": {func(*sealingArming, *time.Time) {}, false},
			"StaleRead": {func(s *sealingArming, now *time.Time) {
				s.observe(migrationObservation{committed: true})
				*now = now.Add(4 * time.Minute)
			}, false},
			"TwoMissed": {func(s *sealingArming, _ *time.Time) {
				s.observe(migrationObservation{committed: true})
				s.observe(migrationObservation{})
				s.observe(migrationObservation{})
			}, true},
			"ThreeMissed": {func(s *sealingArming, _ *time.Time) {
				s.observe(migrationObservation{committed: true})
				for range 3 {
					s.observe(migrationObservation{})
				}
			}, false},
			"ArmingNotEnd": {func(s *sealingArming, _ *time.Time) { s.observe(started) }, false},
		} {
			arm, observe := idpTrustArm(&observerFleet{}, time.Minute)
			now := at
			arm.state.now = func() time.Time { return now }
			c.do(arm.state, &now)
			if _, _, known := observe(); known != c.want {
				t.Errorf("%s: known=%t, want %t", name, known, c.want)
			}
		}
	})
	t.Run("NotInstalled", func(t *testing.T) {
		svc, _, _, _, _ := remoteMFAService(t)
		for _, a := range stepUpObservers(svc) {
			if a.stepID == epoch.IdPTrustStepID {
				t.Fatal("the idp-trust observer is installed before its step is registered")
			}
		}
		if svc.IdPTrustArmed() {
			t.Fatal("a pod reads idp-trust armed with no observer")
		}
	})
}
