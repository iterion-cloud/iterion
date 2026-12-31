package server

import (
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

// Return the receipt alone on a replay. The original effect's response
// body never lives in the act log, even after a successful dispatch.
func dispatchResponse(w http.ResponseWriter, r *http.Request, phase auth.DispatchPhase) {
	status := http.StatusConflict
	if phase == auth.DispatchComplete {
		status = http.StatusOK
	}
	writeJSONStatus(w, status, map[string]any{"dispatch": phase, "act_id": auth.ActID(r.Context())})
}

func (s *Server) dispatchReceipt(w http.ResponseWriter, r *http.Request, op auth.PlatformDispatch) bool {
	if !s.authSvc.RecordsEnabled() {
		return false
	}
	actor, _ := auth.FromContext(r.Context())
	phase, err := s.authSvc.DispatchStatus(r.Context(), actor, op)
	if err != nil {
		s.authError(w, r, err)
		return true
	}
	if phase != "" {
		dispatchResponse(w, r, phase)
		return true
	}
	return false
}

func (s *Server) dispatchPlatform(w http.ResponseWriter, r *http.Request, op auth.PlatformDispatch, work auth.DispatchWork) bool {
	actor, _ := auth.FromContext(r.Context())
	phase, replay, err := s.authSvc.DispatchPlatform(r.Context(), actor, op, work, func(p auth.DispatchPhase) {
		s.auditPlatform(r, "", "platform.dispatch."+string(p), r.Pattern, auth.ActID(r.Context()), op.AuditFields())
	})
	switch {
	case errors.Is(err, auth.ErrDispatchHeld):
		httpError(w, http.StatusConflict, "dispatch already attempted or awaiting reconciliation")
	case errors.Is(err, errPlatformCAS):
		httpError(w, http.StatusConflict, "dispatch target changed")
	case err != nil:
		s.authError(w, r, err)
	case replay || phase != auth.DispatchComplete:
		dispatchResponse(w, r, phase)
	default:
		return true
	}
	return false
}
