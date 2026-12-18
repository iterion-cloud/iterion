package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/plugin"
)

// The repository identity in a receipt has no credentials, signed query
// parameters or fragment. A local path continues to name that exact source.
func pluginSourceIdentity(source string) string {
	if !strings.Contains(source, "://") {
		return source
	}
	u, err := url.Parse(source)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func (s *Server) pluginChange(w http.ResponseWriter, r *http.Request, kind string, change plugin.Change, public ...string) (string, bool) {
	if !s.platformAuthorityStands(w, r) {
		return "", false
	}
	guard := s.pluginGuard(r, kind, public)
	var refusal pluginAuthorityError
	name, replay, err := change.Apply(r.Context(), guard)
	switch {
	case errors.Is(err, plugin.ErrPending):
		s.httpErrorFor(w, r, http.StatusConflict, "plugin write pending recovery; retry the original operation with the same Idempotency-Key")
	case errors.As(err, &refusal):
		s.authError(w, r, refusal.error)
	case errors.Is(err, plugin.ErrMissing) && kind == "plugin.configure":
		http.Error(w, "plugin not found", http.StatusNotFound)
	case err != nil:
		// A source URL can contain private parameters, as can an error from git
		// or the configuration parser. Never return their text to the caller.
		http.Error(w, "plugin change failed", http.StatusBadRequest)
	case replay:
		actDone(w, r)
	default:
		return name, s.platformAuthorityStands(w, r)
	}
	return "", false
}

type pluginAuthorityError struct{ error }

func (e pluginAuthorityError) Unwrap() error { return e.error }
func pluginGuardError(err error) error {
	if err == nil {
		return nil
	}
	return pluginAuthorityError{err}
}
func (s *Server) pluginGuard(r *http.Request, kind string, public []string) plugin.Guard {
	actor, _ := auth.FromContext(r.Context())
	var guard plugin.Guard

	if s.authSvc.RecordsEnabled() && !s.cfg.DisableAuth {
		guard.ID = auth.ActID(r.Context())
		guard.ConfigFields = func(fields []string) { public = append(public, fields...) }
		guard.Probe = func() (bool, error) {
			done, err := s.authSvc.PlatformReplay(r.Context(), actor, kind, public)
			return done, pluginGuardError(err)
		}
		guard.Uncertain = func(err error) bool { return errors.Is(err, auth.ErrCredentialNotDurable) }
	}
	guard.Commit = func() (bool, error) {
		// All filesystem work has already happened, under the registry lock.
		// Retry just the authority read, actor/PAT touches and act receipt.
		if !s.authSvc.RecordsEnabled() && !s.cfg.DisableAuth {
			d, err := s.checkDerivation(r.Context(), actor, auth.ExercisePlatformAuthority)
			if err == nil && !d.User.IsSuperAdmin {
				err = auth.ErrNotDerivable
			}
			return false, pluginGuardError(err)
		}
		done, err := s.platformMutation(r.Context(), kind, public, func(context.Context) error { return nil })
		return done, pluginGuardError(err)
	}

	return guard
}
