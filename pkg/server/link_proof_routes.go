package server

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/deeplink"
)

// linkProofRequest asks for one owed proof: the fields of an entry of
// missing or owed, as the server wrote it.
type linkProofRequest struct {
	Purpose mfa.LinkPurpose `json:"purpose"`
	Target  string          `json:"target"`
	LinkID  string          `json:"link_id"`
	// AsPlatform repeats the entry's: a provider act under the platform's
	// authority.
	AsPlatform bool `json:"as_platform,omitempty"`
	// Next is the path of this app the browser returns to.
	Next string `json:"next,omitempty"`
}

type linkProofsResponse struct {
	Owed []auth.OwedLinkProof `json:"owed"`
}

// linkProofRequired is the refusal of an act that owes flagged links' own
// proofs.
type linkProofRequired struct {
	ErrorCode string               `json:"error_code"`
	Error     string               `json:"error"`
	Missing   []auth.LinkProofNeed `json:"missing"`
}

func (s *Server) handleListLinkProofs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, _ := auth.FromContext(r.Context())
	q := r.URL.Query()
	owed, err := s.authSvc.LinkProofs(r.Context(), actor, auth.LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.LinkPurpose(q.Get("purpose")), Target: q.Get("target")}, AsPlatform: asPlatform(r)})
	if err != nil {
		s.factorFailure(w, r, err)
		return
	}
	s.writeJSONFor(w, r, linkProofsResponse{Owed: owed})
}

// handleBeginLinkProof answers the URL that signs the person in again at
// the owed link's provider. The callback keeps the proof beside the session
// (finishLinkProof).
func (s *Server) handleBeginLinkProof(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var form linkProofRequest
	if !decodeJSON(w, r, &form) {
		return
	}
	actor, _ := auth.FromContext(r.Context())
	ask := auth.LinkProofAsk{For: mfa.LinkProofFor{Purpose: form.Purpose, Target: form.Target}, AsPlatform: form.AsPlatform}
	pending, err := s.authSvc.BeginLinkProof(r.Context(), actor, ask, form.LinkID)
	if err != nil {
		s.factorFailure(w, r, err)
		return
	}
	s.beginOIDCFlow(w, r, pending.Provider, auth.Identity{}, &pending, form.Next)
}

// finishLinkProof keeps the proof its provider returned and sends the
// person back to the act that asked for it, which it never runs.
func (s *Server) finishLinkProof(w http.ResponseWriter, r *http.Request, pending oidc.PendingAuth, started auth.LinkProofStart, ext oidc.ExternalUser, extra url.Values) {
	if err := s.authSvc.FinishLinkProof(r.Context(), *pending.Answer, ext); err != nil {
		if errors.Is(err, auth.ErrMFAUnknown) {
			s.authError(w, r, err)
			return
		}
		if s.logger != nil {
			s.logger.Warn("oidc link proof of user %s via %s refused: %v", started.UserID, pending.Provider, err)
		}
		code := ssoErrStateExpired
		if errors.Is(err, mfa.ErrBadCode) {
			code = ssoErrProofRejected
		}
		redirectCallbackError(w, r, pending, code, extra)
		return
	}
	s.auditPlatform(r, "", "mfa.link_proof_given", "user", started.UserID, map[string]any{"provider": pending.Provider, "purpose": string(started.For.Purpose)})
	done := url.Values{"link_proof": {"done"}}
	if pending.Desktop {
		http.Redirect(w, r, withQuery(pending.DesktopRedirect, done), http.StatusFound)
		return
	}
	http.Redirect(w, r, withQuery(linkProofTarget(pending), done), http.StatusFound)
}

// linkProofTarget is the page a browser's link proof returns to: the one
// that asked, or the account settings.
func linkProofTarget(pending oidc.PendingAuth) string {
	if pending.NextURL != "" {
		return pending.NextURL
	}
	return deeplink.Path("/account")
}

// withQuery adds q to a target the flow's start validated.
func withQuery(target string, q url.Values) string {
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	all := u.Query()
	for k, vs := range q {
		all[k] = vs
	}
	u.RawQuery = all.Encode()
	return u.String()
}
