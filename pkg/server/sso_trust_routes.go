package server

import (
	"cmp"
	"context"
	"net/http"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// maxTrustBodyBytes bounds a trust PUT: the record, its history and each
// audit row copy required_amr.
const maxTrustBodyBytes = 16 << 10

// registerSSOTrustRoutes wires the trust of the deployment's own identity
// providers, the platform's to grant. An org provider's trust is wired with
// its row's routes (registerOrgSSORoutes).
func (s *Server) registerSSOTrustRoutes() {
	s.mux.Handle("GET /api/admin/sso/providers", s.requireSuperAdmin(http.HandlerFunc(s.handleListDeploymentProviders)))
	s.mux.Handle("PUT /api/admin/sso/providers/{provider}/trust", s.requireSuperAdmin(http.HandlerFunc(s.handlePutDeploymentTrust)))
}

// providerTrustReq replaces a provider's trust settings at the revision the
// client read. Every field is required: an omitted one would withdraw a
// setting nobody asked to withdraw.
type providerTrustReq struct {
	IdPSatisfiesMFA bool       `json:"idp_satisfies_mfa"`
	RequiredAMR     [][]string `json:"required_amr"`
	IssuerFamily    mfa.Family `json:"issuer_family"`
	IfRevision      int64      `json:"if_revision"`
}

func (s *Server) trustBody(w http.ResponseWriter, r *http.Request) (auth.TrustBody, bool) {
	var req providerTrustReq
	if !strictJSON(r.Body, &req, "idp_satisfies_mfa", "required_amr", "issuer_family", "if_revision") || req.IfRevision < 0 {
		s.credentialError(w, r, http.StatusBadRequest, "trust_settings_invalid", "idp_satisfies_mfa, required_amr, issuer_family and if_revision are each required once, and no other field")
		return auth.TrustBody{}, false
	}
	return auth.TrustBody{Flag: req.IdPSatisfiesMFA, RequiredAMR: req.RequiredAMR, Family: req.IssuerFamily, IfRevision: req.IfRevision}, true
}

// asPlatform reads whether a super-admin acts on an org's provider under the
// platform's authority rather than its own role in the org: the one that may
// take an account's last source of protection away (step_up_required with
// required_actor).
func asPlatform(r *http.Request) bool { return r.URL.Query().Get("as_platform") == "1" }

// platformInput tells an act under the platform's authority from the same
// request without it.
func platformInput(platform bool, inputs []string) []string {
	if platform {
		return append(inputs, "as_platform")
	}
	return inputs
}

// trustInputs identifies a trust PUT by its request alone, never by the
// state it found: a retry whose answer was lost repeats the same act.
func trustInputs(provider string, p auth.TrustPut) []string {
	return []string{provider, string(p.Key), rosterInput(p.Body.Flag), rosterInput(p.Body.RequiredAMR), string(p.Body.Family), rosterInput(p.Body.IfRevision)}
}

// freshObservation is c's discovery made outside its cache and told to no
// observer; nil for a connector that has none (Google, GitHub).
func freshObservation(c oidc.Connector) func(context.Context) (oidc.Observation, error) {
	if o, ok := c.(interface {
		ObserveFresh(context.Context) (oidc.Observation, error)
	}); ok {
		return o.ObserveFresh
	}
	return nil
}

// handleOrgProviderTrust reads or replaces the trust of an org's OIDC
// provider: whether, and on which methods, its sign-ins stand for the
// second factor.
func (s *Server) handleOrgProviderTrust(w http.ResponseWriter, r *http.Request) {
	id, ok := s.policyActor(w, r)
	if !ok {
		return
	}
	orgID, providerID := r.PathValue("id"), r.PathValue("provider_id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	teamID, ok := s.primaryTeamOfOrgOrFail(w, r, orgID)
	if !ok {
		return
	}
	row, ok := s.loadTenantOrgSSORow(store.WithTenant(r.Context(), teamID), w, teamID, providerID)
	if !ok {
		return
	}
	key := mfa.OrgKey(orgID, row.OIDCSlug())
	if r.Method != http.MethodPut {
		view, err := s.authSvc.GetProviderTrust(r.Context(), key)
		if err != nil {
			s.authError(w, r, err)
			return
		}
		s.writeJSONFor(w, r, view)
		return
	}
	body, ok := s.trustBody(w, r)
	if !ok {
		return
	}
	if row.Kind != orgsso.KindOIDC {
		// A GitHub team gate keeps no trust record.
		s.authError(w, r, auth.ErrFlagRefusedProvider)
		return
	}
	client, strict := s.orgOIDCClient()
	// The secret signs no discovery, and an observer would write what the
	// act itself judges.
	conn := oidc.NewGenericConnectorWithSlug(row.OIDCSlug(), row.IssuerURL, row.ClientID, "", row.DisplayName, row.Scopes, client, strict, oidc.NoDiscoveryObserver)
	put, err := s.authSvc.PrepareTrustPut(r.Context(), key, body, conn.ObserveFresh)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	platform := asPlatform(r)
	var res auth.TrustPutResult
	replayed, err := s.memberMutation(r.Context(), auth.GrantChange{Kind: "provider_trust", PlatformOnly: platform, Provider: row.OIDCSlug(), OrgID: orgID, OrgOnly: true, TeamID: teamID,
		BindingFields: platformInput(platform, trustInputs(providerID, put)), Trust: &put}, func(tx context.Context) (err error) {
		res, err = s.authSvc.PutProviderTrust(store.WithTenant(tx, teamID), put)
		return err
	})
	if err != nil {
		s.orgSSOActError(w, r, err)
		return
	}
	if !replayed {
		s.auditOrgTrust(r, orgID, providerID, res)
	}
	s.trustChanged(w, r, replayed, res)
}

// auditOrgTrust audits what an act wrote of an org provider's trust.
func (s *Server) auditOrgTrust(r *http.Request, orgID, providerID string, res auth.TrustPutResult) {
	if meta := trustChange(r, res); meta != nil {
		s.auditOrg(r, orgID, "org_sso.trust_changed", "org_sso_provider", providerID, meta)
	}
}

type deploymentProvidersResponse struct {
	Providers []deploymentProviderView `json:"providers"`
}

type deploymentProviderView struct {
	Provider    string                 `json:"provider"`
	DisplayName string                 `json:"display_name"`
	Trust       auth.ProviderTrustView `json:"trust"`
}

// handleListDeploymentProviders lists the identity providers this server is
// configured with, each with its trust.
func (s *Server) handleListDeploymentProviders(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.policyActor(w, r); !ok {
		return
	}
	views := []deploymentProviderView{}
	if s.oidcRegistry != nil {
		for _, c := range s.oidcRegistry.Enabled() {
			trust, err := s.authSvc.GetProviderTrust(r.Context(), mfa.DeploymentKey(c.Name()))
			if err != nil {
				s.authError(w, r, err)
				return
			}
			views = append(views, deploymentProviderView{Provider: c.Name(), DisplayName: c.Display(), Trust: trust})
		}
	}
	slices.SortFunc(views, func(a, b deploymentProviderView) int { return cmp.Compare(a.Provider, b.Provider) })
	s.writeJSONFor(w, r, deploymentProvidersResponse{Providers: views})
}

// handlePutDeploymentTrust replaces the trust of a deployment provider
// under the platform's authority. A provider this server holds no connector
// for is unknown: nothing would observe what its trust stands on.
func (s *Server) handlePutDeploymentTrust(w http.ResponseWriter, r *http.Request) {
	id, ok := s.policyActor(w, r)
	if !ok {
		return
	}
	slug, conn := r.PathValue("provider"), oidc.Connector(nil)
	if s.oidcRegistry != nil {
		conn, _ = s.oidcRegistry.Get(slug)
	}
	if conn == nil {
		s.credentialError(w, r, http.StatusNotFound, ssoErrUnknownProvider, "this server is not configured with that identity provider")
		return
	}
	body, ok := s.trustBody(w, r)
	if !ok {
		return
	}
	put, err := s.authSvc.PrepareTrustPut(r.Context(), mfa.DeploymentKey(slug), body, freshObservation(conn))
	if err != nil {
		s.authError(w, r, err)
		return
	}
	var res auth.TrustPutResult
	replayed, err := s.authSvc.DeploymentTrustWrite(r.Context(), id, put, trustInputs(slug, put), func(act auth.Write) (err error) {
		res, err = s.authSvc.PutProviderTrust(act.Context(), put)
		return err
	})
	if err != nil {
		s.authError(w, r, err)
		return
	}
	if meta := trustChange(r, res); meta != nil && !replayed {
		s.auditPlatform(r, "", "sso.trust_changed", "sso_provider", slug, meta)
	}
	s.trustChanged(w, r, replayed, res)
}

// trustChange is what an audit row says of an act's write of a provider's
// trust; nil for an act that wrote none. A void or a rebind beside it has its
// own row (TrustAuditEvent).
func trustChange(r *http.Request, res auth.TrustPutResult) map[string]any {
	if res.After.Revision == res.Before.Revision {
		return nil
	}
	meta := map[string]any{"before": trustSettingsState(res.Before), "after": trustSettingsState(res.After), "revision": res.After.Revision, "act_id": auth.ActID(r.Context())}
	if res.After.Enabled && !mfa.BindingHTTPS(res.After.Binding) {
		meta["plaintext_binding"] = true
	}
	return meta
}

// trustChanged answers a committed trust PUT. A replay was audited by the
// act it repeats.
func (s *Server) trustChanged(w http.ResponseWriter, r *http.Request, replayed bool, res auth.TrustPutResult) {
	if replayed {
		actDone(w, r)
		return
	}
	view, err := s.authSvc.ViewTrustPut(r.Context(), res)
	if err != nil {
		// The act is committed, whatever this server knows of it now.
		s.logger.Warn("idp trust: read back the trust of %s: %v", res.After.Key, err)
		actDone(w, r)
		return
	}
	s.writeJSONFor(w, r, view)
}

// trustSettingsState is what an audit row says of a trust record's
// settings.
func trustSettingsState(r mfa.ProviderTrust) map[string]any {
	return map[string]any{"idp_satisfies_mfa": r.Enabled, "issuer_family": string(r.Family), "required_amr_sets": len(r.RequiredAMR)}
}
