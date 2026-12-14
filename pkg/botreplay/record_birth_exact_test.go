//go:build iterion_exact

package botreplay

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestRecordBirthFollowsAnExactStore is the iterion_exact half of
// TestRecordBirthIsLegacyOnALegacyStore: on a store whose policy births
// exact, Record's run is born Exact × Incarnation from its launch preimage.
// A birth through the creation spec (store.NewLegacyRunInvocation) states
// the legacy binding, which this store refuses.
func TestRecordBirthFollowsAnExactStore(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	got := bornRecordRun(t, func(s store.RunStore) { storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied) })
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol {
		t.Fatalf("the record's run reads format %d × protocol %d, want an Exact × Incarnation birth", got.FormatVersion, got.DataProtocol)
	}
}
