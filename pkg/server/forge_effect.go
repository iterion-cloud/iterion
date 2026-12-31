package server

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Match the actual connection and account. A use stamp is not a change to
// either. Mongo stores time at millisecond precision.
func sameForgeTarget(a, b forge.Connection) bool {
	a.LastUsedAt, b.LastUsedAt = nil, nil
	return reflect.DeepEqual(a, b)
}

func (s *Server) currentForgeTarget(tx context.Context, conn forge.Connection) (forge.Connection, error) {
	live, err := s.forgeConnections.Get(store.WithTenant(tx, conn.TenantID), conn.TenantID, conn.ID)
	if errors.Is(err, forge.ErrConnectionNotFound) {
		// A connection removed since admission is a changed target, not a
		// store failure: the caller refuses it like any other replacement.
		return forge.Connection{}, errPlatformCAS
	}
	if err != nil {
		return forge.Connection{}, err
	}
	if !sameForgeTarget(live, conn) {
		return forge.Connection{}, errPlatformCAS
	}
	return live, nil
}

type forgeEffect struct {
	request *http.Request
	start   auth.Starter
	kind    auth.Effect
	target  forge.Connection
	public  []string
}

// A human who holds the normal team grant has not used the platform
// override. The connection's own automatic upload always has a starter.
func (s *Server) planForgeEffect(w http.ResponseWriter, r *http.Request, kind auth.Effect, conn forge.Connection, public []string, creation *auth.Starter) (*forgeEffect, bool) {
	if !s.authSvc.RecordsEnabled() {
		return nil, true
	}
	id, _ := auth.FromContext(r.Context())
	if s.cfg.DisableAuth && id.Credential == auth.CredentialDevMode {
		return nil, true
	}
	var start auth.Starter
	if kind == auth.ConnectAvatar {
		if creation == nil || creation.Action.Operation != "create-forge-connection" || creation.Action.Destination.TeamID != conn.TenantID || !creation.Matches(id) {
			s.authError(w, r, auth.ErrNotDerivable)
			return nil, false
		}
		// A separate receipt for the child effect, preserving the original
		// credential, authority, grant versions and deadline by value.
		child, err := auth.DocumentActID(r.Context(), 0)
		if err != nil {
			s.authError(w, r, err)
			return nil, false
		}
		r = r.WithContext(child)
		start = creation.Clone()
		start.Action.Operation = kind.Operation()
		start.Action.Target = conn.ID
	} else {
		scoped := id
		scoped.IsSuperAdmin = false
		granted, err := s.canManageTeamOrFail(r.Context(), scoped, conn.TenantID)
		if err != nil {
			s.authError(w, r, err)
			return nil, false
		}
		if granted {
			// The team grant takes the ordinary path. An act id that
			// belongs to a dispatch never does, whatever changed since.
			if s.refuseTakenEffect(w, r, kind) {
				return nil, false
			}
			return nil, true
		}
		start, err = s.authSvc.PlanAction(r.Context(), id, mfa.Action{Operation: kind.Operation(), Target: conn.ID, Scope: mfa.ScopeForTeam("", conn.TenantID), Category: mfa.Platform, Grant: mfa.RequirePlatform})
		if err != nil {
			s.authError(w, r, err)
			return nil, false
		}
	}
	// The receipt binds the caller's intent to the connection's identity.
	// A revision the effect itself writes, as the applied avatar does,
	// cannot take part: the retry would fail its own comparison. The
	// revision at admission is the receipt's version, and the compare
	// before the send reads the live connection.
	fields := []string{conn.BaseURL(), string(conn.Provider), string(conn.Kind), conn.AccountID, conn.AccountLogin, conn.Namespace, conn.OAuthAppID, strconv.FormatInt(conn.InstallationID, 10)}
	return &forgeEffect{request: r, kind: kind, target: conn, start: start, public: append(fields, public...)}, true
}

type effectRefusal struct {
	cause error
	phase auth.DispatchPhase
}

func (e *effectRefusal) Error() string { return "forge operation was not dispatched again" }

func (s *Server) answeredEffect(w http.ResponseWriter, r *http.Request, err error) bool {
	var refusal *effectRefusal
	if !errors.As(err, &refusal) {
		return false
	}
	switch {
	case refusal.cause == nil:
		dispatchResponse(w, r, refusal.phase)
	case errors.Is(refusal.cause, errPlatformCAS), errors.Is(refusal.cause, auth.ErrDispatchHeld):
		s.httpErrorFor(w, r, http.StatusConflict, "connection changed or dispatch held")
	default:
		s.authError(w, r, refusal.cause)
	}
	return true
}

func (s *Server) sendForgeEffect(ctx context.Context, e *forgeEffect, send func(context.Context) error, book func(context.Context) error) error {
	if e == nil {
		if err := send(ctx); err != nil {
			return err
		}
		if book != nil {
			return book(ctx)
		}
		return nil
	}
	var result error
	version := e.target.UpdatedAt.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
	check := func(tx context.Context) error { _, err := s.currentForgeTarget(tx, e.target); return err }
	work := auth.DispatchWork{Check: check, Book: book, Send: func(call context.Context) auth.DispatchPhase {
		result = send(call)
		if result != nil {
			// A refusal raised before the provider request left is an
			// unsent operation, never an uncertain one.
			if errors.Is(result, forge.ErrRepoCreateRefused) {
				return auth.DispatchCancelled
			}
			return auth.DispatchUncertain
		}
		return auth.DispatchComplete
	}}
	phase, replay, err := s.authSvc.DispatchEffect(ctx, e.start, e.kind, version, e.public, work, func(phase auth.DispatchPhase) {
		record := s.auditTenant
		if e.start.Action.Authority == "platform" {
			record = s.auditPlatform
		}
		record(e.request, e.target.TenantID, "forge.dispatch."+string(phase), string(e.kind), e.target.ID, map[string]any{"act_id": auth.ActID(ctx)})
	})
	if replay || err != nil {
		return &effectRefusal{err, phase}
	}
	return result
}

// repoCreateGuard is the last read of the authority that admitted a
// repository creation, run by the provider right before the creation
// request. A dispatch reads its starter and its recorded target on one
// snapshot. The team grant has no starter: the target connection and the
// team grant are read again, and the standing of the session is read
// last, so a revocation committed while either read runs still refuses.
// Neither path records an uncertain send when this refuses: nothing
// reached the forge.
func (s *Server) repoCreateGuard(effect *forgeEffect, id auth.Identity, conn forge.Connection, teamID string) func(context.Context) error {
	return func(call context.Context) error {
		if effect != nil {
			return s.authSvc.CheckStarterTarget(call, effect.start, func(tx context.Context) error {
				_, err := s.currentForgeTarget(tx, effect.target)
				return err
			})
		}
		if !s.authSvc.RecordsEnabled() || s.cfg.DisableAuth && id.Credential == auth.CredentialDevMode {
			return nil
		}
		// The same selection planForgeEffect made: the team grant, never
		// the platform override a super-admin would otherwise reach.
		scoped := id
		scoped.IsSuperAdmin = false
		if _, err := s.currentForgeTarget(call, conn); err != nil {
			return err
		}
		granted, err := s.canManageTeamOrFail(call, scoped, teamID)
		if err != nil {
			return err
		}
		if !granted {
			return auth.ErrNotDerivable
		}
		if _, err := s.authSvc.AdmissionStanding(call, id); err != nil {
			return err
		}
		return nil
	}
}
