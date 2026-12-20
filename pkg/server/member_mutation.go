package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func isGrantRefusal(err error) bool {
	return errors.Is(err, auth.ErrStepUp) || errors.Is(err, auth.ErrPATPolicy) || errors.Is(err, auth.ErrMFAUnknown) || errors.Is(err, auth.ErrCredentialConflict) || errors.Is(err, auth.ErrCredentialNotDurable) || errors.Is(err, auth.ErrIdempotencyKeyMismatch) || errors.Is(err, auth.ErrNotDerivable) || errors.Is(err, auth.ErrRestricted) || errors.Is(err, auth.ErrTokenExpired) || errors.Is(err, auth.ErrSessionRevoked) || errors.Is(err, auth.ErrTokenRevoked)
}

// Use only for public, typed roster and quota settings. In particular a
// provider request, an invitation or a DNS challenge must never enter it.
func rosterInput(settings any) string {
	b, err := json.Marshal(settings)
	if err != nil {
		panic("invalid roster settings type")
	}
	return string(b)
}

func (s *Server) memberMutation(ctx context.Context, change auth.GrantChange, write func(context.Context) error) (bool, error) {
	actor, ok := auth.FromContext(ctx)
	if !s.authSvc.RecordsEnabled() || s.cfg.DisableAuth && actor.Credential == auth.CredentialDevMode {
		return false, write(ctx)
	}
	if !ok {
		return false, auth.ErrNotDerivable
	}
	// GrantMutation resolves the concrete org or team grant before
	// falling back to platform power, including in its transaction.
	if actor.IsSuperAdmin && change.Provider == "" && change.Kind != "create_provider" && change.PlatformOnly && !change.Demote && !change.Remove && change.MemberID == "" {
		public := append([]string{change.OrgID, change.TeamID, change.InvitationID}, change.BindingFields...)
		return s.platformMutation(ctx, change.Kind, public, write)
	}
	return s.authSvc.GrantMutation(ctx, actor, change, write)
}

// memberWrite emits only a receipt on replay. A first result or a domain
// error remains the responsibility of the calling handler.
func (s *Server) memberWrite(w http.ResponseWriter, r *http.Request, change auth.GrantChange, write func(context.Context) error) bool {
	replayed, err := s.memberMutation(r.Context(), change, write)
	switch {
	case auth.RemovalApplied(err):
		writeLocalRemoval(w, r, http.StatusOK)
	case err != nil:
		s.authError(w, r, err)
	case replayed:
		actDone(w, r)
	default:
		return true
	}
	return false
}

func (s *Server) withdrawInvitation(w http.ResponseWriter, r *http.Request, orgID string, inv identity.Invitation) bool {
	change := auth.GrantChange{Kind: "withdraw_invitation", InvitationID: inv.ID, OrgID: orgID, OrgOnly: orgID != "", TeamID: inv.TeamID, Remove: true}
	return s.memberWrite(w, r, change, func(ctx context.Context) error {
		return s.authStore().DeleteInvitation(ctx, inv.ID)
	})
}

