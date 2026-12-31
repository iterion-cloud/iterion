package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// LoginWithExternal completes an OIDC/OAuth flow. It either:
//   - finds an existing user via OIDCLink → logs them in,
//   - finds a user by email → links the new identity to them,
//   - in SignupOpen mode, creates a fresh user (+ personal team),
//   - in SignupInviteOnly mode, returns ErrSignupClosed unless the
//     user was already provisioned.
func (s *Service) LoginWithExternal(ctx context.Context, ext oidc.ExternalUser, userAgent, ip string) (LoginResult, error) {
	return s.loginWithExternal(ctx, ext, userAgent, ip, nil)
}

// LoginWithExternalDesktop is LoginWithExternal for a DESKTOP SSO flow: the
// same identity work at the IdP callback, but the session is DEFERRED to the
// ticket's redemption (RedeemDesktopLogin) — nothing is signed, no session
// row is written, and no refresh token exists while the ticket waits, so the
// ticket store never rests a credential (#2635).
func (s *Service) LoginWithExternalDesktop(ctx context.Context, ext oidc.ExternalUser, userAgent, ip string) (DesktopLogin, error) {
	var d DesktopLogin
	if _, err := s.loginWithExternal(ctx, ext, userAgent, ip, &d); err != nil {
		return DesktopLogin{}, err
	}
	return d, nil
}

