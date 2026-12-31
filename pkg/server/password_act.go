package server

import (
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

// An idempotent retry attests the write, never another login. A pending
// second factor has its own audit record, distinct from a failed login.
func (s *Server) passwordActAnswer(w http.ResponseWriter, r *http.Request, res auth.LoginResult, err error, event string) bool {
	if res.Replayed && err == nil {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{"done": true, "act_id": auth.ActID(r.Context())})
		return true
	}
	var challenge *auth.ChallengeError
	if !errors.As(err, &challenge) {
		return false
	}
	if event != "" {
		s.auditPlatform(r, "", event, "user", res.User.ID, nil)
	}
	s.credentialChangeError(w, r, err)
	return true
}