func (s *Server) removeMembership(w http.ResponseWriter, r *http.Request, org, team, user string) {
	change := auth.GrantChange{OrgID: org, TeamID: team, MemberID: user, Remove: true, Kind: "remove_team_member"}
	if team == "" {
		change.OrgOnly = true
		change.Kind = "remove_org_member"
	}
	if !s.memberWrite(w, r, change, func(tx context.Context) error {
		if team == "" {
			if err := s.authStore().DeleteOrgMembership(tx, user, org); err != nil {
				return err
			}
			return s.revokeOrgTeamAccess(tx, r.WithContext(tx), org, user)
		}
		if err := s.authStore().DeleteMembership(tx, user, team); err != nil {
			return err
		}
		if f := s.takeInvitationsKeptOnRevokedTeamGrant(tx, requestActor(r), team, user, "creator_team_grant_removed"); f != nil {
			return f.err
		}
		return s.takeTeamRankInvitations(tx, requestActor(r), team, user, "", "creator_team_rank_lowered")
	}) {
		return
	}
	if team == "" {
		s.auditOrg(r, org, "org_member.removed", "member", user, nil)
	} else {
		s.auditTenant(r, team, "member.removed", "member", user, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeMembership runs after rank and boundary admission. The target and
// actor versions re-read in GrantMutation fence both ladders. Reconcile
// dependent invitations in the transaction, before publishing the result.
func (s *Server) writeMembership(w http.ResponseWriter, r *http.Request, org, team, user, role string, placement bool) {
	actor, _ := auth.FromContext(r.Context())
	change := auth.GrantChange{MemberID: user, OrgID: org, TeamID: team, Role: role, BindingFields: []string{r.Method, role}}
	at := time.Now().UTC()
	st := s.authStore()
	if team == "" {
		change.OrgOnly, change.PlatformOnly, change.Kind = true, placement, "write_org_member"
		mb, err := st.GetOrgMembership(r.Context(), user, org)
		if placement && errors.Is(err, identity.ErrNotFound) {
			mb = identity.OrgMembership{UserID: user, OrgID: org, JoinedAt: at}
		} else if err != nil {
			s.authError(w, r, err)
			return
		}
		next := identity.OrgRole(role)
		change.Demote = mb.Role.Valid() && (next == mb.Role || !next.AtLeast(mb.Role))
		mb.Role = next
		if !s.memberWrite(w, r, change, func(tx context.Context) error {
			if err := st.UpsertOrgMembership(tx, mb); err != nil {
				return err
			}
			return s.revokeInvitationsAboveOrgStanding(tx, r.WithContext(tx), org, user, next)
		}) {
			return
		}
		action := "org_member.role_changed"
		if placement {
			action = "org_member.added"
		}
		s.auditOrg(r, org, action, "member", user, map[string]any{"role": role})
		writeJSON(w, mb)
		return
	}
	change.Kind = "write_team_member"
	mb, err := st.GetMembership(r.Context(), user, team)
	if placement && errors.Is(err, identity.ErrNotFound) {
		mb = identity.Membership{UserID: user, TeamID: team, InvitedBy: actor.UserID, JoinedAt: at}
	} else if err != nil {
		s.authError(w, r, err)
		return
	}
	next := identity.Role(role)
	boundary := placement || grantNeedsOrgBoundary(next) || grantNeedsOrgBoundary(mb.Role)
	change.Demote = mb.Role.Valid() && (next == mb.Role || !mb.Role.IsConfigOnly() && !next.AtLeast(mb.Role))
	mb.Role = next
	if !s.memberWrite(w, r, change, func(tx context.Context) error {
		if boundary && org != "" {
			if _, err := st.GetOrgMembership(tx, user, org); err != nil {
				return err
			}
		}
		if err := st.UpsertMembership(tx, mb); err != nil {
			return err
		}
		return s.takeTeamRankInvitations(tx, requestActor(r), team, user, next, "creator_team_rank_lowered")
	}) {
		return
	}
	action := "member.role_changed"
	if placement {
		action = "member.added"
	}
	s.auditTenant(r, team, action, "member", user, map[string]any{"role": role})
	writeJSON(w, mb)
}

func (s *Server) patchTeam(w http.ResponseWriter, r *http.Request, teamID string, patch identity.TeamPatch, orgOnly, platformOnly bool) (identity.Team, bool) {
	var updated identity.Team
	ok := s.memberWrite(w, r, auth.GrantChange{Kind: "patch_team", TeamID: teamID, OrgOnly: orgOnly, PlatformOnly: platformOnly, BindingFields: []string{r.Pattern, rosterInput(patch)}}, func(tx context.Context) error {
		var err error
		updated, err = s.authStore().PatchTeam(tx, teamID, patch)
		return err
	})
	return updated, ok
}