func (s *Service) loginWithExternal(ctx context.Context, ext oidc.ExternalUser, userAgent, ip string, desktop *DesktopLogin) (LoginResult, error) {
	if ext.Subject == "" {
		return LoginResult{}, fmt.Errorf("auth: external user missing subject")
	}
	if ext.Email == "" {
		return LoginResult{}, oidc.ErrEmailMissing
	}
	now := s.now().UTC()

	// GitHub team-gating context — a no-op for non-github providers or when no
	// github allow-list is configured on this deployment.
	gh, err := s.githubGateContext(ctx, ext)
	if err != nil {
		return LoginResult{}, err
	}

	link, err := s.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
	if err == nil {
		root, err := s.rootUnderLink(ctx, ext, link.UserID)
		if err != nil {
			return LoginResult{}, err
		}
		u, err := s.store.GetUser(ctx, link.UserID)
		if err != nil {
			return LoginResult{}, err
		}
		if refusal := ssoRefusal(u); refusal != nil {
			return LoginResult{}, refusal
		}
		// Returning user: re-evaluate GitHub grants — pick up newly-matched
		// orgs AND revoke github_sso memberships in orgs no longer matched
		// (left the team / allow-list disabled). Human-created memberships are
		// untouched (see reconcileGitHubGrants).
		granted, err := s.applyGitHubGrants(ctx, u.ID, gh, ext, now)
		if err != nil {
			return LoginResult{}, err
		}
		if gh.provider {
			matched := make(map[string]struct{}, len(granted))
			for _, t := range granted {
				matched[t] = struct{}{}
			}
			if err := s.reconcileGitHubGrants(ctx, u.ID, matched, now); err != nil {
				return LoginResult{}, err
			}
		}
		// The stamp is also this path's commit to the status checked above: a
		// deactivation committed since refuses the write, and the login with
		// it. Any other store error leaves LastLoginAt — cosmetic — unwritten
		// and surfaces at the session write on the next line.
		u, err = s.stampLogin(ctx, u, now, ssoStamp())
		if errors.Is(err, ErrAccountDisabled) {
			return LoginResult{}, err
		}
		return s.finishExternalLogin(ctx, u, root, "", userAgent, ip, desktop, ext)
	}
	if !errors.Is(err, identity.ErrNotFound) {
		return LoginResult{}, err
	}

	email := identity.NormalizeEmail(ext.Email)
	u, err := s.store.GetUserByEmail(ctx, email)
	if err == nil {
		if s.bootstrapAdminEmail != "" && email == s.bootstrapAdminEmail {
			return LoginResult{}, ErrLinkRequiresConsent
		}
		if refusal := ssoRefusal(u); refusal != nil {
			return LoginResult{}, refusal
		}
		// Auto-link the new external identity onto the existing user
		// only when the operator has explicitly trusted this OIDC
		// provider's email verification. Otherwise return
		// ErrLinkRequiresConsent so the UI prompts the user to link
		// the connection from settings — the previous code
		// auto-linked unconditionally, which let any IdP that happened
		// to claim a registered user's email take over the account
		// (only mitigated by hoping every IdP rigorously verifies
		// email, which is not always the case for self-hosted /
		// emerging providers).
		if _, ok := s.trustedAutoLinkProviders[ext.Provider]; !ok {
			return LoginResult{}, ErrLinkRequiresConsent
		}
		// The root before the link is written, the link read again after:
		// see rootUnderLink.
		root, err := NewSessionRoot(ctx, s.sessions, u.ID)
		if err != nil {
			return LoginResult{}, err
		}
		if err := s.autoLink(ctx, identity.OIDCLink{
			Provider:       ext.Provider,
			ProviderUserID: ext.Subject,
			UserID:         u.ID,
			Email:          email,
			CreatedAt:      now,
		}); err != nil {
			return LoginResult{}, err
		}
		if err := s.stillLinked(ctx, ext, u.ID); err != nil {
			return LoginResult{}, err
		}
		if _, err := s.applyGitHubGrants(ctx, u.ID, gh, ext, now); err != nil {
			return LoginResult{}, err
		}
		// The stamp commits to the status checked above — see the returning
		// -user path.
		u, err = s.stampLogin(ctx, u, now, ssoStamp())
		if errors.Is(err, ErrAccountDisabled) {
			return LoginResult{}, err
		}
		return s.finishExternalLogin(ctx, u, root, "", userAgent, ip, desktop, ext)
	}
	if !errors.Is(err, identity.ErrNotFound) {
		return LoginResult{}, err
	}
	if err := s.refuseDeclaredAddress(email); err != nil {
		return LoginResult{}, err
	}

	// New user via SSO. When GitHub team-gating is active, a new GitHub user is
	// admitted ONLY if their teams matched an allow-list — and then bypasses
	// SignupMode (the org admin allow-listed them). A non-matching new GitHub
	// user is, by policy, either refused (default) or admitted as a teamless
	// submitter (marketplace-submit only) — see GitHubUngrantedPolicy.
	gated := gh.provider && gh.active
	if gated && len(gh.rows) == 0 {
		if s.githubUngrantedPolicy == GitHubUngrantedSubmitter {
			return s.provisionSubmitter(ctx, ext, email, now, userAgent, ip, desktop)
		}
		return LoginResult{}, ErrSSORestricted
	}
	if !gated && s.signupMode != SignupOpen {
		return LoginResult{}, ErrSignupClosed
	}
	u = identity.User{
		ID:        uuid.NewString(),
		Email:     email,
		Name:      ext.Name,
		Status:    identity.UserStatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	// Every read the grants need runs BEFORE the account is written, as
	// registerWithInvitation does: a read that fails then leaves no account,
	// no SSO link and no grant behind, and the user retries into the same
	// first login instead of into a half-provisioned one. The id is minted
	// above, so the plan can name the rows it will write.
	plans, err := s.planNewAccountGrants(ctx, u.ID, gh, ext, now)
	if err != nil {
		return LoginResult{}, err
	}
	u, err = s.createWithPrimary(ctx, u, &identity.OIDCLink{
		Provider:       ext.Provider,
		ProviderUserID: ext.Subject,
		UserID:         u.ID,
		Email:          email,
		CreatedAt:      now,
	})
	if err != nil {
		return LoginResult{}, err
	}
	// GitHub-gated users join the allow-listed org(s) and land there (no
	// personal team); every other SSO signup gets a personal team as before.
	granted, err := s.applyNewAccountGrants(ctx, plans, identity.MembershipSourceGitHubSSO, now)
	if err != nil {
		return LoginResult{}, err
	}
	// The landing defaults this signup resolved, plus the stamp. No
	// precondition: the account was created by this very call, so there is
	// no earlier status for a deactivation to have replaced.
	patch := identity.UserPatch{LastLoginAt: &now}
	preferredTeam := ""
	if len(granted) > 0 {
		preferredTeam = granted[0]
		patch.DefaultTeamID = &granted[0]
		// The default org comes from the grant's OWN team read — no second
		// read of a row this call already resolved, and no window between
		// the two for the team to change under.
		if orgID := plans[0].org.orgID; orgID != "" {
			patch.DefaultOrgID = &orgID
		}
	} else {
		space, terr := s.createPersonalTeam(ctx, u)
		if terr != nil {
			return LoginResult{}, terr
		}
		patch.DefaultOrgID = &space.orgID
		patch.DefaultTeamID = &space.team.ID
	}
	// Best-effort, logged: the account, its SSO link and its grants are
	// written, and an SSO first login that answers an error over them cannot
	// be retried — the second attempt finds the email taken and, under the
	// default config, answers 409 link_required forever (patchBestEffort).
	u = s.patchBestEffort(ctx, u, patch, "the landing defaults of the new SSO account")
	return s.finishExternalLogin(ctx, u, NewAccountRoot(), preferredTeam, userAgent, ip, desktop, ext)
}

// provisionSubmitter creates a teamless account for a GitHub login that is
// admitted but matched no allow-listed team (GitHubUngrantedPolicy=submitter).
// Unlike the normal new-user path it does NOT create a personal team, so the
// account can authenticate + submit to the marketplace (auth-only) but has no
// team-scoped rights. If the user is later added to an allow-listed team, the
// returning-user grant re-evaluation in LoginWithExternal upgrades them.
func (s *Service) provisionSubmitter(ctx context.Context, ext oidc.ExternalUser, email string, now time.Time, userAgent, ip string, desktop *DesktopLogin) (LoginResult, error) {
	u := identity.User{
		ID:        uuid.NewString(),
		Email:     email,
		Name:      ext.Name,
		Status:    identity.UserStatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	u, err := s.createWithPrimary(ctx, u, &identity.OIDCLink{
		Provider:       ext.Provider,
		ProviderUserID: ext.Subject,
		UserID:         u.ID,
		Email:          email,
		CreatedAt:      now,
	})
	if err != nil {
		return LoginResult{}, err
	}
	// The stamp alone, on the account this call just created — best-effort
	// and logged: LastLoginAt is cosmetic, and the account plus its SSO link
	// are already written (patchBestEffort).
	u = s.patchBestEffort(ctx, u, identity.UserPatch{LastLoginAt: &now}, "the sign-in stamp of the new submitter account")
	// No team: the login lands with an empty active team.
	return s.finishExternalLogin(ctx, u, NewAccountRoot(), "", userAgent, ip, desktop, ext)
}

// LoginWithExternalForOrg completes a per-org OIDC flow (a tenant's own
// Keycloak, slug "oidc-org-<providerID>"). The org admin has explicitly
// designated this IdP as the org's trust root, so a NEW email is onboarded
// into the org regardless of the global SignupMode — but an SSO identity is
// NEVER auto-linked onto a pre-existing iterion account by email (that needs
// JWKS ID-token verification + explicit consent, a Phase-3 hardening; until
// then → ErrLinkRequiresConsent). The resolved user is granted membership in
// tenantID at the provider's DefaultRole (grant-only, never downgraded, capped
// below owner) and lands in that org.
func (s *Service) LoginWithExternalForOrg(ctx context.Context, ext oidc.ExternalUser, tenantID, providerID, userAgent, ip string) (LoginResult, error) {
	return s.loginWithExternalForOrg(ctx, ext, tenantID, providerID, userAgent, ip, nil)
}

// LoginWithExternalForOrgDesktop is LoginWithExternalForOrg for a DESKTOP SSO
// flow: the session is deferred to the ticket's redemption, as
// LoginWithExternalDesktop defers it (#2635).
func (s *Service) LoginWithExternalForOrgDesktop(ctx context.Context, ext oidc.ExternalUser, tenantID, providerID, userAgent, ip string) (DesktopLogin, error) {
	var d DesktopLogin
	if _, err := s.loginWithExternalForOrg(ctx, ext, tenantID, providerID, userAgent, ip, &d); err != nil {
		return DesktopLogin{}, err
	}
	return d, nil
}

func (s *Service) loginWithExternalForOrg(ctx context.Context, ext oidc.ExternalUser, tenantID, providerID, userAgent, ip string, desktop *DesktopLogin) (LoginResult, error) {
	if s.orgSSO == nil {
		return LoginResult{}, oidc.ErrUnknownProvider
	}
	if ext.Subject == "" {
		return LoginResult{}, fmt.Errorf("auth: external user missing subject")
	}
	if ext.Email == "" {
		return LoginResult{}, oidc.ErrEmailMissing
	}
	row, err := s.orgSSO.Get(ctx, providerID)
	if errors.Is(err, orgsso.ErrNotFound) {
		return LoginResult{}, oidc.ErrUnknownProvider
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("auth: read SSO provider %s: %w", providerID, err)
	}
	// Defence in depth: the provider must belong to the claimed tenant and be
	// an enabled OIDC row. The resolver already checked, but the login path
	// must not trust the slug→tenant mapping blindly.
	if row.TenantID != tenantID || row.Kind != orgsso.KindOIDC || !row.Enabled {
		return LoginResult{}, oidc.ErrUnknownProvider
	}
	role := row.DefaultRole
	if !role.Valid() || role == identity.RoleOwner {
		role = identity.RoleMember
	}
	now := s.now().UTC()

	ctx, err = s.providerGrant(ctx, tenantID, ext.Provider)
	if err != nil {
		return LoginResult{}, err
	}

	// 1) Returning user — existing link for this org's provider slug.
	link, err := s.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
	if err == nil {
		root, err := s.rootUnderLink(ctx, ext, link.UserID)
		if err != nil {
			return LoginResult{}, err
		}
		u, err := s.store.GetUser(ctx, link.UserID)
		if err != nil {
			return LoginResult{}, err
		}
		if refusal := ssoRefusal(u); refusal != nil {
			return LoginResult{}, refusal
		}
		if err := s.grantMembership(ctx, u.ID, tenantID, role, identity.MembershipSourceOIDCSSO, now); err != nil {
			return LoginResult{}, err
		}
		// The stamp commits to the status checked above — see
		// LoginWithExternal's returning-user path.
		u, err = s.stampLogin(ctx, u, now, ssoStamp())
		if errors.Is(err, ErrAccountDisabled) {
			return LoginResult{}, err
		}
		return s.finishExternalLogin(ctx, u, root, tenantID, userAgent, ip, desktop, ext)
	}
	if !errors.Is(err, identity.ErrNotFound) {
		return LoginResult{}, err
	}

	// 2) Existing iterion account by email. Auto-link only when the org opted
	// in AND the email's domain is verified for the org AND the target isn't a
	// privileged account elsewhere (see canAutoLink); otherwise require explicit
	// consent (409).
	email := identity.NormalizeEmail(ext.Email)
	existing, err := s.store.GetUserByEmail(ctx, email)
	if err == nil {
		if s.bootstrapAdminEmail != "" && email == s.bootstrapAdminEmail {
			return LoginResult{}, ErrLinkRequiresConsent
		}
		if refusal := ssoRefusal(existing); refusal != nil {
			return LoginResult{}, refusal
		}
		allowed, linkErr := s.canAutoLink(ctx, row, existing, email)
		if linkErr != nil {
			// A read that could not decide is not the policy's refusal: 409
			// link_required is permanent for an account with no password,
			// and its cause used to vanish unlogged.
			return LoginResult{}, linkErr
		}
		if !allowed {
			return LoginResult{}, ErrLinkRequiresConsent
		}
		// The root before the link is written, the link read again after:
		// see rootUnderLink.
		root, err := NewSessionRoot(ctx, s.sessions, existing.ID)
		if err != nil {
			return LoginResult{}, err
		}
		if err := s.autoLink(ctx, identity.OIDCLink{
			Provider:       ext.Provider,
			ProviderUserID: ext.Subject,
			UserID:         existing.ID,
			Email:          email,
			CreatedAt:      now,
		}); err != nil {
			return LoginResult{}, err
		}
		if err := s.stillLinked(ctx, ext, existing.ID); err != nil {
			return LoginResult{}, err
		}
		if err := s.grantMembership(ctx, existing.ID, tenantID, role, identity.MembershipSourceOIDCSSO, now); err != nil {
			return LoginResult{}, err
		}
		// The stamp commits to the status checked above — see
		// LoginWithExternal's returning-user path.
		existing, err = s.stampLogin(ctx, existing, now, ssoStamp())
		if errors.Is(err, ErrAccountDisabled) {
			return LoginResult{}, err
		}
		return s.finishExternalLogin(ctx, existing, root, tenantID, userAgent, ip, desktop, ext)
	} else if !errors.Is(err, identity.ErrNotFound) {
		return LoginResult{}, err
	}
	if err := s.refuseDeclaredAddress(email); err != nil {
		return LoginResult{}, err
	}

	// 3) New user — onboard into the org (the admin opted this IdP in). No
	// personal team: the user belongs to the configuring org.
	u := identity.User{
		ID:            uuid.NewString(),
		Email:         email,
		Name:          ext.Name,
		Status:        identity.UserStatusActive,
		CreatedAt:     now,
		UpdatedAt:     now,
		DefaultTeamID: tenantID,
	}
	// The grant's read runs before the account exists — see
	// LoginWithExternal's new-user path: a failure here commits nothing.
	grant, err := s.planOrgGrantForNewAccount(ctx, u.ID, tenantID, role, now)
	if err != nil {
		return LoginResult{}, err
	}
	u, err = s.createWithPrimary(ctx, u, &identity.OIDCLink{
		Provider:       ext.Provider,
		ProviderUserID: ext.Subject,
		UserID:         u.ID,
		Email:          email,
		CreatedAt:      now,
	})
	if err != nil {
		return LoginResult{}, err
	}
	if _, err := s.applyNewAccountGrants(ctx, []newAccountGrant{
		{userID: u.ID, teamID: tenantID, role: role, org: grant},
	}, identity.MembershipSourceOIDCSSO, now); err != nil {
		return LoginResult{}, err
	}
	// The stamp alone, on the account this call just created. Best-effort,
	// through the one tolerant writer, so the cause reaches the log instead
	// of nothing at all (patchBestEffort).
	u = s.patchBestEffort(ctx, u, identity.UserPatch{LastLoginAt: &now}, "the sign-in stamp of the new org SSO account")
	return s.finishExternalLogin(ctx, u, NewAccountRoot(), tenantID, userAgent, ip, desktop, ext)
}

// LinkExternalToUser attaches a freshly-authenticated external identity to an
// already-signed-in user (the explicit-consent path that resolves the 409
// ErrLinkRequiresConsent dead-end: log in with your password, then connect SSO
// from settings). Idempotent if the identity is already this user's; refuses
// with ErrLinkAlreadyOwned if it belongs to a different account so an SSO
// identity can never be silently re-pointed.
//
// sessionLineage and sessionGeneration name the signed-in session that links
// it: the link records both (OIDCLink.SessionLineage, WriterGeneration), so
// "sign out everywhere", an admin disable and a reuse revocation of that
// lineage remove it (RemoveSessionSSOLinks), and an end of what the account's
// sessions minted voids it at once (the SSO link floor, stillLinked). created
// reports whether this call wrote the link — false when the identity was
// already this account's.
func (s *Service) LinkExternalToUser(ctx context.Context, ext oidc.ExternalUser, userID, sessionLineage string, sessionGeneration int64) (created bool, err error) {
	w, err := s.ConnectExternal(ctx, ext, userID, sessionLineage, sessionGeneration)
	return w.Created, err
}

// LinkWrite is what a connect of an SSO identity wrote (ConnectExternal):
// Created when it wrote a row, and the row it replaced when it re-stamped a
// void link of the account — what UndoLinkWrite puts back.
type LinkWrite struct {
	flow    string
	Created bool
	userID  string
	ext     oidc.ExternalUser
	lineage string
	prior   *identity.OIDCLink
	// priorEntry is prior's manifest entry, its birth included.
	priorEntry *identity.LinkEntry
}

// ConnectExternal is LinkExternalToUser answering what it wrote, for a
// caller that may undo it (UndoLinkWrite).
func (s *Service) ConnectExternal(ctx context.Context, ext oidc.ExternalUser, userID, sessionLineage string, sessionGeneration int64) (LinkWrite, error) {
	w := LinkWrite{userID: userID, ext: ext, lineage: sessionLineage}
	if ext.Subject == "" {
		return w, fmt.Errorf("auth: external user missing subject")
	}
	if ext.Email == "" {
		return w, oidc.ErrEmailMissing
	}
	if s.RecordsEnabled() {
		return s.connect(ctx, ext, Identity{UserID: userID, Credential: CredentialAccessToken, SessionLineage: sessionLineage, SessionGeneration: sessionGeneration})
	}
	if _, err := s.store.GetUser(ctx, userID); err != nil {
		return w, err
	}
	existing, err := s.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
	if err == nil {
		if existing.UserID != userID {
			return w, ErrLinkAlreadyOwned
		}
		void, verr := s.linkVoid(ctx, existing)
		if verr != nil {
			return w, verr
		}
		if !void {
			return w, nil // already linked to this user — no-op
		}
		prior := existing
		// A link of this account an end of what its sessions minted voided:
		// connecting it again from a live session writes it again, under
		// that session — a new link to the caller (its audit, its mail). Its
		// CreatedAt stays: the keep-the-oldest rule (DeleteSessionOIDCLinks,
		// keptSignInMethod) must not come to prefer a link written since.
		existing.SessionLineage = sessionLineage
		existing.WriterGeneration = writerGeneration(sessionLineage, sessionGeneration)
		w.prior = &prior
		if err := s.store.UpsertOIDCLink(ctx, existing); err != nil {
			return w, err
		}
		w.Created = true
		return w, nil
	}
	if !errors.Is(err, identity.ErrNotFound) {
		return w, err
	}
	if err := s.store.UpsertOIDCLink(ctx, identity.OIDCLink{
		Provider:       ext.Provider,
		ProviderUserID: ext.Subject,
		UserID:         userID,
		Email:          identity.NormalizeEmail(ext.Email),
		CreatedAt:      s.now().UTC(),
		SessionLineage: sessionLineage,
		// Only a session-written link is held to the floor.
		WriterGeneration: writerGeneration(sessionLineage, sessionGeneration),
	}); err != nil {
		return w, err
	}
	w.Created = true
	return w, nil
}

// linkUndoTimeout bounds UndoLinkWrite: a read and a write.
var linkUndoTimeout = 2 * sessionOpTimeout

// UndoLinkWrite takes back what a connect wrote (the link callback's undo:
// its session refused once the link was written, or a write whose answer
// was lost): a re-stamped link is put back as it was read, a
// compare-and-set on the flow's lineage (identity.Store.RestoreOIDCLink) —
// the row predates the flow and is not its to delete — and a row the
// connect wrote is removed (RemoveFlowSSOLink). The undo runs detached
// from the caller's cancellation (a client gone must not leave the row) and
// under its own bound, linkUndoTimeout: a store that no longer answers
// fails the undo instead of holding the callback forever.
func (s *Service) UndoLinkWrite(ctx context.Context, w LinkWrite) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkUndoTimeout)
	defer cancel()
	if s.RecordsEnabled() {
		return s.undoRecordedLink(ctx, w)
	}
	if w.prior != nil {
		if _, err := s.store.RestoreOIDCLink(ctx, *w.prior, w.lineage); err != nil {
			return fmt.Errorf("auth: put back the SSO link %s/%s of user %s: %w", w.ext.Provider, w.ext.Subject, w.userID, err)
		}
		return nil
	}
	return s.RemoveFlowSSOLink(ctx, w.userID, w.ext.Provider, w.ext.Subject, w.lineage)
}

