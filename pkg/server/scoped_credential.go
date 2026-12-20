package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// A create targets the selected scope and owner, never the freshly
// generated id. Subsequent requests target the record actually read.
type storedTarget struct {
	tenant, owner, id string
}

// Even before enforcement, use receipts wherever records are wired.
// Only a local synthetic principal may use the development path.
func (s *Server) storedStanding(ctx context.Context) bool {
	actor, _ := auth.FromContext(ctx)
	return s.authSvc.RecordsEnabled() && (!s.cfg.DisableAuth || actor.Credential != auth.CredentialDevMode)
}

func (s *Server) storedAction(ctx context.Context, id auth.Identity, dst storedTarget, op string) (auth.Starter, error) {
	a := mfa.Action{Operation: op, Target: dst.id, Scope: mfa.ScopeForTeam("", dst.tenant), Category: mfa.Credentials, Grant: mfa.Manage}
	if org, ok := secrets.OrgIDFromTierScope(dst.tenant); ok {
		a.Scope = mfa.ScopeForOrg(org)
	} else if dst.tenant == secrets.PlatformTenantID {
		a.Scope, a.Category, a.Grant = mfa.PlatformScope(), mfa.Platform, ""
	} else if dst.owner != "" {
		a.Grant = mfa.PinnedMember
		if id.UserID != dst.owner {
			// A manager cannot administer someone else's personal row.
			a.Grant = mfa.RequirePlatform
		} else if id.IsSuperAdmin {
			if _, err := s.authStore().GetMembership(ctx, id.UserID, dst.tenant); errors.Is(err, identity.ErrNotFound) {
				a.Grant = mfa.RequirePlatform
			} else if err != nil {
				return auth.Starter{}, err
			}
		}
	}
	return s.authSvc.PlanAction(ctx, id, a)
}

var errAudienceOutsideOrg = errors.New("team is not in this org")

// Only non-credential inputs enter the act binding. Keep the standing
// check, the scoped writer, any default or pin changes, and the receipt in
// one commit. A successful response also needs current disclosure rights.
func (s *Server) writeStored(w http.ResponseWriter, r *http.Request, dst storedTarget, op string, public any, fn func(secrets.StoredWrite) error) bool {
	ctx := r.Context()
	run := func(tx context.Context) error {
		return secrets.InStoredWrite(tx, s.apiKeys, s.genericSecrets, dst.tenant, dst.owner, fn)
	}
	var err error
	var replay bool
	if !s.storedStanding(ctx) {
		// Single-user mode has neither a receipt service nor an actor row.
		err = credentialtx.SharedMemory().Run(context.WithoutCancel(ctx), run)
	} else {
		actor, _ := auth.FromContext(ctx)
		var starter auth.Starter
		var inputs []byte
		inputs, err = json.Marshal(public)
		if err == nil {
			starter, err = s.storedAction(ctx, actor, dst, op)
		}
		if err == nil {
			replay, err = s.authSvc.WriteStarter(ctx, starter, []string{dst.owner, string(inputs)}, func(w auth.Write) error { return run(w.Context()) })
		}
		if err == nil {
			_, err = s.authSvc.CheckStarter(ctx, starter)
		}
	}
	switch {
	case errors.Is(err, errAudienceOutsideOrg):
		httpError(w, http.StatusUnprocessableEntity, "%s", err)
	case errors.Is(err, errManagedSecretEdit) || errors.Is(err, errForgeBindingCheck):
		httpError(w, managedSecretGestureStatus(err), "%s", err)
	case errors.Is(err, secrets.ErrApiKeyNotFound), errors.Is(err, secrets.ErrGenericSecretNotFound):
		httpError(w, http.StatusNotFound, "credential not found")
	case errors.Is(err, secrets.ErrApiKeyChanged), errors.Is(err, secrets.ErrGenericSecretConflict):
		httpError(w, http.StatusConflict, "credential changed concurrently — read it again and retry")
	case err != nil:
		s.authError(w, r, err)
	case replay && (op == "key-pin-sweep" || op == "generic-pin-sweep"):
		// A concurrent sweep acknowledged cleanup only. Its resource was absent.
		missingStoredReply(w, op == "key-pin-sweep")
	case replay:
		actDone(w, r)
	default:
		return true
	}
	return false
}

