package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// registerOrgSSORoutes wires the per-tenant SSO provider CRUD. An org admin
// self-serves their org's Keycloak (and, from Phase 2, a GitHub team
// allow-list), mirroring the forge OAuth-app routes: tenant-scoped, sealed
// secrets, admin-gated, audited.
func (s *Server) registerOrgSSORoutes() {
	s.mux.Handle("GET /api/orgs/{id}/sso/providers", s.requireAuth(http.HandlerFunc(s.handleListOrgSSOProviders)))
	// The writes change how the org's accounts sign in: they ask the
	// chokepoint first (gateDerivation).
	s.mux.Handle("POST /api/orgs/{id}/sso/providers", s.requireAuth(s.gateDerivation(auth.ChangeSignIn, s.handleCreateOrgSSOProvider)))
	s.mux.Handle("PATCH /api/orgs/{id}/sso/providers/{provider_id}", s.requireAuth(s.gateDerivation(auth.ChangeSignIn, s.handleUpdateOrgSSOProvider)))
	s.mux.Handle("DELETE /api/orgs/{id}/sso/providers/{provider_id}", s.requireAuth(s.gateDerivation(auth.ChangeSignIn, s.handleDeleteOrgSSOProvider)))
	s.mux.Handle("GET /api/orgs/{id}/sso/providers/{provider_id}/trust", s.requireAuth(http.HandlerFunc(s.handleOrgProviderTrust)))
	s.mux.Handle("PUT /api/orgs/{id}/sso/providers/{provider_id}/trust", s.requireAuth(s.gateDerivation(auth.ChangeSignIn, s.handleOrgProviderTrust)))
	s.mux.Handle("POST /api/orgs/{id}/sso/providers/{provider_id}/test", s.requireAuth(http.HandlerFunc(s.handleTestOrgSSOProvider)))
}

// orgSSOProviderReq is the create/update body. client_secret is write-only; an
// empty value on PATCH means "don't rotate the stored secret".
type orgSSOProviderReq struct {
	Kind            string   `json:"kind"`
	DisplayName     string   `json:"display_name"`
	Enabled         bool     `json:"enabled"`
	IssuerURL       string   `json:"issuer_url"`
	ClientID        string   `json:"client_id"`
	ClientSecret    string   `json:"client_secret"`
	Scopes          []string `json:"scopes"`
	DefaultRole     string   `json:"default_role"`
	AutoLinkOnEmail bool     `json:"auto_link_on_email"`
	// GitHub fields (wired in Phase 2).
	AutoProvision bool                     `json:"auto_provision"`
	Grants        []orgsso.GitHubTeamGrant `json:"grants"`
}

// orgSSOProviderBody decodes a create or update body. The provider's trust
// settings are not among its fields: a body that names one is refused
// rather than answered as if it had been applied.
func (s *Server) orgSSOProviderBody(w http.ResponseWriter, r *http.Request) (orgSSOProviderReq, bool) {
	var body struct {
		orgSSOProviderReq
		IdPSatisfiesMFA json.RawMessage `json:"idp_satisfies_mfa"`
		RequiredAMR     json.RawMessage `json:"required_amr"`
		IssuerFamily    json.RawMessage `json:"issuer_family"`
	}
	if !decodeJSON(w, r, &body) {
		return orgSSOProviderReq{}, false
	}
	if body.IdPSatisfiesMFA != nil || body.RequiredAMR != nil || body.IssuerFamily != nil {
		s.httpErrorCode(w, r, http.StatusBadRequest, "use_trust_route", "a provider's trust is changed at /api/orgs/{id}/sso/providers/{provider_id}/trust")
		return orgSSOProviderReq{}, false
	}
	return body.orgSSOProviderReq, true
}

// Include only public settings. The input of a credential replacement
// never becomes an idempotency field.
func (req orgSSOProviderReq) publicInputs(id string) []string {
	return []string{id, req.Kind, req.DisplayName, rosterInput(req.Enabled), req.IssuerURL, req.ClientID, rosterInput(req.Scopes), req.DefaultRole, rosterInput(req.AutoLinkOnEmail), rosterInput(req.AutoProvision), rosterInput(req.Grants)}
}

