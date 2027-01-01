package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// The outer auth pass precedes the mux. Only these three handlers consume
// the query selector. Use their precedence before judging a scope header.
func (s *Server) requestedTeam(r *http.Request) string {
	switch s.routePattern(r) {
	case "GET /api/runs", "GET /api/v1/runs/repos", "GET /api/v1/runs/stats":
		if team := strings.TrimSpace(r.URL.Query().Get("team_id")); team != "" {
			return team
		}
	}
	return strings.TrimSpace(r.Header.Get(tenantScopeHeader))
}

type landingKey struct{}

// admitLanding runs after intrinsic credential checks and resource resolution.
// A route which changes the caller's grant or signs a new scope checks the
// resolved destination in the service. Evaluating the old scope here would
// start a deadline for a team this request never visits.
func (s *Server) admitLanding(w http.ResponseWriter, r *http.Request, id auth.Identity) (context.Context, bool) {
	ctx := r.Context()
	if !s.authSvc.RecordsEnabled() || id.Credential == auth.CredentialDevMode {
		if id.Credential == auth.CredentialPAT && ctx.Value(landingKey{}) == nil {
			s.markPATUsed(id.CredentialID)
			ctx = context.WithValue(ctx, landingKey{}, mfa.Scope{})
		}
		return ctx, true
	}
	pattern := s.routePattern(r)
	switch pattern {
	case "POST /api/auth/me/team/{team_id}", "POST /api/auth/me/org/{org_id}", "POST /api/auth/invitations/accept":
		if id.Credential == auth.CredentialAccessToken {
			return ctx, true
		}
	}
	p := s.requestPolicy(r)
	scope, ok := s.requestLanding(w, r, id, pattern, p)
	if !ok {
		return nil, false
	}
	if already, checked := ctx.Value(landingKey{}).(mfa.Scope); checked {
		if already != scope {
			s.authError(w, r, auth.ErrCredentialConflict)
			return nil, false
		}
		return ctx, true
	}
	ctx = auth.WithLanding(ctx, scope)
	live, v, err := s.authSvc.StandingAt(ctx, id, scope, p.operation)
	if err != nil {
		s.authError(w, r, err)
		return nil, false
	}
	if id.IsSuperAdmin && !live.IsSuperAdmin {
		s.authError(w, r, auth.ErrCredentialConflict)
		return nil, false
	}
	if v.Restricted() {
		ctx = context.WithValue(ctx, restrictedProfileKey{}, true)
	}
	if pattern == "GET /api/me/pool" {
		ctx, ok = s.admitPledges(w, r.WithContext(ctx), id, scope)
		if !ok {
			return nil, false
		}
	}
	if id.Credential == auth.CredentialPAT {
		// An unpinned PAT without a team grant relies on platform
		// authority even when reaching an account surface.
		if id.TeamPin == "" && id.Role == "" && !s.platformAuthorityStands(w, r.WithContext(ctx)) {
			return nil, false
		}
		s.markPATUsed(id.CredentialID)
	}
	return context.WithValue(ctx, landingKey{}, scope), true
}

// replaySelector sees exactly the bounded bytes the handler decodes. Decode
// into the handler's shape so even duplicate fields resolve identically.
func replaySelector[T any](w http.ResponseWriter, r *http.Request, dst *T) bool {
	if r.GetBody == nil {
		httpError(w, http.StatusBadRequest, "a request body is required")
		return false
	}
	body, err := r.GetBody()
	if err != nil {
		httpError(w, http.StatusBadRequest, "could not read request body")
		return false
	}
	defer body.Close()
	copy := r.WithContext(r.Context())
	copy.Body = body
	return decodeJSON(w, copy, dst)
}

