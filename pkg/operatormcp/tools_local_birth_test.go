package operatormcp

import (
	"context"
	"errors"
	"fmt"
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

// birthRefusingStore is a run store whose launch birth answers refusal at the
// seal, before any effect, as a store whose birth policy refuses the birth
// does (store.ResolveBirth, read under the store's own lock).
type birthRefusingStore struct {
	store.RunStore
	refusal error
}

func (s birthRefusingStore) SealRunLaunch(context.Context, *store.RunLaunchPreimage) (store.RunLaunchBirth, error) {
	return nil, s.refusal
}

// TestLocalRunAnswersTheExplicitBindingRefusalOnly is the build-independent
// witness of local_run's refusal (the iterion_exact lane drives the real
// policy, TestLocalRunRefusesAStoreThatBirthsExact): the store's refusal of
// local_run's explicit legacy binding (store.ErrExplicitBindingRefused) is
// answered as ErrLocalRunNotBornExact, the store's refusal kept in the chain;
// another refusal of the birth, a bare store.ErrBirthRefused, comes back as
// the store gave it. Each refusal is worded as store.ResolveBirth and
// store.BirthPolicyOf word it.
func TestLocalRunAnswersTheExplicitBindingRefusalOnly(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	explicit := fmt.Errorf("%w: run refused requests format 1 × protocol 0, and this store births format 2 × protocol 1 only", store.ErrExplicitBindingRefused)
	err = birthLocalRun(t.Context(), birthRefusingStore{st, explicit}, "refused", "main", map[string]any{"target": "prod"})
	if !errors.Is(err, ErrLocalRunNotBornExact) || !errors.Is(err, explicit) {
		t.Fatalf("local_run on a store refusing its explicit binding: %v, want ErrLocalRunNotBornExact wrapping %v", err, explicit)
	}
	censused := fmt.Errorf("%w: the store's exact-births step is censused; births wait for its apply or its abort (iterion migrate epoch)", store.ErrBirthRefused)
	err = birthLocalRun(t.Context(), birthRefusingStore{st, censused}, "refused", "main", map[string]any{"target": "prod"})
	if !errors.Is(err, censused) || errors.Is(err, ErrLocalRunNotBornExact) {
		t.Fatalf("local_run on a store refusing the birth for its ledger: %v, want %v as the store gave it, not ErrLocalRunNotBornExact", err, censused)
	}
	if ids, err := st.ListRuns(t.Context()); err != nil || len(ids) != 0 {
		t.Fatalf("the store holds runs %v (%v), want none", ids, err)
	}
}
