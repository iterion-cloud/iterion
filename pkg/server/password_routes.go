package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

// handlePasswordResetRequest mints + emails a one-shot reset link.
// ALWAYS 200 with the same body — account enumeration through this
// endpoint must be impossible (the service logs the real outcome).
func (s *Server) handlePasswordResetRequest(w http.ResponseWriter, r *http.Request) {
	if s.authSvc == nil {
		httpError(w, http.StatusServiceUnavailable, "auth not configured")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := readJSON(r, &req); err != nil || req.Email == "" {
		httpError(w, http.StatusBadRequest, "email required")
		return
	}
	_ = s.authSvc.RequestPasswordReset(r.Context(), req.Email)
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.AuthPasswordResetsTotal.WithLabelValues("requested").Inc()
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

// passwordResetConfirmReq is the body of POST /api/auth/password/reset/confirm.
type passwordResetConfirmReq struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// changeMyPasswordReq is the body of POST /api/me/password.
type changeMyPasswordReq struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// handlePasswordResetConfirm redeems the emailed token: new password,
// every prior session revoked, fresh login issued.
func (s *Server) handlePasswordResetConfirm(w http.ResponseWriter, r *http.Request) {
	if s.authSvc == nil {
		httpError(w, http.StatusServiceUnavailable, "auth not configured")
		return
	}
	var req passwordResetConfirmReq
	if err := readJSON(r, &req); err != nil || req.Token == "" || req.Password == "" {
		httpError(w, http.StatusBadRequest, "token + password required")
		return
	}
	// The redemption mints a session: a sign-in for the audit log, under
	// the password_reset flow, beside the user.password_reset row below.
	attempt := loginAttempt{method: loginMethodPassword, flow: loginFlowPasswordReset}
	res, err := s.authSvc.ConfirmPasswordReset(r.Context(), req.Token, req.Password, r.UserAgent(), s.clientIP(r))
	if s.passwordActAnswer(w, r, res, err, "user.password_reset") {
		return
	}
	if err != nil {
		// A reset committed without a session (ErrPasswordChangedSignIn)
		// answers its account: both rows name it.
		attempt.account = res.User.ID
		s.auditLoginFailed(r, attempt, err)
		if errors.Is(err, auth.ErrPasswordChangedSignIn) {
			s.auditPlatform(r, "", "user.password_reset", "user", res.User.ID, nil)
		}
		s.credentialChangeError(w, r, err)
		return
	}
	s.auditLoginSucceeded(r, attempt, res)
	s.auditPlatform(r, res.ActiveTeamID, "user.password_reset", "user", res.User.ID, nil)
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.AuthPasswordResetsTotal.WithLabelValues("confirmed").Inc()
	}
	s.writeSession(w, r, loginSession(res))
}

// handleChangeMyPassword is the authenticated self-service rotation.
// Other sessions are revoked; this one continues via the re-issued
// cookies in the response. A personal access token is refused (403,
// refusePATProof, before the proof's limiter): the proof is the current
// password, but the route answers with a SESSION —
// a pinned, non-minting credential must not be upgraded into one that
// mints. The caller signs in and proves the password there.
func (s *Server) handleChangeMyPassword(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var req changeMyPasswordReq
	if err := readJSON(r, &req); err != nil || req.CurrentPassword == "" || req.NewPassword == "" {
		httpError(w, http.StatusBadRequest, "current_password + new_password required")
		return
	}
	// The current password is the sign-in's proof, and the answer is a
	// session: audited as a sign-in under the password_change flow, with
	// the caller's identity as the actor on both outcomes.
	attempt := loginAttempt{method: loginMethodPassword, flow: loginFlowPasswordChange}
	res, err := s.authSvc.ChangePassword(r.Context(), id.UserID, req.CurrentPassword, req.NewPassword, r.UserAgent(), s.clientIP(r))
	if s.passwordActAnswer(w, r, res, err, "user.password_changed") {
		return
	}
	if err != nil {
		s.auditLoginFailed(r, attempt, err)
		if errors.Is(err, auth.ErrPasswordChangedSignIn) {
			// The password IS changed; only the session is missing.
			s.auditTenant(r, id.TeamID, "user.password_changed", "user", id.UserID, nil)
		}
		s.credentialChangeError(w, r, err)
		return
	}
	s.auditLoginSucceeded(r, attempt, res)
	s.auditTenant(r, id.TeamID, "user.password_changed", "user", id.UserID, nil)
	s.writeSession(w, r, loginSession(res))
}

// handleRevokeAllSessions is "sign out everywhere", the account's compromise
// response: every refresh session ends (the account's session generation is
// raised: each is refused at its next refresh, and every access token of the
// account at its next request, where the identity middleware asks its
// standing), and what the sessions minted that outlives them ends too —
// every personal access token of the account, and every SSO link a session
// wrote — the one way to end a credential minted from a session before its
// revocation. auth.Service.EndSessionsAndWhatTheyMinted runs the steps in
// the order an SSO sign-in in flight cannot slip through. The caller's own
// cookies are cleared too. The route runs behind the chokepoint, so a step
// that fails after the raise answers the failure and the caller signs in
// again to present the request again: every step is idempotent.
func (s *Server) handleRevokeAllSessions(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ended, err := s.endSessionsAndWhatTheyMinted(r.Context(), id.UserID)
	if auth.RemovalApplied(err) {
		s.clearAuthCookies(w)
		writeLocalRemoval(w, r, http.StatusOK)
		return
	}
	if err != nil && !ended.Raised {
		s.authError(w, r, err)
		return
	}
	if err != nil {
		// The raise landed (the caller's session is already refused), a step
		// of the pass failed: the caller can no longer retry from this
		// session. The code tells the client to have the user sign in again
		// and repeat the request — every step is idempotent.
		s.httpErrorCode(w, r, http.StatusServiceUnavailable, "signout_cleanup_failed",
			"signed out; cleanup incomplete (%v) — sign in again and repeat sign out everywhere", err)
		return
	}
	s.auditTenant(r, id.TeamID, "user.sessions_revoked", "user", id.UserID, map[string]any{
		"personal_access_tokens_revoked": ended.PATs,
		"sso_links_removed":              ended.SSOLinks,
		"invitations_removed":            ended.Invitations,
		"agora_devices_revoked":          ended.Devices,
	})
	s.clearAuthCookies(w)
	w.WriteHeader(http.StatusNoContent)
}

// endSessionsAndWhatTheyMinted ends every session of userID and what they
// minted that outlives them ("sign out everywhere", an admin disable):
// auth.Service.EndSessionsAndWhatTheyMinted, with the server's personal
// access token store.
func (s *Server) endSessionsAndWhatTheyMinted(ctx context.Context, userID string) (auth.MintedEnd, error) {
	var pats auth.PATRevoker
	if s.pats != nil {
		pats = s.pats
	}
	return s.authSvc.EndSessionsAndWhatTheyMinted(ctx, userID, pats)
}
