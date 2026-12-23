package server

import (
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// handleDeleteRun permanently removes a run and ALL of its data — the run
// document, events, seq counter, interactions, queued messages, artifacts
// and attachments (see store.RunStore.DeleteRun). Backs the studio
// "Delete run" action + programmatic cleanup of obsolete runs.
//
// Authz: tenant-scoped. DeleteRunCtx LoadRuns the run under the request's
// tenant first, so a caller can only delete a run in their active team's
// scope; a run outside it surfaces as 404 (never a cross-tenant delete).
func (s *Server) handleDeleteRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	// Delete mutates the store; reject on a read-only cross-store view.
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	// A request the gate admitted on its expected birth deletes that run
	// only: the load and the store's delete are bound to it. When another
	// delete of the admitted run lands between the two, the answer is the
	// store's: the filesystem store refuses (ErrRunDeleted, answered 409
	// run_origin_lost), the Mongo store, whose tombstone keeps the birth,
	// answers the idempotent success. A delete that fails part-way after its
	// bound check leaves the admitted run deleted by this request: its own
	// failure is the answer (writeDeleteFailure).
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	if err := s.runs.DeleteRunCtx(ctx, id); err != nil {
		if s.writeDeleteFailure(w, r, a, err) || s.writeRefusedRunID(w, r, id, err) {
			return
		}
		switch {
		// A lifecycle refusal (the run exists and is ALIVE) is a 409 —
		// answering 404 told the API/MCP caller the exact opposite of the
		// refusal's own reason.
		case errors.Is(err, runview.ErrRunNotDeletable):
			s.httpErrorFor(w, r, http.StatusConflict, "delete run: %v", err)
		// A DELETE that meets the cleanup of a stopped deletion in another
		// call's hands (store.ErrRunDeletionHeld) swept nothing: that call
		// finishes the deletion, or its claim ages out for a later retry.
		// The answer is the conflict of an action to retry, neither the 404
		// of a run that does not exist nor the 204 of a finished deletion.
		case errors.Is(err, store.ErrRunDeletionHeld):
			s.httpErrorFor(w, r, http.StatusConflict, "delete run: %v", err)
		// No run to delete: gone or outside the caller's tenant
		// (ErrRunNotFound), deleted (ErrRunDeleted), or another run under
		// the ID since the delete's read (ErrRunDataIdentityChanged): the 404
		// a GET of the same ID answers. An ID the store refuses for its form
		// (ErrInvalidRunID) answered the same 404 above (writeRefusedRunID).
		// The answer names the run alone; the store's cause, which can carry
		// the host path of the store root, goes to the log.
		case runOriginLost(err):
			s.logDebug("server: delete run %s: no run to delete: %v", id, err)
			s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %s", id)
		// A run whose stored tenant the strict rule refuses answers the 404
		// of a missing run, as scopeRunByID answers it: a distinct status or
		// message would tell that it exists. The corruption is logged for
		// the operator.
		case errors.Is(err, store.ErrInvalidRunDataIdentity):
			s.logWarn("server: delete run %s refused, its stored tenant is invalid: %v", id, err)
			s.httpErrorFor(w, r, http.StatusNotFound, "run not found: %s", id)
		// The run changed between the delete's read and its write: a
		// conflict to retry, as the other run handlers answer it.
		case errors.Is(err, store.ErrRunConflict), errors.Is(err, store.ErrValueFormatChanged):
			s.httpErrorFor(w, r, http.StatusConflict, "delete run: %v", err)
		// Any other failure is the server's: the store refused or failed the
		// removal (a deletion stopped part-way included). The run exists, so
		// a 404 would tell the caller the opposite; the 500's body stays
		// opaque and the cause goes to the log.
		default:
			s.httpErrorFor(w, r, http.StatusInternalServerError, "delete run: %v", err)
		}
		return
	}
	ident, _ := auth.FromContext(r.Context())
	s.auditTenant(r, ident.TeamID, "run.deleted", "run", id, nil)
	w.WriteHeader(http.StatusNoContent)
}
