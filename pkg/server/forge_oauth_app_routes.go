package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// registerForgeOAuthAppRoutes wires the per-tenant forge OAuth-app credential
// CRUD. These replace the legacy process-global env map: an admin registers (or
// later auto-creates) an OAuth app per (provider, instance), and the connect
// flow resolves it from the store — no env var, no redeploy.
func (s *Server) registerForgeOAuthAppRoutes() {
	s.mux.Handle("GET /api/teams/{id}/forge/oauth-apps", s.requireAuth(http.HandlerFunc(s.handleListForgeOAuthApps)))
	s.mux.Handle("POST /api/teams/{id}/forge/oauth-apps", s.requireAuth(http.HandlerFunc(s.handleRegisterForgeOAuthApp)))
	s.mux.Handle("DELETE /api/teams/{id}/forge/oauth-apps/{app_id}", s.requireAuth(http.HandlerFunc(s.handleDeleteForgeOAuthApp)))
	s.registerForgeGitHubManifestRoutes()
	s.registerForgeGitHubOrgsRoutes()
}

// forgeOAuthAppReq registers an OAuth app for a (provider, instance). mode
// "manual" pastes an existing client_id/client_secret; "auto" calls the forge's
// create-app API with a pasted admin token; "auto_from_connection" reuses an
// existing PAT/OAuth connection's token to create the app (no re-paste).
type forgeOAuthAppReq struct {
	Provider     string `json:"provider"`
	ForgeBaseURL string `json:"forge_base_url,omitempty"`
	Mode         string `json:"mode,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	AdminToken   string `json:"admin_token,omitempty"`   // mode=auto
	ConnectionID string `json:"connection_id,omitempty"` // mode=auto_from_connection
	Next         string `json:"next,omitempty"`          // github-manifest: studio return path
	// GitHubOrg (github-manifest): create the App UNDER this org so it can be
	// installed org-wide. Empty = the user's personal account (a private App is
	// then installable only there — the cause of "only your personal account").
	GitHubOrg string `json:"github_org,omitempty"`
	// SecurityReadOnly (github-manifest): build a WATCH-ONLY App —
	// metadata:read + vulnerability_alerts:read and nothing else — meant to be
	// installed org-wide as the Dependabot-alerts source without granting
	// write on every repository. Mutually exclusive with the Allow* options,
	// which only add write grants.
	SecurityReadOnly bool `json:"security_read_only,omitempty"`
	// AllowRepoCreation (github-manifest): request administration:write on
	// the App so iterion can CREATE repositories in the installed org
	// (opt-in — the connect wizard surfaces it as a visible checkbox;
	// absent keeps the least-privilege baseline).
	AllowRepoCreation bool `json:"allow_repo_creation,omitempty"`
	// AllowAppDelivery (github-manifest): request workflows:write +
	// packages:write so a bot can publish the CI that builds an app and the
	// image it produces. Without them GitHub REFUSES a push touching
	// .github/workflows/**, which blocks the build-and-deploy chain at its
	// first step. Opt-in: workflows:write means the holder can run arbitrary
	// code in CI.
	AllowAppDelivery bool `json:"allow_app_delivery,omitempty"`
	// AllowSecurityRead (github-manifest): request vulnerability_alerts:read
	// so a bot can read the org's Dependabot alerts (see
	// docs/forge-security-read.md). Opt-in: alert data names every
	// vulnerable dependency of every repo, and at run time it is minted only
	// into the dedicated security-read token, never the runtime forge one.
	// Without it here, an existing App has to be edited on GitHub by hand
	// and re-approved by an org admin.
	AllowSecurityRead bool `json:"allow_security_read,omitempty"`
	// AllowProjectBoard (github-manifest): request organization_projects:write
	// so iterion can read the org's Projects v2 board and reflect native card
	// transitions onto its Status field (ADR-097, docs/github-board-sync.md).
	// Opt-in: it is an ORG-level grant spanning every project the org owns,
	// not only the installed repositories, and at run time it is minted per
	// board call only — the cached runtime token never carries it. Without it
	// here, an existing App has to be edited on GitHub by hand and the new
	// grant re-approved by an org owner.
	AllowProjectBoard bool `json:"allow_project_board,omitempty"`
	// AllowSecurityAlerts (github-manifest): request security_events:write +
	// vulnerability_alerts:write so the server can read a repository's
	// code-scanning and Dependabot alerts and dismiss them for a posture bot
	// (ADR-177, docs/forge-security-alerts.md). Opt-in, because a dismissal
	// hides an alert. At run time they are minted per server call only,
	// narrowed to one repository and one permission, and never reach a run.
	// Without it here, an existing App has to be edited on GitHub by hand
	// and the new grant re-approved by an org owner.
	AllowSecurityAlerts bool `json:"allow_security_alerts,omitempty"`
	// WebhookBaseURL (manual and auto modes) is the hook base every
	// connection made through this app inherits unless it pins its own — for
	// an instance that only delivers to allowlisted hosts
	// (forge.ForgeOAuthApp.WebhookBaseURL). Validated like the connection's
	// own pin: absolute http(s), host only. The GitHub manifest flow takes
	// none: GitHub delivers anywhere.
	WebhookBaseURL string `json:"webhook_base_url,omitempty"`
}

func (s *Server) handleListForgeOAuthApps(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	apps, err := s.forgeOAuthApps.ListByTenant(store.WithTenant(r.Context(), teamID), teamID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "list oauth apps: %v", err)
		return
	}
	// The platform's apps serve this team too: listed read-only so the
	// connect wizard offers OAuth on the instances they cover.
	platform, err := s.listPlatformForgeOAuthApps(r.Context())
	if err != nil {
		httpError(w, http.StatusInternalServerError, "list platform oauth apps: %v", err)
		return
	}
	// Platform rows are the deployment's, shown to the team read-only: who
	// registered them is a platform fact a team viewer has no business with.
	for i := range platform {
		platform[i].CreatedBy = ""
	}
	apps = append(apps, platform...)
	for i := range apps {
		// Installable = a manifest-created GitHub App whose private key we hold,
		// so it can be INSTALLED (least-privilege github_app), not only OAuth-used.
		apps[i].Installable = len(apps[i].SealedPrivateKey) > 0
		apps[i].LogoUploadURL = apps[i].DeriveLogoUploadURL()
		apps[i].SealedSecret = nil     // defensive — also json:"-"
		apps[i].SealedPrivateKey = nil // defensive — also json:"-"
	}
	writeJSON(w, map[string]any{"apps": apps})
}

func (s *Server) handleRegisterForgeOAuthApp(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	var req forgeOAuthAppReq
	if !decodeJSON(w, r, &req) {
		return
	}
	provider := forge.Provider(strings.TrimSpace(req.Provider))
	if !provider.Valid() {
		httpError(w, http.StatusBadRequest, "unknown provider %q", req.Provider)
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "manual"
	}
	switch mode {
	case "manual":
		clientID := strings.TrimSpace(req.ClientID)
		clientSecret := strings.TrimSpace(req.ClientSecret)
		if clientID == "" || clientSecret == "" {
			httpError(w, http.StatusBadRequest, "client_id and client_secret are required for mode=manual")
			return
		}
		webhookBase, err := canonicalWebhookBaseURL(req.WebhookBaseURL)
		if err != nil {
			httpError(w, http.StatusBadRequest, "%v", err)
			return
		}
		if !s.oauthAppHookBaseAdmitted(w, r, webhookBase) {
			return
		}
		base, err := forge.ParseForgeBaseURL(provider, req.ForgeBaseURL)
		if err != nil {
			s.writeForgeOAuthAppError(w, forgeOAuthAppInputError{err})
			return
		}
		intent, ok := s.admitForgeApp(w, r, teamID, provider, base, mode, clientID, webhookBase, nil)
		if !ok {
			return
		}
		app, err := s.createForgeOAuthApp(r, teamID, id.UserID, provider, base, clientID, clientSecret, "", false, mode, githubAppFacts{Intent: intent, WebhookBaseURL: webhookBase})
		s.finishForgeApp(w, r, intent, app, err)
	case "auto", "auto_from_connection":
		s.autoCreateForgeOAuthApp(w, r, teamID, id.UserID, provider, mode, req)
	default:
		httpError(w, http.StatusBadRequest, "unknown mode %q", mode)
	}
}

// oauthAppHookBaseAdmitted asks the derivation chokepoint whether the
// request's credential may pin an app's hook base: every connection made
// through the app inherits it, and the reconcile of each of their repos
// registers the hook, durable secret included, at that base — the pin a
// connection's own webhook_base_url takes a live session for
// (handlePatchForgeConnection). So a non-empty base asks the same question
// (auth.MintTeamToken): a personal access token pins none (403), the access
// token of a revoked session neither (401). An app with no base leaves its
// connections on the deployment's own public URL, and stays open. Reports
// whether the registration may proceed, having answered the refusal when it
// may not.
func (s *Server) oauthAppHookBaseAdmitted(w http.ResponseWriter, r *http.Request, webhookBase string) bool {
	if webhookBase == "" {
		return true
	}
	id, _ := auth.FromContext(r.Context())
	if _, err := s.checkDerivation(r.Context(), id, auth.MintTeamToken); err != nil {
		s.derivationError(w, r, err)
		return false
	}
	return true
}

// autoCreateForgeOAuthApp obtains an admin token (pasted, or reused from an
// existing connection), calls the forge's create-app API, then persists the
// returned credentials — so the operator never hand-creates the app on the
// forge or pastes its secret.
func (s *Server) autoCreateForgeOAuthApp(w http.ResponseWriter, r *http.Request, teamID, userID string, provider forge.Provider, mode string, req forgeOAuthAppReq) {
	baseURL, err := forge.ParseForgeBaseURL(provider, req.ForgeBaseURL)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	var borrowed *forge.Connection
	var cred boundForgeCredential
	switch mode {
	case "auto":
		adminToken := strings.TrimSpace(req.AdminToken)
		if adminToken == "" {
			httpError(w, http.StatusBadRequest, "admin_token is required for mode=auto")
			return
		}
		// The caller's own token, for the instance it names.
		cred = forgeCredentialForCallerToken(provider, baseURL, adminToken, s.outboundStrict())
	case "auto_from_connection":
		connID := strings.TrimSpace(req.ConnectionID)
		if connID == "" {
			httpError(w, http.StatusBadRequest, "connection_id is required for mode=auto_from_connection")
			return
		}
		conn, ok := s.forgeConnForTenant(w, r, teamID, connID)
		if !ok {
			return // forgeConnForTenant already wrote the 404
		}
		if conn.Provider != provider {
			httpError(w, http.StatusBadRequest, "connection %s is a %s connection, not %s", conn.ID, conn.Provider, provider)
			return
		}
		borrowed = &conn
		if strings.TrimSpace(req.ForgeBaseURL) == "" {
			baseURL = conn.BaseURL() // default to the connection's instance
		}
		// The connection's token reaches the connection's instance only: a
		// forge_base_url naming another host is refused below, not served.

	}

	// The hook base is a fact about the instance, whatever created the app.
	webhookBase, err := canonicalWebhookBaseURL(req.WebhookBaseURL)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if !s.oauthAppHookBaseAdmitted(w, r, webhookBase) {
		return
	}
	intent, ok := s.admitForgeApp(w, r, teamID, provider, baseURL, mode, "", webhookBase, borrowed)
	if !ok {
		return
	}
	if borrowed != nil {
		tok, err := connection.ForgeAdminToken(r.Context(), s.credentialUses(), s.sealer, *borrowed)
		if err != nil {
			httpError(w, http.StatusInternalServerError, "could not open connection credential")
			return
		}
		cred = forgeCredentialForConnection(*borrowed, tok, s.outboundStrict())
	}
	prov, err := s.forgeOAuthAppProvisioner(cred, baseURL)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if intent.start.Version != 0 {
		if err := s.authSvc.CheckStarterTarget(r.Context(), intent.start, func(tx context.Context) error { return s.registrationSource(tx, intent) }); err != nil {
			if errors.Is(err, errPlatformCAS) {
				httpError(w, http.StatusConflict, "connection changed")
				return
			}
			s.authError(w, r, err)
			return
		}
	}
	creds, err := prov.CreateOAuthApp(r.Context(), forge.OAuthAppSpec{
		Name:         "iterion",
		RedirectURI:  s.forgeOAuthRedirectURI(),
		Scopes:       forgeDefaultOAuthScopes(provider),
		Confidential: true,
	})
	if err != nil {
		s.writeForgeOAuthAppError(w, err)
		return
	}
	app, err := s.createForgeOAuthApp(r, teamID, userID, provider, baseURL, creds.ClientID, creds.ClientSecret, creds.ProviderAppID, true, mode, githubAppFacts{Intent: intent, WebhookBaseURL: webhookBase})
	// A failed majority acknowledgement may still leave a committed app.
	// A replay, in contrast, committed a different request's creation.
	if err != nil && !errors.Is(err, auth.ErrCredentialNotDurable) {
		if !s.undoForgeApp(r.Context(), prov, teamID, provider, baseURL, creds.ProviderAppID) {
			httpError(w, http.StatusConflict, "the new OAuth application could not be recorded or safely removed — check the instance's applications before retrying")
			return
		}
	}
	s.finishForgeApp(w, r, intent, app, err)

}

func (s *Server) handleDeleteForgeOAuthApp(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	appID := r.PathValue("app_id")
	start, ok := s.prepareTeamDoor(w, r, teamID, mfa.Manage, "forge-app-delete", appID, nil)
	if !ok {
		return
	}
	ctx := store.WithTenant(r.Context(), teamID)
	app, err := s.forgeOAuthApps.Get(ctx, appID)
	if err != nil || app.TenantID != teamID {
		httpError(w, http.StatusNotFound, "oauth app not found")
		return
	}
	// Refuse to strand a connection. Now that a Connection names the app whose
	// key mints its installation tokens, deleting that app out from under it
	// would leave a connection that cannot mint — and the failure would surface
	// later, in the background refresh worker, far from this action.
	if used, err := s.connectionsUsingOAuthApp(ctx, teamID, appID); err != nil {
		httpError(w, http.StatusInternalServerError, "check connections using this app: %v", err)
		return
	} else if len(used) > 0 {
		httpError(w, http.StatusConflict,
			"%d connection(s) still authenticate through this app (%s) — remove them first, then delete the app",
			len(used), strings.Join(used, ", "))
		return
	}
	if err, answered := s.commitDoor(w, r, start, nil, func(tx context.Context) error {
		tx = store.WithTenant(tx, teamID)
		current, err := s.forgeOAuthApps.Get(tx, appID)
		if err != nil {
			return err
		}
		current.LastUsedAt = app.LastUsedAt
		if current.TenantID != teamID || !reflect.DeepEqual(current, app) {
			return errPlatformCAS
		}
		used, err := s.connectionsUsingOAuthApp(tx, teamID, appID)
		if err != nil {
			return err
		}
		if len(used) > 0 {
			return errPlatformCAS
		}
		return s.forgeOAuthApps.Delete(tx, appID)
	}); answered {
		return
	} else if err != nil {
		httpError(w, http.StatusInternalServerError, "delete oauth app: %v", err)
		return
	}
	s.auditTenant(r, teamID, "forge.oauth_app.deleted", "forge_oauth_app", appID, nil)
	w.WriteHeader(http.StatusNoContent)
}

// createForgeOAuthApp seals the client_secret, persists the app row, and audits
// it. Shared by the manual-register handler and (later) the auto-create modes —
// connectionsUsingOAuthApp returns the display names of a team's connections
// that are bound to an app record, so deletion can refuse with a message naming
// what would break rather than a bare conflict.
func (s *Server) connectionsUsingOAuthApp(ctx context.Context, teamID, appID string) ([]string, error) {
	if s.forgeConnections == nil {
		return nil, nil
	}
	conns, err := s.forgeConnections.ListByTenant(ctx, teamID)
	if err != nil {
		return nil, err
	}
	var used []string
	for _, c := range conns {
		if c.OAuthAppID == appID {
			name := c.DisplayName
			if name == "" {
				name = c.ID
			}
			used = append(used, name)
		}
	}
	return used, nil
}

// githubAppFacts carries the GitHub-App-only attributes of a forge app record.
// They travel together (a manifest conversion produces all of them at once, and
// every non-GitHub mode leaves all of them empty), so they are one parameter
// rather than four positional strings.
// githubAppFacts carries what a GitHub-manifest creation learned about the
// App, plus the one registration-time fact every provider may carry: the
// hook base its connections inherit.
type githubAppFacts struct {
	Intent  *forgeAppIntent
	Pending *forgePending
	// WebhookBaseURL is forge.ForgeOAuthApp.WebhookBaseURL, already canonical.
	WebhookBaseURL string
	// ManageURL deep-links the App's settings page for operator cleanup.
	ManageURL string
	// Slug is the github.com/apps/<slug> segment used to build the install URL.
	Slug string
	// PrivateKeyPEM is sealed on store; its presence is what makes an app
	// INSTALLABLE rather than merely OAuth-authorizable.
	PrivateKeyPEM string
	// OwnerLogin is the account the App belongs to — the discriminator once a
	// tenant holds one App per org.
	OwnerLogin string
	// SecurityReadOnly marks the App as watch-only (see
	// ForgeOAuthApp.SecurityReadOnly); every connection installed from it is
	// stamped forge.PurposeSecurityRead.
	SecurityReadOnly bool
}

// the latter pass the client_id/client_secret they got back from the forge.
// Returns the stored app with SealedSecret nilled, ready to serialise.
func (s *Server) createForgeOAuthApp(r *http.Request, teamID, userID string, provider forge.Provider, rawBaseURL, clientID, clientSecret, providerAppID string, autoCreated bool, mode string, gh githubAppFacts) (forge.ForgeOAuthApp, error) {
	appManageURL, appSlug, privateKeyPEM := gh.ManageURL, gh.Slug, gh.PrivateKeyPEM
	baseURL, err := forge.ParseForgeBaseURL(provider, rawBaseURL)
	if err != nil {
		return forge.ForgeOAuthApp{}, forgeOAuthAppInputError{err}
	}
	appID := uuid.NewString()
	sealed, err := forge.SealOAuthAppSecret(s.sealer, appID, clientSecret)
	if err != nil {
		return forge.ForgeOAuthApp{}, fmt.Errorf("seal secret: %w", err)
	}
	// A manifest-created GitHub App also carries a private key — seal it (bound
	// to this record id) so the least-privilege github_app install path can mint
	// installation tokens. Other connect modes pass "".
	var sealedKey []byte
	if privateKeyPEM != "" {
		sealedKey, err = forge.SealForgeAppPrivateKey(s.sealer, appID, privateKeyPEM)
		if err != nil {
			return forge.ForgeOAuthApp{}, fmt.Errorf("seal app key: %w", err)
		}
	}
	now := time.Now().UTC()
	app := forge.ForgeOAuthApp{
		ID: appID, TenantID: teamID, Provider: provider, ForgeBaseURL: baseURL,
		ClientID: clientID, SealedSecret: sealed, RedirectURI: s.forgeOAuthRedirectURI(),
		ProviderAppID: providerAppID, AutoCreated: autoCreated, AppManageURL: appManageURL,
		AppSlug: appSlug, SealedPrivateKey: sealedKey, OwnerLogin: gh.OwnerLogin,
		SecurityReadOnly: gh.SecurityReadOnly, WebhookBaseURL: gh.WebhookBaseURL,
		CreatedBy: userID, CreatedAt: now, UpdatedAt: now,
	}
	if gh.Pending != nil {
		pending := *gh.Pending
		if pending.TenantID != teamID || pending.UserID != userID || pending.Origin != nil && pending.Purpose != forgeManifest {
			return forge.ForgeOAuthApp{}, auth.ErrNotDerivable
		}
		replay, err := s.commitForgeFlow(r.Context(), pending, []string{clientID, providerAppID}, func(tx context.Context) error { return s.forgeOAuthApps.Create(tx, app) })
		if err != nil {
			return forge.ForgeOAuthApp{}, err
		}
		if replay {
			return forge.ForgeOAuthApp{}, auth.ErrIdempotencyKeyMismatch
		}
	} else if teamID == secrets.PlatformTenantID && s.authSvc.RecordsEnabled() {
		replay, err := s.platformMutation(store.WithTenant(r.Context(), teamID), "platform-forge-register", []string{string(provider), baseURL, clientID, providerAppID, mode, gh.WebhookBaseURL}, func(tx context.Context) error { return s.forgeOAuthApps.Create(tx, app) })
		if replay || err != nil && !errors.Is(err, forge.ErrOAuthAppExists) {
			return forge.ForgeOAuthApp{}, platformWriteResult{err}
		}
		if err != nil {
			return forge.ForgeOAuthApp{}, err
		}
	} else if s.storedStanding(r.Context()) {
		intent := gh.Intent
		if intent == nil || intent.start.Version == 0 || intent.start.UserID != userID || intent.start.Action.Destination.TeamID != teamID || intent.start.Action.Operation != "forge-app-register" {
			return forge.ForgeOAuthApp{}, auth.ErrNotDerivable
		}
		replay, err := s.authSvc.WriteStarter(r.Context(), intent.start, intent.public, func(write auth.Write) error {
			tx := store.WithTenant(write.Context(), teamID)
			if err := s.registrationSource(tx, intent); err != nil {
				return err
			}
			if err := s.forgeOAuthApps.Create(tx, app); err != nil {
				return err
			}
			if source := intent.borrowed; source != nil {
				return s.forgeConnections.FenceProvision(tx, source.TenantID, source.ID)
			}
			return nil
		})
		if err != nil {
			return forge.ForgeOAuthApp{}, err
		}
		if replay {
			return forge.ForgeOAuthApp{}, errForgeAppReplay
		}
	} else if err := s.forgeOAuthApps.Create(store.WithTenant(r.Context(), teamID), app); err != nil {
		return forge.ForgeOAuthApp{}, err
	}
	meta := map[string]any{
		"provider": provider, "mode": mode, "instance": auditURL(baseURL), "auto_created": autoCreated,
		"webhook_base_url": auditURL(gh.WebhookBaseURL),
	}
	if teamID == secrets.PlatformTenantID {
		s.auditPlatform(r, teamID, "forge.oauth_app.created", "forge_oauth_app", appID, meta)
	} else {
		s.auditTenant(r, teamID, "forge.oauth_app.created", "forge_oauth_app", appID, meta)
	}
	app.SealedSecret = nil
	app.SealedPrivateKey = nil
	app.Platform = teamID == secrets.PlatformTenantID
	return app, nil
}

// forgeOAuthAppInputError is a refusal of what the caller sent, found by
// createForgeOAuthApp before any write: a 400. The store's own refusal of
// the same value is not one — reaching it means a write skipped the gate,
// an iterion fault.
type forgeOAuthAppInputError struct{ err error }

func (e forgeOAuthAppInputError) Error() string { return e.err.Error() }
func (e forgeOAuthAppInputError) Unwrap() error { return e.err }

// writeForgeOAuthAppError maps store / provider errors to HTTP responses,
// including the auto-create scope errors used in a later step. The two
// forge-shaped refusals keep their own wording (they name the remedy); the
// rest goes through the shared upstream table, so a rate limit reads as one
// and only an iterion fault reaches 500.
func (s *Server) writeForgeOAuthAppError(w http.ResponseWriter, err error) {
	var input forgeOAuthAppInputError
	switch {
	case errors.As(err, &input):
		httpError(w, http.StatusBadRequest, "%v", input.err)
	case errors.Is(err, forge.ErrOAuthAppExists):
		httpError(w, http.StatusConflict, "%v", err)
	case errors.Is(err, forge.ErrForbidden):
		writeJSONStatus(w, http.StatusForbidden, map[string]any{
			"error":  "insufficient_scope",
			"detail": "the token can't create an OAuth app on this instance — GitLab needs an instance-admin token; or paste an existing client_id/client_secret instead",
		})
	case errors.Is(err, forge.ErrUnauthorized):
		httpError(w, http.StatusBadRequest, "the token was rejected by the forge")
	case writeForgeUpstreamError(w, err, "%v", err):
	default:
		httpError(w, http.StatusInternalServerError, "%v", err)
	}
}

var errForgeAppReplay = errors.New("OAuth app already registered by the same request")

// The borrowed connection is local to this request. Only the public
// identifiers in public enter the receipt, never the provider response.
type forgeAppIntent struct {
	start    auth.Starter
	public   []string
	borrowed *forge.Connection
}

func (s *Server) admitForgeApp(w http.ResponseWriter, r *http.Request, team string, provider forge.Provider, base, mode, client, hook string, borrowed *forge.Connection) (*forgeAppIntent, bool) {
	public := []string{string(provider), base, mode, client, hook, s.forgeOAuthRedirectURI()}
	if borrowed != nil {
		public = append(public, borrowed.ID)
	}
	start, ok := s.prepareTeamDoor(w, r, team, mfa.Manage, "forge-app-register", base, public)
	return &forgeAppIntent{start: start, public: public, borrowed: borrowed}, ok
}

func (s *Server) registrationSource(ctx context.Context, intent *forgeAppIntent) error {
	if intent.borrowed == nil {
		return nil
	}
	_, err := s.currentForgeTarget(ctx, *intent.borrowed)
	return err
}

func (s *Server) finishForgeApp(w http.ResponseWriter, r *http.Request, intent *forgeAppIntent, app forge.ForgeOAuthApp, err error) {
	switch {
	case errors.Is(err, errForgeAppReplay):
		actDone(w, r)
	case errors.Is(err, errPlatformCAS):
		httpError(w, http.StatusConflict, "connection changed")
	case isGrantRefusal(err):
		s.authError(w, r, err)
	case err != nil:
		s.writeForgeOAuthAppError(w, err)
	default:
		if intent.start.Version != 0 {
			if _, err := s.authSvc.CheckStarter(r.Context(), intent.start); err != nil {
				s.authError(w, r, err)
				return
			}
		}
		writeJSON(w, app)
	}
}

// Undo only a known new application on the original instance. A missing
// or malformed id is never an instruction to select by name. A cancelled
// browser cannot suppress cleanup after a confirmed refusal.
func (s *Server) undoForgeApp(ctx context.Context, prov forge.OAuthAppProvisioner, team string, provider forge.Provider, base, appID string) bool {
	id, err := strconv.ParseInt(appID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != appID {
		return false
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), auth.DefaultActTimeout)
	defer cancel()
	apps, err := s.forgeOAuthApps.ListByInstance(store.WithTenant(cleanup, team), team, provider, base)
	if err != nil {
		return false
	}
	for _, app := range apps {
		if app.ProviderAppID == appID {
			return false
		}
	}
	err = prov.DeleteOAuthApp(cleanup, id)
	return err == nil || errors.Is(err, forge.ErrNotFound)
}