func (s *Server) requestLanding(w http.ResponseWriter, r *http.Request, id auth.Identity, pattern string, p requestPolicy) (mfa.Scope, bool) {
	ctx := r.Context()
	switch pattern {
	case "GET /api/auth/me":
		// Where the session works, as the answer that minted it: the two
		// name one restriction.
		scope, err := s.authSvc.ProfileLanding(ctx, id)
		if err != nil {
			s.identityFailure(w, r, err)
			return mfa.Scope{}, false
		}
		return scope, true
	case "POST /api/v1/assistant/authoring/commit":
		if s.botSources != nil {
			var req struct {
				EditorPath string `json:"editor_path"`
			}
			if !replaySelector(w, r, &req) {
				return mfa.Scope{}, false
			}
			if path := strings.TrimSpace(req.EditorPath); strings.HasPrefix(path, botSourceEditorScheme) {
				team, _, _, err := parseBotSourceEditorPathServer(path)
				if err != nil {
					httpError(w, http.StatusBadRequest, "invalid botsource editor path")
					return mfa.Scope{}, false
				}
				return s.teamLanding(w, r, team)
			}
		}
	case "POST /api/me/tokens", "POST /api/me/gateway-provision-tokens":
		var req createPATReq
		if !replaySelector(w, r, &req) {
			return mfa.Scope{}, false
		}
		if req.TeamID != "" {
			return s.teamLanding(w, r, req.TeamID)
		}
		if id.IsSuperAdmin {
			return mfa.PlatformScope(), true
		}
		return s.teamLanding(w, r, id.TeamID)
	case "POST /api/me/agora/devices":
		var req agoraApprovalReq
		if !replaySelector(w, r, &req) {
			return mfa.Scope{}, false
		}
		if req.OrgID == "" {
			httpError(w, http.StatusBadRequest, "org_id required")
			return mfa.Scope{}, false
		}
		if _, err := s.agoraOrgFor(ctx, id.UserID, req.OrgID); err != nil {
			s.agoraApprovalError(w, r, err)
			return mfa.Scope{}, false
		}
		return mfa.ScopeForOrg(req.OrgID), true
	case "POST /api/me/tokens/{token_id}/enable", "POST /api/me/tokens/{token_id}/regenerate":
		row, err := s.pats.Get(ctx, extractRunID(r.URL.EscapedPath(), 3))
		if err != nil {
			s.patStateError(w, r, extractRunID(r.URL.EscapedPath(), 3), err)
			return mfa.Scope{}, false
		}
		if row.UserID != id.UserID {
			httpError(w, http.StatusForbidden, "token owner required")
			return mfa.Scope{}, false
		}
		if row.TeamID == "" {
			if !s.platformAuthorityStands(w, r) {
				return mfa.Scope{}, false
			}
			return mfa.PlatformScope(), true
		}
		return s.teamLanding(w, r, row.TeamID)
	case "POST /api/teams":
		var req createTeamReq
		if !replaySelector(w, r, &req) {
			return mfa.Scope{}, false
		}
		if req.OrgID == "" {
			req.OrgID = id.OrgID
		}
		return mfa.ScopeForOrg(req.OrgID), true
	case "GET /api/me/pool", "PUT /api/me/pool/{source}/{ref}":
		org := id.OrgID
		if org == "" && id.TeamID != "" {
			t, ok := s.teamLanding(w, r, id.TeamID)
			if !ok {
				return mfa.Scope{}, false
			}
			org = t.OrgID
		}
		if org == "" {
			return mfa.AccountScope(), true
		}
		return mfa.ScopeForOrg(org), true
	case "GET /api/me/api-keys", "POST /api/me/api-keys", "GET /api/me/secrets", "POST /api/me/secrets":
		return s.teamLanding(w, r, id.TeamID)
	case "PATCH /api/me/api-keys/{key_id}", "DELETE /api/me/api-keys/{key_id}":
		row, err := s.apiKeys.Get(ctx, extractRunID(r.URL.EscapedPath(), 3))
		if errors.Is(err, secrets.ErrApiKeyNotFound) {
			if r.Method == http.MethodDelete {
				// An absent key and a key hidden by the tenant filter take
				// the same path. Only an authorized receipt can confirm removal.
				return s.teamLanding(w, r, id.TeamID)
			}
			httpError(w, http.StatusNotFound, "key not found")
			return mfa.Scope{}, false
		}
		if err != nil {
			s.identityFailure(w, r, err)
			return mfa.Scope{}, false
		}
		return s.teamLanding(w, r, row.ScopeTeamID)
	case "PATCH /api/me/secrets/{secret_id}", "DELETE /api/me/secrets/{secret_id}":
		row, err := s.genericSecrets.Get(ctx, extractRunID(r.URL.EscapedPath(), 3))
		if errors.Is(err, secrets.ErrGenericSecretNotFound) {
			if r.Method == http.MethodDelete {
				// A missing row still retries a pin sweep in the selected team.
				return s.teamLanding(w, r, id.TeamID)
			}
			httpError(w, http.StatusNotFound, "secret not found")
			return mfa.Scope{}, false
		}
		if err != nil {
			s.identityFailure(w, r, err)
			return mfa.Scope{}, false
		}
		return s.teamLanding(w, r, row.ScopeTeamID)
	}
	switch p.landing {
	case mfa.ScopePlatform:
		return mfa.PlatformScope(), true
	case mfa.ScopeAccount:
		return mfa.AccountScope(), true
	case mfa.ScopeTeam:
		if teamIDRoutePattern(pattern) {
			// A tracing middleware stamps Pattern before dispatch without
			// the mux's path values, so an empty wildcard — not Pattern
			// alone — tells whether the match still has to be read.
			if r.Pattern == "" || r.PathValue("id") == "" {
				// Before dispatch use the mux's matched wildcard position,
				// preserving escaped slashes and the normal slug lookup.
				r = r.Clone(ctx)
				r.Pattern = pattern
				r.SetPathValue("id", extractRunID(r.URL.EscapedPath(), 2))
				s.canonicalizeTeamPathValue(r)
			}
			return s.teamLanding(w, r, r.PathValue("id"))
		}
	case mfa.ScopeOrg:
		org := extractRunID(r.URL.EscapedPath(), 2)
		if pattern == "POST /api/orgs/{id}/invitations" {
			var req orgInvitationRequest
			if !replaySelector(w, r, &req) {
				return mfa.Scope{}, false
			}
			if req.TeamID == "" {
				var err error
				req.TeamID, err = s.firstTeamInOrg(ctx, org)
				if err != nil {
					s.identityFailure(w, r, err)
					return mfa.Scope{}, false
				}
			}
			team, ok := s.teamLanding(w, r, req.TeamID)
			if ok && team.OrgID != org {
				httpError(w, http.StatusNotFound, "team not in org")
				return mfa.Scope{}, false
			}
			return team, ok
		}
		return mfa.ScopeForOrg(org), true
	}
	if id.TeamID != "" {
		return s.teamLanding(w, r, id.TeamID)
	}
	if id.OrgID != "" {
		return mfa.ScopeForOrg(id.OrgID), true
	}
	return mfa.AccountScope(), true
}

