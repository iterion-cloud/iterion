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
		409: "gateway_conflict: it changed since the revision the request carries. gateway_window_over, gateway_not_active, gateway_not_open, gateway_member_closed, gateway_key_revoked, gateway_key_disabled, gateway_model_on, gateway_model_narrower, gateway_model_not_ready, gateway_certifying, gateway_certification_dearer: see error_code",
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
		"PUT /api/teams/{id}/gateway/member-limits": {request: gatewayadmin.GatewayMemberLimitsRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
			description: team + " The limits a new member of the team starts with. Those who have a budget keep theirs."},
		"POST /api/teams/{id}/gateway/members/{user_id}/reopen": {request: gatewayadmin.GatewayRevRequest{}, response: gatewayadmin.GatewayBudgetView{}, errors: errors,
			description: team + " Opens again the access of a member who left the team and came back."},
		"GET /api/teams/{id}/gateway/keys": {response: gatewayadmin.GatewayKeysView{}, errors: errors, query: after,
			description: team + " The team's keys, a page at a time, never their secrets."},
		"POST /api/teams/{id}/gateway/keys/provision": {request: GatewayProvisionRequest{}, response: GatewayProvisionResult{}, errors: errors,
			description: "An administrator of both the gateway and the team provisions a bot key directly into the team vault for one repository and model. Requires a dedicated gateway provisioning token or session. Returns IDs only."},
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
		"GET /api/me/gateway": {response: gatewayadmin.GatewayMyView{}, errors: errors, query: append([]queryParam{{name: "team_id", description: "This team alone; the one of after, for its next page.", schemaType: "string"}}, after...),
			description: "What the caller may still spend in each of their teams the gateway is open to, or in ?team_id= alone, and their own keys, a page at a time." + amounts},
	}
	days := []queryParam{
		{name: "from", description: "The first day, such as 2026-12-01, in the time zone of the budgets. Without from and to, this month.", schemaType: "string"},
		{name: "to", description: "The last day, included: 366 days at most.", schemaType: "string"},
		{name: "by", description: "What tells the lines apart, separated by commas: day, org, team, member, key, model, provider. Without it, the total alone.", schemaType: "string"},
		{name: "format", description: "json, or csv: a file of 50,000 lines at most.", schemaType: "string"},
	}
	const counted = " What was used, by day: the calls that ended by counted_at, told apart by ?by=, the 1,000 dearest lines, and the total of all of them. The budgets do not read it." + amounts
	maps.Copy(out, map[string]routeOp{
		"GET /api/gateway/usage": {response: gatewayadmin.GatewayUsageView{}, errors: errors, query: days,
			description: platform + counted + " It also has the certifications, which no budget counts."},
		"GET /api/orgs/{id}/gateway/usage": {response: gatewayadmin.GatewayUsageView{}, errors: errors, query: days,
			description: org + counted + " A token that is bound to a team reads this team's part, and team_id says so."},
		"GET /api/teams/{id}/gateway/usage": {response: gatewayadmin.GatewayUsageView{}, errors: errors, query: days,
			description: team + counted + " What the team used in another organization, before it moved, is that one's to read."},
		"GET /api/me/gateway/usage": {response: gatewayadmin.GatewayUsageView{}, errors: errors, query: append([]queryParam{{name: "team_id", description: "One of the caller's teams, required.", schemaType: "string"}}, days...),
			description: "What the caller used in one of their teams, with their own keys." + counted},
	})
	const (
		shelf  = " Answers with the whole catalog as it is then."
		prices = " Prices are whole micro-euros before tax per million tokens."
	)
	maps.Copy(out, map[string]routeOp{
		"GET /api/gateway/catalog": {response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " The providers, never their keys, the public models, what each lacks to serve, and the exchange rate." + prices},
		"PUT /api/gateway/rate": {request: gatewayadmin.GatewayRateRequest{}, response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " How many millionths of a dollar one euro buys, for the prices iterion is told of." + shelf},
		"PUT /api/gateway/providers": {request: gatewayadmin.GatewayProviderRequest{}, response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " Creates or replaces a provider. Its key is kept unless the request has one, and is given again with another address." + shelf},
		"PUT /api/gateway/models": {request: gatewayadmin.GatewayModelRequest{}, response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " Creates a public model, off, or replaces it. 409 gateway_model_on: only the prices of a model that is on change. 409 gateway_model_narrower: a name that served offers less only with force." + prices + shelf},
		"PUT /api/gateway/models/enabled": {request: gatewayadmin.GatewayModelSwitchRequest{}, response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " Turns a model on or off. 409 gateway_model_not_ready names what it lacks." + shelf},
		"POST /api/gateway/models/certify": {request: gatewayadmin.GatewayCertifyRequest{}, response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " Starts some 500 calls to the provider, which prove that the model keeps its bounds, are billed by the provider and count in no budget of the gateway. It goes on after the answer: GET /api/gateway/catalog says how far it is. 409 gateway_certification_dearer: it may cost more than most, and nothing was sent." + shelf},
		"POST /api/gateway/models/unsuspend": {request: gatewayadmin.GatewayUnsuspendRequest{}, response: gatewayadmin.GatewayCatalogView{}, errors: errors,
			description: platform + " Puts back in service a model that used more than was held for a call. The request carries the suspended_by and suspended_times that were read. 409 gateway_conflict: another call used too much since." + shelf},
	})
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