// ErrLastSignInMethod refuses the removal of an account's last sign-in
// method: an account with no password and no other SSO identity would have
// no way back in.
var ErrLastSignInMethod = errors.New("auth: this is the account's last sign-in method — connect another provider or set a password first")

// ErrLastSSOIdentity refuses the removal of the last SSO identity an account
// without a password signed up or signed in with through SSO (a link an SSO
// sign-in wrote, not one a signed-in session connected): a session-connected
// identity may be an intruder's, and an account left with only those would
// keep its oldest on "sign out everywhere". Set a password first.
var ErrLastSSOIdentity = errors.New("auth: this is the last identity this account signed in with through SSO, and the account has no password — set a password first, then remove it")

// linkVoid reports whether a session-written link is below the account's SSO
// link floor (stillLinked refuses it). An SSO-written link is never void.
func (s *Service) linkVoid(ctx context.Context, link identity.OIDCLink) (bool, error) {
	if link.SessionLineage == "" {
		return false, nil
	}
	floor, err := s.sessions.SSOLinkFloor(ctx, link.UserID)
	if err != nil {
		return false, fmt.Errorf("auth: read the SSO link floor of user %s: %w", link.UserID, err)
	}
	return link.WriterGeneration < floor, nil
}

// RemoveSessionSSOLinks removes every SSO link of userID a signed-in session
// wrote from the account settings ("sign out everywhere", an admin disable): a
// link an SSO sign-in wrote itself — the account's sign-up through the IdP, its
// first SSO sign-in — stays, so an account that signs in through SSO only keeps
// its sign-in. It answers how many it removed; a failure is returned.
func (s *Service) RemoveSessionSSOLinks(ctx context.Context, userID string) (int64, error) {
	n, err := s.store.DeleteSessionOIDCLinks(ctx, userID, "")
	if err != nil {
		return 0, fmt.Errorf("auth: remove the SSO links the sessions of user %s wrote: %w", userID, err)
	}
	return n, nil
}

