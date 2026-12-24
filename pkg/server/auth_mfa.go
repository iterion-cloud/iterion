package server

import (
	"errors"
	"net/http"

	"context"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
)

type ActReceipt struct {
	Done  bool   `json:"done"`
	ActID string `json:"act_id"`
}

type beginFactorResponse struct {
	mfa.Enrollment
	TransportWarning string `json:"transport_warning,omitempty"`
}

type factorResponse struct {
	TransportWarning string `json:"transport_warning,omitempty"`
	Replayed         bool   `json:"replayed"`
	ActReceipt
	Legacy      bool     `json:"legacy,omitempty"`
	Codes       []string `json:"codes,omitempty"`
	Restricted  *bool    `json:"restricted,omitempty"`
	AccessToken string   `json:"access_token,omitempty"`
}

type factorListResponse struct {
	Factors []factorView `json:"factors"`
}

// Code answers a non-link method; a link answer omits it (a non-empty code
// with method link is refused), so the schema does not require it.
type verifyFactorRequest struct {
	Next     string   `json:"next,omitempty"`
	Ticket   string   `json:"ticket"`
	FactorID string   `json:"factor_id"`
	Method   mfa.Kind `json:"method"`
	Code     string   `json:"code,omitempty"`
}

type enrollFactorRequest struct {
	ID     string `json:"id"`
	Ticket string `json:"ticket"`
	Code   string `json:"code"`
}

func (s *Server) factorFailure(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, mfa.ErrExpiredChallenge), errors.Is(err, mfa.ErrBadCode), errors.Is(err, mfa.ErrFactorChanged):
		s.credentialError(w, r, http.StatusUnauthorized, "mfa_invalid", "Invalid or expired proof")
	case errors.Is(err, mfa.ErrRecordsDormant):
		s.credentialError(w, r, http.StatusForbidden, "mfa_not_armed", "Enrollment is not active")
	case errors.Is(err, mfa.ErrAmbiguousCode):
		s.credentialError(w, r, http.StatusConflict, "mfa_ambiguous_code", "Enter a code from the next time step")
	case errors.Is(err, mfa.ErrLastCodeLeavesChallenge):
		s.credentialError(w, r, http.StatusConflict, "mfa_last_code_cannot_continue", "Your last recovery code cannot complete this sign-in; answer with another method")
	default:
		s.authError(w, r, err)
	}
}

func (s *Server) handleVerifyFactor(w http.ResponseWriter, r *http.Request) {
	s.verifyProof(w, r, nil)
}

func (s *Server) handleVerifyStepUp(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.FromContext(r.Context())
	if !ok || actor.Credential != auth.CredentialAccessToken {
		s.authError(w, r, auth.ErrNotDerivable)
		return
	}
	s.verifyProof(w, r, &actor)
}

func (s *Server) stepLinkAvailable(ctx context.Context, provider string, maximumAge time.Duration) (bool, error) {
	c, _, _, err := s.resolveConnector(ctx, provider)
	if err != nil {
		switch {
		case errors.Is(err, oidc.ErrProviderUnavailable):
			return false, err
		case errors.Is(err, oidc.ErrUnknownProvider), errors.Is(err, oidc.ErrProviderDisabled):
			return false, nil
		default:
			return false, err
		}
	}
	_, timed := c.(oidc.FreshConnector)
	return maximumAge == 0 || timed, nil
}

func (s *Server) verifyProof(w http.ResponseWriter, r *http.Request, actor *auth.Identity) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var form verifyFactorRequest
	if !decodeJSON(w, r, &form) {
		return
	}
	if form.Method == mfa.KindLink {
		if form.Ticket == "" || form.FactorID == "" || form.Code != "" {
			httpError(w, http.StatusBadRequest, "a link answer requires only ticket and factor_id")
			return
		}
		var pending oidc.LinkAnswer
		var err error
		if actor != nil {
			pending, err = s.authSvc.BeginStepUpLink(r.Context(), *actor, form.Ticket, form.FactorID)
		} else {
			pending, err = s.authSvc.BeginLinkAnswer(r.Context(), form.Ticket, form.FactorID)
		}
		if err != nil {
			s.factorFailure(w, r, err)
			return
		}
		s.beginOIDCFlow(w, r, pending.Provider, auth.Identity{}, &pending, form.Next)
		return
	}
	if form.Ticket == "" || form.Code == "" {
		httpError(w, http.StatusBadRequest, "ticket and code required")
		return
	}
	var result auth.LoginResult
	var err error
	attempt := loginAttempt{method: "mfa"}
	if actor != nil {
		attempt.account = actor.UserID
		result, err = s.authSvc.VerifyStepUp(r.Context(), *actor, form.Ticket, form.Method, form.FactorID, form.Code, r.UserAgent(), s.clientIP(r))
	} else {
		result, err = s.authSvc.VerifySecondFactor(r.Context(), form.Ticket, form.Method, form.FactorID, form.Code, r.UserAgent(), s.clientIP(r))
	}
	if err != nil {
		if !errors.Is(err, auth.ErrSecondFactor) && !errors.Is(err, auth.ErrStepUp) {
			s.auditLoginFailed(r, attempt, err)
		}
		s.factorFailure(w, r, err)
		return
	}
	if actor != nil {
		// A step-up replaces a live session's proof; it is not a new
		// sign-in and never remembers the device.
		result.StrongProof = false
	}
	if result.Replayed {
		actDone(w, r)
		return
	}
	if actor != nil {
		s.auditPlatform(r, "", "mfa.step_up_completed", "user", actor.UserID, nil)
	} else {
		s.auditLoginSucceeded(r, attempt, result)
		s.markLogin("success")
	}
	s.writeSession(w, r, loginSession(result))
}

