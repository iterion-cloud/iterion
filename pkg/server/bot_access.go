package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/store"
)

// botPrincipal resolves current standing, not the role cached in a JWT. A
// credential pin and synthetic purpose remain outer boundaries of delegation.
func (s *Server) botPrincipal(ctx context.Context, id auth.Identity, team string) authz.Principal {
	p := authz.Principal{UserID: id.UserID, TenantID: team}
	if id.IsSynthetic() || id.PinRefusesTeam(team) || team == "" || s.authStore() == nil {
		return authz.Principal{}
	}
	if id.IsSuperAdmin {
		p.Administrator = true
		return p
	}
	// Organization standing is a boundary before a team administration grant,
	// not merely a check for non-administrators. Resolve it from current rows.
	t, err := s.authStore().GetTeam(ctx, team)
	if err != nil {
		return p
	}
	orgMember := t.OrgID == ""
	if t.OrgID != "" {
		om, err := s.authStore().GetOrgMembership(ctx, id.UserID, t.OrgID)
		if err == nil && om.Role.Valid() {
			orgMember = true
			if om.Role == identity.OrgRoleAdmin || om.Role == identity.OrgRoleOwner {
				p.Administrator = true
				return p
			}
		}
	}
	mb, err := s.authStore().GetMembership(ctx, id.UserID, team)
	if err != nil || !mb.Role.Valid() {
		return p
	}
	if identity.OrgRoleForTeamRole(mb.Role) != "" && !orgMember {
		return p
	}
	if mb.Role.AtLeast(identity.RoleAdmin) {
		p.Administrator = true
		return p
	}

	p.Member, p.Role = true, string(mb.Role)
	return p
}

func (s *Server) botDecision(ctx context.Context, id auth.Identity, action authz.Action, bs botsource.BotSource) authz.Decision {
	policy, err := s.authorizationPolicy(ctx, authz.BotPolicy())
	if err != nil {
		return authz.Decision{Reason: "policy_unavailable"}
	}
	if !policy.Defines(action) {
		return authz.Decision{Reason: "unknown_action"}
	}
	if bs.TenantID == botsource.PlatformTenantID {
		return authz.Decision{Allowed: !id.IsSynthetic() && id.IsSuperAdmin, Reason: "platform_administrator"}
	}
	p := s.botPrincipal(ctx, id, bs.TenantID)
	// Compatibility is bounded to pre-ownership rows; an author does not gain
	// another author's new object merely by holding the old editor role.
	if policy.LegacyTeamEditor && bs.Access.OwnerID == "" && p.Member && p.Role == string(identity.RoleConfigEditor) && action != authz.BotShare {
		return authz.Decision{Allowed: true, Reason: "legacy_team_editor"}
	}
	return policy.Decide(p, action, authz.Resource{ID: bs.ID, TenantID: bs.TenantID, Access: bs.Access})
}

func (s *Server) canCreateBotSource(ctx context.Context, id auth.Identity, team, slug string) bool {
	if team == botsource.PlatformTenantID {
		return !id.IsSynthetic() && id.IsSuperAdmin
	}
	p := s.botPrincipal(ctx, id, team)
	policy, err := s.authorizationPolicy(ctx, authz.BotPolicy())
	if err != nil || !policy.Decide(p, authz.BotCreate, authz.Resource{TenantID: team}).Allowed {
		return false
	}
	if p.Administrator {
		return true
	}
	// A member's new object must not replace the implementation of an existing
	// catalog/platform name used by somebody else's schedules or bindings.
	hit, exists, err := s.resolveBotTier(ctx, team, slug, "")
	if err != nil {
		return false
	}
	if exists && hit.origin == "team" {
		return false
	}
	return !exists || p.Role == string(identity.RoleConfigEditor)
}

func (s *Server) requireBotAction(w http.ResponseWriter, r *http.Request, action authz.Action, bs botsource.BotSource) bool {
	id, _ := auth.FromContext(r.Context())
	if s.botDecision(r.Context(), id, action, bs).Allowed {
		return true
	}
	s.httpErrorFor(w, r, http.StatusForbidden, "permission %s required on this bot", action)
	return false
}

func (s *Server) registerBotAccessRoutes() {
	s.mux.Handle("GET /api/teams/{id}/bot-sources/{slug}/access", s.requireAuth(http.HandlerFunc(s.handleBotAccess)))
	s.mux.Handle("PUT /api/teams/{id}/bot-sources/{slug}/access", s.requireAuth(http.HandlerFunc(s.handleBotAccess)))
}