func missingStoredReply(w http.ResponseWriter, key bool) {
	if key {
		httpError(w, http.StatusNotFound, "key not found")
		return
	}
	httpError(w, http.StatusNotFound, "secret not found")
}

// A delete and a repair of pins left by an earlier release are distinct
// operations. An acknowledged repair still means "not found". Consult both
// before looking at a replacement row or attempting a fresh repair.
func (s *Server) replayStoredDelete(w http.ResponseWriter, r *http.Request, tenant, target, family string) bool {
	if !s.storedStanding(r.Context()) {
		return false
	}
	actor, _ := auth.FromContext(r.Context())
	var missing bool
	done, err := s.authSvc.ReplayRemoval(r.Context(), actor, []string{family + "-delete", family + "-pin-sweep"}, func(ctx context.Context, kind string, scope auth.RemovalScope) (auth.Starter, []string, error) {
		missing = kind == family+"-pin-sweep"
		if scope.OwnerID == "" {
			if _, err := s.checkDerivation(ctx, actor, auth.MintTeamToken); err != nil {
				return auth.Starter{}, nil, err
			}
		}
		starter, err := s.storedAction(ctx, actor, storedTarget{tenant, scope.OwnerID, target}, kind)
		return starter, []string{scope.OwnerID, "null"}, err
	})
	switch {
	case err != nil:
		s.authError(w, r, err)
	case !done:
		return false
	case missing:
		missingStoredReply(w, family == "key")
	default:
		actDone(w, r)
	}
	return true
}

// A tenant manager may finish an old, interrupted pin sweep. Neither a
// missing row nor the retry itself grants authority over that tenant.
// Re-read absence before touching the pins and keep the original 404.
func (s *Server) sweepMissingStored(w http.ResponseWriter, r *http.Request, dst storedTarget, key bool) ([]string, bool) {
	ctx := r.Context()
	if !s.storedStanding(ctx) {
		pins, err := s.retryCredentialPinSweep(r, dst.tenant, dst.id)
		if err != nil {
			httpError(w, http.StatusInternalServerError, "credential %s is deleted, but clearing the pins that name it still fails: %v", dst.id, err)
			return nil, false
		}
		return pins, true
	}
	actor, _ := auth.FromContext(ctx)
	allowed, err := s.mayClearTenantPinsOrFail(ctx, actor, dst.tenant)
	if err != nil {
		s.identityFailure(w, r, err)
		return nil, false
	}
	if !allowed {
		return nil, true
	}
	if _, err = s.checkDerivation(ctx, actor, auth.MintTeamToken); err != nil {
		s.derivationError(w, r, err)
		return nil, false
	}
	op := "generic-pin-sweep"
	if key {
		op = "key-pin-sweep"
	}
	var pins []string
	ok := s.writeStored(w, r, dst, op, nil, func(tx secrets.StoredWrite) error {
		var err error
		var missing error
		if key {
			_, err = s.apiKeys.Get(tx.Context(), dst.id)
			missing = secrets.ErrApiKeyNotFound
		} else {
			_, err = s.genericSecrets.Get(tx.Context(), dst.id)
			missing = secrets.ErrGenericSecretNotFound
		}
		if err == nil {
			return auth.ErrCredentialConflict
		}
		if !errors.Is(err, missing) {
			return err
		}
		pins, err = s.sweepCredentialPins(tx.Context(), dst.tenant, dst.id)
		return err
	})
	return pins, ok
}

// The no-records local studio keeps the legacy detached sweep. Everywhere
// with standing, failure to remove a pin aborts the deletion too.
func (s *Server) deleteStored(w http.ResponseWriter, r *http.Request, dst storedTarget, op string, fn func(secrets.StoredWrite) error) (pins []string, sweepErr error, ok bool) {
	standing := s.storedStanding(r.Context())
	ok = s.writeStored(w, r, dst, op, nil, func(tx secrets.StoredWrite) error {
		if err := fn(tx); err != nil {
			return err
		}
		if !standing {
			return nil
		}
		var err error
		pins, err = s.sweepCredentialPins(tx.Context(), dst.tenant, dst.id)
		return err
	})
	if ok && !standing {
		ctx, cancel := pinGuardCtx(r)
		defer cancel()
		pins, sweepErr = s.sweepCredentialPins(ctx, dst.tenant, dst.id)
	}
	return pins, sweepErr, ok
}