// rootUnderLink is the session root an SSO sign-in of account userID mints
// under: read FIRST, before the link is read again — it must still name the
// account and not be void (stillLinked) — so an end of what the account's
// sessions minted (endMinted: GrantUnderRevocation, a sign-out everywhere),
// which raises the SSO link floor before the session generation, covers the
// sign-in either way: the root follows the raise and a link any session
// alive before it wrote is void, or the root predates the raise and the
// session it mints is refused at its next use. The password sign-in follows the same
// order (Login: the root before the stamp commits to the hash verified).
func (s *Service) rootUnderLink(ctx context.Context, ext oidc.ExternalUser, userID string) (SessionRoot, error) {
	root, err := NewSessionRoot(ctx, s.sessions, userID)
	if err != nil {
		return SessionRoot{}, err
	}
	if err := s.stillLinked(ctx, ext, userID); err != nil {
		return SessionRoot{}, err
	}
	return root, nil
}

// stillLinked reads ext's link again: it must still name userID, and not be
// void. A link removed or moved meanwhile, or one a signed-in session wrote
// under a generation below the account's SSO link floor (an end of what the
// account's sessions minted landed since, endMinted), refuses the sign-in
// (ErrSSOLinkRemoved). A link an SSO sign-in wrote itself has no floor.
func (s *Service) stillLinked(ctx context.Context, ext oidc.ExternalUser, userID string) error {
	link, err := s.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
	switch {
	case errors.Is(err, identity.ErrNotFound) || (err == nil && link.UserID != userID):
		return ErrSSOLinkRemoved
	case err != nil:
		return fmt.Errorf("auth: read the SSO link %s/%s again: %w", ext.Provider, ext.Subject, err)
	}
	if link.SessionLineage == "" {
		return nil
	}
	floor, err := s.sessions.SSOLinkFloor(ctx, userID)
	if err != nil {
		return fmt.Errorf("auth: read the SSO link floor of user %s: %w", userID, err)
	}
	if link.WriterGeneration >= floor {
		return nil
	}
	kept, err := s.keptSignInMethod(ctx, userID, link, floor)
	if err != nil {
		return err
	}
	if !kept {
		return ErrSSOLinkRemoved
	}
	return nil
}