type factorView struct {
	ID                      string   `json:"id"`
	Method                  mfa.Kind `json:"method"`
	Algorithm               string   `json:"algorithm"`
	Unusable                bool     `json:"unusable,omitempty"`
	RegenerationRecommended bool     `json:"regeneration_recommended,omitempty"`
}

func (s *Server) handleListFactors(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, _ := auth.FromContext(r.Context())
	rows, renew, err := s.authSvc.FactorDisplay(r.Context(), actor)
	if err != nil {
		s.factorFailure(w, r, err)
		return
	}
	views := make([]factorView, 0, len(rows))
	for _, c := range rows {
		views = append(views, factorView{
			ID: c.ID, Method: c.Method, Algorithm: c.Algorithm, Unusable: c.Unusable,
			RegenerationRecommended: c.Method == mfa.KindRecovery && renew != "" && c.ID == renew,
		})
	}
	s.writeJSONFor(w, r, factorListResponse{Factors: views})
}

func (s *Server) handleBeginTOTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSafeOrigin(w, r) {
		return
	}
	actor, _ := auth.FromContext(r.Context())
	transport := s.factorTransport(r)
	e, err := s.authSvc.BeginTOTP(r.Context(), actor, transport)
	if err != nil {
		s.factorFailure(w, r, err)
		return
	}
	s.auditTenant(r, actor.TeamID, "mfa.enrollment_started", "user", actor.UserID, nil)
	s.writeJSONFor(w, r, beginFactorResponse{Enrollment: e, TransportWarning: s.factorWarning(transport)})
}

func (s *Server) handleFinishTOTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var form enrollFactorRequest
	if !decodeJSON(w, r, &form) {
		return
	}
	actor, _ := auth.FromContext(r.Context())
	result, err := s.authSvc.FinishTOTP(r.Context(), actor, form.ID, form.Ticket, form.Code, s.factorTransport(r), r.UserAgent(), s.clientIP(r))
	s.factorAnswer(w, r, actor, "mfa.enrolled", result, err)
}
func (s *Server) handleRegenerateRecovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSafeOrigin(w, r) {
		return
	}
	actor, _ := auth.FromContext(r.Context())
	result, err := s.authSvc.RegenerateRecovery(r.Context(), actor, s.factorTransport(r))
	s.factorAnswer(w, r, actor, "mfa.recovery_regenerated", result, err)
}
func (s *Server) handleRemoveFactor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSafeOrigin(w, r) {
		return
	}
	actor, _ := auth.FromContext(r.Context())
	result, err := s.authSvc.RemoveFactor(r.Context(), actor, r.PathValue("id"), r.UserAgent(), s.clientIP(r))
	s.factorAnswer(w, r, actor, "mfa.removed", result, err)
}

func (s *Server) factorAnswer(w http.ResponseWriter, r *http.Request, actor auth.Identity, event string, result auth.FactorResult, err error) {
	if err != nil {
		s.factorFailure(w, r, err)
		return
	}
	body := factorResponse{Replayed: result.Replayed, ActReceipt: ActReceipt{Done: true, ActID: auth.ActID(r.Context())}}
	if !result.Replayed {
		s.auditTenant(r, actor.TeamID, event, "user", actor.UserID, nil)
		if result.Downgraded {
			s.auditTenant(r, actor.TeamID, "mfa.totp_legacy", "user", actor.UserID, nil)
			body.Legacy = true
		}
		if len(result.Codes) > 0 {
			body.Codes = result.Codes
			body.TransportWarning = s.factorWarning(s.factorTransport(r))
		}
		if session := result.Session; session != nil {
			s.setAuthCookies(w, session.AccessToken, session.AccessExpires, session.RefreshToken, session.RefreshExpires)
			if !isBrowserClient(r) {
				body.AccessToken = session.AccessToken
			}
			body.Restricted = &session.Restricted
		}
	}
	s.writeJSONFor(w, r, body)
}
