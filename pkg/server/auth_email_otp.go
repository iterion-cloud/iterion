package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// emailOTPRequest names the challenge whose mailbox receives a code. The
// ticket is the credential, as for /api/auth/mfa/verify.
type emailOTPRequest struct {
	Ticket string `json:"ticket"`
}

// handleSendEmailOTP mails a code for a sign-in challenge that offers the
// mailbox (POST /api/auth/mfa/email-otp, public).
func (s *Server) handleSendEmailOTP(w http.ResponseWriter, r *http.Request) {
	s.sendEmailOTP(w, r, nil)
}

// handleSendStepUpEmailOTP mails a code for the caller's requirement
// step-up (POST /api/me/mfa/step-up/email-otp). The service refuses any
// caller but an interactive session's access token.
func (s *Server) handleSendStepUpEmailOTP(w http.ResponseWriter, r *http.Request) {
	actor, _ := auth.FromContext(r.Context())
	s.sendEmailOTP(w, r, &actor)
}

func (s *Server) sendEmailOTP(w http.ResponseWriter, r *http.Request, actor *auth.Identity) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSafeOrigin(w, r) {
		return
	}
	var form emailOTPRequest
	if !decodeJSON(w, r, &form) {
		return
	}
	if form.Ticket == "" {
		httpError(w, http.StatusBadRequest, "ticket required")
		return
	}
	// The route's bucket keys on the client; this one on the ticket, so a
	// ticket asked from many networks shares one budget.
	if id := mfa.ChallengeID(form.Ticket); id != "" && s.authLimiter != nil {
		if ok, retry, _ := s.rateLimit("mfa-mail", "mfa-mail:ticket:"+id, loginRouteBucket); !ok {
			w.Header().Set("Retry-After", ceilSeconds(retry))
			s.credentialError(w, r, http.StatusTooManyRequests, "email_otp_throttled", "Too many codes requested for this challenge")
			return
		}
	}
	var sent auth.EmailOTPSent
	var err error
	if actor != nil {
		sent, err = s.authSvc.SendStepUpEmailOTP(r.Context(), *actor, form.Ticket)
	} else {
		sent, err = s.authSvc.SendEmailOTP(r.Context(), form.Ticket)
	}
	if err != nil {
		s.emailOTPFailure(w, r, err)
		return
	}
	writeJSONStatus(w, http.StatusAccepted, sent)
}

// emailOTPFailure answers a refused send: 429 past a limit with the wait
// in Retry-After, 429 without one once the challenge mailed its last code
// (no wait makes it mail another), 410 for a challenge that is gone, no
// longer names the account's mailbox, or belongs to an account whose
// sessions were revoked, that was disabled or erased, or that must change
// its password since, 403 where the challenge never offered the mailbox,
// 503 when the committed send's mail did not leave.
func (s *Server) emailOTPFailure(w http.ResponseWriter, r *http.Request, err error) {
	var throttle *mfa.MailThrottle
	switch {
	case errors.As(err, &throttle):
		w.Header().Set("Retry-After", ceilSeconds(throttle.RetryAfter))
		s.credentialError(w, r, http.StatusTooManyRequests, "email_otp_throttled", "Too many codes requested; retry later")
	case errors.Is(err, mfa.ErrMailSendsExhausted):
		s.credentialError(w, r, http.StatusTooManyRequests, "email_otp_sends_exhausted", "This challenge mailed its last code; answer it, or sign in again for more")
	case errors.Is(err, mfa.ErrExpiredChallenge), errors.Is(err, mfa.ErrFactorChanged),
		errors.Is(err, auth.ErrSessionRevoked), errors.Is(err, auth.ErrAccountDisabled):
		s.credentialError(w, r, http.StatusGone, "mfa_challenge_gone", "The challenge is gone: it expired, was used, no longer names this mailbox, or its account's sessions ended")
	case errors.Is(err, mfa.ErrEmailOTPNotOffered):
		s.credentialError(w, r, http.StatusForbidden, "email_otp_not_offered", "This challenge does not offer an emailed code")
	case errors.Is(err, auth.ErrEmailOTPUnavailable):
		s.credentialError(w, r, http.StatusServiceUnavailable, "email_otp_unavailable", "The code could not be emailed; retry later")
	default:
		s.factorFailure(w, r, err)
	}
}

// ceilSeconds rounds a wait up to whole seconds: a client retrying at the
// announced second is never early.
func ceilSeconds(d time.Duration) string {
	secs := int((d + time.Second - 1) / time.Second)
	return strconv.Itoa(max(secs, 1))
}