// keptSignInMethod answers whether a void link is the sign-in method the
// account keeps — the rule a removal of session-written links follows
// (identity.Store.DeleteSessionOIDCLinks): an account with no password every
// link of which is void keeps its OLDEST link (ties broken by provider and
// subject), so the floor never locks out an account that signs in through
// SSO only.
func (s *Service) keptSignInMethod(ctx context.Context, userID string, link identity.OIDCLink, floor int64) (bool, error) {
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("auth: read user %s for its SSO sign-in: %w", userID, err)
	}
	if u.PasswordHash != "" {
		return false, nil
	}
	links, err := s.store.ListOIDCLinksByUser(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("auth: list the SSO links of user %s: %w", userID, err)
	}
	oldest := link
	for _, l := range links {
		if l.SessionLineage == "" || l.WriterGeneration >= floor {
			return false, nil // the account keeps another sign-in method
		}
		if l.CreatedAt.Before(oldest.CreatedAt) || (l.CreatedAt.Equal(oldest.CreatedAt) && linkKey(l) < linkKey(oldest)) {
			oldest = l
		}
	}
	return linkKey(oldest) == linkKey(link), nil
}

// linkKey orders links as the identity stores' keep rule does.
func linkKey(l identity.OIDCLink) string { return l.Provider + "\x00" + l.ProviderUserID }

// writerGeneration is the generation a link records: its writing session's
// for a session-written link, none for one an SSO sign-in writes.
func writerGeneration(sessionLineage string, sessionGeneration int64) int64 {
	if sessionLineage == "" {
		return 0
	}
	return sessionGeneration
}

// ErrSSOLinkRemoved refuses an SSO sign-in whose link to the account was
// removed (or moved) while it signed in: the account's links ended under
// it — a credential grant, an unlink — and this identity reaches nothing.
var ErrSSOLinkRemoved = errors.New("auth: this SSO identity is no longer linked to the account: sign in again")

// RemoveAllSSOLinks deletes every SSO identity linked to userID — the ones
// a signed-in session wrote and the ones an SSO sign-in wrote — and
// answers how many it removed.
func (s *Service) RemoveAllSSOLinks(ctx context.Context, userID string) (int64, error) {
	links, err := s.store.ListOIDCLinksByUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("auth: list the SSO links of user %s: %w", userID, err)
	}
	var n int64
	for _, l := range links {
		if err := s.store.DeleteOIDCLink(ctx, l.Provider, l.ProviderUserID); err != nil && !errors.Is(err, identity.ErrNotFound) {
			return n, fmt.Errorf("auth: remove the SSO link %s/%s of user %s: %w", l.Provider, l.ProviderUserID, userID, err)
		}
		n++
	}
	return n, nil
}

// PATRevoker revokes every personal access token of an account
// (pat.Store).
type PATRevoker interface {
	RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error)
}

// GrantRevocation counts what GrantUnderRevocation ended, both passes
// together.
type GrantRevocation struct {
	PATs, SSOLinks, Invitations int64
}

// GrantUnderRevocation runs commit — a write that hands account userID a
// password, the super-admin flag or an active status (the bootstrap
// reconcile) — under the account's credential-change claim, and ends
// everything the account minted around it: every session, personal access
// token and SSO link, before the write and again after it. The pass after
// follows NewSessionRoot's rule: the write lands first, then the session
// generation is raised, so a sign-in that read the account before the
// write and stamped meanwhile is covered too. commit's error is returned as
// it is (a precondition it lost included): the pass before has run.
func (s *Service) GrantUnderRevocation(ctx context.Context, userID string, pats PATRevoker, commit func(context.Context) error) (GrantRevocation, error) {
	return s.grantUnder(ctx, userID, pats, commit)
}

// grantUnder runs commit under the account's credential-change claim,
// ending its sessions — and, with pats set, its personal access tokens and
// SSO links — before the write and after it, each pass in endMinted's
// order. The pass after runs after every commit attempt, a failed one
// included, and is tried again after each pause of afterWriteBackoff before
// it fails (retryAfterWrite); a failed commit's error comes first, joined
// with the pass's.
func (s *Service) grantUnder(ctx context.Context, userID string, pats PATRevoker, commit func(context.Context) error) (GrantRevocation, error) {
	ctx, release, err := s.claimCredentialChange(ctx, userID)
	if err != nil {
		return GrantRevocation{}, err
	}
	defer release()
	links := NoSSOLinks
	if pats != nil {
		links = AllSSOLinks
	}
	var total GrantRevocation
	end := func(when string) error {
		ended, err := s.endMinted(ctx, userID, links, pats)
		total.PATs += ended.PATs
		total.SSOLinks += ended.SSOLinks
		total.Invitations += ended.Invitations
		if err != nil {
			return fmt.Errorf("auth: end what user %s minted %s the grant: %w", userID, when, err)
		}
		return nil
	}
	if err := end("before"); err != nil {
		return total, err
	}
	// The pass after runs whatever commit answered: a write whose answer
	// was lost may have landed, and what the account minted since the pass
	// before must not outlive it.
	cerr := commit(ctx)
	aerr := retryAfterWrite(ctx, func() error { return end("after") })
	if cerr != nil {
		return total, errors.Join(cerr, aerr)
	}
	return total, aerr
}

// ListSSOLinks returns the SSO identities linked to a user, for the "connected
// accounts" settings view.
func (s *Service) ListSSOLinks(ctx context.Context, userID string) ([]identity.OIDCLink, error) {
	return s.store.ListOIDCLinksByUser(ctx, userID)
}

