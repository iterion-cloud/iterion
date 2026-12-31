package runner

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestDeliveryRunContextBindsTheBirthItsMessageNames: a message that names
// its run's data header binds the delivery to that birth, as the picked-run
// binding its pickup compares; one that names none leaves the context as it
// is; a header the store cannot bind is an error, never an unbound delivery.
func TestDeliveryRunContextBindsTheBirthItsMessageNames(t *testing.T) {
	base := context.Background()
	ctx, err := deliveryRunContext(base, &queue.RunMessage{V: queue.SchemaVersion, RunID: "r1"})
	if err != nil || ctx != base {
		t.Fatalf("a v%d message: (%v, %v), want the context as it is", queue.SchemaVersion, ctx, err)
	}
	exact := &queue.RunMessage{V: queue.ExactSchemaVersion, RunID: "r1",
		RunData: &queue.RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"}}
	ctx, err = deliveryRunContext(base, exact)
	if err != nil {
		t.Fatal(err)
	}
	want := store.RunDataHeader{RunID: "r1", Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"}
	if b, ok := pickedRunFrom(ctx); !ok || b.Header() != want {
		t.Fatalf("a v%d message binds %+v (bound %t), want %+v", queue.ExactSchemaVersion, b.Header(), ok, want)
	}
	exact.RunData.BirthID = ""
	if ctx, err := deliveryRunContext(base, exact); err == nil || ctx != nil {
		t.Fatalf("an incarnation header without a birth: (%v, %v), want an error and no context", ctx, err)
	}
}
