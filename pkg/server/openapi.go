package server

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
)

// registerOpenAPIRoutes serves the live route inventory as an OpenAPI 3 document
// (GET /api/openapi.json) and as a flat list (GET /api/routes). Both are
// generated from the recordingMux's captured routes, so they are zero-drift by
// construction. The CLI consumes them (`iterion remote openapi` / `routes`) to
// drive the instance without a hand-maintained client.
//
// Auth: both require a session (requireAuth) — the inventory reveals the API
// shape, not data, but there's no reason to expose it anonymously.
func (s *Server) registerOpenAPIRoutes() {
	s.mux.Handle("GET /api/openapi.json", s.requireAuth(http.HandlerFunc(s.handleOpenAPI)))
	s.mux.Handle("GET /api/routes", s.requireAuth(http.HandlerFunc(s.handleRoutes)))
}

func (s *Server) handleRoutes(w http.ResponseWriter, r *http.Request) {
	s.writeJSONFor(w, r, map[string]any{"routes": s.mux.Routes()})
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	s.writeJSONFor(w, r, s.buildOpenAPI())
}

var routePathParamRe = regexp.MustCompile(`\{([^}]+)\}`)

// buildOpenAPI assembles a minimal-but-valid OpenAPI 3.1 document from the
// recorded routes. Paths and methods are exact; path params are derived from
// the `{name}` segments; tags group by the first meaningful path element.
// Request/response schemas are intentionally left open ({}) — this v1 is a
// faithful route inventory; richer schemas are an incremental follow-on.
func (s *Server) buildOpenAPI() map[string]any {
	paths := map[string]any{}
	gen := newSchemaGen()
	schemas := routeSchemas()
	for _, rt := range s.mux.Routes() {
		if !strings.HasPrefix(rt.Pattern, "/api/") {
			continue
		}
		oasPath := toOpenAPIPath(rt.Pattern)
		item, _ := paths[oasPath].(map[string]any)
		if item == nil {
			item = map[string]any{}
			if params := pathParams(rt.Pattern); len(params) > 0 {
				item["parameters"] = params
			}
			paths[oasPath] = item
		}
		methods := methodsFor(rt.Method)
		for _, m := range methods {
			op := map[string]any{
				"operationId": operationID(m, rt.Pattern),
				"tags":        []string{tagFor(rt.Pattern)},
				"summary":     m + " " + rt.Pattern,
			}
			// Enrich from the route→types registry when present; otherwise
			// fall back to an open "default" response.
			if rs, ok := schemas[m+" "+rt.Pattern]; ok {
				// Query parameters are per-OPERATION: the DELETE of a bundle
				// file reads an if-match token the PUT takes in its body, so
				// they cannot ride the path-level list.
				if len(rs.query) > 0 || rs.credentialAct {
					params := make([]any, 0, len(rs.query))
					for _, q := range rs.query {
						params = append(params, map[string]any{
							"name":        q.name,
							"in":          "query",
							"required":    false,
							"description": q.description,
							"schema":      map[string]any{"type": q.schemaType},
						})
					}
					if rs.credentialAct {
						params = append(params, map[string]any{"in": "header", "name": "Idempotency-Key", "required": false,
							"description": "Generate a random 128-bit id before the first attempt. Retry the same act with the same id and body. If omitted the server generates one.",
							"schema":      map[string]any{"type": "string", "pattern": "^[A-Fa-f0-9]{32}$"}})
						if !isPublicPath(rt.Pattern) {
							for _, name := range []string{expectedActorHeader, expectedLineageHeader} {
								params = append(params, map[string]any{"in": "header", "name": name, "required": false,
									"description": "Refuse a write if its authenticated session changed after the caller prepared it (409 session_changed).",
									"schema":      map[string]any{"type": "string"}})
							}
						}
					}
					op["parameters"] = params
				}
				if rs.request != nil {
					op["requestBody"] = map[string]any{
						"required": !rs.requestOptional,
						"content": map[string]any{
							"application/json": map[string]any{"schema": gen.schema(rs.request)},
						},
					}
				}
				if rs.description != "" {
					op["description"] = rs.description
				}
				if rs.response != nil || rs.responseStatus != 0 {
					status := rs.responseStatus
					if status == 0 {
						status = http.StatusOK
					}
					entry := map[string]any{
						"description": http.StatusText(status),
					}
					// A nil response with a status is a bodyless success
					// (204): the entry documents the status, and no content
					// schema pretends a body exists.
					if rs.response != nil {
						schema := gen.schema(rs.response)
						if rs.replayReceipt && status == http.StatusOK {
							choices := []any{schema, gen.schema(ActReceipt{})}
							if rs.linkAnswer {
								choices = append(choices, gen.schema(linkAuthorization{}))
							}
							schema = map[string]any{"oneOf": choices}
						}
						entry["content"] = map[string]any{
							"application/json": map[string]any{"schema": schema},
						}
					}
					responses := map[string]any{
						strconv.Itoa(status): entry,
					}
					// A successful mint returns 201 once. A replay returns only
					// the receipt, with 200 and no one-time material.
					if rs.replayReceipt && status != http.StatusOK {
						responses["200"] = map[string]any{
							"description": "Already committed",
							"content": map[string]any{
								"application/json": map[string]any{"schema": gen.schema(ActReceipt{})},
							},
						}
					}
					op["responses"] = responses
				}
				if len(rs.errors) > 0 || rs.challenge || rs.credentialAct {
					responses, _ := op["responses"].(map[string]any)
					if responses == nil {
						responses = map[string]any{}
					}
					for code, description := range rs.errors {
						responses[strconv.Itoa(code)] = map[string]any{"description": description}
					}
					if rs.credentialAct {
						responses["422"] = map[string]any{"description": "idempotency_key_mismatch"}
						responses["503"] = map[string]any{"description": "credential_not_durable or password_hashing_busy. Retry with the same id and body."}
					}
					if m == "POST" && rt.Pattern == "/api/me/mfa/step-up/verify" {
						responses["503"] = map[string]any{"description": "No confirmed session replacement. Check the current session before starting a fresh challenge."}
						responses["403"] = map[string]any{"description": "A further proof is needed (step_up_required, the stepUpResponse shape) or access was refused",
							"content": map[string]any{"application/json": map[string]any{"schema": gen.schema(stepUpResponse{})}}}
					}
					if rs.challenge {
						refusal := "mfa_required with a challenge, or access refused"
						if rs.signIn {
							refusal = "mfa_required with a challenge; mfa_policy_not_met with no challenge when the sign-in asks a second answer and none can be offered; or access refused"
						}
						responses["403"] = map[string]any{"description": refusal,
							"content": map[string]any{"application/json": map[string]any{"schema": gen.schema(challengeResponse{})}}}
					}
					op["responses"] = responses
				}
			}
			// The credential-derivation chokepoint's refusal statuses: the
			// routes that mint a credential, grant or exercise platform
			// authority, or change or remove one answer the refusals before
			// their handler runs, and the spec carries them (the generator
			// has no other source for error responses).
			if responses := chokepointResponses(m, rt.Pattern); responses != nil {
				resp, _ := op["responses"].(map[string]any)
				if resp == nil {
					resp = map[string]any{}
				}
				for code, r := range responses {
					// The same status can be returned by the handler and the
					// gate. Keep the route's schema (e.g. a password challenge).
					if declared, ok := resp[code].(map[string]any); ok {
						refusal := r.(map[string]any)["description"].(string)
						if text, ok := declared["description"].(string); ok && text != refusal {
							declared["description"] = text + ". " + refusal
						}
						continue
					}
					resp[code] = r
				}
				op["responses"] = resp
			}
			if _, ok := op["responses"]; !ok {
				op["responses"] = map[string]any{"default": map[string]any{"description": "Response"}}
			}
			item[strings.ToLower(m)] = op
		}
	}

	version := appinfo.Version
	if appinfo.Commit != "" {
		version += " (" + appinfo.Commit + ")"
	}
	doc := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "iterion API",
			"version":     version,
			"description": "Auto-generated route inventory for this iterion instance. Routes and methods are exact; request/response schemas are populated for the typed surface (see components) and enriched route-by-route. Note: the /api/v1/native, /api/v1/dispatcher and /api/v1/mcp/{board,runs} sub-trees are served but registered on a separate mux, so they are intentionally not catalogued here.",
		},
		"servers": []any{map[string]any{"url": "/"}},
		"paths":   paths,
	}
	if len(gen.components) > 0 {
		doc["components"] = map[string]any{"schemas": gen.components}
	}
	return doc
}