// UnlinkExternal removes one SSO identity from a user. Ownership is enforced:
// the link must belong to userID (a user can only detach their own
// identities). An account with no password keeps its sign-in method: this
// one identity is refused (ErrLastSignInMethod), and so is its last
// SSO-written identity, whatever session-connected ones it holds
// (ErrLastSSOIdentity) — the owner sets a password first. The decision and
// the delete run under the account's credential-change claim, on the user
// and links read inside it: two unlinks sent at once are decided one after
// the other, each on what the other left.
func (s *Service) UnlinkExternal(ctx context.Context, userID, provider, providerUserID string) error {
	if s.RecordsEnabled() {
		actor, ok := FromContext(ctx)
		if !ok || actor.UserID != userID {
			return ErrNotDerivable
		}
		_, err := s.linkAct(ctx, actor, identity.OIDCLink{Provider: provider, ProviderUserID: providerUserID, UserID: userID}, true, nil)
		return err
	}
	ctx, release, err := s.claimCredentialChange(ctx, userID)
	if err != nil {
		return err
	}
	defer release()
	return s.unlink(ctx, userID, provider, providerUserID)
}
func (s *Service) unlink(ctx context.Context, userID, provider, providerUserID string) error {
	link, err := s.store.GetOIDCLink(ctx, provider, providerUserID)
	if err != nil {
		return err
	}
	if link.UserID != userID {
		return identity.ErrNotFound
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	if u.PasswordHash == "" {
		links, lerr := s.store.ListOIDCLinksByUser(ctx, userID)
		if lerr != nil {
			return lerr
		}
		if len(links) <= 1 {
			return ErrLastSignInMethod
		}
		if err := lastSSOIdentity(link, links); err != nil {
			return err
		}
	}
	return s.store.DeleteOIDCLink(ctx, provider, providerUserID)
}

// lastSSOIdentity refuses removing link when it is the last SSO-written link
// among links (an account without a password: ErrLastSSOIdentity).
func lastSSOIdentity(link identity.OIDCLink, links []identity.OIDCLink) error {
	if link.SessionLineage != "" {
		return nil
	}
	for _, l := range links {
		if l.SessionLineage == "" && linkKey(l) != linkKey(link) {
			return nil
		}
	}
	return ErrLastSSOIdentity
}

// RemoveFlowSSOLink removes an SSO identity link only when it is the row the
// CALLING FLOW wrote: same account, the flow's session lineage on the row.
// The link callback's undo runs it — a session refused once the link was
// written, or a write whose answer was lost — so the row the flow wrote
// never survives while a row anyone else wrote (another lineage, the
// account's sign-up link) is not ours to remove. The last-sign-in-method
// guard does not apply here: what is undone is the flow's own write, not a
// sign-in method the account chose to keep.
func (s *Service) RemoveFlowSSOLink(ctx context.Context, userID, provider, subject, lineage string) error {
	link, err := s.store.GetOIDCLink(ctx, provider, subject)
	if errors.Is(err, identity.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if link.UserID != userID || lineage == "" || link.SessionLineage != lineage {
		return nil
	}
	return s.store.DeleteOIDCLink(ctx, provider, subject)
}

// grantMembership ensures userID has at least `role` in teamID. Grant-only: an
// existing membership at an equal-or-higher role is left untouched (never
// downgrade a manually-promoted user); a lower one is upgraded.
func (s *Service) grantMembership(ctx context.Context, userID, teamID string, role identity.Role, source string, now time.Time) error {
	// The team and its mirror must use one snapshot. A concurrent org
	// promotion must never be replaced by an old member row.
	if s.RecordsEnabled() && !credentialtx.InTransaction(ctx) {
		acts := s.records.acts
		return credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
			return acts.runner.Run(attempt, func(tx context.Context) error {
				return s.grantMembership(tx, userID, teamID, role, source, now)
			})
		})
	}
	if source == identity.MembershipSourceGitHubSSO {
		var err error
		ctx, err = s.providerGrant(ctx, teamID, "github")
		if err != nil {
			return err
		}
	}
	// The first grant after a rolling upgrade can itself be the first
	// reader of an unannotated invitation. Resolve its sponsor before
	// constructing either replacement row.
	if s.RecordsEnabled() {
		u, err := s.store.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if _, _, err = s.facts(ctx, u); err != nil {
			return err
		}
	}
	existing, err := s.store.GetMembership(ctx, userID, teamID)
	missing := errors.Is(err, identity.ErrNotFound)
	if err != nil && !missing {
		return err
	}
	changed := missing || !existing.Role.AtLeast(role)
	if changed && !missing && s.RecordsEnabled() {
		ctx = withGrantProofs(ctx, existing.Provenance.Resolve(string(existing.Role), nil))
	}
	if _, err := s.grantOrgMembershipForTeam(ctx, userID, teamID, role, changed, now); err != nil || !changed {
		return err
	}
	if missing {
		return s.store.UpsertMembership(ctx, identity.Membership{UserID: userID, TeamID: teamID, Role: role, Source: source, JoinedAt: now})
	}
	// Upgrade the role but PRESERVE the existing Source: a membership a human
	// created (invitation/manual) must not become SSO-revocable just because an
	// SSO grant later matched it.
	existing.Role = role
	return s.store.UpsertMembership(ctx, existing)
}

// newAccountGrant is one team grant an SSO login writes for an account the
// same call creates: the team, the role, and the org membership the grant is
// mirrored up to — all decided from reads taken before the account row.
type newAccountGrant struct {
	userID string
	teamID string
	role   identity.Role
	org    orgGrant
}

// planNewAccountGrants decides every grant the matched GitHub rows take for
// an account this call is about to create. Reads only: nothing is written
// yet, so a read that fails leaves the store as it was.
func (s *Service) planNewAccountGrants(ctx context.Context, userID string, gh githubGate, ext oidc.ExternalUser, now time.Time) ([]newAccountGrant, error) {
	if !gh.provider || len(gh.rows) == 0 {
		return nil, nil
	}
	plans := make([]newAccountGrant, 0, len(gh.rows))
	for _, row := range gh.rows {
		role, ok := row.RoleForGroups(ext.Groups)
		if !ok {
			continue
		}
		grant, err := s.planOrgGrantForNewAccount(ctx, userID, row.TenantID, role, now)
		if err != nil {
			return nil, err
		}
		plans = append(plans, newAccountGrant{userID: userID, teamID: row.TenantID, role: role, org: grant})
	}
	return plans, nil
}

