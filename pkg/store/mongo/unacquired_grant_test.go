package mongo

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestSaveRunRefusesUnacquiredGrantBeforeDatabaseAccess(t *testing.T) {
	r := &store.Run{ID: "forged-mongo-birth", WorkflowName: "wf", Status: store.RunStatusRunning, ExecutionGrantEpoch: "unacquired"}
	err := (&Store{}).SaveRun(store.WithTenant(t.Context(), "test"), r)
	if !errors.Is(err, store.ErrRunConflict) {
		t.Fatalf("UNACQUIRED_MONGO_GRANT_ACCEPTED: %v", err)
	}
}
