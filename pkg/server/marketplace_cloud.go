package server

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
)

// marketplaceViewer builds the scope/status visibility context for a
// browse request. In local single-tenant mode it returns the zero value
// (Enforce false → every entry visible to the sole operator); in cloud
// mode it reflects the authenticated principal (or an anonymous enforced
// viewer when no identity is present).
func (s *Server) marketplaceViewer(r *http.Request) marketplace.ViewerContext {
	if s.cfg.Mode != "cloud" {
		return marketplace.ViewerContext{}
	}
	v := marketplace.ViewerContext{Enforce: true}
	if id, ok := auth.FromContext(r.Context()); ok && id.UserID != "" {
		v.Authenticated = true
		v.UserID = id.UserID
		v.IsSuperAdmin = s.mayExercisePlatform(r.Context(), id)
		if id.TeamID != "" {
			v.OrgIDs = []string{id.TeamID}
		}
	}
	return v
}

// marketplaceConfigResponse is the wire body for
// GET /api/v1/marketplace/config — what the studio submit form needs to
// render the scope picker and decide whether submission is available.
type marketplaceConfigResponse struct {
	Mode          string   `json:"mode"`           // "cloud" | "local"
	SubmitEnabled bool     `json:"submit_enabled"` // false when the registry is read-only
	Scopes        []string `json:"scopes"`         // allowed visibility scopes
	DefaultScope  string   `json:"default_scope"`  // pre-selected scope
	Moderated     bool     `json:"moderated"`      // submissions land pending (cloud)
}

// marketplaceAllowedScopes resolves the visibility scopes an operator may
// pick at submit time. Configurable via ITERION_MARKETPLACE_SCOPES
// (comma-separated subset of public,instance,org); defaults to all three
// in cloud mode and just "public" in local mode (scope is moot there).
func (s *Server) marketplaceAllowedScopes() []string {
	if s.cfg.Mode != "cloud" {
		return []string{string(marketplace.ScopePublic)}
	}
	raw := strings.TrimSpace(envOperator("ITERION_MARKETPLACE_SCOPES"))
	if raw == "" {
		return []string{
			string(marketplace.ScopeOrg),
			string(marketplace.ScopeInstance),
			string(marketplace.ScopePublic),
		}
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		switch marketplace.Scope(strings.TrimSpace(p)) {
		case marketplace.ScopePublic, marketplace.ScopeInstance, marketplace.ScopeOrg:
			out = append(out, strings.TrimSpace(p))
		}
	}
	if len(out) == 0 {
		out = []string{string(marketplace.ScopeOrg)}
	}
	return out
}

// marketplaceDefaultScope is the pre-selected submit scope: the first
// allowed scope, overridable via ITERION_MARKETPLACE_DEFAULT_SCOPE.
func (s *Server) marketplaceDefaultScope() string {
	allowed := s.marketplaceAllowedScopes()
	want := strings.TrimSpace(envOperator("ITERION_MARKETPLACE_DEFAULT_SCOPE"))
	for _, a := range allowed {
		if a == want {
			return want
		}
	}
	return allowed[0]
}

// resolveSubmitScope validates a requested scope against the allowed
// set, falling back to the configured default when empty or invalid.
func (s *Server) resolveSubmitScope(want string) string {
	want = strings.TrimSpace(want)
	for _, a := range s.marketplaceAllowedScopes() {
		if a == want {
			return want
		}
	}
	return s.marketplaceDefaultScope()
}

// handleMarketplaceConfig answers GET /api/v1/marketplace/config.
func (s *Server) handleMarketplaceConfig(w http.ResponseWriter, r *http.Request) {
	if !s.requireMarketplace(w, r) {
		return
	}
	mode := "local"
	if s.cfg.Mode == "cloud" {
		mode = "cloud"
	}
	s.writeJSONFor(w, r, marketplaceConfigResponse{
		Mode:          mode,
		SubmitEnabled: true,
		Scopes:        s.marketplaceAllowedScopes(),
		DefaultScope:  s.marketplaceDefaultScope(),
		Moderated:     s.cfg.Mode == "cloud",
	})
}

// marketplaceModerateGate authorizes a moderation action on entry by the
// request's principal: org-scoped entries are moderated by that org's
// admins, instance/public entries by a platform super-admin (platformAuthority:
// the claim re-derived at the identity). Returns the identity on success, or
// writes the error response and returns ok=false.
func (s *Server) marketplaceModerateGate(w http.ResponseWriter, r *http.Request, entry *marketplace.Entry) (auth.Identity, bool) {
	id, ok := auth.FromContext(r.Context())
	if !ok || id.UserID == "" {
		s.httpErrorFor(w, r, http.StatusUnauthorized, "authentication required")
		return auth.Identity{}, false
	}
	switch marketplace.EffectiveScope(*entry) {
	case marketplace.ScopeOrg:
		if !s.canManageTeam(r.Context(), id, entry.OrgID) {
			s.httpErrorFor(w, r, http.StatusForbidden, "org admin required")
			return auth.Identity{}, false
		}
	default: // public / instance
		if !s.platformAuthority(w, r) {
			return auth.Identity{}, false
		}
	}
	return id, true
}

func (s *Server) marketplaceTeamAdmin(r *http.Request, id auth.Identity) bool {
	if s.cfg.DisableAuth {
		return id.Role.AtLeast(identity.RoleAdmin)
	}
	return id.TeamID != "" && s.canManageTeam(r.Context(), id, id.TeamID)
}

