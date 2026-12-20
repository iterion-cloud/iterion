package server

import (
	"fmt"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The ORG credential tier's control surface: an org's own provider keys and
// forfait blobs, plus the audience deciding which of its teams may spend
// them. Org-admin managed, and deliberately a mirror of the team endpoints
// — the records ARE ordinary ApiKey / OAuthRecord rows, under a reserved
// scope (secrets.OrgTierTenantID / OrgTierOwnerKey), so every shared write
// path (shape gate, sealing, rotation, the refresh worker) is reused.
//
// It exists because sharing a key across an org's product teams previously
// meant copying it into each of them: N writes per rotation, N places to
// forget one, and no way to tell whose spend was whose. See
// pkg/server/cloudpublisher/org_tier.go for the resolution side.
func (s *Server) registerOrgCredentialRoutes() {
	s.mux.Handle("GET /api/orgs/{id}/api-keys", s.requireAuth(http.HandlerFunc(s.handleListOrgApiKeys)))
	s.mux.Handle("POST /api/orgs/{id}/api-keys", s.requireAuth(http.HandlerFunc(s.handleCreateOrgApiKey)))
	s.mux.Handle("PATCH /api/orgs/{id}/api-keys/{key_id}", s.requireAuth(http.HandlerFunc(s.handleUpdateOrgApiKey)))
	s.mux.Handle("DELETE /api/orgs/{id}/api-keys/{key_id}", s.requireAuth(http.HandlerFunc(s.handleDeleteOrgApiKey)))

	s.mux.Handle("GET /api/orgs/{id}/oauth/connections", s.requireAuth(http.HandlerFunc(s.handleOrgListOAuth)))
	s.mux.Handle("POST /api/orgs/{id}/oauth/{kind}/authorize/start", s.requireAuth(http.HandlerFunc(s.handleOrgStartOAuth)))
	s.mux.Handle("POST /api/orgs/{id}/oauth/{kind}/authorize/complete", s.requireAuth(http.HandlerFunc(s.handleOrgCompleteOAuth)))
	s.mux.Handle("POST /api/orgs/{id}/oauth/{kind}/credentials", s.requireAuth(http.HandlerFunc(s.handleOrgUploadOAuth)))
	s.mux.Handle("POST /api/orgs/{id}/oauth/{kind}/refresh", s.requireAuth(http.HandlerFunc(s.handleOrgRefreshOAuth)))
	s.mux.Handle("PATCH /api/orgs/{id}/oauth/{kind}", s.requireAuth(http.HandlerFunc(s.handleOrgRenameOAuth)))
	s.mux.Handle("DELETE /api/orgs/{id}/oauth/{kind}", s.requireAuth(http.HandlerFunc(s.handleOrgDeleteOAuth)))

	s.mux.Handle("GET /api/orgs/{id}/credential-audience", s.requireAuth(http.HandlerFunc(s.handleGetOrgCredentialAudience)))
	s.mux.Handle("PATCH /api/orgs/{id}/credential-audience", s.requireAuth(s.gateDerivation(auth.MintTeamToken, http.HandlerFunc(s.handleUpdateOrgCredentialAudience))))
}

// orgCredentialScope validates the caller may administer the org's shared
// credentials and returns the reserved scope to store them under. It
// answers false having already written the error.
func (s *Server) orgCredentialScope(w http.ResponseWriter, r *http.Request, manage bool) (orgID, scope string, ok bool) {
	id, _ := auth.FromContext(r.Context())
	orgID = r.PathValue("id")
	allowed := s.canViewOrg(r.Context(), id, orgID)
	if manage {
		allowed = s.canManageOrg(r.Context(), id, orgID)
	}
	if !allowed {
		if manage {
			httpError(w, http.StatusForbidden, "org admin or owner required")
		} else {
			httpError(w, http.StatusForbidden, "not a member of this org")
		}
		return "", "", false
	}
	return orgID, secrets.OrgTierTenantID(orgID), true
}

// ---- API keys ----

func (s *Server) handleListOrgApiKeys(w http.ResponseWriter, r *http.Request) {
	_, scope, ok := s.orgCredentialScope(w, r, false)
	if !ok {
		return
	}
	// Owner "" — an org key is never user-scoped: it is the org's, and a
	// personal key hidden inside the org tier would be spendable by teams
	// whose members cannot see it.
	keys, err := s.apiKeys.ListByTeam(store.WithTenant(r.Context(), scope), scope, "")
	s.writeApiKeyList(w, r, scope, keys, err)
}

func (s *Server) handleCreateOrgApiKey(w http.ResponseWriter, r *http.Request) {
	_, scope, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.handleCreateApiKey(w, r, scope, "")
}

func (s *Server) handleUpdateOrgApiKey(w http.ResponseWriter, r *http.Request) {
	_, scope, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.handleUpdateApiKeyIn(w, r, scope)
}

func (s *Server) handleDeleteOrgApiKey(w http.ResponseWriter, r *http.Request) {
	_, scope, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.handleDeleteApiKeyIn(w, r, scope)
}

// ---- OAuth forfaits ----

func (s *Server) handleOrgListOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, false)
	if !ok {
		return
	}
	s.listOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID))
}