// orgSSOProviderView is the response shape: the stored row (SealedSecret is
// json:"-") plus the redirect URI an admin registers at their IdP.
type orgSSOProviderView struct {
	orgsso.OrgSSOProvider
	RedirectURI string `json:"redirect_uri,omitempty"`
}

func (s *Server) viewOrgSSOProvider(p orgsso.OrgSSOProvider) orgSSOProviderView {
	p.SealedSecret = nil // defensive — also json:"-"
	v := orgSSOProviderView{OrgSSOProvider: p}
	if p.Kind == orgsso.KindOIDC {
		v.RedirectURI = s.oidcRedirectURI(p.OIDCSlug())
	}
	return v
}

func (s *Server) handleListOrgSSOProviders(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canViewOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	teamID, ok := s.primaryTeamOfOrgOrFail(w, r, orgID)
	if !ok {
		return
	}
	rows, err := s.orgSSO.ListByTenant(store.WithTenant(r.Context(), teamID), teamID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "list sso providers: %v", err)
		return
	}
	views := make([]orgSSOProviderView, 0, len(rows))
	for _, p := range rows {
		views = append(views, s.viewOrgSSOProvider(p))
	}
	writeJSON(w, map[string]any{"providers": views})
}

func (s *Server) handleCreateOrgSSOProvider(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	teamID, ok := s.primaryTeamOfOrgOrFail(w, r, orgID)
	if !ok {
		return
	}
	req, ok := s.orgSSOProviderBody(w, r)
	if !ok {
		return
	}
	now := time.Now().UTC()
	row := orgsso.OrgSSOProvider{
		ID:        uuid.NewString(),
		TenantID:  teamID,
		Kind:      orgsso.Kind(strings.TrimSpace(req.Kind)),
		Enabled:   req.Enabled,
		CreatedBy: id.UserID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.applyOrgSSOReq(&row, req, true); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	proofs, override, err := s.prepareSSOGrants(r.Context(), id, &row)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	replayed, err := s.memberMutation(r.Context(), auth.GrantChange{Kind: "create_provider", Provider: createProviderExclusion(row), PlatformOnly: override, OrgID: orgID, OrgOnly: true, TeamID: teamID, BindingFields: req.publicInputs("")}, func(tx context.Context) error {
		tx = store.WithTenant(tx, teamID)

		if err := s.checkSSOProofs(tx, teamID, proofs); err != nil {
			return err
		}
		return s.authSvc.CreateOrgProvider(tx, s.orgSSO, orgID, row)
	})
	if replayed && err == nil {
		actDone(w, r)
		return
	}
	if err != nil {
		s.orgSSOActError(w, r, err)
		return
	}
	s.auditOrg(r, orgID, "org_sso.created", "org_sso_provider", row.ID, map[string]any{
		"kind": string(row.Kind), "enabled": row.Enabled,
	})
	writeJSON(w, s.viewOrgSSOProvider(row))
}

func (s *Server) handleUpdateOrgSSOProvider(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	teamID, ok := s.primaryTeamOfOrgOrFail(w, r, orgID)
	if !ok {
		return
	}
	providerID := r.PathValue("provider_id")
	ctx := store.WithTenant(r.Context(), teamID)
	row, ok := s.loadTenantOrgSSORow(ctx, w, teamID, providerID)
	if !ok {
		return
	}
	req, ok := s.orgSSOProviderBody(w, r)
	if !ok {
		return
	}
	// Kind is immutable; ignore any kind in the body.
	req.Kind = string(row.Kind)
	before := row
	row.Enabled = req.Enabled
	row.UpdatedAt = time.Now().UTC()
	if err := s.applyOrgSSOReq(&row, req, false); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	proofs, override, err := s.prepareSSOGrants(r.Context(), id, &row)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	platform := asPlatform(r)
	var taken auth.TrustPutResult
	change := auth.GrantChange{Kind: "update_provider", PlatformOnly: override || platform, Provider: providerSlug(row), OrgID: orgID, OrgOnly: true, TeamID: teamID,
		BindingFields: platformInput(platform, req.publicInputs(providerID)), Repoint: auth.RepointsProvider(before, row)}
	replayed, err := s.memberMutation(r.Context(), change, func(tx context.Context) (err error) {
		tx = store.WithTenant(tx, teamID)
		if err := s.matchSSO(tx, before); err != nil {
			return err
		}
		if err := s.checkSSOProofs(tx, teamID, proofs); err != nil {
			return err
		}
		taken, err = s.authSvc.UpdateOrgProvider(tx, s.orgSSO, orgID, row)
		return err
	})
	if replayed && err == nil {
		actDone(w, r)
		return
	}
	if err != nil {
		s.orgSSOActError(w, r, err)
		return
	}
	s.auditOrgTrust(r, orgID, row.ID, taken)
	s.auditOrg(r, orgID, "org_sso.updated", "org_sso_provider", row.ID, map[string]any{
		"kind": string(row.Kind), "enabled": row.Enabled,
	})
	writeJSON(w, s.viewOrgSSOProvider(row))
}

func (s *Server) handleDeleteOrgSSOProvider(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	teamID, ok := s.primaryTeamOfOrgOrFail(w, r, orgID)
	if !ok {
		return
	}
	providerID, platform := r.PathValue("provider_id"), asPlatform(r)
	change := auth.GrantChange{Kind: "delete_provider", PlatformOnly: platform, OrgID: orgID, OrgOnly: true, TeamID: teamID, BindingFields: platformInput(platform, []string{providerID})}
	row, err := s.orgSSO.Get(store.WithTenant(r.Context(), teamID), providerID)
	if err != nil || row.TenantID != teamID {
		// The retry of a deletion whose answer was lost finds no row.
		switch done, err := s.authSvc.GrantReplay(r.Context(), id, change); {
		case err != nil:
			s.orgSSOActError(w, r, err)
		case done:
			actDone(w, r)
		default:
			httpError(w, http.StatusNotFound, "provider not found")
		}
		return
	}
	change.Provider = providerSlug(row)
	var taken auth.TrustPutResult
	replayed, err := s.memberMutation(r.Context(), change, func(tx context.Context) (err error) {
		tx = store.WithTenant(tx, teamID)
		if err := s.matchSSO(tx, row); err != nil {
			return err
		}
		taken, err = s.authSvc.DeleteOrgProvider(tx, s.orgSSO, orgID, row)
		return err
	})
	if replayed && err == nil {
		actDone(w, r)
		return
	}
	if err != nil {
		s.orgSSOActError(w, r, err)
		return
	}
	s.auditOrgTrust(r, orgID, providerID, taken)
	s.auditOrg(r, orgID, "org_sso.deleted", "org_sso_provider", providerID, map[string]any{"kind": string(row.Kind)})
	w.WriteHeader(http.StatusNoContent)
}

// handleTestOrgSSOProvider runs a discovery smoke test against an OIDC row's
// issuer (through the SSRF guard) so an admin can validate config before
// enabling it. Never returns the client secret or the upstream body.
func (s *Server) handleTestOrgSSOProvider(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	teamID, ok := s.primaryTeamOfOrgOrFail(w, r, orgID)
	if !ok {
		return
	}
	providerID := r.PathValue("provider_id")
	row, ok := s.loadTenantOrgSSORow(store.WithTenant(r.Context(), teamID), w, teamID, providerID)
	if !ok {
		return
	}
	if row.Kind != orgsso.KindOIDC {
		httpError(w, http.StatusBadRequest, "test is only supported for oidc providers")
		return
	}
	var voided atomic.Bool
	conn, err := s.observedOrgOIDCConnector(r.Context(), row, func(got auth.TrustObservation) {
		if got.Outcome.Kind == mfa.OutcomeVoid {
			voided.Store(true)
		}
	})
	if err != nil {
		httpError(w, http.StatusInternalServerError, "open secret")
		return
	}
	// AuthorizeURL triggers discovery; a build success means the issuer is
	// reachable, advertises matching endpoints, and (strict) is https. The
	// discovery is observed as any other: when it voids the provider's
	// trust flag, the answer says so.
	if _, derr := conn.AuthorizeURL(r.Context(), s.oidcRedirectURI(row.OIDCSlug()), "test-state", "test-verifier"); derr != nil {
		writeJSON(w, map[string]any{"ok": false, "error": derr.Error()})
		return
	}
	if voided.Load() {
		writeJSON(w, map[string]any{"ok": true, "trust_voided": true})
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// applyOrgSSOReq validates a request against the row's kind and applies the
// mutable fields. On create, the secret is required for OIDC; on update an
// empty client_secret preserves the stored one. The role ceiling is enforced
// by orgsso.Validate (which rejects owner) — anyone reaching here passed
// canManageTeam (admin/owner), whose SSO grant ceiling is exactly "admin".
// A new issuer or client id must make a trust binding (oidc.ConfigBinding). A
// stored one that makes none keeps its other settings editable.
func (s *Server) applyOrgSSOReq(row *orgsso.OrgSSOProvider, req orgSSOProviderReq, create bool) error {
	issuer, client := row.IssuerURL, row.ClientID
	row.DisplayName = req.DisplayName
	switch orgsso.Kind(req.Kind) {
	case orgsso.KindOIDC:
		row.Kind = orgsso.KindOIDC
		row.IssuerURL = req.IssuerURL
		row.ClientID = req.ClientID
		row.Scopes = req.Scopes
		row.DefaultRole = identity.Role(strings.TrimSpace(req.DefaultRole))
		row.AutoLinkOnEmail = req.AutoLinkOnEmail
		if req.ClientSecret != "" {
			sealed, err := orgsso.SealClientSecret(s.sealer, row.ID, req.ClientSecret)
			if err != nil {
				return err
			}
			row.SealedSecret = sealed
		} else if create {
			return orgsso.ErrInvalid // client_secret required on create
		}
		// (update with empty secret keeps row.SealedSecret unchanged)
	case orgsso.KindGitHub:
		row.Kind = orgsso.KindGitHub
		row.AutoProvision = req.AutoProvision
		row.Grants = slices.Clone(req.Grants)
		// Only the server can grant control. Ignore self-asserted evidence.
		for i := range row.Grants {
			row.Grants[i].Verified = false
		}
	default:
		return orgsso.ErrInvalid
	}
	row.Normalize()
	if err := row.Validate(); err != nil || row.Kind != orgsso.KindOIDC || row.IssuerURL == issuer && row.ClientID == client {
		return err
	}
	if _, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID); err != nil {
		return fmt.Errorf("%w: %v", orgsso.ErrInvalid, err)
	}
	return nil
}

// loadTenantOrgSSORow fetches a provider and asserts it belongs to teamID,
// writing a 404 (and returning ok=false) otherwise. Shared by the
// update/delete/test handlers.
func (s *Server) loadTenantOrgSSORow(ctx context.Context, w http.ResponseWriter, teamID, providerID string) (orgsso.OrgSSOProvider, bool) {
	row, err := s.orgSSO.Get(ctx, providerID)
	if err != nil || row.TenantID != teamID {
		httpError(w, http.StatusNotFound, "provider not found")
		return orgsso.OrgSSOProvider{}, false
	}
	return row, true
}

// githubSSOOrigin is the forge origin GitHub SSO logins authenticate
// against (pkg/auth/oidc's github.com endpoints): an org of that name on any
// other GitHub instance is another org.
var githubSSOOrigin = forgeOrigin{scheme: "https", host: "github.com"}

// teamControlsGitHubOrg reports whether the team has proven control of a GitHub
// org — an active forge GitHub connection to github.com whose token is an org
// admin. This is the proof gate for GitHub SSO grants (an admin may only
// allow-list teams of a GitHub org they actually administer, closing H-8). A
// connection to another GitHub instance proves nothing: a team admin creates
// connections to any host, and that host answers what it likes about an org
// of the same name. Returns false when forge isn't wired or no connection
// proves control.
func (s *Server) teamControlsGitHubOrg(ctx context.Context, teamID, org string) bool {
	_, ok := s.gitHubControl(ctx, teamID, org)
	return ok
}

type controlProof struct {
	id, write        string
	created, updated time.Time
}

func (s *Server) gitHubControl(ctx context.Context, teamID, org string) (controlProof, bool) {
	if s.forgeConnections == nil || s.sealer == nil || org == "" {
		return controlProof{}, false
	}
	conns, err := s.forgeConnections.ListByTenant(store.WithTenant(ctx, teamID), teamID)
	if err != nil {
		return controlProof{}, false
	}
	for _, conn := range conns {
		if conn.Provider != forge.ProviderGitHub || conn.Status != forge.StatusActive {
			continue
		}
		if o, oerr := canonicalForgeBase(conn.BaseURL()); oerr != nil || o != githubSSOOrigin {
			continue
		}
		token, err := connection.ForgeAdminToken(ctx, s.credentialUses(), s.sealer, conn)
		if err != nil {
			continue
		}
		var installation int64
		if conn.Kind == forge.KindGitHubApp {
			// A github_app connection's sealed token is its installation's.
			installation = conn.InstallationID
		}
		cred := forgeCredentialForConnection(conn, token, s.outboundStrict())
		role, active, err := forgegithub.New(forge.InstallationClient(s.forgeEgressClient(cred), installation), conn.BaseURL(), cred.token).OrgMembershipRole(ctx, org)
		if err == nil && active && role == "admin" {
			return controlProof{conn.ID, conn.WriteID, conn.CreatedAt, conn.UpdatedAt}, true
		}
	}
	return controlProof{}, false
}

// orgSSOActError answers a refused act on an org provider: a refusal the
// auth routes classify keeps its status and code there, and what is left is
// the provider store's own.
func (s *Server) orgSSOActError(w http.ResponseWriter, r *http.Request, err error) {
	if isGrantRefusal(err) || mapAuthErrorStatus(err) < http.StatusInternalServerError {
		s.authError(w, r, err)
		return
	}
	s.writeOrgSSOError(w, err)
}

func (s *Server) writeOrgSSOError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, orgsso.ErrNotFound):
		httpError(w, http.StatusNotFound, "provider not found")
	case errors.Is(err, errPlatformCAS):
		httpError(w, http.StatusConflict, "provider or control proof changed")
	case errors.Is(err, orgsso.ErrExists):
		httpError(w, http.StatusConflict, "a github provider already exists for this org")
	case errors.Is(err, orgsso.ErrInvalid) || errors.Is(err, orgsso.ErrOwnerNotGrant):
		httpError(w, http.StatusBadRequest, "%v", err)
	default:
		httpError(w, http.StatusInternalServerError, "%v", err)
	}
}