func (s *Server) teamLanding(w http.ResponseWriter, r *http.Request, teamID string) (mfa.Scope, bool) {
	t, err := s.landingTeam(r.Context(), teamID)
	if errors.Is(err, identity.ErrNotFound) {
		httpError(w, http.StatusNotFound, "team not found")
		return mfa.Scope{}, false
	}
	if err != nil {
		s.identityFailure(w, r, err)
		return mfa.Scope{}, false
	}
	return mfa.ScopeForTeam(t.OrgID, t.ID), true
}

func (s *Server) landingTeam(ctx context.Context, teamID string) (identity.Team, error) {
	t, err := s.authStore().GetTeam(ctx, teamID)
	if err != nil {
		return identity.Team{}, err
	}
	if teamID == "" || t.ID != teamID {
		return identity.Team{}, identity.ErrNotFound
	}
	if t.OrgID != "" {
		if _, err := s.authStore().GetOrg(ctx, t.OrgID); err != nil {
			return identity.Team{}, err
		}
	}
	return t, nil
}

type admittedPledgesKey struct{}

// The list includes earlier pledges outside the currently selected org.
// Resolve each owning org once and give the handler exactly that snapshot.
func (s *Server) admitPledges(w http.ResponseWriter, r *http.Request, id auth.Identity, selected mfa.Scope) (context.Context, bool) {
	ctx := r.Context()
	rows, err := s.credPoolPledges.ListByUser(ctx, id.UserID)
	if err != nil {
		s.identityFailure(w, r, err)
		return nil, false
	}
	checked := map[string]bool{}
	for _, p := range rows {
		if checked[p.PoolID] {
			continue
		}
		pool, err := s.credPoolPools.Get(ctx, p.PoolID)
		if errors.Is(err, credpool.ErrNotFound) {
			httpError(w, http.StatusNotFound, "pledge owner not found")
			return nil, false
		}
		if err != nil {
			s.identityFailure(w, r, err)
			return nil, false
		}
		checked[p.PoolID] = true
		scope := mfa.AccountScope()
		switch pool.EffectiveOwnerType() {
		case credpool.PoolOwnerOrg:
			scope = mfa.ScopeForOrg(pool.OrgID)
		case credpool.PoolOwnerPlatform:
			scope = mfa.PlatformScope()
		}
		if scope == selected {
			continue
		}
		if _, _, err = s.authSvc.StandingAt(ctx, id, scope, ""); err != nil {
			s.authError(w, r, err)
			return nil, false
		}
	}
	return context.WithValue(ctx, admittedPledgesKey{}, rows), true
}
