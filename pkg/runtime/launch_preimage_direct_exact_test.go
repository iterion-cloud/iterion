//go:build iterion_exact

package runtime

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestDirectBirthIsExactAndItsStartSavesNothing is the iterion_exact half of
// the engine's direct birth (ADR-181 D3, Exact P6): an Engine.Run that finds
// no document, on a store whose policy births exact, births the run Exact ×
// Incarnation from its own launch preimage (a child sharing its parent's
// binding), and its start compares the birth with its stamp, finds it equal
// and writes nothing (compareBornExact). A direct birth through the creation
// spec (store.NewLegacyRunInvocation) states the legacy binding, which this
// store refuses.
func TestDirectBirthIsExactAndItsStartSavesNothing(t *testing.T) {
	for name, child := range map[string]bool{"root": false, "child": true} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			exec := newStubExecutor()
			opts := rootStampOptions()
			if child {
				_, parent := bornLaunch(t, ctx, s, New(stampWorkflow(nil), s, exec, parentOptions()...), store.Run{ID: "parent"})
				requireBornExact(t, parent)
				opts = everyStampOption("parent")
			}
			s.reset()
			e := New(stampWorkflow(launchBudget()), s, exec, opts...)
			_, run, err := e.runResolveDoc(ctx, "run", exactInputs())
			if err != nil {
				t.Fatalf("the direct birth under an exact policy: %v", err)
			}
			requireBornExact(t, run)
			if got := s.fromStamp(); len(got) != 0 {
				t.Fatalf("the start of a run born from its own engine's preimage wrote %v, want nothing", got)
			}
			_, stored, err := store.ObserveRun(ctx, s, "run")
			if err != nil {
				t.Fatal(err)
			}
			if stored.BirthBudget == nil || stored.Name != "stamp-launch-run" || stored.Inputs["big"] == nil {
				t.Fatalf("the born run reads birth budget %+v name %q inputs %v, want its preimage's", stored.BirthBudget, stored.Name, stored.Inputs)
			}
		})
	}
}
