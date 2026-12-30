package server

import (
	"maps"

	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
)

// llmGatewaySchemas types the administration of the LLM gateway (ADR-196).
func llmGatewaySchemas() map[string]routeOp {
	const (
		amounts  = " Amounts are whole micro-euros before tax."
		platform = "A super-admin, or an administrator of the LLM gateway for the whole platform."
		org      = "An administrator of the organization, or of the LLM gateway for it."
		team     = "An administrator of the team or of its organization, or of the LLM gateway for it."
	)
	errors := map[int]string{
		400: "gateway_invalid: no retry makes the request right",
		401: "Authentication required",
		403: "gateway_admin_required: the caller does not decide at this level; gateway_member_keys_off: the team does not let its members issue keys; step_up_required (the stepUpResponse shape): a further proof is needed",
		404: "gateway_not_configured, or not_found: what belongs to another organization or team does not exist for the caller",
		409: "gateway_conflict: it changed since the revision the request carries. gateway_window_over, gateway_not_active, gateway_not_open, gateway_member_closed, gateway_key_revoked: see error_code",
		503: "llm_gateway_unavailable: the gateway's database did not answer, and a write may have been made",
	}
	after := []queryParam{{name: "after", description: "The next of the page before; absent for the first.", schemaType: "string"}}
	out := map[string]routeOp{
		"GET /api/gateway": {response: gatewayadmin.GatewayPlatformView{}, errors: errors, query: after,
			description: platform + " The budget of the whole platform, and the organizations that have one, a page at a time." + amounts},
		"DELETE /api/gateway": {responseStatus: 204, errors: errors, query: []queryParam{{name: "lost", description: "true when the gateway's database is gone: nothing is checked.", schemaType: "boolean"}},
			description: "Super-admin only. Forgets that this iterion has a gateway, so that accesses end without it; no server may be told where it is any more. 409 gateway_open unless the whole gateway is paused. ?lost=true says that its database is gone, and checks nothing."},
		"GET /api/orgs/{id}/gateway": {response: gatewayadmin.GatewayOrgView{}, errors: errors,
			description: org + " What the organization and each of its teams may still spend." + amounts},
		"GET /api/teams/{id}/gateway": {response: gatewayadmin.GatewayTeamView{}, errors: errors,
			description: team + " What the team and each of its members may still spend." + amounts},
		"PUT /api/teams/{id}/gateway/member-keys": {request: gatewayadmin.GatewayMemberKeysRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
			description: team + " Whether the members may issue keys of their own."},
		"POST /api/teams/{id}/gateway/members/{user_id}/reopen": {request: gatewayadmin.GatewayRevRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
			description: team + " Opens again the access of a member who left the team and came back."},
		"GET /api/teams/{id}/gateway/keys": {response: gatewayadmin.GatewayKeysView{}, errors: errors, query: after,
			description: team + " The team's keys, a page at a time, never their secrets."},
		"POST /api/teams/{id}/gateway/keys": {request: gatewayadmin.GatewayCreateKeyRequest{}, response: gatewayadmin.GatewayIssuedView{}, errors: errors,
			description: team + " A member issues one for themselves if the team lets them. The secret is in this answer alone. From a session only: a personal access token issues no key."},
		"PATCH /api/teams/{id}/gateway/keys/{key_id}": {request: gatewayadmin.GatewayEditKeyRequest{}, response: gatewayadmin.GatewayKeyView{}, errors: errors,
			description: team + " Names a key and says when it ends."},
		"DELETE /api/teams/{id}/gateway/keys/{key_id}": {response: gatewayadmin.GatewayKeyView{}, errors: errors,
			description: team + " Or the member the key was issued to. Revokes it for good."},
		"POST /api/teams/{id}/gateway/keys/{key_id}/rotate": {request: gatewayadmin.GatewayRotateKeyRequest{}, response: gatewayadmin.GatewayIssuedView{}, errors: errors,
			description: team + " Or the member the key was issued to. Gives it another secret, in this answer alone. From a session only."},
		"POST /api/teams/{id}/gateway/keys/{key_id}/end-overlap": {request: gatewayadmin.GatewayRevRequest{}, response: gatewayadmin.GatewayKeyView{}, errors: errors,
			description: team + " Or the member the key was issued to. Stops the secret that a rotation replaced."},
		"GET /api/me/gateway": {response: gatewayadmin.GatewayMyView{}, errors: errors,
			description: "What the caller may still spend in each of their teams the gateway is open to, or in ?team_id= alone, and their own keys, a page at a time." + amounts},
	}
	for base, who := range map[string]string{
		"/api/gateway":                              platform,
		"/api/gateway/orgs/{id}":                    platform,
		"/api/orgs/{id}/gateway/teams/{team_id}":    org,
		"/api/teams/{id}/gateway/members/{user_id}": team,
		"/api/teams/{id}/gateway/keys/{key_id}":     team,
	} {
		maps.Copy(out, map[string]routeOp{
			"PUT " + base + "/limits": {request: gatewayadmin.GatewayLimitsRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
				description: who + " Replaces the limits and the models of the budget, and opens it if nobody did." + amounts},
			"PUT " + base + "/pause": {request: gatewayadmin.GatewayPauseRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
				description: who + " Refuses every call of the budget, or lets them leave again."},
			"PUT " + base + "/top-up": {request: gatewayadmin.GatewayTopUpRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
				description: who + " Sets what the budget may spend on top of its limit in one window, the one the caller saw." + amounts},
		})
	}
	for _, method := range []string{"PUT", "DELETE"} {
		out[method+" /api/admin/users/{id}/gateway-admin"] = routeOp{responseStatus: 204, credentialAct: true, query: []queryParam{{name: "org_id", description: "The organization the role is for; absent for the whole platform.", schemaType: "string"}},
			description: "Super-admin only, from a session. Gives or takes the role that administers the LLM gateway, and nothing else: over the organization ?org_id=, which the account must be a member of, or over the whole platform."}
	}
	return out
}
