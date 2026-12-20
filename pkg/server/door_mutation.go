package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// doorMutation keeps the authority that admitted a durable credential or
// delivery channel through publication. Only the transaction callback may
// write. The caller handles domain errors and releases no result on replay.
func (s *Server) doorMutation(w http.ResponseWriter, r *http.Request, action mfa.Action, public []string, write func(context.Context) error) (error, bool) {
	ctx := r.Context()
	actor, ok := auth.FromContext(ctx)
	if !s.authSvc.RecordsEnabled() || s.cfg.DisableAuth && actor.Credential == auth.CredentialDevMode {
		return write(ctx), false
	}
	if !ok {
		s.authError(w, r, auth.ErrNotDerivable)
		return nil, true
	}
	starter, err := s.authSvc.PlanAction(ctx, actor, action)
	if err != nil {
		s.authError(w, r, err)
		return nil, true
	}
	return s.commitDoor(w, r, starter, public, write)
}

func (s *Server) commitDoor(w http.ResponseWriter, r *http.Request, starter auth.Starter, public []string, write func(context.Context) error) (error, bool) {
	return s.commitDoorWithOutcome(w, r, starter, public, write, func(bool, error) {})
}

// Report the publication decision exactly once, outside any retried
// transaction. A later refusal to disclose does not undo a committed write.
func (s *Server) commitDoorWithOutcome(w http.ResponseWriter, r *http.Request, starter auth.Starter, public []string, write func(context.Context) error, outcome func(replay bool, err error)) (error, bool) {
	ctx := r.Context()
	if starter.Version == 0 {
		actor, _ := auth.FromContext(ctx)
		if !s.authSvc.RecordsEnabled() || s.cfg.DisableAuth && actor.Credential == auth.CredentialDevMode {
			err := write(ctx)
			outcome(false, err)
			return err, false
		}
		outcome(false, auth.ErrNotDerivable)
		s.authError(w, r, auth.ErrNotDerivable)
		return nil, true
	}
	var domain error
	replay, err := s.authSvc.WriteStarter(ctx, starter, public, func(tx auth.Write) error {
		domain = write(tx.Context())
		return domain
	})
	outcome(replay, err)
	switch {
	case errors.Is(err, errPlatformCAS):
		s.httpErrorFor(w, r, http.StatusConflict, "record changed concurrently — re-read and retry")
	case err != nil && domain != nil && errors.Is(err, domain) && !isGrantRefusal(err):
		return err, false
	case err != nil:
		s.authError(w, r, err)
	case replay:
		actDone(w, r)
	default:
		if _, err = s.authSvc.CheckStarter(ctx, starter); err == nil {
			return nil, false
		}
		s.authError(w, r, err)
	}
	return nil, true
}

func (s *Server) teamDoor(w http.ResponseWriter, r *http.Request, team, op, target string, public []string, write func(context.Context) error) (error, bool) {
	a := mfa.Action{Operation: op, Target: target, Scope: mfa.ScopeForTeam("", team), Grant: mfa.Manage, Category: mfa.Credentials}
	return s.doorMutation(w, r, a, public, write)
}

// prepareDoor checks receipts before an expensive probe. A request may
// publish only through commitDoor, which repeats the check at the write.
func (s *Server) prepareDoor(w http.ResponseWriter, r *http.Request, action mfa.Action, public []string) (auth.Starter, bool) {
	ctx := r.Context()
	id, ok := auth.FromContext(ctx)
	if !s.authSvc.RecordsEnabled() || s.cfg.DisableAuth && id.Credential == auth.CredentialDevMode {
		return auth.Starter{}, true
	}
	if !ok {
		s.authError(w, r, auth.ErrNotDerivable)
		return auth.Starter{}, false
	}
	start, err := s.authSvc.PlanAction(ctx, id, action)
	if err == nil {
		var replay bool
		replay, err = s.authSvc.StarterReplay(ctx, start, public)
		if err == nil {
			if replay {
				actDone(w, r)
				return auth.Starter{}, false
			}
			return start, true
		}
	}
	s.authError(w, r, err)
	return auth.Starter{}, false
}

func (s *Server) prepareTeamDoor(w http.ResponseWriter, r *http.Request, team, grant, op, target string, public []string) (auth.Starter, bool) {
	return s.prepareDoor(w, r, mfa.Action{Operation: op, Target: target, Scope: mfa.ScopeForTeam("", team), Grant: grant, Category: mfa.Credentials}, public)
}
