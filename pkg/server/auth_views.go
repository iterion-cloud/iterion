package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/internal/httpx"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// ---- Request / response shapes ----

// AuthMeResponse is GET /api/auth/me: the caller's identity view — the
// account, the org→teams tree, and the active context its access token
// carries. /api/auth/me marks individually corrupt orgs unavailable; a read
// it cannot complete is answered as an error, never as an empty tree.
type AuthMeResponse struct {
	MFARecordsArmed bool `json:"mfa_records_armed"`
	// Restricted reports the session restricted where it works — its team,
	// else its organization, else the account level —, the restriction the
	// answer that minted it names. It then carries no active context, and
	// Orgs lists only the teams the session can still switch to.
	Restricted bool `json:"restricted,omitempty"`
	// AccountRestricted reports the session restricted at the account level:
	// the routes of the account itself (/api/me/…) wait for a factor that
	// counts there, whatever the session may do in its team.
	AccountRestricted bool          `json:"account_restricted,omitempty"`
	User              UserView      `json:"user"`
	Orgs              []OrgTreeView `json:"orgs"`
	ActiveOrg         string        `json:"active_org_id,omitempty"`
	ActiveOrgRole     string        `json:"active_org_role,omitempty"`
	ActiveTeam        string        `json:"active_team_id,omitempty"`
	ActiveRole        string        `json:"active_role,omitempty"`
	// SessionLineage is the lineage of the refresh session the presented
	// access token belongs to — what POST /api/auth/logout?lineage= names, so
	// a client's pending sign-out ends that session and no other. Empty for a
	// credential that names no session (a personal access token).
	SessionLineage string `json:"session_lineage,omitempty"`
	// ExpiresAt is that session's bound as the server holds it now — the
	// machine's expireStale reads it to drop a pending sign-out's record
	// once the session it would end is gone by itself — and never the
	// access token's own short-lived exp. Empty for a credential that names
	// no session (a personal access token) and when the session is gone: a
	// revocation landed between the mint and this read.
	ExpiresAt string `json:"expires_at,omitempty"`
}