// toOpenAPIPath maps Go ServeMux wildcards to OpenAPI templating. Go's
// `{name}` and OpenAPI's `{name}` already match; trailing `{name...}` becomes
// `{name}` (OpenAPI has no catch-all syntax). Trailing slashes are kept.
func toOpenAPIPath(pattern string) string {
	return strings.ReplaceAll(pattern, "...}", "}")
}

func pathParams(pattern string) []any {
	var out []any
	seen := map[string]bool{}
	for _, m := range routePathParamRe.FindAllStringSubmatch(pattern, -1) {
		name := strings.TrimSuffix(m[1], "...")
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, map[string]any{
			"name":     name,
			"in":       "path",
			"required": true,
			"schema":   map[string]any{"type": "string"},
		})
	}
	return out
}

// methodsFor returns the concrete HTTP methods to emit for a recorded route.
// A route registered with no method (Go matches any) is documented as GET+POST
// — the two verbs the SPA actually uses against method-less patterns.
func methodsFor(method string) []string {
	if method == "" {
		return []string{"GET", "POST"}
	}
	return []string{method}
}

// tagFor groups operations under a human bucket: the first path element after
// /api (and after a /v1 version prefix), e.g. /api/orgs/{id} → "orgs",
// /api/v1/triggers → "triggers".
func tagFor(pattern string) string {
	parts := strings.Split(strings.Trim(pattern, "/"), "/")
	// parts[0] == "api"
	i := 1
	if i < len(parts) && (parts[i] == "v1" || parts[i] == "v2") {
		i++
	}
	if i < len(parts) && parts[i] != "" {
		return parts[i]
	}
	return "api"
}

