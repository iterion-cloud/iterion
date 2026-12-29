package auth

import (
	"errors"
	"testing"
	"time"
)

// TestObservedArmsIdPTrust: observedArms reads idp-trust first and sees it
// armed only through an armed step-up (D-31); with no observer installed it
// is unchanged for every existing caller.
func TestObservedArmsIdPTrust(t *testing.T) {
	t.Run("NoObserverUnchanged", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		arms, err := s.observedArms()
		if err != nil || arms.idpTrustArmed || !arms.idpTrustClaim.IsZero() {
			t.Fatalf("no observer: %+v, %v", arms, err)
		}
		now := time.Now()
		armProofs(now, s)
		arms, err = s.observedArms()
		if err != nil || arms.stepUpClaim.IsZero() || arms.idpTrustArmed {
			t.Fatalf("step-up armed, no idp-trust observer: %+v, %v", arms, err)
		}
	})
	t.Run("Unknown", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		armProofs(time.Now(), s)
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, false })
		if _, err := s.observedArms(); !errors.Is(err, ErrMFAUnknown) {
			t.Fatalf("idp-trust unknown: %v", err)
		}
		if s.MFAAvailable() {
			t.Fatal("MFA reads available with idp-trust unknown")
		}
	})
	t.Run("ArmedWithoutStepUp", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		at := time.Now().Add(-time.Minute)
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return at, at, true })
		if _, err := s.observedArms(); !errors.Is(err, ErrMFAUnknown) {
			t.Fatalf("idp-trust armed before step-up: %v", err)
		}
	})
	t.Run("ArmedThroughStepUp", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		armProofs(time.Now(), s)
		at := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return at, at, true })
		arms, err := s.observedArms()
		if err != nil || !arms.idpTrustArmed || !arms.idpTrustClaim.Equal(at) {
			t.Fatalf("idp-trust armed through step-up: %+v, %v", arms, err)
		}
		if !s.IdPTrustArmed() {
			t.Fatal("the latch reads unarmed")
		}
	})
}

// TestIdPTrustGate: the gate's three answers by direct call. Through a
// route, admission refuses an unknown arming first, so only a direct call
// witnesses the gate's unknown branch.
func TestIdPTrustGate(t *testing.T) {
	refusal := errors.New("the act awaits idp-trust")
	t.Run("Unknown", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		armProofs(time.Now(), s)
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, false })
		if err := s.idpTrustGate(refusal); !errors.Is(err, ErrMFAUnknown) {
			t.Fatalf("unknown: %v", err)
		}
	})
	// The observer reports an arm it does not vouch for: the latch passes
	// it through, the gate does not.
	t.Run("UnknownLatchArmed", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		armProofs(time.Now(), s)
		at := time.Now().Add(-time.Minute)
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return at, at, false })
		if !s.IdPTrustArmed() {
			t.Fatal("fixture: the latch should read armed")
		}
		if err := s.idpTrustGate(refusal); !errors.Is(err, ErrMFAUnknown) {
			t.Fatalf("an unknown arming with the latch set: %v", err)
		}
	})
	t.Run("Unarmed", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		armIdPTrust(s, false)
		if err := s.idpTrustGate(refusal); !errors.Is(err, refusal) {
			t.Fatalf("unarmed: %v", err)
		}
	})
	t.Run("Armed", func(t *testing.T) {
		s, _, _, _ := memoryActPods(t)
		armIdPTrust(s, true)
		if err := s.idpTrustGate(refusal); err != nil {
			t.Fatalf("armed: %v", err)
		}
	})
}