func (s *Server) handleBotAccess(w http.ResponseWriter, r *http.Request) {
	if s.botSources == nil {
		httpError(w, 501, "bot editing is not enabled")
		return
	}
	if r.Method == http.MethodPut && !s.requireSafeOrigin(w, r) {
		return
	}
	team := r.PathValue("id")
	id, _ := auth.FromContext(r.Context())
	p := s.botPrincipal(r.Context(), id, team)
	if !p.Member && !p.Administrator {
		httpError(w, 403, "not a member")
		return
	}
	ctx := store.WithTenant(r.Context(), team)
	bs, err := s.botSources.GetBySlug(ctx, team, r.PathValue("slug"))
	if err != nil {
		s.botSourceError(w, r, err)
		return
	}
	if !s.requireBotAction(w, r, authz.BotShare, bs) {
		return
	}
	if r.Method == http.MethodPut {
		var req botAccessRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.ID != bs.ID || req.Version <= 0 || req.Version != bs.Version {
			httpError(w, 409, "bot changed; reload its access before saving")
			return
		}
		if err := authz.BotPolicy().ValidateAccess(req.Access); err != nil {
			httpError(w, 400, "%s", err)
			return
		}
		subjects := []string{req.Access.OwnerID}
		for _, grant := range req.Access.Grants {
			if grant.UserID != "" {
				subjects = append(subjects, grant.UserID)
			}
			if grant.Role != "" && !identity.Role(grant.Role).Valid() {
				httpError(w, 400, "unknown team role")
				return
			}
		}
		for _, user := range subjects {
			mb, err := s.authStore().GetMembership(ctx, user, team)
			if err != nil || !mb.Role.Valid() {
				httpError(w, 400, "owners and recipients must be current team members")
				return
			}
		}
		bs, err = s.botSources.UpdateAccess(ctx, bs.ID, bs.Version, req.Access, id.UserID)
		if err != nil {
			s.botSourceError(w, r, err)
			return
		}
		s.auditTenant(r, team, "bot_source.access_changed", "bot_source", bs.ID, map[string]any{"owner_id": bs.Access.OwnerID, "grants": len(bs.Access.Grants), "version": bs.Version})
	}
	members := []botAccessMember{}
	roster, err := s.authStore().ListMembershipsByTeam(ctx, team)
	if err != nil {
		httpError(w, 503, "team recipients unavailable")
		return
	}
	for _, mb := range roster {
		name := mb.UserID
		if u, err := s.authStore().GetUser(ctx, mb.UserID); err == nil && u.Name != "" {
			name = u.Name
		}
		members = append(members, botAccessMember{ID: mb.UserID, Name: name})
	}
	policy, err := s.authorizationPolicy(r.Context(), authz.BotPolicy())
	if err != nil {
		httpError(w, 503, "authorization settings unavailable")
		return
	}
	s.writeJSONFor(w, r, botAccessResponse{ID: bs.ID, Version: bs.Version, Access: bs.Access, Defaults: policy, Members: members})
}

// authorizeBotSourceRoute handles admission before any submitted bundle is
// compiled or existing content is returned. The write seam checks again on the
// exact version it will replace, including assistant-mediated writes.
func (s *Server) authorizeBotSourceRoute(r *http.Request, id auth.Identity, team string) bool {
	slug := r.PathValue("slug")
	if slug == "" {
		// The list filters every object. An off-ladder role can have an
		// explicit grant without a global metadata default.
		p := s.botPrincipal(r.Context(), id, team)
		return p.Member || p.Administrator
	}
	bs, err := s.botSources.GetBySlug(store.WithTenant(r.Context(), team), team, slug)
	if errors.Is(err, botsource.ErrNotFound) {
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			return s.canCreateBotSource(r.Context(), id, team, slug)
		}
		// A team reader may learn that a name is absent; the handler answers
		// 404. This does not authorize reading or deleting an existing row.
		policy, err := s.authorizationPolicy(r.Context(), authz.BotPolicy())
		return err == nil && policy.Decide(s.botPrincipal(r.Context(), id, team), authz.BotRead, authz.Resource{TenantID: team}).Allowed
	}
	if err != nil {
		return false
	}
	action := authz.BotUpdate
	if r.Method == http.MethodGet {
		action = authz.BotSourceRead
	}
	if r.Method == http.MethodDelete && !strings.Contains(r.URL.Path, "/files/") {
		action = authz.BotDelete
	}
	return s.botDecision(r.Context(), id, action, bs).Allowed
}

func (s *Server) botSourcePermissions(ctx context.Context, team, slug string) (editable, sourceReadable bool) {
	if s.botSources == nil {
		return false, false
	}
	bs, err := s.botSources.GetBySlug(store.WithTenant(ctx, team), team, slug)
	if err != nil {
		return false, false
	}
	id, _ := auth.FromContext(ctx)
	return s.botDecision(ctx, id, authz.BotUpdate, bs).Allowed,
		s.botDecision(ctx, id, authz.BotSourceRead, bs).Allowed
}

type botAccessRequest struct {
	ID      string       `json:"id"`
	Version int          `json:"version"`
	Access  authz.Access `json:"access"`
}
type botAccessMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type botAccessResponse struct {
	ID       string            `json:"id"`
	Version  int               `json:"version"`
	Access   authz.Access      `json:"access"`
	Defaults authz.Policy      `json:"defaults"`
	Members  []botAccessMember `json:"members"`
}
