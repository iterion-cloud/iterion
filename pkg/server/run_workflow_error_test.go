package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestRunWorkflowErrorAnswersGoneForADeletedRun: the workflow export of a run
// whose deletion has begun answers 410, as the run's snapshot does, never a
// 500: the read through the door reports it as store.ErrRunDeleted.
func TestRunWorkflowErrorAnswersGoneForADeletedRun(t *testing.T) {
	s, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/runs/gone/workflow", nil)
	s.runWorkflowError(rec, req, fmt.Errorf("runview: observe run gone: store: run gone: %w", store.ErrRunDeleted))
	if rec.Code != http.StatusGone {
		t.Fatalf("workflow export of a deleted run = %d %s, want 410", rec.Code, rec.Body.String())
	}
}
