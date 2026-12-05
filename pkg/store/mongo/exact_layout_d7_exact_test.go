//go:build iterion_exact

package mongo

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestExactLayoutAppendixMongoRunDocumentProtocol1 holds the run document's
// key cell to a protocol-1 document, which only the iterion_exact build
// births: born Exact × Incarnation, the document carries data_protocol 1.
func TestExactLayoutAppendixMongoRunDocumentProtocol1(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	p, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "layout-run", WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, p, "layout-run", "", store.ExactValueFormat, store.IncarnationRunData)
	checkMongoRunDocumentKeys(t, ctx, s, "layout-run", store.IncarnationRunData)
}
