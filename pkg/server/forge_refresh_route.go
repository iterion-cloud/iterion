package server

import (
	"context"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
)

// handleForgeConnectionRefresh re-probes a GitHub-App connection's live state
// and re-syncs the stored GrantedPermissions immediately, so an owner who just
// changed the App's permissions on the forge (e.g. granted Commit statuses:
// write for the merge gate) doesn't have to wait for the periodic refresh
// worker — or restart the server — for iterion to pick them up. It also forces
// a fresh installation-token mint so the last-minted-token observability
// reflects the new grants. The connection store is shared, so the re-synced
// grant is visible to every replica at once — no cross-pod cache to flush.
// Team-scoped, same auth as the connection health view.
func (s *Server) handleForgeConnectionRefresh(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	if s.forgeConnections == nil {
		httpError(w, http.StatusNotFound, "forge integrations disabled")
		return
	}
	conn, ok := s.forgeConnForTenant(w, r, teamID, r.PathValue("conn_id"))
	if !ok {
		return
	}
	if conn.Kind != forge.KindGitHubApp || conn.InstallationID == 0 {
		httpError(w, http.StatusBadRequest, "refresh applies to GitHub-App connections only")
		return
	}
	starter, ok := s.prepareTeamDoor(w, r, teamID, mfa.View, "forge-reprobe", conn.ID, nil)
	if !ok {
		return
	}
	cfg, _, appErr := s.githubAppConfigForConnection(r.Context(), conn)
	if appErr != nil {
		// Never 502 here: resolving the App reads iterion's own store and
		// unseals its own key — no socket is opened, so blaming the forge
		// would send the operator to GitHub's status page for our outage.
		httpError(w, http.StatusInternalServerError, "%v", appErr)
		return
	}
	inst, err := forgegithub.InstallationInfo(r.Context(), s.forgeConnectionEgressClient(conn),
		forgegithub.APIBaseFor(conn.BaseURL()), cfg, conn.InstallationID, time.Now().UTC())
	if err != nil {
		httpError(w, http.StatusBadGateway, "probe installation: %v", err)
		return
	}
	// Re-sync the stored grant AND the installation account with the live
	// ones (the mint reads the first, the security-read key the second).
	if err, answered := s.commitDoor(w, r, starter, nil, func(tx context.Context) error {
		return s.syncGrantedPermissions(tx, conn, inst.Permissions, inst.Login)
	}); answered {
		return
	} else if err != nil {
		httpError(w, http.StatusInternalServerError, "could not record the installation grants")
		return
	}

	out := forgeConnectionHealth{
		Status:               string(conn.Status),
		StatusReason:         conn.StatusReason,
		Provider:             string(conn.Provider),
		Kind:                 string(conn.Kind),
		AccountLogin:         conn.AccountLogin,
		AppSlug:              conn.AppSlug,
		InstallationID:       conn.InstallationID,
		InstallationAccount:  inst.Login,
		ManageInstallURL:     inst.HTMLURL,
		GrantedPermissions:   inst.Permissions,
		MissingPermissions:   missingDeliveryFor(conn, inst.Permissions),
		MissingCIPermissions: missingCIFor(conn, inst.Permissions),
	}
	// Force a fresh token mint so the observability reflects the new grants:
	// the connection's cached client is dropped first, so forgeAdminFor
	// builds a new one and rest() mints on first use.
	s.forgetForgeAppClient(conn.ID)
	if admin, err := s.forgeAdminFor(r.Context(), conn); err == nil {
		if _, err := admin.ListRepos(r.Context(), forge.RepoQuery{}); err != nil {
			out.LiveError = err.Error()
		}
	}
	if tokenPerms, ok := forgegithub.LastMintedPermissions(conn.InstallationID); ok {
		out.TokenPermissions = tokenPerms
		out.TokenMissingPermissions = missingDeliveryFor(conn, tokenPerms)
	}
	if starter.Version != 0 {
		if _, err := s.authSvc.CheckStarter(r.Context(), starter); err != nil {
			s.authError(w, r, err)
			return
		}
	}
	writeJSON(w, out)
}
