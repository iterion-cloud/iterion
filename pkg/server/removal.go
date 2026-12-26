package server

import (
	"github.com/iterion-cloud/iterion/pkg/auth"
	"net/http"
)

// An ending confirmed only by the primary is distinct from an unknown
// outcome. Return no token, invitation or other first-use material.
func writeLocalRemoval(w http.ResponseWriter, r *http.Request, status int) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, status, map[string]any{"applied": true, "durable": false, "act_id": auth.ActID(r.Context())})
}
