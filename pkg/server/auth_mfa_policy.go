package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func (s *Server) registerMFAPolicyRoutes() {
	s.mux.Handle("GET /api/me/mfa/policy", s.requireAuth(http.HandlerFunc(s.handleMyMFAPolicy)))
	s.mux.Handle("GET /api/admin/mfa/policy", s.requireSuperAdmin(http.HandlerFunc(s.handleMFAPolicy)))
	s.mux.Handle("PUT /api/admin/mfa/policy", s.requireSuperAdmin(http.HandlerFunc(s.handleMFAPolicy)))
	s.mux.Handle("GET /api/orgs/{id}/mfa/policy", s.requireAuth(http.HandlerFunc(s.handleMFAPolicy)))
	s.mux.Handle("PUT /api/orgs/{id}/mfa/policy", s.requireAuth(http.HandlerFunc(s.handleMFAPolicy)))
	s.mux.Handle("GET /api/teams/{id}/mfa/policy", s.requireAuth(http.HandlerFunc(s.handleMFAPolicy)))
	s.mux.Handle("PUT /api/teams/{id}/mfa/policy", s.requireAuth(http.HandlerFunc(s.handleMFAPolicy)))
	s.mux.Handle("GET /api/admin/users/{id}/mfa/exemption", s.requireSuperAdmin(http.HandlerFunc(s.handleMFAExemption)))
	s.mux.Handle("PUT /api/admin/users/{id}/mfa/exemption", s.requireSuperAdmin(http.HandlerFunc(s.handleMFAExemption)))
	s.mux.Handle("DELETE /api/admin/users/{id}/mfa/exemption", s.requireSuperAdmin(http.HandlerFunc(s.handleMFAExemption)))
}

func (s *Server) policyActor(w http.ResponseWriter, r *http.Request) (auth.Identity, bool) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := auth.FromContext(r.Context())
	if !ok || id.UserID == "" || s.cfg.DisableAuth || !s.authSvc.RecordsEnabled() {
		httpError(w, http.StatusForbidden, "MFA policy requires an authenticated account")
		return auth.Identity{}, false
	}
	return id, true
}

func (s *Server) handleMyMFAPolicy(w http.ResponseWriter, r *http.Request) {
	id, ok := s.policyActor(w, r)
	if !ok {
		return
	}
	view, err := s.authSvc.MyMFAPolicy(r.Context(), id)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	s.writeJSONFor(w, r, view)
}

// Policy changes replace a level at the revision they name.
func policyJSON(body io.Reader, change any) bool { return strictJSON(body, change, "revision") }

// strictJSON decodes a body that replaces settings. It rejects ambiguous
// edits: a required field absent or null, an unknown field, duplicate keys at
// any depth and the case aliases encoding/json accepts. The outer body
// deadline and byte limit have already been applied.
func strictJSON(body io.Reader, change any, required ...string) bool {
	b, err := io.ReadAll(body)
	if err != nil || !json.Valid(b) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(b, &fields) != nil {
		return false
	}
	for _, name := range required {
		if raw := string(fields[name]); raw == "" || raw == "null" {
			return false
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(change) == nil && uniquePolicyKeys(json.NewDecoder(bytes.NewReader(b)))
}

func uniquePolicyKeys(d *json.Decoder) bool {
	t, err := d.Token()
	if err != nil {
		return false
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || name != strings.ToLower(name) || seen[name] || !uniquePolicyKeys(d) {
				return false
			}
			seen[name] = true
		}
	case json.Delim('['):
		for d.More() {
			if !uniquePolicyKeys(d) {
				return false
			}
		}
	default:
		return true
	}
	_, err = d.Token()
	return err == nil
}

func (s *Server) handleMFAPolicy(w http.ResponseWriter, r *http.Request) {
	id, ok := s.policyActor(w, r)
	if !ok {
		return
	}
	// Reuse the resolved, canonical landing. The service rechecks grants,
	// parents, policy and the exact credential again in the change transaction.
	scope, ok := r.Context().Value(landingKey{}).(mfa.Scope)
	if !ok || scope.Kind != s.requestPolicy(r).landing || !scope.Valid() {
		s.authError(w, r, auth.ErrPolicyInvalid)
		return
	}
	if scope.Kind == mfa.ScopeTeam && id.PinRefusesTeam(scope.TeamID) || scope.OrgID != "" && id.PinRefusesOrg(scope.OrgID) {
		s.authError(w, r, auth.ErrNotDerivable)
		return
	}
	var view mfa.PolicyView
	var err error
	if r.Method == http.MethodPut {
		var change mfa.PolicyChange
		if !policyJSON(r.Body, &change) || change.Policy == nil {
			s.authError(w, r, auth.ErrPolicyInvalid)
			return
		}
		view, err = s.authSvc.PutMFAPolicy(r.Context(), id, scope, change)
		if view.CommittedRevision > 0 {
			audit, target := s.auditPlatform, ""
			switch scope.Kind {
			case mfa.ScopeOrg:
				audit, target = s.auditOrg, scope.OrgID
			case mfa.ScopeTeam:
				audit, target = s.auditTenant, scope.TeamID
			}
			audit(r, target, "mfa.policy_changed", "mfa_policy", scope.PolicyKey(), map[string]any{
				"revision": view.CommittedRevision, "act_id": auth.ActID(r.Context()),
			})
		}
	} else {
		view, err = s.authSvc.GetMFAPolicy(r.Context(), id, scope)
	}
	if err != nil {
		s.authError(w, r, err)
		return
	}
	if view.ReceiptOnly {
		s.writeJSONFor(w, r, map[string]any{"scope": view.Scope, "revision": view.Revision})
		return
	}
	s.writeJSONFor(w, r, view)
}

func (s *Server) handleMFAExemption(w http.ResponseWriter, r *http.Request) {
	id, ok := s.policyActor(w, r)
	if !ok {
		return
	}
	target := r.PathValue("id")
	var view mfa.ExemptionView
	var err error
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		var change mfa.ExemptionChange
		action := "mfa.exemption_granted"
		if r.Method == http.MethodDelete {
			q, queryErr := url.ParseQuery(r.URL.RawQuery)
			revision, parseErr := strconv.ParseInt(q.Get("revision"), 10, 64)
			body, readErr := io.ReadAll(r.Body)
			if queryErr != nil || parseErr != nil || revision < 0 || len(q) != 1 || len(q["revision"]) != 1 || readErr != nil || len(body) != 0 {
				s.authError(w, r, auth.ErrPolicyInvalid)
				return
			}
			change.Revision, change.Revoke = revision, true
			action = "mfa.exemption_revoked"
		} else if !policyJSON(r.Body, &change) {
			s.authError(w, r, auth.ErrPolicyInvalid)
			return
		}
		view, err = s.authSvc.PutMFAExemption(r.Context(), id, target, change)
		if view.CommittedRevision > 0 {
			s.auditPlatform(r, "", action, "user", target, map[string]any{
				"revision": view.CommittedRevision, "act_id": auth.ActID(r.Context()),
			})
		}
	} else {
		view, err = s.authSvc.GetMFAExemption(r.Context(), id, target)
	}
	if err != nil {
		s.authError(w, r, err)
		return
	}
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.writeJSONFor(w, r, view)
}
