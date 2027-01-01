package mfagate

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
	"github.com/iterion-cloud/iterion/internal/routescan"
)

// Landing is a property of the registered operation, not of any team
// mentioned for attribution. Changes to a handler's tenant reads must be
// reviewed alongside these decisions, even if the registration is intact.
func meLanding(method, path string) string {
	switch path {
	case "/api/me/api-keys", "/api/me/secrets":
		return "selected-team"
	case "/api/me/api-keys/{key_id}", "/api/me/secrets/{secret_id}":
		if method == "DELETE" && strings.Contains(path, "/secrets/") {
			return "owner-or-retry-team"
		}
		return "owner-team"
	case "/api/me/mfa/step-up/verify", "/api/me/mfa/step-up/email-otp":
		return "starter"
	case "/api/me/pool/entries/{pledge}":
		return "pledge-org"
	case "/api/me/pool":
		return "pledge-org"
	case "/api/me/pool/{source}/{ref}":
		if method == "PUT" || method == "DELETE" {
			return "pledge-org"
		}
	case "/api/me/agora/devices":
		if method == "POST" {
			return "requested-org"
		}
	case "/api/me/tokens", "/api/me/gateway-provision-tokens":
		if method == "POST" {
			return "pin-or-platform"
		}
	case "/api/me/tokens/{token_id}/enable", "/api/me/tokens/{token_id}/regenerate":
		return "pin-or-platform"
	case "/api/me/password", "/api/me/sessions/revoke-all", "/api/me/tokens/{token_id}", "/api/me/tokens/{token_id}/disable", "/api/me/tokens/{token_id}/purge", "/api/me/agora/devices/{device_id}", "/api/me/oauth/{kind}/credentials", "/api/me/oauth/{kind}/authorize/complete":
		return "account-audit"
	}
	return "account"
}

func scopeReads(p *modtypes.Package, r refs) {
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.SelectorExpr:
				sel := p.Info.Selections[e]
				if sel != nil && sel.Kind() == types.FieldVal && typeName(sel.Recv()) == auth+".Identity" {
					switch e.Sel.Name {
					case "OrgID", "TeamID", "OrgRole", "Role":
						r.add("landing", from, e.Sel.Name)
					}
				}
			case *ast.CallExpr:
				fn := callee(p.Info, e.Fun)
				if fn == nil {
					return true
				}
				name := symbol(fn)
				switch name {
				case "net/http.Request.PathValue", "net/url.Values.Get", "net/http.Header.Get":
					if len(e.Args) != 1 {
						return true
					}
					v := p.Info.Types[e.Args[0]].Value
					if v == nil || v.Kind() != constant.String {
						return true
					}
					switch key := constant.StringVal(v); key {
					case "org_id", "team_id", "X-Iterion-Team", "tenant", "team", "org":
						r.add("landing", from, name+"."+key)
					}
				case "pkg/store.TenantFromContext", api + "requestTenantID", api + "requestTeamID", "pkg/store.WithTenant":
					r.add("landing", from, name)
				}
			}
			return true
		})
	})
}

// The independent scanner also accounts for the two raw dispatcher
// subtrees mounted through the underlying HTTP registrar.
func served(t *testing.T, m *modtypes.Module, r refs) {
	t.Helper()
	known := map[string]bool{}
	for name := range r {
		if strings.HasPrefix(name, "route ") {
			split := strings.LastIndexByte(name, ' ')
			known[name[len("route "):split]] = true
		}
	}
	for _, route := range routescan.ServedRouteTable(t, m.Root) {
		if !strings.HasPrefix(route.Pattern, "/api/") {
			continue
		}
		key := strings.TrimSpace(route.Method + " " + route.Pattern)
		if known[key] && !strings.HasPrefix(route.Pattern, "/api/me/") {
			continue
		}
		klass := "dispatcher"
		if !known[key] && !strings.HasPrefix(route.Pattern, "/api/v1/native/") && !strings.HasPrefix(route.Pattern, "/api/v1/dispatcher/") {
			t.Errorf("unresolved route %s", key)
		}
		if strings.HasPrefix(route.Pattern, "/api/me/") {
			klass = meLanding(route.Method, route.Pattern)
		}
		r.add("served", key, klass)
	}
}