func (s *Server) handleOrgStartOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.startOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID), secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleOrgCompleteOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.completeOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID), secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleOrgUploadOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.uploadOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID), secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleOrgRefreshOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.refreshOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID), secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleOrgRenameOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.renameOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID), secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleOrgDeleteOAuth(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	s.deleteOAuthForOwner(w, r, secrets.OrgTierOwnerKey(orgID), secrets.OAuthKind(r.PathValue("kind")))
}

// ---- Audience ----

type orgCredentialAudienceView struct {
	Teams    []string `json:"teams"`
	AllTeams bool     `json:"all_teams"`
}

func (s *Server) handleGetOrgCredentialAudience(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, false)
	if !ok {
		return
	}
	o, err := s.authStore().GetOrg(r.Context(), orgID)
	if err != nil {
		httpError(w, mapAuthErrorStatus(err), "%s", err.Error())
		return
	}
	teams := o.CredentialAudience.Teams
	if teams == nil {
		teams = []string{}
	}
	writeJSON(w, orgCredentialAudienceView{Teams: teams, AllTeams: o.CredentialAudience.AllTeams})
}

func (s *Server) handleUpdateOrgCredentialAudience(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := s.orgCredentialScope(w, r, true)
	if !ok {
		return
	}
	var req struct {
		Teams    *[]string `json:"teams,omitempty"`
		AllTeams *bool     `json:"all_teams,omitempty"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	var o identity.Org
	dst := storedTarget{secrets.OrgTierTenantID(orgID), "", orgID}
	if !s.writeStored(w, r, dst, "org-credential-audience", req, func(tx secrets.StoredWrite) error {
		// Re-merge on each retry and validate every team in the same
		// snapshot in which the audience is replaced.
		ctx := tx.Context()
		var err error
		o, err = s.authStore().GetOrg(ctx, orgID)
		if err != nil {
			return err
		}
		if req.Teams != nil {
			teams, err := s.authStore().ListTeamsByOrg(ctx, orgID)
			if err != nil {
				return err
			}
			inOrg := make(map[string]bool, len(teams))
			for _, team := range teams {
				inOrg[team.ID] = true
			}
			clean := make([]string, 0, len(*req.Teams))
			seen := map[string]bool{}
			for _, id := range *req.Teams {
				if !inOrg[id] {
					return fmt.Errorf("team %s: %w — an org lends its credentials only to its own teams", id, errAudienceOutsideOrg)
				}
				if !seen[id] {
					clean = append(clean, id)
					seen[id] = true
				}
			}
			o.CredentialAudience.Teams = clean
		}
		if req.AllTeams != nil {
			o.CredentialAudience.AllTeams = *req.AllTeams
		}
		_, err = s.authStore().PatchOrg(ctx, orgID, identity.OrgPatch{CredentialAudience: &o.CredentialAudience})
		return err
	}) {
		return
	}
	s.auditOrg(r, orgID, "org.credential_audience.updated", "org", orgID, map[string]any{
		"teams": o.CredentialAudience.Teams, "all_teams": o.CredentialAudience.AllTeams,
	})
	teamsOut := o.CredentialAudience.Teams
	if teamsOut == nil {
		teamsOut = []string{}
	}
	writeJSON(w, orgCredentialAudienceView{Teams: teamsOut, AllTeams: o.CredentialAudience.AllTeams})
}
