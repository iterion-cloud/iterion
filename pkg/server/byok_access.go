package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// Only shared team BYOK records have object permissions. Personal credentials
// and the reserved organization/platform tiers retain their own boundaries.
func isTeamApiKey(k secrets.ApiKey) bool {
	return k.ScopeUserID == "" && ordinaryKeyTeam(k.ScopeTeamID)
}
func ordinaryKeyTeam(team string) bool {
	return team != "" && team != secrets.PlatformTenantID && !secrets.IsOrgTierScope(team)
}
func (s *Server) keyPrincipal(ctx context.Context, id auth.Identity, team string) authz.Principal {
	if id.IsSynthetic() || id.PinRefusesTeam(team) || !ordinaryKeyTeam(team) {
		return authz.Principal{}
	}
	if id.IsSuperAdmin {
		return authz.Principal{UserID: id.UserID, TenantID: team, Administrator: true}
	}
	return s.botPrincipal(ctx, id, team)
}
func (s *Server) keyDecision(ctx context.Context, id auth.Identity, action authz.Action, k secrets.ApiKey) authz.Decision {
	if !authz.KeyPolicy().Defines(action) {
		return authz.Decision{Reason: "unknown_action"}
	}
	if !isTeamApiKey(k) {
		return authz.Decision{Allowed: s.canMutateScopedRecord(ctx, id, k.ScopeUserID, k.ScopeTeamID), Reason: "credential_scope"}
	}
	policy, err := s.authorizationPolicy(ctx, authz.KeyPolicy())
	if err != nil {
		return authz.Decision{Reason: "policy_unavailable"}
	}
	return policy.Decide(s.keyPrincipal(ctx, id, k.ScopeTeamID), action, authz.Resource{ID: k.ID, TenantID: k.ScopeTeamID, Access: k.Access})
}
func (s *Server) requireKeyAction(w http.ResponseWriter, r *http.Request, action authz.Action, k secrets.ApiKey) bool {
	id, _ := auth.FromContext(r.Context())
	d := s.keyDecision(r.Context(), id, action, k)
	if d.Allowed {
		return true
	}
	if d.Reason == "policy_unavailable" {
		httpError(w, 503, "authorization policy unavailable")
		return false
	}
	httpError(w, 403, "permission %s required on this key", action)
	return false
}

// apiKeyAccessResponse contains sharing metadata only, never the credential,
// its ciphertext or authentication material.
type apiKeyAccessResponse struct {
	ID       string            `json:"id"`
	Version  int               `json:"version"`
	Access   authz.Access      `json:"access"`
	Defaults authz.Policy      `json:"defaults"`
	Members  []botAccessMember `json:"members"`
}
type apiKeyAccessRequest struct {
	ID      string       `json:"id"`
	Version int          `json:"version"`
	Access  authz.Access `json:"access"`
}

func (s *Server) handleApiKeyAccess(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("id")
	id, _ := auth.FromContext(r.Context())
	if r.Method == http.MethodPut && !s.requireSafeOrigin(w, r) {
		return
	}
	p := s.keyPrincipal(r.Context(), id, team)
	if !p.Member && !p.Administrator {
		httpError(w, 403, "not a current team member")
		return
	}
	ctx := teamTenantCtx(r.Context(), team)
	key, err := s.apiKeys.Get(ctx, r.PathValue("key_id"))
	if err != nil {
		if errors.Is(err, secrets.ErrApiKeyNotFound) {
			httpError(w, 404, "key not found")
		} else {
			httpError(w, 503, "key unavailable")
		}
		return
	}
	if !isTeamApiKey(key) || key.ScopeTeamID != team {
		httpError(w, 403, "object sharing is available for team keys only")
		return
	}
	if !s.requireKeyAction(w, r, authz.KeyShare, key) {
		return
	}
	policy, err := s.authorizationPolicy(ctx, authz.KeyPolicy())
	if err != nil {
		httpError(w, 503, "authorization policy unavailable")
		return
	}
	if r.Method == http.MethodPut {
		var req apiKeyAccessRequest
		if err := readJSONStrict(r, &req); err != nil {
			httpError(w, 400, "invalid access request")
			return
		}
		if req.ID != key.ID || req.Version < 0 || req.Version != key.AccessVersion {
			httpError(w, 409, "key access changed; reload before saving")
			return
		}
		if err := policy.ValidateAccess(req.Access); err != nil {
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
			if s.authStore() == nil {
				httpError(w, 503, "team recipients unavailable")
				return
			}
			mb, err := s.authStore().GetMembership(ctx, user, team)
			if err != nil || !mb.Role.Valid() {
				httpError(w, 400, "owners and recipients must be current team members")
				return
			}
			candidate := s.keyPrincipal(ctx, auth.Identity{UserID: user}, team)
			if !candidate.Member && !candidate.Administrator {
				httpError(w, 400, "owners and recipients must be current team members")
				return
			}
		}
		key, err = s.apiKeys.UpdateAccess(ctx, key.ID, key.AccessVersion, req.Access, id.UserID)
		if err != nil {
			if errors.Is(err, secrets.ErrApiKeyChanged) {
				httpError(w, 409, "key access changed; reload before saving")
			} else if errors.Is(err, secrets.ErrApiKeyNotFound) {
				httpError(w, 404, "key not found")
			} else {
				httpError(w, 503, "key access unavailable")
			}
			return
		}
		s.auditApiKey(r, team, "access_changed", key.ID, map[string]any{"owner_id": key.Access.OwnerID, "grants": len(key.Access.Grants), "version": key.AccessVersion})
	}
	members := []botAccessMember{}
	if s.authStore() == nil {
		httpError(w, 503, "team recipients unavailable")
		return
	}
	roster, err := s.authStore().ListMembershipsByTeam(ctx, team)
	if err != nil {
		httpError(w, 503, "team recipients unavailable")
		return
	}
	for _, mb := range roster {
		name := mb.UserID
		if user, err := s.authStore().GetUser(ctx, mb.UserID); err == nil && user.Name != "" {
			name = user.Name
		}
		members = append(members, botAccessMember{ID: mb.UserID, Name: name})
	}
	writeJSON(w, apiKeyAccessResponse{ID: key.ID, Version: key.AccessVersion, Access: key.Access, Defaults: policy, Members: members})
}