// handleMarketplaceModerationList answers
// GET /api/v1/marketplace/moderation — the pending queue scoped to the
// principal (super-admin sees all; an org admin sees only their org's).
func (s *Server) handleMarketplaceModerationList(w http.ResponseWriter, r *http.Request) {
	if !s.requireMarketplace(w, r) {
		return
	}
	if s.cfg.Mode != "cloud" {
		s.httpErrorFor(w, r, http.StatusNotFound, "marketplace: moderation is cloud-only")
		return
	}
	id, ok := auth.FromContext(r.Context())
	if !ok || id.UserID == "" {
		s.httpErrorFor(w, r, http.StatusUnauthorized, "authentication required")
		return
	}
	platform, err := s.platformBranch(r.Context(), id)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	if !platform && !s.marketplaceTeamAdmin(r, id) {
		s.httpErrorFor(w, r, http.StatusForbidden, "admin required")
		return
	}
	q := marketplace.ModerationQuery{Statuses: []marketplace.Status{marketplace.StatusPending}}
	if platform {
		q.All = true
	} else {
		q.OrgIDs = []string{id.TeamID}
	}
	entries, err := s.marketplace.ListForModeration(r.Context(), q)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "marketplace: moderation list: %v", err)
		return
	}
	if entries == nil {
		entries = []marketplace.Entry{}
	}
	// Moderators read entries whole (no ForViewer): the queue needs the
	// submitter and the review trail to decide.
	s.writeJSONFor(w, r, map[string]any{"bots": entries})
}

// marketplaceRejectRequest is the body for the reject endpoint.
type marketplaceRejectRequest struct {
	Reason string `json:"reason,omitempty"`
}

// handleMarketplaceApprove answers
// POST /api/v1/marketplace/moderation/{slug}/approve.
func (s *Server) handleMarketplaceApprove(w http.ResponseWriter, r *http.Request) {
	s.marketplaceModerate(w, r, marketplace.StatusApproved, "")
}

// handleMarketplaceReject answers
// POST /api/v1/marketplace/moderation/{slug}/reject (with an optional
// reason surfaced to the submitter).
func (s *Server) handleMarketplaceReject(w http.ResponseWriter, r *http.Request) {
	var req marketplaceRejectRequest
	_ = readJSON(r, &req) // reason is optional; ignore decode errors
	s.marketplaceModerate(w, r, marketplace.StatusRejected, strings.TrimSpace(req.Reason))
}

// marketplaceModerate is the shared approve/reject tail: resolve the
// entry, authorize by scope, transition the status, and audit.
func (s *Server) marketplaceModerate(w http.ResponseWriter, r *http.Request, next marketplace.Status, reason string) {
	if !s.requireMarketplace(w, r) {
		return
	}
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.cfg.Mode != "cloud" {
		s.httpErrorFor(w, r, http.StatusNotFound, "marketplace: moderation is cloud-only")
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "marketplace: slug required")
		return
	}
	entry, ok, err := s.marketplace.Get(r.Context(), slug)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "marketplace: get: %v", err)
		return
	}
	if !ok {
		s.httpErrorFor(w, r, http.StatusNotFound, "marketplace: %q not found", slug)
		return
	}
	id, ok := s.marketplaceModerateGate(w, r, entry)
	if !ok {
		return
	}
	review := marketplace.Review{
		By:     id.UserID,
		At:     time.Now().UTC().Format(time.RFC3339),
		Reason: reason,
	}
	op := mfa.Action{Operation: "marketplace.moderate", Target: slug, Scope: mfa.PlatformScope(), Category: mfa.Platform}
	if marketplace.EffectiveScope(*entry) == marketplace.ScopeOrg {
		op.Scope, op.Grant, op.Category, op.Use = mfa.ScopeForTeam("", entry.OrgID), mfa.Manage, "", mfa.Check
	}
	var refreshed *marketplace.Entry
	err, answered := s.doorMutation(w, r, op, []string{slug, entry.OrgID, string(next)}, func(tx context.Context) error {
		if err := s.matchListing(tx, slug, entry); err != nil {
			return err
		}
		if err := s.marketplace.SetStatus(tx, slug, marketplace.EffectiveStatus(*entry), next, review); err != nil {
			return err
		}
		current, found, err := s.marketplace.Get(tx, slug)
		if err != nil {
			return err
		}
		if !found {
			return errPlatformCAS
		}
		refreshed = current
		return nil
	})
	if answered {
		return
	}
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "marketplace: set status: %v", err)
		return
	}
	action := "marketplace.approved"
	if next == marketplace.StatusRejected {
		action = "marketplace.rejected"
	}
	meta := map[string]any{"slug": slug, "scope": string(marketplace.EffectiveScope(*entry))}
	if marketplace.EffectiveScope(*entry) == marketplace.ScopeOrg {
		s.auditTenant(r, entry.OrgID, action, "marketplace", slug, meta)
	} else {
		s.auditPlatform(r, entry.OrgID, action, "marketplace", slug, meta)
	}
	// The moderator who just decided reads the whole entry, review
	// trail included (no ForViewer).
	s.writeJSONFor(w, r, refreshed)
}

// matchListing holds the listing seen by the reviewer through the decision.
// An unrelated install counter increment does not change the submission.
func (s *Server) matchListing(ctx context.Context, slug string, before *marketplace.Entry) error {
	current, found, err := s.marketplace.Get(ctx, slug)
	if err != nil {
		return err
	}
	if !found {
		if before == nil {
			return nil
		}
		return errPlatformCAS
	}
	if before == nil {
		return errPlatformCAS
	}
	expected := *before
	expected.Installs = current.Installs
	if !reflect.DeepEqual(expected, *current) {
		return errPlatformCAS
	}
	return nil
}
