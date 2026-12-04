//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"os"
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (GrantExactBirthsInTest).

// TestLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal: a birth sealed under
// the legacy policy re-reads the policy under the lock of its insert
// (LaunchResolution.Verify): once the exact-births step is applied, or while
// it is applying, the insert is refused and nothing is written, whether the
// store minted the binding or the spec stated it.
func TestLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal(t *testing.T) {
	ctx := context.Background()
	freezes := map[string]func(id string) (*RunLaunchPreimage, error){
		"store-bound": func(id string) (*RunLaunchPreimage, error) {
			return FreezeRunLaunch(ctx, &Run{ID: id, WorkflowName: "wf"})
		},
		"explicit legacy": func(id string) (*RunLaunchPreimage, error) {
			return FreezeRunCreateSpec(ctx, RunCreateSpec{ID: id, WorkflowName: "wf", Format: LegacyValueFormat}, Run{ID: id, WorkflowName: "wf"})
		},
	}
	for _, state := range []ExactBirthsLedgerState{ExactBirthsApplied, ExactBirthsApplying} {
		for name, freeze := range freezes {
			t.Run(state.String()+"/"+name, func(t *testing.T) {
				s, err := New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				p, err := freeze("sealed-legacy")
				if err != nil {
					t.Fatal(err)
				}
				birth, err := s.SealRunLaunch(ctx, p)
				if err != nil {
					t.Fatal(err)
				}
				grantExactBirths(t)
				setExactBirthsLedger(t, s, state)
				if err := birth.Insert(ctx); !errors.Is(err, ErrBirthRefused) {
					t.Fatalf("an insert after the ledger moved to %s: %v, want ErrBirthRefused", state, err)
				}
				if _, err := os.Stat(s.runJSONPath("sealed-legacy")); !os.IsNotExist(err) {
					t.Fatalf("the refused insert wrote run.json: %v", err)
				}
			})
		}
	}
}
