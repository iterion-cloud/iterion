package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"net/http"
)

// platformMutation is called at the write, after validation and external
// preparation. A failed or replayed transaction never publishes its result.
func (s *Server) platformMutation(ctx context.Context, kind string, inputs []string, fn func(context.Context) error) (bool, error) {
	actor, ok := auth.FromContext(ctx)
	if !s.authSvc.RecordsEnabled() || actor.Credential == auth.CredentialDevMode && s.cfg.DisableAuth {
		return false, fn(ctx)
	}
	if !ok || !actor.IsSuperAdmin {
		return false, auth.ErrNotDerivable
	}
	return s.authSvc.StandingWrite(ctx, actor, kind, inputs, func(w auth.Write) error { return fn(w.Context()) })
}

var errPlatformCAS = errors.New("platform record changed concurrently")

// platformWrite binds only the selected, validated non-credential fields.
// It handles the HTTP result when the write failed or was already committed.
func (s *Server) platformWrite(w http.ResponseWriter, r *http.Request, kind string, public any, write func(context.Context) error) bool {
	inputs, err := json.Marshal(public)
	if err != nil {
		s.authError(w, r, err)
		return false
	}
	replay, err := s.platformMutation(r.Context(), kind, []string{string(inputs)}, write)
	if errors.Is(err, errPlatformCAS) {
		s.httpErrorFor(w, r, http.StatusConflict, "record changed concurrently — re-read and retry")
		return false
	}
	if err != nil {
		s.authError(w, r, err)
		return false
	}
	if replay {
		actDone(w, r)
		return false
	}
	return true
}

// On a failed compare-and-set abort the act too. Otherwise replay could
// acknowledge a write which never landed.
func (s *Server) platformCAS(w http.ResponseWriter, r *http.Request, platform bool, kind string, public any, write func(context.Context) (bool, error)) (wrote bool, err error, answered bool) {
	if !platform || !s.authSvc.RecordsEnabled() {
		wrote, err = write(r.Context())
		return
	}
	ok := s.platformWrite(w, r, kind, public, func(tx context.Context) error {
		won, e := write(tx)
		if e != nil {
			return e
		}
		if !won {
			return errPlatformCAS
		}
		return nil
	})
	return ok, nil, !ok
}

type platformWriteResult struct{ cause error }

func (platformWriteResult) Error() string { return "platform write did not publish a result" }
func (s *Server) answeredPlatformWrite(w http.ResponseWriter, r *http.Request, err error) bool {
	var write platformWriteResult
	if !errors.As(err, &write) {
		return false
	}
	if write.cause != nil {
		s.authError(w, r, write.cause)
	} else {
		actDone(w, r)
	}
	return true
}
