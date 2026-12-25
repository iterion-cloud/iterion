package server

import (
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// writeRefusedRunID answers err when it is the store's refusal of runID for
// its form (store.ErrInvalidRunID) and reports whether it did. No run is
// stored under such an ID, so the answer is the 404 of a run that does not
// exist, naming the run alone: every run route gives it, on the authenticated
// chain (scopeRunByID) and on the local one (runOriginGate), with an
// expected birth or without. The refusal itself goes to the debug log.
func (s *Server) writeRefusedRunID(w http.ResponseWriter, r *http.Request, runID string, err error) bool {
	if !errors.Is(err, store.ErrInvalidRunID) {
		return false
	}
	s.logDebug("server: run %q refused for its form: %v", runID, err)
	s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %s", runID)
	return true
}
