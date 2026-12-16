package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// legacyForkRefusingStore answers the fork's read of its parent with the
// refusal runview's Fork gives a legacy parent on a store that births Exact
// runs: ErrForkOfLegacyRun, wrapping store.ErrBirthRefused, naming the
// relaunch. The default build never takes the fork's Exact arm, and the
// iterion_exact lane does not compile pkg/server, so the store stands in for
// it. The handler then reads the refusal under Fork's "load parent run" wrap,
// where the Exact arm returns it bare, and its mapping reads errors.Is either
// way; runview's TestForkOfALegacyParentOnAnExactStoreIsRefused holds the real
// fork to the bare refusal and to the relaunch phrase this test asserts.
type legacyForkRefusingStore struct{ store.RunStore }

func (legacyForkRefusingStore) LoadRun(_ context.Context, id string) (*store.Run, error) {
	return nil, fmt.Errorf("%w: run %s is bound format 1 × protocol 0, and this store births format 2 × protocol 1 only: relaunch its workflow instead of forking it: %w", runview.ErrForkOfLegacyRun, id, store.ErrBirthRefused)
}

// TestForkOfALegacyRunAnswersConflictWithTheRelaunch: POST
// /api/runs/{id}/fork refused as the fork of a legacy run (ADR-181 D5b)
// answers 409 with the refusal's message, which tells the operator to
// relaunch, never the redacted 500 of a server fault.
func TestForkOfALegacyRunAnswersConflictWithTheRelaunch(t *testing.T) {
	s, rs, ctx := newLaunchAuditServer(t, &countingPublisher{})
	s.runs = newTestRunviewService(t, "", runview.WithStore(legacyForkRefusingStore{rs}))
	const parentID = "run-parent"
	r := httptest.NewRequest(http.MethodPost, "/api/runs/"+parentID+"/fork", strings.NewReader(`{"node_id":"review"}`)).WithContext(ctx)
	r.SetPathValue("id", parentID)
	rec := httptest.NewRecorder()
	s.handleForkRun(rec, r)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "relaunch its workflow instead of forking it") {
		t.Fatalf("fork of a legacy run on a store that births Exact runs: HTTP %d %s; want 409 with the relaunch the refusal names", rec.Code, rec.Body.String())
	}
}
