package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The dispatch reads the run presenting the grant through the run door: a
// run whose deletion has begun holds no grant, and dispatches nothing; the
// witness, the same run before its deletion, dispatches.
func TestWorkflowDispatch_ARunBeingDeletedHoldsNoGrant(t *testing.T) {
	w := newDispatchWorld(t)
	token, _ := w.scheduleGrant(t, "workflow-kick", "run-del", store.RunTrustDefault)
	fs, ok := w.runs.(*store.FilesystemRunStore)
	if !ok {
		t.Fatalf("fixture: the dispatch world's run store is a %T, not the file store", w.runs)
	}
	// The marker a deletion that has begun leaves beside the run record
	// (store_delete.go deletionMarkerName).
	if err := os.WriteFile(filepath.Join(fs.Root(), "runs", "run-del", ".deleted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, raw := w.dispatch(t, token, "run-del", "acme/widgets", "renovate.yml")
	if code != http.StatusForbidden || out.Code != dispatchRefusedRun {
		t.Fatalf("a dispatch by a run being deleted = %d %s, want 403 %s", code, raw, dispatchRefusedRun)
	}
	w.assertForgeUntouched(t)

	w2 := newDispatchWorld(t)
	token2, _ := w2.scheduleGrant(t, "workflow-kick", "run-del", store.RunTrustDefault)
	if code, _, raw := w2.dispatch(t, token2, "run-del", "acme/widgets", "renovate.yml"); code != http.StatusOK {
		t.Fatalf("witness: the same run, not being deleted = %d %s, want 200", code, raw)
	}
}
