//go:build iterion_exact

package store

import (
	"context"
	"testing"
)

// TestReservedPublishRefusesAPolicyMovedSinceItsRead: a reserved Publish
// minted under the legacy policy re-reads the policy under the store lock it
// publishes in (LaunchResolution.Verify): once the exact-births step is
// applied, or while it is applying, the publication is refused and no run is
// published. The seal's twin is TestLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal.
// It holds the process-wide exact-births grant: not parallel.
func TestReservedPublishRefusesAPolicyMovedSinceItsRead(t *testing.T) {
	if !runBirthAtomicPublicationSupported() {
		t.Skip("atomic no-replace publication is unavailable on this platform")
	}
	for _, state := range []ExactBirthsLedgerState{ExactBirthsApplied, ExactBirthsApplying} {
		t.Run(state.String(), func(t *testing.T) {
			ctx := context.Background()
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			spec := RunCreateSpec{ID: "reserved-legacy", WorkflowName: "wf", Format: LegacyValueFormat}
			bound, err := WithRunValueFormat(ctx, RunValueFormat{RunID: spec.ID, Format: spec.Format})
			if err != nil {
				t.Fatal(err)
			}
			reservation, err := s.BeginRunBirth(bound, spec.ID)
			if err != nil {
				t.Fatal(err)
			}
			b := reservation.(*filesystemRunBirth)
			t.Cleanup(func() { _ = b.Unlock() })
			moveBeforePublication(t, b, func() error {
				grantExactBirths(t)
				setExactBirthsLedger(t, s, state)
				return nil
			})
			r, err := b.Publish(bound, spec)
			requireRefusedPublication(t, s, b, spec.ID, r, err)
		})
	}
}
