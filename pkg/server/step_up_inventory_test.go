package server

import (
	_ "embed"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// Independently reviewed operation inventory. The mounted surface and the
// OpenAPI/unpublished split are reconciled by the same mux walk in
// TestEveryMountedAPIRouteIsInventoriedAndPublishedOrNamed.
//
//go:embed testdata/step_up_routes.txt
var stepUpRoutes string

func stepUpClasses(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	var class string
	for _, line := range strings.Split(stepUpRoutes, "\n") {
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			class = line[1 : len(line)-1]
		default:
			if class == "" || out[line] != "" {
				t.Fatalf("missing or duplicate classification for %s", line)
			}
			out[line] = class
		}
	}
	return out
}

// Compare exactly what the first pass sees. A category on a conditional
// route describes the gated arm. The final authority, including dispatch
// and the link delta of global sign-out, is selected after decoding.
func validStepUpRoute(r RouteInfo, class string, p requestPolicy) bool {
	if p.limit <= 0 {
		return false
	}
	key := r.Method + " " + r.Pattern
	stream := key == "POST /api/teams/{id}/bot-sources/{slug}/import" || key == "POST /api/runs/uploads" ||
		key == "POST /api/v1/bots/upload" || key == "POST /api/memory/import"
	if p.streaming != stream || isPublicMarketplaceRead(r.Method, r.Pattern) != (class == "catalogue") {
		return false
	}
	// Recorder metadata is only the first landing. Resource ownership
	// and starter checks inside handlers are tracked separately.
	var landing mfa.ScopeKind
	switch {
	case class == "platform-admin":
		landing = mfa.ScopePlatform
	case r.Pattern == "/api/auth/invitations/accept", r.Pattern == "/api/teams/{id}", strings.HasPrefix(r.Pattern, "/api/teams/{id}/"):
		landing = mfa.ScopeTeam
	case r.Pattern == "/api/orgs/{id}", strings.HasPrefix(r.Pattern, "/api/orgs/{id}/"):
		landing = mfa.ScopeOrg
	case class == "public-account", r.Pattern == "/api/auth/me", strings.HasPrefix(r.Pattern, "/api/me/"):
		landing = mfa.ScopeAccount
	}
	if p.landing != landing {
		return false
	}
	if class == "read" {
		// An ordinary authenticated read: no state, no public path, named
		// explicitly in the table so a GET added through any registration
		// style (helper, factory, handler variable or registration alias) is
		// a missing row until reviewed. Its automatic HEAD shares the policy.
		return (r.Method == http.MethodGet || r.Method == http.MethodOptions) && !p.public && !p.write
	}
	if class == "" {
		// No mounted route omits a row: an unlisted GET is refused rather
		// than assumed to be an ordinary read.
		return false
	}
	var category mfa.Category
	public := false
	write := true
	switch class {
	case "pending-state", "opening", "public-info", "webhook", "share", "run-token":
		public = true
	case "public-account":
		public = true
		category = mfa.AccountSecurity
	case "access-only":
		if p.operation != mfa.RevokeAccess {
			return false
		}
	case "step-up":
		if p.operation != mfa.ProveHeldFactor {
			return false
		}
	case "catalogue":
		write = false
	case "platform-admin":
		write = r.Method != http.MethodGet
		if write {
			category = mfa.Platform
		}
	case "conditional-platform":
		category = mfa.Platform
	case "profile-start", "ordinary", "session", "local", "dispatch", "conditional-memory":
		// Dispatch and global-memory overrides select platform authority
		// inside their handlers. The symbol inventory tracks both branches.
	case "account_security", "credentials", "members", "org_settings", "sign_in_config":
		category = mfa.Category(class)
	default:
		return false
	}
	return p.write == write && p.public == public && (!write || p.category == category)
}

func TestStepUpRouteInventory(t *testing.T) {
	classes := stepUpClasses(t)
	seen := map[string]bool{}
	for _, w := range walkedMuxes(t) {
		srv := &Server{mux: w.mux}
		for _, r := range w.mux.MountedRoutes() {
			if !strings.HasPrefix(r.Pattern, "/api/") {
				continue
			}
			key := r.Method + " " + r.Pattern
			seen[key] = true
			p, ok := w.mux.policies[key]
			if !ok || !validStepUpRoute(r, classes[key], p) {
				t.Errorf("route %s incorrect class %s", key, classes[key])
			}
			if r.Method == http.MethodGet {
				// ServeMux automatically dispatches HEAD to GET: an automatic
				// HEAD shares the route's decision, read or write.
				req := httptest.NewRequest(http.MethodHead, probePath(r.Pattern), nil)
				if _, got := w.mux.Handler(req); got != key || srv.requestPolicy(req) != p {
					t.Errorf("route %s missing HEAD policy", key)
				}
			}
		}
	}
	for key := range classes {
		if !seen[key] {
			t.Errorf("missing route %s", key)
		}
	}
}

func TestStepUpRouteInventoryRejectsMissingAuthority(t *testing.T) {
	classes := stepUpClasses(t)
	for _, key := range []string{"POST /api/me/tokens", "PATCH /api/orgs/{id}/settings", "DELETE /api/teams/{id}", "POST /api/teams/{id}/webhooks", "POST /api/auth/invitations/accept"} {
		method, path := splitRoutePattern(key)
		r := RouteInfo{method, path}
		p := admissionPolicy(method, path)
		if !validStepUpRoute(r, classes[key], p) {
			t.Fatalf("route %s missing control", key)
		}
		wrong := p
		wrong.landing = mfa.ScopePlatform
		if validStepUpRoute(r, classes[key], wrong) {
			t.Errorf("route %s accepted a different authority", key)
		}
		p.category = ""
		if validStepUpRoute(r, classes[key], p) {
			t.Errorf("route %s accepted missing category", key)
		}
	}
	r := RouteInfo{"GET", "/api/forge/oauth/callback"}
	p := admissionPolicy(r.Method, r.Pattern)
	p.write = false
	if validStepUpRoute(r, "pending-state", p) {
		t.Error("accepted a callback as a read")
	}
	r = RouteInfo{"POST", "/api/new"}
	if validStepUpRoute(r, "", admissionPolicy(r.Method, r.Pattern)) {
		t.Error("accepted an unclassified write")
	}
	r = RouteInfo{"GET", "/api/new"}
	if validStepUpRoute(r, "", admissionPolicy(r.Method, r.Pattern)) {
		t.Error("accepted an unlisted read")
	}
	if !validStepUpRoute(r, "read", admissionPolicy(r.Method, r.Pattern)) {
		t.Error("refused a declared read")
	}
}