// AuthSessionResponse is what every route that mints a credential answers —
// a login, a registration, a refresh, a password change or reset, a desktop
// exchange, a team or org switch: the account, the active context the new
// access token carries, its expiry, and — for a non-browser client — the
// token itself. It carries no org tree: the tree would be read from the
// store after the credential is minted, and a read failing there would
// answer an error for a credential already minted. A client reads the tree
// from GET /api/auth/me.
type AuthSessionResponse struct {
	// On step-up the client compares the new root with /api/auth/me before resuming.
	SessionLineage string   `json:"session_lineage,omitempty"`
	ActID          string   `json:"act_id,omitempty"`
	Restricted     bool     `json:"restricted,omitempty"`
	User           UserView `json:"user"`
	ActiveOrg      string   `json:"active_org_id,omitempty"`
	ActiveOrgRole  string   `json:"active_org_role,omitempty"`
	ActiveTeam     string   `json:"active_team_id,omitempty"`
	ActiveRole     string   `json:"active_role,omitempty"`
	AccessToken    string   `json:"access_token,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
}

// OrgTreeView is one organization the user belongs to, with the teams
// inside it they can access. It is the shape /api/auth/me returns so
// the SPA can render an Org picker → Team picker without extra calls.
// Exported (with AuthMeResponse / MembershipView / UserView): pkg/cli
// decodes /api/auth/me with these exact types (RemoteMe aliases
// AuthMeResponse), so the CLI's decode target cannot drift from this
// wire.
//
// OrgName is what the caller reads: for a personal organization, "Personal
// space" to its owner and whose it is to anybody else, unless somebody chose
// its name.
type OrgTreeView struct {
	OrgID    string `json:"org_id"`
	OrgName  string `json:"org_name"`
	OrgSlug  string `json:"org_slug"`
	OrgRole  string `json:"org_role"`
	Personal bool   `json:"personal,omitempty"`
	// GatewayAdmin administers the LLM gateway for this organization.
	GatewayAdmin bool `json:"gateway_admin,omitempty"`
	// OnlyMember is true when the caller owns this personal organization and
	// is known to be the one account with access to it. Absent means "others,
	// or unknown".
	OnlyMember bool             `json:"only_member,omitempty"`
	Teams      []MembershipView `json:"teams"`
	// Unavailable identifies a corrupt org document, not an empty org.
	// Only the membership's org ID is known; no role or teams are asserted.
	Unavailable bool `json:"unavailable,omitempty"`
}

type UserView struct {
	PasswordManaged bool   `json:"password_managed,omitempty"`
	RecoveryPending *bool  `json:"recovery_pending,omitempty"`
	ID              string `json:"id"`
	Email           string `json:"email"`
	Name            string `json:"name,omitempty"`
	Status          string `json:"status"`
	IsSuperAdmin    bool   `json:"is_super_admin"`
	// GatewayAdmin administers the LLM gateway for the whole platform.
	GatewayAdmin bool   `json:"gateway_admin,omitempty"`
	CreatedAt    string `json:"created_at,omitempty"`
	// UpdatedAt and LastLoginAt answer "is this account dormant, or was it
	// never able to sign in at all?" — the first question an operator asks
	// about an account that reports seeing nothing, and the one the admin
	// console could not answer because the fields existed in the store and
	// nothing exposed them. LastLoginAt is empty when the account has never
	// completed a sign-in.
	//
	// UpdatedAt is the ROW's last change, stamped by the store on every
	// write: an admin edit, but also a sign-in and a failed sign-in, which
	// move the login stamp and the brute-force counter. Dormancy is
	// LastLoginAt's question, not this field's.
	UpdatedAt   string `json:"updated_at,omitempty"`
	LastLoginAt string `json:"last_login_at,omitempty"`
}

// MembershipView is a team as the caller reads it: a personal space's team is
// worded for them (membershipView), as its organization is.
type MembershipView struct {
	TeamID   string `json:"team_id"`
	TeamName string `json:"team_name"`
	TeamSlug string `json:"team_slug"`
	Role     string `json:"role"`
	Personal bool   `json:"personal,omitempty"`
}

type loginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type changePasswordReq struct {
	Email           string `json:"email"`
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

type registerReq struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	Name       string `json:"name,omitempty"`
	Invitation string `json:"invitation,omitempty"`
}

type createTeamReq struct {
	Name  string `json:"name"`
	Slug  string `json:"slug,omitempty"`
	OrgID string `json:"org_id,omitempty"`
}

type createInvitationReq struct {
	Email string `json:"email"`
	Role  string `json:"role"`
	// OrgRole is accepted only as "member" (or absent): a team invitation
	// names no org rank above it (handleCreateInvitation).
	OrgRole string `json:"org_role,omitempty"`
}

type updateMemberReq struct {
	Role string `json:"role"`
}

type adminUpdateUserReq struct {
	Status       *string `json:"status,omitempty"`
	IsSuperAdmin *bool   `json:"is_super_admin,omitempty"`
	Name         *string `json:"name,omitempty"`
	// Email moves the account to this address at once: the administrator
	// vouches for it, no confirmation link is sent; both addresses are
	// notified.
	Email *string `json:"email,omitempty"`
}

// ---- Helpers ----

func (s *Server) profileView(ctx context.Context, u identity.User) (UserView, error) {
	v := s.toUserView(u)
	if s.authSvc.RecordsEnabled() {
		pending, err := s.authSvc.RecoveryPending(ctx, u)
		if err != nil {
			return UserView{}, err
		}
		v.RecoveryPending = &pending
	}
	return v, nil
}

func (s *Server) toUserView(u identity.User) UserView {
	v := UserView{
		PasswordManaged: s.authSvc.PasswordManaged(u.Email),
		ID:              u.ID,
		Email:           u.Email,
		Name:            u.Name,
		Status:          string(u.Status),
		IsSuperAdmin:    u.IsSuperAdmin,
		GatewayAdmin:    u.GatewayAdmin,
		CreatedAt:       u.CreatedAt.Format(time.RFC3339),
	}
	// A zero UpdatedAt renders as year 1 rather than as "unknown" — rows
	// predating the field would read as edited in the year 1.
	if !u.UpdatedAt.IsZero() {
		v.UpdatedAt = u.UpdatedAt.Format(time.RFC3339)
	}
	if u.LastLoginAt != nil && !u.LastLoginAt.IsZero() {
		v.LastLoginAt = u.LastLoginAt.Format(time.RFC3339)
	}
	return v
}

// isBrowserClient reports whether the caller is a browser. We use it
// to suppress the access_token field from the JSON body: browsers
// receive the JWT via the HttpOnly cookie set by setAuthCookies, so
// echoing it in the body would defeat the HttpOnly protection and
// expose the token to any future XSS in the SPA. CLI/SDK clients
// can't read Set-Cookie reliably and still need the token in the body.
//
// Browsers send Origin on cross-origin fetches and Sec-Fetch-Site on
// every request (Chrome/Firefox/Safari since 2020). Treating their
// presence as the browser tell is conservative — false positives
// only force a CLI client to fall back to the cookie path, never the
// reverse.
func isBrowserClient(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Sec-Fetch-Mode") != "" {
		return true
	}
	if r.Header.Get("Origin") != "" {
		return true
	}
	return false
}

// mintedSession is a credential a route minted: the account, the active
// context and access token, and — for a route that minted one — the
// refresh session.
type mintedSession struct {
	replacementLineage string
	restricted         bool
	// strong marks a sign-in that verified a held factor; only it may
	// remember its device. renewed marks a refresh, which neither remembers
	// a device nor sends the new-device notice.
	strong         bool
	renewed        bool
	user           identity.User
	orgID          string
	orgRole        identity.OrgRole
	teamID         string
	role           identity.Role
	access         string
	accessExpires  time.Time
	refresh        string
	refreshExpires time.Time
}

func loginSession(res auth.LoginResult) mintedSession {
	return mintedSession{
		user:               res.User,
		replacementLineage: res.ReplacementLineage,
		restricted:         res.Restricted,
		strong:             res.StrongProof,
		renewed:            res.Renewed,
		orgID:              res.ActiveOrgID,
		orgRole:            res.ActiveOrgRole,
		teamID:             res.ActiveTeamID,
		role:               res.ActiveRole,
		access:             res.AccessToken,
		accessExpires:      res.AccessExpires,
		refresh:            res.RefreshToken,
		refreshExpires:     res.RefreshExpires,
	}
}

// switchSession is a team or org switch's credential: a new access token
// on the session the caller already holds, so no refresh.
func switchSession(sw auth.SwitchResult) mintedSession {
	return mintedSession{
		user:          sw.User,
		orgID:         sw.Identity.OrgID,
		orgRole:       sw.Identity.OrgRole,
		teamID:        sw.Identity.TeamID,
		role:          sw.Identity.Role,
		access:        sw.AccessToken,
		accessExpires: sw.AccessExpires,
	}
}

// writeSession delivers a minted credential as an AuthSessionResponse: the
// cookies, then the body, whose access token only a non-browser client
// receives — a browser holds it in the HttpOnly cookie. The operation that
// minted the credential has committed, and its answer cannot fail after it:
// remembering the device and the new-device notice are best effort, their
// store failures logged, never returned.
func (s *Server) writeSession(w http.ResponseWriter, r *http.Request, m mintedSession) {
	s.setAuthCookies(w, m.access, m.accessExpires, m.refresh, m.refreshExpires)
	if m.refresh != "" && s.authSvc != nil {
		if m.strong && !m.restricted {
			s.rememberDevice(w, r, m.user.ID)
		}
		if !m.renewed {
			now := time.Now().UTC()
			// The session is minted: a client that disconnects now must not
			// turn a known browser into a new-device notice.
			ctx := context.WithoutCancel(r.Context())
			if !s.authSvc.KnownDevice(ctx, m.user.ID, s.deviceCookie(r), now) {
				client, network := clientSummary(r.UserAgent()), s.clientIP(r)
				s.goSafe("new-device-notice", func() {
					s.authSvc.SendNewDeviceNotice(ctx, m.user.ID, client, network, now)
				})
			}
		}
	}
	resp := AuthSessionResponse{
		SessionLineage: m.replacementLineage,
		ActID:          auth.ActID(r.Context()),
		Restricted:     m.restricted,
		User:           s.toUserView(m.user),
		ActiveOrg:      m.orgID,
		ActiveOrgRole:  string(m.orgRole),
		ActiveTeam:     m.teamID,
		ActiveRole:     string(m.role),
		ExpiresAt:      m.accessExpires.Format(time.RFC3339),
	}
	if !isBrowserClient(r) {
		resp.AccessToken = m.access
	}
	writeJSON(w, resp)
}

// Identity failures share the generic server-error message. Correlation IDs
// connect the response to the cause logged by the shared HTTP writer.
const identityUnavailable = httpx.InternalServerError

// passwordHashingRetryAfter is the Retry-After of a password route refused
// because the hashing memory budget was full: the budget frees as soon as
// one hash in flight finishes, well under a second at the default cost.
const passwordHashingRetryAfter = "1"

// passwordHashingBusy answers a password route whose hash or verification
// did not get the hashing memory budget in time (auth.ErrPasswordHashingBusy):
// 503 `password_hashing_busy` with a Retry-After, the transient answer a
// client retries rather than a refusal of its credential.
func (s *Server) passwordHashingBusy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", passwordHashingRetryAfter)
	s.httpErrorCode(w, r, http.StatusServiceUnavailable, "password_hashing_busy", "%s", auth.ErrPasswordHashingBusy.Error())
}

// authError answers err with the status mapAuthErrorStatus gives it: a
// refusal (4xx) carries its own message, a busy password hashing budget
// answers 503 with a Retry-After (passwordHashingBusy), any other failure
// (5xx) is answered by identityFailure.
func (s *Server) authError(w http.ResponseWriter, r *http.Request, err error) {
	if auth.RemovalApplied(err) {
		writeLocalRemoval(w, r, http.StatusOK)
		return
	}
	switch {
	case errors.Is(err, auth.ErrPasswordManaged):
		s.credentialError(w, r, http.StatusConflict, "password_managed", auth.ErrPasswordManaged.Error())
		return
	case errors.Is(err, auth.ErrMFAUnknown):
		s.credentialError(w, r, http.StatusServiceUnavailable, "mfa_state_unknown", auth.ErrMFAUnknown.Error())
		return
	case errors.Is(err, auth.ErrGatewayAccess):
		s.credentialError(w, r, http.StatusServiceUnavailable, "llm_gateway_unavailable", auth.ErrGatewayAccess.Error())
		return
	case errors.Is(err, mfa.ErrReopenRefusedProvider):
		// Before the policy refusal that wraps it.
		s.credentialError(w, r, http.StatusBadRequest, "reopen_refused_provider", mfa.ErrReopenRefusedProvider.Error())
		return
	case errors.Is(err, auth.ErrPolicyInvalid):
		s.credentialError(w, r, http.StatusBadRequest, "mfa_policy_invalid", auth.ErrPolicyInvalid.Error())
		return
	case errors.Is(err, auth.ErrPolicyConflict):
		s.credentialError(w, r, http.StatusConflict, "mfa_policy_conflict", auth.ErrPolicyConflict.Error())
		return
	case errors.Is(err, auth.ErrPolicyNotMet):
		s.credentialError(w, r, http.StatusForbidden, "mfa_policy_not_met", auth.ErrPolicyNotMet.Error())
		return
	case errors.Is(err, auth.ErrEmailOTPNotArmed):
		s.credentialError(w, r, http.StatusForbidden, "email_otp_not_armed", auth.ErrEmailOTPNotArmed.Error())
		return
	case errors.Is(err, auth.ErrIdPTrustNotArmed):
		s.credentialError(w, r, http.StatusForbidden, "idp_trust_not_armed", auth.ErrIdPTrustNotArmed.Error())
		return
	case errors.Is(err, auth.ErrProviderChanged):
		s.credentialError(w, r, http.StatusConflict, "provider_changed", auth.ErrProviderChanged.Error())
		return
	case errors.Is(err, auth.ErrProviderRebound):
		s.credentialError(w, r, http.StatusConflict, "provider_rebound", auth.ErrProviderRebound.Error())
		return
	case errors.Is(err, auth.ErrFlagRefusedProvider):
		s.credentialError(w, r, http.StatusBadRequest, "flag_refused_provider", auth.ErrFlagRefusedProvider.Error())
		return
	case errors.Is(err, auth.ErrInvalidIssuerFamily):
		s.credentialError(w, r, http.StatusBadRequest, "invalid_issuer_family", err.Error())
		return
	case errors.Is(err, auth.ErrFlagNeedsJWKS):
		s.credentialError(w, r, http.StatusBadRequest, "flag_needs_jwks", auth.ErrFlagNeedsJWKS.Error())
		return
	case errors.Is(err, auth.ErrFlagNeedsHTTPS):
		// The two refusals of a discovery say what it met: whoever may trust
		// the provider may test its connection.
		s.credentialError(w, r, http.StatusBadRequest, "flag_needs_https", err.Error())
		return
	case errors.Is(err, auth.ErrFlagNeedsDiscovery):
		s.credentialError(w, r, http.StatusBadRequest, "flag_needs_discovery", err.Error())
		return
	case errors.Is(err, auth.ErrCredentialLimit):
		s.credentialError(w, r, http.StatusConflict, "credential_limit_reached", auth.ErrCredentialLimit.Error())
		return
	case errors.Is(err, auth.ErrResetPathRequired):
		s.credentialError(w, r, http.StatusForbidden, "admin_reset_required", auth.ErrResetPathRequired.Error())
		return
	case errors.Is(err, auth.ErrAdminThroughProvider):
		s.credentialError(w, r, http.StatusForbidden, "administered_through_provider", auth.ErrAdminThroughProvider.Error())
		return
	case errors.Is(err, auth.ErrLinkProofRequired):
		s.reflectAllowedOrigin(w, r)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusForbidden, linkProofRequired{ErrorCode: "link_proof_required", Error: auth.ErrLinkProofRequired.Error(), Missing: auth.LinkProofsMissing(err)})
		return
	case errors.Is(err, auth.ErrPATPolicy):
		if id, ok := auth.FromContext(r.Context()); ok && id.Credential == auth.CredentialPAT {
			s.auditPlatform(r, "", "mfa.pat_refused", "pat", id.CredentialID, map[string]any{"owner_id": id.UserID})
		}
		s.credentialError(w, r, http.StatusForbidden, "mfa_pat_refused", auth.ErrPATPolicy.Error())
		return
	}
	var prompt *auth.ChallengeError
	if errors.As(err, &prompt) {
		s.auditPlatform(r, "", "mfa.challenge_issued", "user", prompt.AccountID, nil)
		s.reflectAllowedOrigin(w, r)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error_code": "mfa_required", "error": auth.ErrSecondFactor.Error(), "challenge": prompt.Prompt})
		return
	}
	if errors.Is(err, auth.ErrRestricted) {
		s.restrictedSession(w, r, auth.RestrictedAtAccount(err))
		return
	}
	if errors.Is(err, auth.ErrStepUp) {
		var next *auth.StepContinuation
		if errors.As(err, &next) {
			s.writeStepUp(w, r, next.Prompt)
			return
		}
		actor, interactive := auth.FromContext(r.Context())
		if action, ok := auth.StepUpAction(err); ok && interactive && actor.Credential == auth.CredentialAccessToken && s.authSvc != nil && s.authSvc.RecordsEnabled() {
			prompt, issueErr := s.authSvc.IssueStepUp(r.Context(), actor, action, s.stepLinkAvailable)
			if issueErr == nil {
				s.writeStepUp(w, r, prompt)
				return
			}
			if !errors.Is(issueErr, auth.ErrStepUp) {
				s.factorFailure(w, r, issueErr)
				return
			}
		}
		category := auth.StepUpCategory(err)
		if category == "" {
			category = s.requestPolicy(r).category
		}
		guidance := "Sign in again with an interactive session."
		switch category {
		case mfa.Platform:
			guidance = "Sign in again with an untainted authenticator, or an untainted multi-factor sign-in through a trusted identity provider, if enrolled, otherwise an untainted primary credential. Recovery codes cannot authorize platform changes."
		case mfa.AccountSecurity:
			guidance = "Sign in again with an authenticator, a recovery code or a multi-factor sign-in through a trusted identity provider that counts for the account. For first enrollment, prove a primary credential that counts for the account."
		}
		age, _ := category.MaximumAge()
		body := map[string]any{
			"error_code": "step_up_required", "error": auth.ErrStepUp.Error(),
			"category": category, "maximum_age_seconds": int(age.Seconds()), "act_id": auth.ActID(r.Context()),
		}
		if auth.StepUpNeedsSuperAdmin(err) {
			body["required_actor"] = "super_admin"
			switch {
			case errors.Is(err, auth.ErrLeavesUnprotected):
				// The one a super-admin lifts by acting under the platform's
				// authority.
				body["reason"] = "leaves_unprotected"
				guidance = "A platform administrator makes this change, with as_platform=1: members rest on this provider alone."
			case errors.Is(err, auth.ErrWideningTaintedGrant):
				body["reason"] = "tainted_grant"
				guidance = "Ask a platform administrator whose own access to this organization does not rest on an identity provider. No proof of yours authorizes this change."
			}
		}
		body["required_proof"] = guidance
		s.reflectAllowedOrigin(w, r)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusForbidden, body)
		return
	}

	if errors.Is(err, auth.ErrPasswordHashingBusy) {
		s.passwordHashingBusy(w, r)
		return
	}
	// Every route that changes an account's credentials under its claim
	// (a password change or reset, an SSO unlink, an admin reset) answers
	// a claim held past the wait the same way: the client presents the
	// request again.
	if errors.Is(err, auth.ErrCredentialNotDurable) {
		s.credentialError(w, r, http.StatusServiceUnavailable, "credential_not_durable", auth.ErrCredentialNotDurable.Error())
		return
	}
	if errors.Is(err, auth.ErrIdempotencyKeyMismatch) {
		s.credentialError(w, r, http.StatusUnprocessableEntity, "idempotency_key_mismatch", auth.ErrIdempotencyKeyMismatch.Error())
		return
	}
	if errors.Is(err, auth.ErrCredentialChangeBusy) || errors.Is(err, auth.ErrCredentialConflict) {
		s.credentialError(w, r, http.StatusConflict, "credential_change_busy", auth.ErrCredentialChangeBusy.Error())
		return
	}
	status := mapAuthErrorStatus(err)
	if status >= http.StatusInternalServerError {
		s.identityFailure(w, r, err)
		return
	}
	httpError(w, status, "%s", err.Error())
}

type stepUpResponse struct {
	auth.StepUpPrompt
	ErrorCode     string `json:"error_code"`
	Error         string `json:"error"`
	RequiredProof string `json:"required_proof"`
}

func (s *Server) writeStepUp(w http.ResponseWriter, r *http.Request, prompt auth.StepUpPrompt) {
	guidance := "Sign in again with an eligible credential."
	if prompt.Challenge != nil {
		if actor, ok := auth.FromContext(r.Context()); ok {
			s.auditPlatform(r, "", "mfa.challenge_issued", "user", actor.UserID, nil)
		}
		guidance = "Verify one of the listed methods, then review the action again."
	}
	s.reflectAllowedOrigin(w, r)
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, http.StatusForbidden, stepUpResponse{
		StepUpPrompt: prompt, ErrorCode: "step_up_required", Error: auth.ErrStepUp.Error(), RequiredProof: guidance,
	})
}

// identityFailure answers a failed store read or write of an auth or
// identity route: its cause is logged, the client gets 500 and
// identityUnavailable.
func (s *Server) identityFailure(w http.ResponseWriter, r *http.Request, err error) {
	s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
}

// buildOrgTree assembles the org→teams view for a user: every org they
// belong to (via OrgMembership, plus any org reachable through a team
// grant), each carrying the teams in it they can access. Org admins see
// every team in their org; plain members see only their granted teams.
//
// A query or cursor failure aborts the build: an incomplete read says nothing
// about which organizations exist. Only a completed bulk read can name corrupt
// org documents as unavailable while returning their readable siblings. Other
// failures, including a team's list read, still fail the whole tree. A missing
// org is skipped because the successful read says that row is absent.
func (s *Server) buildOrgTree(ctx context.Context, userID string) ([]OrgTreeView, error) {
	st := s.authStore()
	if st == nil {
		return nil, nil
	}
	// Organization memberships define the ordinary navigation tree. Curator
	// grants are added below without inventing organization membership.
	orgMems, err := st.ListOrgMembershipsByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("build org tree: list org memberships for user %s: %w", userID, err)
	}
	teamMems, err := st.ListMembershipsByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("build org tree: list team memberships for user %s: %w", userID, err)
	}
	teamRole := make(map[string]identity.Role, len(teamMems))
	for _, m := range teamMems {
		teamRole[m.TeamID] = m.Role
	}
	// Curators intentionally have no organization membership. Include the
	// parents of their explicit grants as navigation containers with NO org
	// role; never persist a mirrored membership or expose ungranted teams.
	knownOrgs := make(map[string]bool, len(orgMems))
	for _, om := range orgMems {
		knownOrgs[om.OrgID] = true
	}
	for _, m := range teamMems {
		if m.Role != identity.RoleConfigCurator {
			continue
		}
		team, err := st.GetTeam(ctx, m.TeamID)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("build org tree: read curator team %s: %w", m.TeamID, err)
		}
		if team.OrgID != "" && !knownOrgs[team.OrgID] {
			orgMems = append(orgMems, identity.OrgMembership{OrgID: team.OrgID, UserID: userID})
			knownOrgs[team.OrgID] = true
		}
	}
	orgIDs := make([]string, 0, len(orgMems))
	for _, om := range orgMems {
		orgIDs = append(orgIDs, om.OrgID)
	}
	// One bulk fetch instead of a GetOrg per membership. An org absent
	// from the map is skipped only when it is not named as corrupt. A read
	// that cannot complete aborts the build instead of inventing an empty tree.
	orgsByID, err := st.GetOrgsByIDs(ctx, orgIDs)
	partial, corrupt := err.(*identity.BulkDecodeError)
	if err != nil && !corrupt {
		return nil, fmt.Errorf("build org tree: bulk-load orgs for user %s: %w", userID, err)
	}
	if corrupt && s.logger != nil {
		s.logger.Error("build org tree: %v", partial)
	}
	personal := make([]identity.Org, 0, 1)
	for _, o := range orgsByID {
		if o.Personal {
			personal = append(personal, o)
		}
	}
	owners := s.personalSpaceOwners(ctx, personal)
	out := make([]OrgTreeView, 0, len(orgMems))
	for _, om := range orgMems {
		if corrupt && partial.Failures[om.OrgID] != nil {
			out = append(out, OrgTreeView{OrgID: om.OrgID, Unavailable: true, Teams: []MembershipView{}})
			continue
		}
		org, ok := orgsByID[om.OrgID]
		if !ok {
			continue
		}
		orgRole := om.Role
		teams, err := st.ListTeamsByOrg(ctx, om.OrgID)
		if err != nil {
			return nil, fmt.Errorf("build org tree: list teams of org %s for user %s: %w", om.OrgID, userID, err)
		}
		tv := make([]MembershipView, 0, len(teams))
		for _, t := range teams {
			role, granted := teamRole[t.ID]
			if orgRole == "" && role != identity.RoleConfigCurator {
				continue
			}
			if !granted {
				// Org admins can see/manage every team in their org.
				if !orgRole.AtLeast(identity.OrgRoleAdmin) {
					continue
				}
				role = identity.RoleAdmin
			}
			tv = append(tv, membershipView(t, role, owners, userID))
		}
		name, slug := spaceAsRead(org.Personal, org.CreatedBy, org.Name, org.Slug, org.ID, owners, userID, orgRole != "")
		out = append(out, OrgTreeView{
			OrgID:    org.ID,
			OrgName:  name,
			OrgSlug:  slug,
			OrgRole:  string(orgRole),
			Personal: org.Personal,
			Teams:    tv,

			GatewayAdmin: om.GatewayAdmin,

			OnlyMember: s.aloneInSpace(ctx, org, teams, userID),
		})
	}
	return out, nil
}

// authStore returns the identity.Store used by the embedded auth
// service. We can't do this generically through the auth package's
// public API today, so we read it back via reflection-free helpers.
// This is a small layering hack: when auth.Service exposes Store()
// in a future revision, drop this.
func (s *Server) authStore() identity.Store {
	if s.authSvc == nil {
		return nil
	}
	return s.authSvc.Store()
}

func mapAuthErrorStatus(err error) int {
	switch {
	case errors.Is(err, auth.ErrMFAUnknown), errors.Is(err, auth.ErrGatewayAccess):
		return http.StatusServiceUnavailable
	case errors.Is(err, auth.ErrPATPolicy), errors.Is(err, auth.ErrPolicyNotMet), errors.Is(err, auth.ErrEmailOTPNotArmed),
		errors.Is(err, auth.ErrRestricted), errors.Is(err, auth.ErrStepUp), errors.Is(err, auth.ErrSecondFactor),
		errors.Is(err, auth.ErrResetPathRequired), errors.Is(err, auth.ErrLinkProofRequired), errors.Is(err, auth.ErrIdPTrustNotArmed), errors.Is(err, auth.ErrWideningTaintedGrant), errors.Is(err, auth.ErrLeavesUnprotected):
		return http.StatusForbidden
	case errors.Is(err, auth.ErrPolicyInvalid), errors.Is(err, mfa.ErrReopenRefusedProvider), errors.Is(err, auth.ErrFlagRefusedProvider),
		errors.Is(err, auth.ErrInvalidIssuerFamily), errors.Is(err, auth.ErrFlagNeedsDiscovery), errors.Is(err, auth.ErrFlagNeedsJWKS), errors.Is(err, auth.ErrFlagNeedsHTTPS):
		return http.StatusBadRequest
	case errors.Is(err, auth.ErrProviderChanged), errors.Is(err, auth.ErrProviderRebound), errors.Is(err, auth.ErrPolicyConflict), errors.Is(err, auth.ErrCredentialConflict), errors.Is(err, auth.ErrDispatchHeld), errors.Is(err, auth.ErrOAuthRefreshBusy),
		errors.Is(err, auth.ErrCredentialLimit):
		return http.StatusConflict
	case errors.Is(err, auth.ErrCredentialNotDurable):
		return http.StatusServiceUnavailable
	case errors.Is(err, auth.ErrIdempotencyKeyMismatch):
		return http.StatusUnprocessableEntity
	}
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials),
		errors.Is(err, auth.ErrAccountDisabled),
		errors.Is(err, auth.ErrSessionRevoked),
		errors.Is(err, auth.ErrSessionExpired),
		errors.Is(err, auth.ErrSessionNotFound),
		errors.Is(err, auth.ErrResetNotFound),
		errors.Is(err, auth.ErrTokenExpired),
		errors.Is(err, auth.ErrTokenInvalid),
		errors.Is(err, auth.ErrTokenRevoked),
		errors.Is(err, auth.ErrSSOLinkRemoved):
		return http.StatusUnauthorized
	case errors.Is(err, auth.ErrSignupClosed),
		errors.Is(err, auth.ErrInvitationMismatch),
		errors.Is(err, auth.ErrPasswordWeak),
		errors.Is(err, identity.ErrInvalidRole),
		errors.Is(err, identity.ErrReservedEmail),
		errors.Is(err, identity.ErrInvalidEmail),
		errors.Is(err, auth.ErrEmailUnchanged),
		errors.Is(err, auth.ErrEmailChangeLinkInvalid),
		errors.Is(err, identity.ErrErasedStatusReserved):
		return http.StatusBadRequest
	case errors.Is(err, auth.ErrLinkRequiresConsent),
		errors.Is(err, auth.ErrLinkAlreadyOwned):
		// 409 Conflict: an account exists with the same email but we
		// refuse to auto-link the new SSO identity (the UI prompts the
		// user to log in with their password, then link the SSO
		// connection from settings), or the identity is another
		// account's.
		return http.StatusConflict
	case errors.Is(err, auth.ErrInvitationNotFound),
		errors.Is(err, auth.ErrTeamNotFound),
		errors.Is(err, auth.ErrOrgNotFound),
		errors.Is(err, identity.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, identity.ErrEmailAlreadyTaken),
		errors.Is(err, identity.ErrSlugAlreadyTaken),
		errors.Is(err, identity.ErrOrgSlugAlreadyTaken),
		errors.Is(err, identity.ErrRunnerPoolHeld),
		errors.Is(err, identity.ErrUserStatusChanged),
		errors.Is(err, identity.ErrUserEmailChanged),
		errors.Is(err, auth.ErrPasswordRequired),
		errors.Is(err, auth.ErrEmailDeliveryUnavailable),
		errors.Is(err, auth.ErrEmailDeclaredByOperator),
		errors.Is(err, auth.ErrPasswordManaged),
		errors.Is(err, identity.ErrInvitationUsed),
		errors.Is(err, auth.ErrLastOrgOwner):
		return http.StatusConflict
	case errors.Is(err, identity.ErrInvitationExpired),
		errors.Is(err, auth.ErrInvitationCredentialGone):
		return http.StatusGone
	case errors.Is(err, auth.ErrNotAMember),
		errors.Is(err, auth.ErrNotAnOrgMember),
		errors.Is(err, auth.ErrNoTeamInOrg),
		errors.Is(err, auth.ErrPasswordChangeRequired),
		errors.Is(err, auth.ErrSSORestricted),
		errors.Is(err, auth.ErrNotDerivable),
		errors.Is(err, auth.ErrInvitationNeedsEmail):
		// 403: a GitHub login whose teams match no allow-listed org (and the
		// deployment uses GitHub team-gating); a credential that may never
		// mint what the route mints (a personal access token at a switch); an
		// invitation a personal access token asked for on an instance with no
		// mailer, which could deliver it nowhere.
		return http.StatusForbidden
	case errors.Is(err, auth.ErrGrantRefused):
		return http.StatusUnprocessableEntity
	case errors.Is(err, auth.ErrPasswordHashingBusy):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// derivationError answers a refusal of auth.Service.CheckDerivation: 403 for
// a credential that may never mint what the route mints, 401 for a revoked
// session or a disabled or pending account, and a read that failed through
// identityFailure.
func (s *Server) derivationError(w http.ResponseWriter, r *http.Request, err error) {
	s.authError(w, r, err)
}

// credentialChangeError answers a failed password change, reset confirm or
// forced rotation. ErrPasswordChangedSignIn — the new password IS committed,
// the new session could not be opened — answers 409
// `password_changed_sign_in` with its own message and clears the cookies of
// the session the change ended, so the client sends its user to sign in
// with the new password instead of retrying into "invalid credentials"; the
// cause is logged. Everything else goes through authError, which answers
// ErrCredentialChangeBusy 409 `credential_change_busy`.
func (s *Server) credentialChangeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrPasswordChangedSignIn):
		if s.logger != nil {
			s.logger.Error("auth: %s %s: %v", r.Method, r.URL.Path, err)
		}
		s.clearAuthCookies(w)
		s.httpErrorCode(w, r, http.StatusConflict, "password_changed_sign_in", "%s", auth.ErrPasswordChangedSignIn.Error())
	default:
		s.authError(w, r, err)
	}
}

// restrictedSessionResponse is a restricted_session refusal. Scope "account"
// says the account level refused an act on the account: the session may still
// stand in its team, and a client keeps the workspace it shows.
type restrictedSessionResponse struct {
	ErrorCode string `json:"error_code"`
	Error     string `json:"error"`
	Scope     string `json:"scope,omitempty"`
	ActID     string `json:"act_id,omitempty"`
}

func (s *Server) restrictedSession(w http.ResponseWriter, r *http.Request, account bool) {
	body := restrictedSessionResponse{ErrorCode: "restricted_session", Error: auth.ErrRestricted.Error(), ActID: auth.ActID(r.Context())}
	if account {
		body.Scope = string(mfa.ScopeAccount)
	}
	s.reflectAllowedOrigin(w, r)
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, http.StatusForbidden, body)
}

func (s *Server) credentialError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if id := auth.ActID(r.Context()); id != "" {
		s.reflectAllowedOrigin(w, r)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, status, map[string]any{"error": message, "error_code": code, "act_id": id})
		return
	}
	s.httpErrorCode(w, r, status, code, "%s", message)
}