// operationID builds a stable, unique-ish id: method + path elements, with
// `{p}` params rendered as `By<Param>`. e.g. GET /api/orgs/{id} → getOrgsById.
func operationID(method, pattern string) string {
	parts := strings.Split(strings.Trim(pattern, "/"), "/")
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	for _, p := range parts {
		if p == "" || p == "api" {
			continue
		}
		if strings.HasPrefix(p, "{") {
			name := strings.Trim(p, "{}")
			name = strings.TrimSuffix(name, "...")
			b.WriteString("By")
			b.WriteString(title(name))
			continue
		}
		b.WriteString(title(p))
	}
	return b.String()
}

func title(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, "-", " ")
	var b strings.Builder
	for _, w := range strings.Fields(s) {
		b.WriteString(strings.ToUpper(w[:1]))
		b.WriteString(w[1:])
	}
	return b.String()
}

// chokepointRefusalDescriptions are the shared refusal bodies: what the
// credential-derivation chokepoint (auth.Service.CheckDerivation, and the
// super-admin re-derivation at the identity) refuses, per status.
var chokepointRefusalDescriptions = map[int]string{
	http.StatusUnauthorized:       "The credential presented is refused: the access token's session is revoked (signed out everywhere, refresh reuse, a password change), the account is disabled or pending a password change, the token is expired, or a personal access token's row is revoked, expired or gone.",
	http.StatusForbidden:          "The credential presented may not do this: a personal access token asked for a credential of its own account (a switch, a token, an SSO link, a password) or for a team token that would outlive it (a webhook, share-link or invitation token), or asked to re-aim which stored credential a team lane presents or where it sends it (a webhook's or trigger's pins, a bot binding or its removal, a team secret's name, its removal or its creation under a forge secret name, a schedule's key pins, routing, pool or repository, a project-board binding, a hook base, a forge connection's token or the switch-on of its security-read token, a team secret's value under a forge secret name, a repo integration's routing or pool, a pool attachment, a pool's audience or entries, a pledge, a routing policy, the platform credential settings, a shared api key's default flag, audience, gateway or removal, a bot source's credential facts — its routing, forge secret, token scopes, review bots, dependencies, or a workflow's secrets, MCP servers, sandbox, backend, model, capabilities or connection —, an org approval of a parked provisioning), an access token naming no session asked for an SSO link, or the account is not a platform super-admin on a platform-admin route. A write refused for a missing or stale second-factor proof answers step_up_required in the stepUpResponse shape (act_id, category, minimum, scope, proof_kind, required_proof, maximum_age_seconds and, when a challenge is issued, the offered choices); a fallback that issues no challenge omits scope, minimum and proof_kind.",
	http.StatusConflict:           "The change conflicts with the account's state (see the error code in the body).",
	http.StatusTooManyRequests:    "The proof is throttled like the sign-in it stands for; Retry-After names the wait.",
	http.StatusServiceUnavailable: "The request's record landed but a later step failed; sign in again and repeat the request (every step is idempotent).",
}