func providerSlug(row orgsso.OrgSSOProvider) string {
	if row.Kind == orgsso.KindGitHub {
		return "github"
	}
	return row.OIDCSlug()
}

// A GitHub gate operates on the existing deployment connector. A new
// per-org OIDC connector has no proofs before it is first published.
func createProviderExclusion(row orgsso.OrgSSOProvider) string {
	if row.Kind == orgsso.KindGitHub {
		return providerSlug(row)
	}
	return ""
}

// Prefer independently established control. Only a grant that would
// otherwise remain inert calls for the platform override. All network
// requests finish before the standing transaction starts.
func (s *Server) prepareSSOGrants(ctx context.Context, id auth.Identity, row *orgsso.OrgSSOProvider) ([]controlProof, bool, error) {
	var proofs []controlProof
	override := false
	for i, grant := range row.Grants {
		if proof, ok := s.gitHubControl(ctx, row.TenantID, grant.GitHubOrg); ok {
			row.Grants[i].Verified = true
			proofs = append(proofs, proof)
			continue
		}
		if id.IsSuperAdmin {
			if !override {
				allowed, err := s.platformBranch(ctx, id)
				if err != nil {
					return nil, false, err
				}
				if !allowed {
					return nil, false, auth.ErrNotDerivable
				}
				override = true
			}
			row.Grants[i].Verified = true
		}
	}
	row.Normalize()
	return proofs, override, nil
}

func (s *Server) checkSSOProofs(tx context.Context, team string, proofs []controlProof) error {
	for _, proof := range proofs {
		c, err := s.forgeConnections.Get(tx, team, proof.id)
		if err != nil {
			return errPlatformCAS
		}
		if c.WriteID != proof.write || c.Status != forge.StatusActive || c.Provider != forge.ProviderGitHub || !c.CreatedAt.Equal(proof.created) || !c.UpdatedAt.Equal(proof.updated) {
			return errPlatformCAS
		}
		if credentialtx.InTransaction(tx) {
			if err := s.forgeConnections.FenceProvision(tx, team, c.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// An omitted client credential keeps the version that the caller saw.
// A last-use stamp alone must not invalidate an edit.
func (s *Server) matchSSO(tx context.Context, before orgsso.OrgSSOProvider) error {
	row, err := s.orgSSO.Get(tx, before.ID)
	if err != nil {
		return err
	}
	before.LastUsedAt = row.LastUsedAt
	if !reflect.DeepEqual(row, before) {
		return errPlatformCAS
	}
	return nil
}
