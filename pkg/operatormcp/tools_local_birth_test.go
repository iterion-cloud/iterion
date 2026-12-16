package operatormcp

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// TestLocalRunDocKeepsTheLegacyRecord is the legacy-equivalence witness of
// local_run's move to the birth port (ADR-181 D3, Exact P7a): on a store
// whose policy births legacy, the run doc local_run pre-creates through the
// port (birthLocalRun) is, byte for byte once a birth's minted values are
// masked, the one its CreateRun created, in as many record writes: the
// detached runner's engine claims, stamps and saves the same document.
func TestLocalRunDocKeepsTheLegacyRecord(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"target": "prod", "n": "3"}
	if _, err := st.CreateRun(t.Context(), "today", "main", inputs); err != nil {
		t.Fatal(err)
	}
	if err := birthLocalRun(t.Context(), st, "ported", "main", inputs); err != nil {
		t.Fatalf("birthLocalRun on a legacy store: %v", err)
	}
	want := storetest.NormalizedRunFiles(t, st.Root(), "today", "today", "<run>")
	if got := storetest.NormalizedRunFiles(t, st.Root(), "ported", "ported", "<run>"); got != want {
		t.Fatalf("the ported run doc differs from CreateRun's:\n--- got\n%s\n--- want\n%s", got, want)
	}
}

// TestLocalRunRefusesAStoreThatBirthsExact (ADR-181 D3, D5b): local_run
// cannot birth the launch preimage of the detached `iterion run
// --background` that executes it, whose engine options this server does not
// build, so under a policy that births exact its birth is refused, typed
// (ErrLocalRunNotBornExact, a store.ErrBirthRefused), before any effect: no
// run is born. The store below births legacy, so a birth that ignored the
// policy it was handed would land in it.
func TestLocalRunRefusesAStoreThatBirthsExact(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := birthLocalRunUnder(t.Context(), st, store.ExactBirths, "refused", "main", map[string]any{"target": "prod"}); !errors.Is(err, ErrLocalRunNotBornExact) || !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("local_run under a policy that births exact: %v, want ErrLocalRunNotBornExact", err)
	}
	if ids, err := st.ListRuns(t.Context()); err != nil || len(ids) != 0 {
		t.Fatalf("the store holds runs %v (%v), want none", ids, err)
	}
}