// gatedRouteChokepointCodes lists the refusal statuses of every route the
// chokepoint gates, beyond the platform-admin family (every /api/admin/
// route and the non-GET plugin routes, which all answer 401 and 403). Keyed
// "METHOD pattern" as the mux registers them; keep in step with the
// gateDerivation / requireSuperAdmin registrations.
var gatedRouteChokepointCodes = map[string][]int{
	"POST /api/auth/me/team/{team_id}":                   {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/auth/me/org/{org_id}":                     {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/gateway-provision-tokens":              {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/tokens":                                {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/ws/ticket":                                {http.StatusUnauthorized, http.StatusForbidden},
	"GET /api/me/sso/{provider}/link/start":              {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/me/sso/links/{provider}/{subject}":      {http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict},
	"POST /api/me/agora/devices":                         {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/me/agora/devices/{device_id}":           {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/me/tokens/{token_id}":                   {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/tokens/{token_id}/regenerate":          {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/tokens/{token_id}/disable":             {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/tokens/{token_id}/enable":              {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/tokens/{token_id}/purge":               {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/me/password":                              {http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests},
	"POST /api/me/email":                                 {http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests},
	"POST /api/me/sessions/revoke-all":                   {http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable},
	"POST /api/admin/users/{id}/reset-password":          {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/orgs/{id}/sso/providers":                  {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/orgs/{id}/sso/providers/{provider_id}":   {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/orgs/{id}/sso/providers/{provider_id}":  {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/orgs/{id}/sso/domains":                    {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/orgs/{id}/sso/domains/{domain_id}/verify": {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/orgs/{id}/sso/domains/{domain_id}":      {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/gateway/keys":                  {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/gateway/keys/{key_id}/rotate":  {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/webhooks":                      {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/teams/{id}/webhooks/{webhook_id}":        {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/webhooks/{webhook_id}/rotate":  {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/config-shares":                 {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/config-shares/{sid}/rotate":    {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/invitations":                   {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/orgs/{id}/invitations":                    {http.StatusUnauthorized, http.StatusForbidden},
	// A provider's trust decides whose sign-ins stand for a second factor.
	"PUT /api/orgs/{id}/sso/providers/{provider_id}/trust": {http.StatusUnauthorized, http.StatusForbidden},
	// The repo-bot provisioning mints the repo's webhook token through the
	// orchestrator (forge.Orchestrator.Provision → webhooks.MintToken), and
	// the org approval replays that exact request.
	"POST /api/teams/{id}/forge/repo-bots":                          {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/teams/{id}/forge/repo-bots/{integration_id}":        {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/orgs/{id}/provision-approvals/{approval_id}/approve": {http.StatusUnauthorized, http.StatusForbidden},
	// A connection's patch is asked inside the handler on the three writes
	// that re-aim or mint: the pin of a hook base (the reconcile that
	// follows it re-registers every hook of the connection, durable secret
	// included, at that base), the switch-on of security-read (it mints an
	// org-wide token into the team's dependabot_tokens map) and the
	// replacement of a pat connection's token (what every lane on the
	// connection presents). Clearing the pin and switching security-read off
	// stay open.
	"PATCH /api/teams/{id}/forge/connections/{conn_id}": {http.StatusUnauthorized, http.StatusForbidden},
	// The routes that re-aim which stored credential a team lane presents,
	// or where its hook delivers the durable secret, ask what a webhook's
	// update asks (auth.MintTeamToken): a bot binding (gated at the
	// registration), and inside the handler a trigger's pins, a team
	// secret's rename, a schedule's key pins or repository, an app's hook
	// base.
	"POST /api/teams/{id}/bots/{bot_id}/bindings":               {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}": {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/triggers":                             {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/triggers/{sub}":                        {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/v1/triggers":                                     {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/v1/triggers/{id}":                                 {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/teams/{id}/secrets/{secret_id}":                 {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/me/secrets/{secret_id}":                         {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/schedules":                            {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/teams/{id}/schedules/{sid}":                     {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/forge/oauth-apps":                     {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/admin/forge/oauth-apps":                          {http.StatusUnauthorized, http.StatusForbidden},
	// The routes whose write makes a lane fall through to, or present,
	// another stored credential ask the same: a binding's delete and a
	// board binding (gated at the registration), and inside the handler a
	// team secret's delete and its create under a forge secret name.
	"DELETE /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}": {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/board-binding":                          {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/secrets":                               {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/teams/{id}/secrets/{secret_id}":                 {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/me/secrets/{secret_id}":                         {http.StatusUnauthorized, http.StatusForbidden},
	// The routes that choose which stored key, pool or routing pair a lane
	// spends, or which lanes may spend a stored credential, ask the same:
	// pool attachments at every level, a pool's audience and entries, the
	// org pool policy and a donor's pledge, the tenant routing policies and
	// the platform credential settings (gated at the registration), and
	// inside the handler a shared api key's default flag, audience and
	// delete.
	"PUT /api/admin/llm/pool-attachment":                {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/admin/llm/pool-attachment":             {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/orgs/{id}/pool-attachment":                {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/orgs/{id}/pool-attachment":             {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/pool-attachment":               {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/teams/{id}/pool-attachment":            {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/bots/{bot}/pool-attachment":    {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/teams/{id}/bots/{bot}/pool-attachment": {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/pools/{id}":                               {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/pools/{id}/entries":                       {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/pool":                          {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/me/pool/{source}/{ref}":                   {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/orgs/{id}/routing-policy":                 {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/routing-policy":                {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/admin/settings/platform-credentials":      {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/orgs/{id}/credential-audience":          {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/admin/teams/{id}/llm-fallback":            {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/api-keys":                     {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/teams/{id}/api-keys/{key_id}":           {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/teams/{id}/api-keys/{key_id}":          {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/me/api-keys/{key_id}":                   {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/me/api-keys/{key_id}":                  {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/orgs/{id}/api-keys":                      {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/orgs/{id}/api-keys/{key_id}":            {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/orgs/{id}/api-keys/{key_id}":           {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/admin/llm/api-keys":                      {http.StatusUnauthorized, http.StatusForbidden},
	"PATCH /api/admin/llm/api-keys/{key_id}":            {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/admin/llm/api-keys/{key_id}":           {http.StatusUnauthorized, http.StatusForbidden},
	// Every write of a bot source asks inside the handler when it changes
	// the bundle's credential facts (botCredentialWriteAdmitted): a create,
	// an update, a file put or delete, a fork, an import, the assistant's
	// commit, and a delete that hands the lanes to the tier below.
	"PUT /api/teams/{id}/bot-sources/{slug}":                    {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/teams/{id}/bot-sources/{slug}/files/{path...}":    {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/teams/{id}/bot-sources/{slug}/files/{path...}": {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/teams/{id}/bot-sources/{slug}":                 {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/bot-sources/{slug}/fork":              {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/teams/{id}/bot-sources/{slug}/import":            {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/admin/bots/{slug}":                                {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/admin/bots/{slug}":                             {http.StatusUnauthorized, http.StatusForbidden},
	"PUT /api/admin/bots/{slug}/files/{path...}":                {http.StatusUnauthorized, http.StatusForbidden},
	"DELETE /api/admin/bots/{slug}/files/{path...}":             {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/admin/bots/{slug}/fork":                          {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/v1/bots":                                         {http.StatusUnauthorized, http.StatusForbidden},
	"POST /api/v1/assistant/authoring/commit":                   {http.StatusUnauthorized, http.StatusForbidden},
}

// chokepointResponses answers the refusal response objects a route carries:
// the platform-admin family (every /api/admin/ route, the non-GET plugin
// routes) always, the explicit table's codes where the route is gated, nil
// for a route the chokepoint does not gate.
func chokepointResponses(method, pattern string) map[string]any {
	codes, ok := gatedRouteChokepointCodes[method+" "+pattern]
	if !ok {
		isPlatformAdmin := strings.HasPrefix(pattern, "/api/admin/") || pattern == "/api/admin"
		isPluginWrite := strings.HasPrefix(pattern, "/api/v1/plugins") && method != http.MethodGet
		if !isPlatformAdmin && !isPluginWrite {
			return nil
		}
		codes = []int{http.StatusUnauthorized, http.StatusForbidden}
	}
	out := make(map[string]any, len(codes))
	for _, code := range codes {
		out[strconv.Itoa(code)] = map[string]any{"description": chokepointRefusalDescriptions[code]}
	}
	return out
}