// planOrgGrantForNewAccount is planOrgGrantForTeam for an account THIS call
// creates: the org-membership read is skipped, because a uuid minted a
// moment ago holds no membership row — the read can only answer "not found"
// or fail, and a read that can only fail is one no path should owe its
// outcome to. The team read stays: it resolves the parent org, which the
// landing defaults need too.
func (s *Service) planOrgGrantForNewAccount(ctx context.Context, userID, teamID string, teamRole identity.Role, now time.Time) (orgGrant, error) {
	t, err := s.store.GetTeam(ctx, teamID)
	if err != nil {
		return orgGrant{}, err
	}
	if t.OrgID == "" {
		return orgGrant{}, nil
	}
	want := identity.OrgRoleForTeamRole(teamRole)
	if want == "" {
		// A team capability outside the ladder (config_editor) confers no org
		// membership — see planOrgGrantForTeam. ADR-078.
		return orgGrant{orgID: t.OrgID}, nil
	}
	return orgGrant{orgID: t.OrgID, write: &identity.OrgMembership{
		UserID:   userID,
		OrgID:    t.OrgID,
		Role:     want,
		JoinedAt: now,
	}}, nil
}

// applyNewAccountGrants writes the planned grants, org membership first —
// the order registerWithInvitation states: a grant left standing by a
// failure between the two is live access to a team of an org its holder is
// not a member of. It reads nothing: the account is this call's own, so
// there is no role to preserve and no grant to keep.
func (s *Service) applyNewAccountGrants(ctx context.Context, plans []newAccountGrant, source string, now time.Time) ([]string, error) {
	granted := make([]string, 0, len(plans))
	for _, p := range plans {
		grantCtx := ctx
		if source == identity.MembershipSourceGitHubSSO {
			var err error
			grantCtx, err = s.providerGrant(ctx, p.teamID, "github")
			if err != nil {
				return granted, err
			}
		}
		if err := s.applyOrgGrant(grantCtx, p.org); err != nil {
			return granted, err
		}
		if err := s.store.UpsertMembership(grantCtx, identity.Membership{
			UserID: p.userID, TeamID: p.teamID, Role: p.role, Source: source, JoinedAt: now,
		}); err != nil {
			return granted, err
		}
		granted = append(granted, p.teamID)
	}
	return granted, nil
}

// reconcileGitHubGrants revokes the user's github_sso-sourced memberships in
// tenants they no longer match (e.g. removed from the allow-listed GitHub team,
// or the allow-list was disabled). matched is the set of tenant IDs the user
// currently matches. Only github_sso-minted memberships are touched —
// human-created ones (Source empty / invitation / manual) are never revoked.
//
// Each revoke withdraws two premises at once. The kept half: the grant is
// the premise a mint's own confirmation keeps a self-addressed invitation on
// — a grant in the team, held by a creator with no org membership row in its
// org (pkg/server standingAfterMintTakesInvitation) — so the rows kept on
// the grant go with it, through the sweep the server registers
// (SetTeamGrantSweep): the one selection the three writes that owe it share.
// The minted half: the revoke is a LOWERING of the creator's team authority
// to no grant at all, so the rows they minted above what that leaves them —
// the cap that would bind their minting NOW refuses them — go too, through
// the reconcile the server registers (SetTeamRankReconcile). A sweep or a
// reconcile that fails fails the login, as every other store error on this
// path does: the row it could not take is a re-entry ticket into the team
// this revoke just closed.
//
// With either seam unregistered, a grant is NOT revoked: taking the grant
// and leaving the rows that rest on it — kept on it, or minted above the
// authority its loss leaves — is the state this exists to prevent, and a
// silent half-revoke is not an answer the caller can act on.
func (s *Service) reconcileGitHubGrants(ctx context.Context, userID string, matched map[string]struct{}, now time.Time) error {
	memberships, err := s.store.ListMembershipsByUser(ctx, userID)
	if err != nil {
		return err
	}
	for _, m := range memberships {
		if m.Source != identity.MembershipSourceGitHubSSO {
			continue
		}
		if _, ok := matched[m.TeamID]; ok {
			continue
		}
		if s.teamGrantSweep == nil {
			return fmt.Errorf("auth: no team-grant invitation sweep is registered, so revoking the %s grant of %s would leave the pending invitations kept on it standing (SetTeamGrantSweep)", m.TeamID, userID)
		}
		if s.teamRankReconcile == nil {
			return fmt.Errorf("auth: no team-rank reconcile is registered, so revoking the %s grant of %s would leave the invitations they minted above the authority its loss leaves standing (SetTeamRankReconcile)", m.TeamID, userID)
		}
		if err := s.store.DeleteMembership(ctx, userID, m.TeamID); err != nil {
			return err
		}
		if err := s.teamGrantSweep(ctx, userID, m.TeamID, MembershipRevokedBySSOReason); err != nil {
			return fmt.Errorf("auth: sweep the invitations kept on the %s grant of %s, revoked with the github allow-list that granted it: %w", m.TeamID, userID, err)
		}
		if err := s.teamRankReconcile(ctx, userID, m.TeamID, ""); err != nil {
			return fmt.Errorf("auth: take the invitations the %s grant of %s minted above the authority its revoke leaves: %w", m.TeamID, userID, err)
		}
	}
	return nil
}

// MembershipRevokedBySSOReason is the audit cause each invitation revoked
// with a github_sso grant carries, naming the write that withdrew the premise
// the row rested on.
const MembershipRevokedBySSOReason = "creator_team_grant_sso_revoked"

// githubGate captures the per-login GitHub team-gating context: whether the
// flow is a GitHub login, whether any allow-list is configured deployment-wide
// (active), and the enabled rows whose allow-list this user's groups matched.
type githubGate struct {
	provider bool
	active   bool
	rows     []orgsso.OrgSSOProvider
}

// githubGateContext resolves the GitHub team-gating context for a login. It is
// a no-op (zero githubGate) for non-github providers or when the orgsso store
// is unwired. The matched rows are looked up via the multikey reverse index —
// a single positive-only query, never a cross-tenant scan.
func (s *Service) githubGateContext(ctx context.Context, ext oidc.ExternalUser) (githubGate, error) {
	var g githubGate
	if ext.Provider != "github" || s.orgSSO == nil {
		return g, nil
	}
	g.provider = true
	active, err := s.orgSSO.GitHubGatingActive(ctx)
	if err != nil {
		return githubGate{}, err
	}
	g.active = active
	if active && len(ext.Groups) > 0 {
		rows, err := s.orgSSO.FindGitHubGrantingOrgs(ctx, ext.Groups)
		if err != nil {
			return githubGate{}, err
		}
		g.rows = rows
	}
	return g, nil
}

// applyGitHubGrants upserts a membership for userID in each matched GitHub
// row's tenant at the row's (capped-at-member) granted role. Grant-only — it
// never downgrades a manually-set higher role, and never revokes. Returns the
// tenant IDs granted, for active-team selection.
func (s *Service) applyGitHubGrants(ctx context.Context, userID string, gh githubGate, ext oidc.ExternalUser, now time.Time) ([]string, error) {
	if !gh.provider || len(gh.rows) == 0 {
		return nil, nil
	}
	granted := make([]string, 0, len(gh.rows))
	for _, row := range gh.rows {
		role, ok := row.RoleForGroups(ext.Groups)
		if !ok {
			continue
		}
		if err := s.grantMembership(ctx, userID, row.TenantID, role, identity.MembershipSourceGitHubSSO, now); err != nil {
			return granted, err
		}
		granted = append(granted, row.TenantID)
	}
	return granted, nil
}

// canAutoLink reports whether a fresh per-org OIDC identity may be auto-linked
// onto an existing user matched by email — only when the org opted in
// (row.AutoLinkOnEmail), the email's domain is VERIFIED for the org (so the
// org's IdP has authority over that address — JWKS alone is insufficient since
// the org controls its own signing keys), and the target is not a privileged
// account whose takeover would escalate beyond the org: never a super-admin nor
// an administrator of the platform's LLM gateway, and never one who administers
// a team, an org or its LLM gateway other than the linking one's, but for the
// personal space they are alone in.
//
// (false, nil) is the POLICY's refusal, which the caller answers as
// ErrLinkRequiresConsent — "sign in, then link". An error is a read that
// could not decide: the caller owes it its own answer, because a 409 for a
// failed read is permanent (the account the SSO login matched has no
// password, so the "sign in, then link" remedy is a dead end) and the cause
// used to disappear with nothing logged. Policy and failure answer apart.
func (s *Service) canAutoLink(ctx context.Context, row orgsso.OrgSSOProvider, target identity.User, email string) (bool, error) {
	if !row.AutoLinkOnEmail || s.domains == nil || target.HasPlatformRole() {
		return false, nil
	}
	ok, err := s.domains.IsVerifiedForTenant(ctx, row.TenantID, orgsso.EmailDomain(email))
	if err != nil {
		return false, fmt.Errorf("auth: read whether domain %s is verified for tenant %s: %w",
			orgsso.EmailDomain(email), row.TenantID, err)
	}
	if !ok {
		return false, nil
	}
	ms, err := s.store.ListMembershipsByUser(ctx, target.ID)
	if err != nil {
		return false, fmt.Errorf("auth: read the grants of account %s the auto-link would take over: %w", target.ID, err)
	}
	spaces := map[string]bool{}
	for _, m := range ms {
		if m.TeamID == row.TenantID || !m.Role.AtLeast(identity.RoleAdmin) {
			continue
		}
		t, terr := s.store.GetTeam(ctx, m.TeamID)
		if terr != nil {
			// The team that decides whether this grant is privileged cannot
			// be read: the refusal stands (the safe direction), and it says
			// why instead of claiming the policy refused.
			return false, fmt.Errorf("auth: read team %s to decide whether the grant of account %s is privileged: %w", m.TeamID, target.ID, terr)
		}
		if !t.Personal || t.CreatedBy != target.ID {
			return false, nil
		}
		if t.OrgID != "" {
			spaces[t.OrgID] = true
			continue
		}
		alone, err := s.aloneInTeam(ctx, t.ID, target.ID)
		if err != nil {
			return false, fmt.Errorf("auth: decide whether account %s is privileged: %w", target.ID, err)
		}
		if !alone {
			return false, nil
		}
	}
	linking, err := s.store.GetTeam(ctx, row.TenantID)
	if err != nil {
		return false, fmt.Errorf("auth: read team %s, whose org links account %s: %w", row.TenantID, target.ID, err)
	}
	oms, err := s.store.ListOrgMembershipsByUser(ctx, target.ID)
	if err != nil {
		return false, fmt.Errorf("auth: read the orgs of account %s the auto-link would take over: %w", target.ID, err)
	}
	for _, m := range oms {
		if m.OrgID != linking.OrgID && (m.GatewayAdmin || m.Role.AtLeast(identity.OrgRoleAdmin)) {
			spaces[m.OrgID] = true
		}
	}
	for org := range spaces {
		alone, err := s.aloneInOrg(ctx, org, target.ID)
		if err != nil {
			return false, fmt.Errorf("auth: read org %s to decide whether account %s is privileged there: %w", org, target.ID, err)
		}
		if !alone {
			return false, nil
		}
	}
	return true, nil
}

// aloneInOrg is AloneInSpace for an org by its id. A membership whose org row is
// gone administers nothing.
func (s *Service) aloneInOrg(ctx context.Context, orgID, userID string) (bool, error) {
	o, err := s.store.GetOrg(ctx, orgID)
	if errors.Is(err, identity.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	teams, err := s.store.ListTeamsByOrg(ctx, orgID)
	if err != nil {
		return false, err
	}
	return s.AloneInSpace(ctx, o, teams, userID)
}

// AloneInSpace reports whether userID is the one account with access to org, a
// personal organization of theirs whose teams are teams: its only member, and the
// only holder of a grant on its teams (a config curator holds one with no
// membership of the organization). A guest is not alone, whatever the rosters say.
func (s *Service) AloneInSpace(ctx context.Context, org identity.Org, teams []identity.Team, userID string) (bool, error) {
	if !org.Personal || org.CreatedBy != userID {
		return false, nil
	}
	members, err := s.store.ListOrgMembershipsByOrg(ctx, org.ID)
	if err != nil {
		return false, fmt.Errorf("list the members of organization %s: %w", org.ID, err)
	}
	for _, m := range members {
		if m.UserID != userID {
			return false, nil
		}
	}
	for _, t := range teams {
		if alone, err := s.aloneInTeam(ctx, t.ID, userID); err != nil || !alone {
			return false, err
		}
	}
	return len(members) > 0, nil
}

// aloneInTeam reports whether nobody but userID holds a grant on the team.
func (s *Service) aloneInTeam(ctx context.Context, teamID, userID string) (bool, error) {
	grants, err := s.store.ListMembershipsByTeam(ctx, teamID)
	if err != nil {
		return false, fmt.Errorf("list the grants of team %s: %w", teamID, err)
	}
	return !slices.ContainsFunc(grants, func(g identity.Membership) bool { return g.UserID != userID }), nil
}

// ssoRefusal is the answer of an SSO sign-in for an account no session may be
// opened on: a disabled one, and one pending a password change — whose exit
// is the forced change for an account that has a password, and the emailed
// reset (or its administrator) for one that signs in through SSO only. Nil
// for an active account.
func ssoRefusal(u identity.User) error {
	if refusal := accountRefusal(u); refusal != nil {
		return refusal
	}
	if u.Status == identity.UserStatusPendingPasswordChange {
		return ErrPasswordChangeRequired
	}
	return nil
}

// ssoStamp is the precondition an SSO sign-in stamps under: the statuses
// ssoRefusal refused at read time (stampLogin adds disabled), refused again at
// write time.
func ssoStamp() identity.UserPatch {
	return identity.UserPatch{IfNotStatus: []identity.UserStatus{identity.UserStatusPendingPasswordChange}}
}
