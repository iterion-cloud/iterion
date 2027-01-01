package server

import (
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/backend/detect"
	"github.com/iterion-cloud/iterion/pkg/botsetup"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/modelcatalog"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// This file turns the v1 route inventory (openapi.go) into a typed spec: a
// reflection-based Go-type → JSON Schema generator plus a route→types registry.
// The registry references the EXACT structs the handlers decode/encode, so the
// schemas are a projection of the real types — single source of truth, zero
// duplication. Enriching a route = one line in routeSchemas().

// routeOp names the request/response Go types for a single route, by zero
// value. nil means "no body" (e.g. a GET with no request, or a 204).
type routeOp struct {
	request        any
	response       any
	responseStatus int
	description    string
	errors         map[int]string
	// Credential acts accept one stable request id. A replay that would
	// otherwise deliver one-time material returns only a receipt.
	credentialAct bool
	replayReceipt bool
	linkAnswer    bool
	challenge     bool
	// signIn marks a challenge route that opens a session through the
	// sign-in gate: when the gate asks a second answer and none can be
	// offered, it answers 403 mfa_policy_not_met with no challenge.
	signIn bool
	// requestOptional marks a body the handler accepts EMPTY (every field has
	// a default); the spec must not declare it required.
	requestOptional bool
	// query declares the query parameters a route READS. Path parameters are
	// derived from the pattern, but a query token is invisible to the
	// generator — and a spec that hides a parameter the route reads is a
	// false document: a client built from it silently gets the weaker
	// behaviour. Declare one here whenever a handler's decision depends on it.
	query []queryParam
}

// queryParam is one declared query parameter of a route.
type queryParam struct {
	name        string
	description string
	// schemaType is the OpenAPI primitive ("integer", "string", …).
	schemaType string
}

// ifMatchVersionParam is the if-match token the bodyless bundle-file write
// reads (parseIfMatchVersion). Absent = last-write-wins; a malformed value is
// refused rather than read as absent.
var ifMatchVersionParam = queryParam{
	name:        "version",
	description: "If-match token: the bundle version the caller read. Omit for last-write-wins. A value that is not a positive integer is refused with 400.",
	schemaType:  "integer",
}

// botIDParam is the identity a delete presents beside its version — the same
// echo the PUTs carry in their bodies. Required when version is presented; a
// bot deleted and re-created is a new id and takes no old client's delete.
// Omit BOTH for last-write-wins; presented without a version, the id is
// still honored (the identity is judged, the freshest version is deleted).
var botIDParam = queryParam{
	name:        "bot_id",
	description: "The bot's id as the caller's read answered it. Required when version is presented — a bot deleted and re-created is a new id, and takes no old client's delete. Omit BOTH for last-write-wins. Presented without a version, the id is still honored: the identity is judged and the freshest version is deleted. Present with an EMPTY value is refused with 400 rather than read as absent, so a caller that asked for the identity check never silently gets the one that does not check.",
	schemaType:  "string",
}

type challengeResponse struct {
	Error     string      `json:"error"`
	ErrorCode string      `json:"error_code,omitempty"`
	Challenge *mfa.Prompt `json:"challenge,omitempty"`
}

// routeSchemas maps "METHOD /pattern" (matching the recorded route key) to the
// Go types of its request/response bodies. Seeded with the high-value,
// CLI-driven surface; extend it route-by-route as schemas are needed.
func routeSchemas() map[string]routeOp {
	factorErrors := map[int]string{401: "Authentication required or mfa_invalid", 403: "mfa_not_armed, step_up_required (the stepUpResponse shape) or restricted_session", 409: "mfa_ambiguous_code or credential_change_busy", 429: "Throttled like a sign-in"}
	// A verification also answers the last recovery code that cannot finish
	// the ceremony: refused by name and not spent.
	verifyErrors := maps.Clone(factorErrors)
	verifyErrors[400] = "A malformed body; ticket and code required; or a link answer that carries a code or lacks ticket or factor_id"
	verifyErrors[401] = "Authentication required; mfa_invalid; or, with no error_code, the challenge's account had its sessions revoked, was disabled or erased, or must change its password since the challenge was issued"
	verifyErrors[404] = "unknown provider: a link answer whose identity provider is no longer configured"
	verifyErrors[409] = "mfa_ambiguous_code, mfa_last_code_cannot_continue (the last recovery code cannot complete this challenge and was not spent: answer with another method) or credential_change_busy"
	verifyErrors[500] = "The identity or credential store failed; the cause is logged"
	// An enrolment also answers an account at its credential cap.
	credentialLimit := "credential_limit_reached: the account already holds its cap of second factors and SSO links together (ITERION_AUTH_MAX_ACCOUNT_CREDENTIALS, " +
		strconv.Itoa(auth.DefaultMaxAccountCredentials) + " by default); remove one before adding another"
	enrolErrors := maps.Clone(factorErrors)
	enrolErrors[409] = "mfa_ambiguous_code, " + credentialLimit + ", or credential_change_busy"
	enrolErrors[403] = "mfa_not_armed; step_up_required (the stepUpResponse shape); restricted_session; link_proof_required: the first enrolment owes the fresh sign-in of each link of missing (POST /api/me/mfa/link-proofs), " +
		"or admin_reset_required: those links cannot all give it, or a protection they gave was kept"
	linkProofErrors := map[int]string{401: "Authentication required", 403: "Insufficient permissions, a link the act does not owe, step_up_required (the stepUpResponse shape), restricted_session, mfa_pat_refused, or link_proof_required when the provider cannot be asked", 409: "session_changed", 503: "mfa_state_unknown"}
	emailOTPErrors := map[int]string{
		400: "ticket required or a malformed body",
		403: "email_otp_not_offered: the challenge does not offer the mailbox (none does while the platform policy does not allow email_otp, which waits for the migration step mfa-idp-trust-armed); or a refused origin",
		409: "credential_change_busy: the send's transaction kept conflicting with another write of the account; retry",
		410: "mfa_challenge_gone: the ticket is unknown, expired or used, or no longer names the account's mailbox; or the account had its sessions revoked, was disabled or erased, or must change its password since the challenge was issued",
		429: "email_otp_throttled with Retry-After in whole seconds, rounded up (the 60-second resend spacing, the per-account hourly limit or the ticket's request bucket); email_otp_sends_exhausted without Retry-After: the challenge mailed its last code, which still answers until it expires; or the route's client bucket, with Retry-After and no error_code",
		500: "The identity or credential store failed; the cause is logged",
		503: "email_otp_unavailable: the code was counted but could not be emailed; credential_not_durable: the send's write was not confirmed durable; or mfa_state_unknown",
	}
	stepEmailOTPErrors := maps.Clone(emailOTPErrors)
	stepEmailOTPErrors[401] = "Authentication required"
	stepEmailOTPErrors[403] = "email_otp_not_offered, a refused origin, or a credential other than an interactive session's access token (a personal access token)"
	stepEmailOTPErrors[410] = "mfa_challenge_gone: the ticket is unknown, expired or used, is not this session's requirement step-up, or no longer names the account's mailbox"
	stepEmailOTPErrors[429] = "email_otp_throttled with Retry-After in whole seconds, rounded up (the 60-second resend spacing, the per-account hourly limit or the ticket's request bucket); email_otp_sends_exhausted without Retry-After: the challenge mailed its last code, which still answers until it expires; or, with Retry-After and no error_code, the client's bucket or the account's bucket (five requests, then one every 12 seconds), which the account's other credential routes share: /api/me/mfa/step-up/verify, /api/me/mfa/totp/begin and /finish, /api/me/mfa/recovery, DELETE /api/me/mfa/factors/{id}, /api/me/password and /api/me/email"
	policyErrors := map[int]string{400: "mfa_policy_invalid", 401: "Authentication required", 403: "Insufficient permissions, restricted_session, step_up_required (the stepUpResponse shape) or mfa_policy_not_met", 409: "session_changed, mfa_policy_conflict or credential_change_busy", 422: "idempotency_key_mismatch", 503: "mfa_state_unknown or credential_not_durable"}
	readPolicy := routeOp{response: mfa.PolicyView{}, errors: policyErrors, description: "Read this level, effective policy, sources and time-limited holds."}
	writePolicy := routeOp{request: mfa.PolicyChange{}, response: mfa.PolicyView{}, errors: policyErrors, credentialAct: true, description: "Replace this level at its current revision. Supply an empty policy object to inherit."}
	const ownLinkProof = "link_proof_required: the provider's flag alone protects the caller's own account, and the act owes the fresh sign-in of each link of missing (POST /api/me/mfa/link-proofs)"
	const otherActor = "its reason is leaves_unprotected, which a super-admin lifts with as_platform=1, or tainted_grant: the caller's own access to the organization came through an identity provider, and another super-admin acts; " +
		"administered_through_provider: the caller administers the organization through this very provider, and another administrator acts; "
	// takesProtection is what an act that ends the trust of an org's
	// provider asks: turning its flag off, re-pointing it, deleting it.
	const takesProtection = "When the provider's sign-ins stand for the second factor, this ends it: the act then needs a held factor's proof or a multi-factor one where members rest on the provider, " +
		"and a super-admin's where one of them rests on nothing else (step_up_required with required_actor super_admin). "
	asPlatformParam := queryParam{name: "as_platform", description: "1 acts under the platform's authority rather than the caller's role in the organization. Super-admin only. It ends the protection of the members who rest on this provider alone.", schemaType: "string"}
	editProviderErrors := map[int]string{400: "An invalid provider, or use_trust_route: its trust is changed at its own route", 401: "Authentication required",
		403: "Insufficient permissions, mfa_pat_refused, restricted_session, step_up_required (the stepUpResponse shape), with required_actor super_admin when no proof of the caller's authorizes the change; " + otherActor + ownLinkProof,
		404: "The organization has no team, or no such provider", 409: "provider_changed: the provider, its trust or the accounts linked to it moved since the request read them; submit anew; session_changed or credential_change_busy", 422: "idempotency_key_mismatch"}
	readTrustErrors := map[int]string{401: "Authentication required", 403: "Insufficient permissions, or restricted_session", 404: "The organization has no team, or no such provider", 409: "session_changed", 503: "mfa_state_unknown"}
	writeTrustErrors := map[int]string{
		400: "trust_settings_invalid: a field is missing, repeated or unknown; invalid_issuer_family; flag_refused_provider: Google, GitHub and GitHub team gates never stand for the second factor; " +
			"flag_needs_discovery: the provider's discovery document could not be read; flag_needs_jwks: it names no jwks_uri; flag_needs_https: a location of the provider, or a redirect to it, is not https",
		401: "Authentication required",
		403: "Insufficient permissions; idp_trust_not_armed: the migration step mfa-idp-trust-armed is not applied; mfa_pat_refused; restricted_session; " +
			"step_up_required (the stepUpResponse shape), with required_actor super_admin when no proof of the caller's authorizes the change; " + otherActor + ownLinkProof,
		404: "The organization has no team, or no such provider",
		409: "provider_changed: the provider's trust or configuration moved since if_revision was read, or the accounts linked to it since the request read them; read it again and submit anew; session_changed or credential_change_busy",
	}
	writePlatformTrustErrors := maps.Clone(writeTrustErrors)
	writePlatformTrustErrors[404] = "unknown_provider: this server is not configured with that identity provider"
	const writeTrust = "Replace whether, and on which sign-in methods, the provider's sign-ins stand for the second factor, at the revision read. Every field is required. " +
		"Each set of required_amr is an alternative; a set the issuer family does not admit is accepted and stands for nothing (warning required_amr_set_inert:<index>). " +
		"A change that lets a sign-in count asks for a fresh proof made through no provider this account's access rests on. " +
		"When the provider's configuration moved since the settings were made, the act ends them first (warning binding_voided or binding_rebound) and applies the body after. "
	out := map[string]routeOp{
		"GET /api/orgs/{id}/sso/providers/{provider_id}/trust": {response: auth.ProviderTrustView{}, errors: readTrustErrors,
			description: "Read whether an organization's identity provider stands for the second factor, and what its trust is bound to. Organization admins only."},
		"PUT /api/orgs/{id}/sso/providers/{provider_id}/trust": {request: providerTrustReq{}, response: auth.ProviderTrustView{}, errors: writeTrustErrors, credentialAct: true, replayReceipt: true,
			description: writeTrust + takesProtection + "Organization admins only.", query: []queryParam{asPlatformParam}},
		"PATCH /api/orgs/{id}/sso/providers/{provider_id}": {request: orgSSOProviderReq{}, response: orgSSOProviderView{}, errors: editProviderErrors, credentialAct: true, replayReceipt: true, query: []queryParam{asPlatformParam},
			description: "Replace an identity provider's settings; an empty client_secret keeps the stored one. Moving issuer_url or client_id re-points the provider: its trust settings are cleared. " + takesProtection + "Organization admins only."},
		"DELETE /api/orgs/{id}/sso/providers/{provider_id}": {responseStatus: 204, errors: editProviderErrors, credentialAct: true, query: []queryParam{asPlatformParam},
			description: "Delete an identity provider. The links its sign-ins made stay on their accounts. " + takesProtection + "A repeated Idempotency-Key answers 200 with the act's receipt. Organization admins only."},
		"GET /api/admin/sso/providers": {response: deploymentProvidersResponse{}, errors: map[int]string{401: "Authentication required", 403: "Super-admin required", 409: "session_changed", 503: "mfa_state_unknown"},
			description: "Super-admin only. List the identity providers this server is configured with, each with its trust."},
		"PUT /api/admin/sso/providers/{provider}/trust": {request: providerTrustReq{}, response: auth.ProviderTrustView{}, errors: writePlatformTrustErrors, credentialAct: true, replayReceipt: true,
			description: writeTrust + "Super-admin only; {provider} is a slug of GET /api/admin/sso/providers."},
		"POST /api/webhooks/deliveries/{id}/retry": {
			response: webhookAcceptedResponse{}, responseStatus: 202,
			description: "Super-admin only. Claims a launch_error delivery for retry under its original tenant and idempotency key. Bypasses the scheduled delay, never the attempt limit or a prior run.",
			errors:      map[int]string{401: "Authentication required", 403: "Super-admin required; a missing or stale proof answers step_up_required in the stepUpResponse shape", 404: "delivery_not_found", 409: "delivery_not_retryable; status names the stored delivery state", 500: "Delivery store unavailable", 503: "server_draining or webhooks unavailable"},
		},
		// Auth + identity. Every route that mints a credential answers the
		// session alone (AuthSessionResponse); the identity view with its
		// org tree is GET /api/auth/me's (AuthMeResponse).
		"POST /api/auth/login": {request: loginReq{}, response: AuthSessionResponse{}, challenge: true, signIn: true},
		"POST /api/auth/mfa/verify": {
			request: verifyFactorRequest{}, linkAnswer: true, response: AuthSessionResponse{}, credentialAct: true, replayReceipt: true, challenge: true,
			description: "Answer an offered challenge using its ticket, method and factor_id. code is required unless method is link, where it must be omitted: for link, omit code and open authorize_url in the same browser. An optional local next path resumes the browser sign-in. Native clients set desktop=1 and a loopback next URL, open authorize_url in the system browser and redeem the returned ticket at /api/auth/desktop/exchange. A further challenge issues no session. A replay of the final recovery code can return a receipt only.",
			errors:      verifyErrors,
		},
		"POST /api/auth/mfa/email-otp": {
			request: emailOTPRequest{}, response: auth.EmailOTPSent{}, responseStatus: http.StatusAccepted, errors: emailOTPErrors,
			description: "Email a code for a sign-in challenge that offers the mailbox (method email_otp, factor_id mailbox); the ticket is the credential. Answer it at /api/auth/mfa/verify with method email_otp. A code has 8 digits and lives 10 minutes, never past its challenge. A challenge emails at most 3 codes at least 60 seconds apart and an account at most 10 per hour; a new code replaces the previous one. resend_after is when another code may be asked for, absent when this was the challenge's last code or no other could be asked for before this one expires. Wrong answers spend the challenge's attempts like every method's.",
		},
		"POST /api/me/mfa/step-up/email-otp": {
			request: emailOTPRequest{}, response: auth.EmailOTPSent{}, responseStatus: http.StatusAccepted, errors: stepEmailOTPErrors,
			description: "Email a code for this session's requirement step-up whose challenge offers the mailbox; answer it at /api/me/mfa/step-up/verify with method email_otp. Only an interactive session's access token may ask. Limits and resend_after as for /api/auth/mfa/email-otp.",
		},
		"POST /api/me/mfa/step-up/verify": {
			request: verifyFactorRequest{}, response: AuthSessionResponse{}, linkAnswer: true, credentialAct: true, replayReceipt: true, errors: verifyErrors,
			description: "Verify an offered proof on the initiating session. code is required unless method is link, where it must be omitted. A link returns an authorization URL. A further challenge replaces the ticket. Success replaces the session without executing the original action. Review it before resubmitting. Never automatically repeat a lost answer.",
		},
		"GET /api/me/mfa/policy":                     {response: mfa.Guidance{}, errors: policyErrors, description: "Read personal MFA requirements, registration options and deadlines, including on a restricted session."},
		"GET /api/admin/mfa/policy":                  readPolicy,
		"PUT /api/admin/mfa/policy":                  writePolicy,
		"GET /api/orgs/{id}/mfa/policy":              readPolicy,
		"PUT /api/orgs/{id}/mfa/policy":              writePolicy,
		"GET /api/teams/{id}/mfa/policy":             readPolicy,
		"PUT /api/teams/{id}/mfa/policy":             writePolicy,
		"GET /api/admin/users/{id}/mfa/exemption":    {response: mfa.ExemptionView{}, errors: policyErrors, description: "Read a user's MFA exemption."},
		"PUT /api/admin/users/{id}/mfa/exemption":    {request: mfa.ExemptionChange{}, response: mfa.ExemptionView{}, errors: policyErrors, credentialAct: true, description: "Grant a different user a time-limited exemption with a reason."},
		"DELETE /api/admin/users/{id}/mfa/exemption": {responseStatus: 204, errors: policyErrors, credentialAct: true, description: "Revoke a different user's exemption.", query: []queryParam{{name: "revision", description: "Required current revision of the exemption.", schemaType: "integer"}}},
		"GET /api/admin/mfa/inventory": {
			response: factorInventoryResponse{}, description: "Super-admin only. Count enrolled factors and active recovery batches by method, algorithm and class.",
			errors: map[int]string{401: "Authentication required", 403: "Super-admin required"},
		},
		"GET /api/me/mfa/link-proofs": {
			response: linkProofsResponse{}, errors: linkProofErrors,
			query: []queryParam{
				{name: "purpose", description: "The act the proof serves: first_enrolment, link_write, unlink, sign_out_everywhere or provider_act", schemaType: "string"},
				{name: "target", description: "The caller's user id for first_enrolment and sign_out_everywhere, the provider's slug for link_write and unlink, the key of the provider's trust for provider_act", schemaType: "string"},
				{name: "as_platform", description: "1 for a provider_act on an organization's provider under the platform's authority, as the act itself. Super-admin only.", schemaType: "string"},
			},
			description: "List the trusted identity providers' links that protect this account and whose own fresh sign-in the act owes beside its step-up. satisfied_by is session or receipt once the session meets one, empty until then. by is what gives it: ask (POST this route), sign_in (the provider asserts no sign-in time: sign out, then in through it, then enrol or connect), or none (an administrator resets the account).",
		},
		"POST /api/me/mfa/link-proofs": {
			request: linkProofRequest{}, response: linkAuthorization{}, errors: linkProofErrors,
			description: "Start the fresh sign-in one owed link needs, from an entry of missing or owed. The answer is the provider's authorization URL. Its callback keeps the proof beside the session for that one act, single use, and returns to next with link_proof=done, or link_proof_error (proof_rejected when the provider's answer names no second factor or no sign-in time). The act is then submitted again.",
		},
		"GET /api/me/mfa": {response: factorListResponse{}, description: "List enrolled factors and unusable records. A readable recovery batch protected by an earlier key requests regeneration. No seeds, key identifiers or codes are returned."},
		"POST /api/me/mfa/totp/begin": {
			response: beginFactorResponse{}, errors: enrolErrors, description: "Begin TOTP enrollment with a fresh session proof. Display the URI once. Keep the id and ticket for confirmation before expiry. A classical TLS key exchange adds transport_warning.",
		},
		"POST /api/me/mfa/totp/finish": {
			request: enrollFactorRequest{}, response: factorResponse{}, credentialAct: true, errors: enrolErrors,
			description: "Confirm the enrollment by id, ticket and code. First enrollment replaces the session and issues recovery codes once, with transport_warning over classical TLS. A replay returns a receipt only.",
		},
		"GET /api/me/sso/{provider}/link/start": {
			errors:      map[int]string{http.StatusConflict: credentialLimit},
			description: "Start connecting an SSO identity to this account: redirects to the provider, whose callback returns to the account settings with sso_linked, or sso_link_error (already_linked, credential_limit, failed).",
		},
		"POST /api/me/mfa/recovery": {
			response: factorResponse{}, credentialAct: true, errors: factorErrors, description: "Invalidate the previous recovery batch and display the replacement codes once, with transport_warning over classical TLS.",
		},
		"DELETE /api/me/mfa/factors/{id}": {
			response: factorResponse{}, credentialAct: true, errors: factorErrors, description: "Remove a factor on a fresh account security proof. Removing the last factor replaces the session.",
		},
		"POST /api/admin/users/{id}/sessions/revoke-all": {
			response: ActReceipt{}, credentialAct: true, description: "Super-admin only. Revoke another account's sessions under a fresh platform proof.",
			errors: map[int]string{409: "credential_change_busy"},
		},
		// An invited registration joins a team whose requirement the fresh
		// account's password and mailbox can meet: it is challenged like a
		// sign-in. The fresh account holds the password and the mailbox
		// alone, and where the gate asks, the mailbox answers, so it is
		// never refused mfa_policy_not_met.
		"POST /api/auth/register":               {request: registerReq{}, response: AuthSessionResponse{}, challenge: true},
		"POST /api/auth/refresh":                {response: AuthSessionResponse{}},
		"POST /api/auth/password/change":        {request: changePasswordReq{}, response: AuthSessionResponse{}, credentialAct: true, replayReceipt: true, challenge: true, signIn: true},
		"POST /api/auth/password/reset/confirm": {request: passwordResetConfirmReq{}, response: AuthSessionResponse{}, credentialAct: true, replayReceipt: true, challenge: true, signIn: true},
		"POST /api/auth/desktop/exchange":       {request: desktopExchangeReq{}, response: AuthSessionResponse{}, challenge: true, signIn: true},
		"POST /api/me/password":                 {request: changeMyPasswordReq{}, response: AuthSessionResponse{}, credentialAct: true, replayReceipt: true, challenge: true, signIn: true},
		"POST /api/me/email": {request: requestMyEmailChangeReq{}, response: emailChangePendingResponse{}, responseStatus: 202,
			description: "Asks for the caller's account to move to new_email: the current password proves the request, a one-shot link sent to new_email (valid 60 minutes) proves the address. Nothing changes until POST /api/auth/email/confirm redeems it; a new request replaces the pending one.",
			errors:      map[int]string{400: "invalid_email, email_unchanged", 401: "Wrong current password, or the credential is refused", 403: "A personal access token cannot change the account email", 409: "email_taken, password_required (an SSO-only account sets a password first), email_delivery_unavailable (no mailer), email_declared_by_operator", 429: "The proof is throttled like a sign-in"}},
		"POST /api/auth/email/confirm": {request: confirmEmailChangeReq{}, response: emailChangedResponse{},
			description: "Redeems the link POST /api/me/email sent: the account moves to the address the link reached. Public (the link is the credential); opens no session.",
			errors:      map[int]string{400: "email_change_link_invalid (unknown, used, expired or outdated)", 409: "email_taken (another account took the address meanwhile)", 429: "Throttled like a sign-in"}},
		"POST /api/auth/me/team/{team_id}": {response: AuthSessionResponse{}},
		"POST /api/auth/me/org/{org_id}":   {response: AuthSessionResponse{}},
		"GET /api/auth/me":                 {response: AuthMeResponse{}},

		// The caller's connected SSO identities: session_linked is the
		// kept-identity marker "sign out everywhere" acts on, so the response
		// is typed instead of the untyped default no client can read it from.
		"GET /api/me/sso/links": {response: struct {
			Links []ssoLinkView `json:"links"`
		}{}},

		// The gateway price feed (ADR-163): a scope's feed list and the
		// manual sync; the state view derives staleness at read time. The
		// PUTs declare NO request schema, like the routing-policy PUTs: the
		// feeds field is a one-of(list, null) the handler decodes from a
		// json.RawMessage, which the generator would render as a base64
		// string and teach every generated client to send base64.
		"GET /api/admin/price-feeds": {
			response:    priceFeedsView{},
			description: "Super-admin only. The platform's feed list, folded below every org and team.",
		},
		"PUT /api/admin/price-feeds": {
			response:    priceFeedsView{},
			description: "Super-admin only. Body {\"feeds\": [feed, ...] | null, \"expected_updated_at\": RFC3339 (optional CAS)}: the list replaces the platform's feed list, null clears it; audited as platform.price_feeds.updated.",
		},
		"POST /api/admin/price-feeds/sync": {
			request:     priceFeedsSyncReq{},
			response:    priceFeedsSyncResponse{},
			description: "Super-admin only. Forces one platform feed's refresh (name) or every enabled one's, answering what changed per id.",
		},
		"GET /api/orgs/{id}/price-feeds": {response: priceFeedsView{}},
		"PUT /api/orgs/{id}/price-feeds": {
			response:    priceFeedsView{},
			description: "Org-admin only. Body {\"feeds\": [feed, ...] | null, \"expected_updated_at\": RFC3339 (optional CAS)}: the list replaces the org's feed list, null clears it.",
		},
		"POST /api/orgs/{id}/price-feeds/sync": {
			request:     priceFeedsSyncReq{},
			response:    priceFeedsSyncResponse{},
			description: "Org-admin only. Forces one feed's refresh (name) or every enabled feed's, answering what changed per id.",
		},
		// Key pools (ADR-164): named pools of provider credentials, their
		// entries (pledges with an entry-level route binding) and the
		// per-scope attachments that opt a cascade level into one pool.
		"POST /api/me/pools":                      {request: poolCreateRequest{}, response: namedPoolView{}},
		"GET /api/me/pools":                       {response: []namedPoolView{}},
		"POST /api/orgs/{id}/pools":               {request: poolCreateRequest{}, response: namedPoolView{}},
		"GET /api/orgs/{id}/pools":                {response: []namedPoolView{}},
		"POST /api/admin/llm/pools":               {request: poolCreateRequest{}, response: namedPoolView{}},
		"GET /api/admin/llm/pools":                {response: []namedPoolView{}},
		"PUT /api/pools/{id}":                     {request: poolPutRequest{}, response: namedPoolView{}},
		"DELETE /api/pools/{id}":                  {response: map[string]string{}},
		"PUT /api/pools/{id}/entries":             {request: poolEntryRequest{}, response: poolEntryView{}},
		"GET /api/pools/{id}/entries":             {response: []poolEntryView{}},
		"DELETE /api/pools/{id}/entries/{pledge}": {response: map[string]string{}},
		"POST /api/pools/{id}/entries/import": {
			request:     poolImportRequest{},
			response:    poolEntryView{},
			description: "Pool-manager only. Seals a subscription credentials blob verbatim under the pool's lender key and pledges it; a shape with no funding lane answers inert with a named reason.",
		},
		"POST /api/pools/{id}/entries/{pledge}/reset": {
			request:     nil,
			response:    poolEntryView{},
			description: "Pool-manager only. Clears the provider cooldown, forgets the stale readings the margin skip acted on, resets held state.",
		},
		"GET /api/admin/llm/pool-attachment":                {response: attachmentView{}},
		"PUT /api/admin/llm/pool-attachment":                {request: poolAttachmentRequest{}, response: attachmentView{}},
		"DELETE /api/admin/llm/pool-attachment":             {response: map[string]string{}},
		"GET /api/orgs/{id}/pool-attachment":                {response: attachmentView{}},
		"PUT /api/orgs/{id}/pool-attachment":                {request: poolAttachmentRequest{}, response: attachmentView{}},
		"DELETE /api/orgs/{id}/pool-attachment":             {response: map[string]string{}},
		"GET /api/teams/{id}/pool-attachment":               {response: attachmentView{}},
		"PUT /api/teams/{id}/pool-attachment":               {request: poolAttachmentRequest{}, response: attachmentView{}},
		"DELETE /api/teams/{id}/pool-attachment":            {response: map[string]string{}},
		"GET /api/teams/{id}/bots/{bot}/pool-attachment":    {response: attachmentView{}},
		"PUT /api/teams/{id}/bots/{bot}/pool-attachment":    {request: poolAttachmentRequest{}, response: attachmentView{}},
		"DELETE /api/teams/{id}/bots/{bot}/pool-attachment": {response: map[string]string{}},
		"POST /api/admin/llm/pools/sync": {
			request:     nil,
			response:    map[string]string{},
			description: "Super-admin only. Runs one pool-signal-sync sweep inline (the onboarding proof).",
		},
		"GET /api/teams/{id}/price-feeds": {response: priceFeedsView{}},
		"PUT /api/teams/{id}/price-feeds": {
			response:    priceFeedsView{},
			description: "Team-admin only. Body {\"feeds\": [feed, ...] | null, \"expected_updated_at\": RFC3339 (optional CAS)}: the list replaces the team's feed list, null clears it.",
		},
		"GET /api/teams/{id}/price-feeds/effective": {
			response:    priceFeedEffectiveView{},
			description: "Member-readable. The team's effective price-feed table — the one a run launched now for the team seals, for the requested ids — and per gateway id the answering entry and accepted efforts beside every level and feed stating it, the fold's warnings, and a note that the runner's own environment tables are not visible from the server.",
			query: []queryParam{
				{name: "model", description: "A gateway model id to report (repeatable; compared lower-cased and trimmed). Absent reports every id a level states. The ids are also the fold's narrowing set, as a run naming them gets.", schemaType: "string"},
			},
		},
		"POST /api/teams/{id}/price-feeds/sync": {
			request:     priceFeedsSyncReq{},
			response:    priceFeedsSyncResponse{},
			description: "Team-admin only. Forces one feed's refresh (name) or every enabled feed's, answering what changed per id.",
		},

		// OAuth metadata projections exclude provider UUIDs and sealed secrets.
		"GET /api/me/oauth/connections":         {response: oauthConnectionsView{}},
		"GET /api/teams/{id}/oauth/connections": {response: oauthConnectionsView{}},
		"GET /api/orgs/{id}/oauth/connections":  {response: oauthConnectionsView{}},
		"GET /api/admin/llm/oauth/connections":  {response: oauthConnectionsView{}},
		"POST /api/teams/{id}/credentials/preview": {
			request: runview.CredentialPreviewRequest{}, response: runview.CredentialPreview{},
		},

		// The bot setup read model (#3973): a view over the team's stores,
		// scoped to the team in the path. Each step degrades on its own.
		"GET /api/teams/{id}/bots/{bot_id}/setup": {
			response:    botsetup.BotSetup{},
			description: "What connecting a bot in the team still needs: six steps (source, repositories, triggers, secrets, funding, first_run), each with a state (ok | attention | missing | unknown | n/a), a summary and its typed facts. A step whose store fails is unknown with an error; a store this server does not wire is n/a. No secret value, webhook secret or hook URL is answered. Funding is the caller's own launch (a personal credential preview).",
			errors: map[int]string{
				http.StatusForbidden:          "not a member of this team",
				http.StatusNotFound:           "no tier of this team knows the bot",
				http.StatusServiceUnavailable: "the bot resolution tier did not answer",
			},
		},
		"GET /api/teams/{id}/bots/setup-summary": {
			response:    botsetup.BotSetupSummary{},
			description: "The setup chip of every team bot and every bot the team wired: overall state, attention count, whether anything is configured, and the steps left out (secrets and funding, which would need a compile per bot).",
			errors: map[int]string{
				http.StatusForbidden:          "not a member of this team",
				http.StatusServiceUnavailable: "the bot list did not answer",
			},
		},
		"POST /api/teams/{id}/bots/{bot_id}/workspace/configuration/preview": {
			request: workspaceEditProposal{}, response: workspaceConfiguration{},
			description: "Manager-only, read-only hypothetical configuration and conditional funding for an exact versioned installation. No persistence or model call.",
		},
		"GET /api/teams/{id}/bots/{bot_id}/workspace/configuration": {
			response:    workspaceConfiguration{},
			description: "Read-only configured webhook values, routing provenance and conditional credential preview for an exact bot installation. Inherited source values require bot authoring rights. Issue declarations are separate and do not claim effective funding. No secret values or durable writes.",
			query:       []queryParam{{name: "target", schemaType: "string", description: "all, none, or exact installation ID"}, {name: "source", schemaType: "string", description: "webhook (default) or issue"}},
			errors:      map[int]string{http.StatusBadRequest: "invalid source", http.StatusForbidden: "team viewer required", http.StatusNotFound: "bot or installation unavailable", http.StatusServiceUnavailable: "context unavailable"},
		},
		"GET /api/teams/{id}/bots/{bot_id}/workspace": {
			response:    botWorkspace{},
			description: "Team-viewer bot workspace. target is all (default), none (recorded schedules without a repository), or an exact installation ID. Recorded bot identity and source attribution are filtered before limit (default 20). Missing historical source associations are excluded with a notice. No secret or source text is returned.",
			query: []queryParam{
				{name: "target", schemaType: "string", description: "all, none, or an exact installation ID"},
				{name: "limit", schemaType: "integer", description: "Positive result limit; has_more reports remaining attributed runs"},
			},
			errors: map[int]string{http.StatusBadRequest: "invalid limit", http.StatusForbidden: "team viewer required", http.StatusNotFound: "bot or installation unavailable", http.StatusServiceUnavailable: "context or history unavailable"},
		},
		"POST /api/teams/{id}/bot-sources/{slug}/import": {
			response:    botSourceView{},
			description: "Import a team bot from a .botz archive or a folder. The body is multipart/form-data with exactly one of `file` (one .botz archive, zip or tar.gz) or `files` (a folder: one part per file, each part's filename its slash-separated path relative to the folder's root), plus `replace` (\"true\" overwrites an existing bot) and, with it, optional `version` and `id`: the row the caller read, refused with 409 when the stored row is another or is gone. The body is capped at 16 MiB; an archive is extracted under the store's own limits (6 MiB, its file and entry caps) and a folder is counted before anything is written. Both land in a private temporary directory and are read back by botsource.ReadBundleDir (its skip rules; a symlink, a non-UTF-8 file, a path deeper than 16 segments or longer than 512 bytes, a .git segment and control or bidi characters refused by name), then written through the same path as PUT /bot-sources/{slug} (Validate, compile, fold check, version pin). A warning names a manifest whose name differs from the slug.",
			errors: map[int]string{
				http.StatusBadRequest:            "both or neither of file and files, an invalid archive, an unsafe, repeated, too deep or too long path, a symlink, a non-UTF-8 file, a bundle over the store's limits, an invalid version, or a bot that does not compile",
				http.StatusForbidden:             "bot editor, team admin, or owner required",
				http.StatusConflict:              "the slug exists and replace is not \"true\", the stored row is not the version and id the caller read, or a concurrent write",
				http.StatusRequestEntityTooLarge: "the body is over 16 MiB",
				http.StatusNotImplemented:        "bot editing is not enabled on this server",
			},
		},

		// Personal access tokens (the CLI mints/lists these).
		"POST /api/me/gateway-provision-tokens": {
			request: struct {
				Name          string `json:"name"`
				TeamID        string `json:"team_id"`
				ExpiresInDays int    `json:"expires_in_days,omitempty"`
			}{}, response: patCreatedView{}, responseStatus: http.StatusCreated,
			description:   "Mint a dedicated gateway provisioning token from an interactive session. Requires team and gateway administration. Only POST /api/teams/{id}/gateway/keys/provision is allowed, for the named team. Reissue explicitly instead of regenerating.",
			credentialAct: true, replayReceipt: true,
		},
		"POST /api/me/tokens": {
			request: createPATReq{}, response: patCreatedView{}, responseStatus: http.StatusCreated,
			credentialAct: true, replayReceipt: true,
		},
		"GET /api/me/tokens": {
			response: struct {
				Tokens []pat.Token `json:"tokens"`
			}{},
			description: "List the caller's tokens, never their plaintext. Live and disabled tokens by default; revoked and expired ones — which never authenticate again — only with include_revoked.",
			query: []queryParam{{
				name:        includeRevokedParam,
				description: "List the revoked and expired tokens too (1/true). A value that is not a boolean is refused with 400.",
				schemaType:  "boolean",
			}},
		},
		"GET /api/me/devices": {
			response:    deviceListResponse{},
			description: "List the account's remembered devices: public id, created, last-seen and expiry times, and the last network and user agent. Expired records are omitted; the cookie token is never returned.",
		},
		"DELETE /api/me/devices": {
			responseStatus: http.StatusNoContent,
			description:    "Revoke every remembered device of the account. The presented browser cookie is forgotten; a later full sign-in that proves a held factor remembers its device again.",
			errors:         map[int]string{401: "Authentication required"},
		},
		"DELETE /api/me/devices/{id}": {
			responseStatus: http.StatusNoContent,
			description:    "Revoke one remembered device of the account by its public id.",
			errors:         map[int]string{401: "Authentication required"},
		},
		"GET /api/me/agora/devices": {
			response:    agoraDevicesView{},
			description: "List the account's Agora devices, never their tokens, and the organisations it can approve one for. Revoked devices are left out.",
		},
		"POST /api/me/agora/devices": {
			request: agoraApprovalReq{}, response: agoraApprovalView{}, responseStatus: http.StatusCreated,
			credentialAct: true, replayReceipt: true,
			description: "Approve an Agora device for one organisation, from a session (a personal access token is refused 403). Answers a one-time code, bound to the client's PKCE S256 challenge and valid a few minutes, which the client trades at POST /api/auth/agora/exchange. With device_id, approves a new token for a device the account already has.",
			errors: map[int]string{
				http.StatusNotFound: "No such device in this organisation (agora_device_unknown)",
				http.StatusConflict: "The device is revoked: it comes back as a new one (agora_device_revoked)",
			},
		},
		"DELETE /api/me/agora/devices/{device_id}": {
			responseStatus: http.StatusNoContent,
			description:    "Revoke a device of the account for good. Idempotent.",
			errors:         map[int]string{http.StatusNotFound: "No such device on this account"},
		},
		"POST /api/auth/agora/exchange": {
			request: agoraExchangeReq{}, response: agoraExchangeView{}, responseStatus: http.StatusCreated,
			description: "Trade an approval code and its PKCE verifier for an Agora device token, shown once. Public: the code and the verifier are the credential. A code serves once, and a wrong verifier uses it up.",
			errors: map[int]string{
				http.StatusBadRequest:   "The body lacks the code or the verifier (malformed)",
				http.StatusUnauthorized: "The code is unknown, expired or used, the verifier is wrong, or the approval no longer stands (agora_code_refused)",
				http.StatusForbidden:    "Agora is not enabled for the organisation (not_enabled)",
			},
		},
		"DELETE /api/me/tokens/{token_id}": {
			response:    patRevokedView{},
			description: "Revoke a token. 204 when the revoke ended nothing; 200 naming the pending invitations the token had emailed (ADR-174), now revoked, with invitations_error when the sweep could not take every one out — re-issuing the revoke finishes it.",
			errors:      map[int]string{http.StatusNoContent: "The revoke ended no invitation: no body"},
		},
		"POST /api/me/tokens/{token_id}/regenerate": {
			response: patRegeneratedView{}, responseStatus: http.StatusCreated,
			credentialAct: true, replayReceipt: true,
			description: "Replace a token by a new one with the same name, team pin and expiry instant (clamped to ITERION_PAT_MAX_TTL), its plaintext shown once, then revoke the replaced token as DELETE does: the pending invitations it emailed end and are named. Owner only, from a session (a personal access token is refused 403). The replacement is minted first: when the revoke then fails, the answer still carries the replacement, with revoke_error saying the replaced token still authenticates.",
			errors: map[int]string{
				http.StatusNotFound: "No such token",
				http.StatusConflict: "The token is revoked (pat_revoked — also when another call retired it during this regenerate: the replacement is then revoked and nothing is handed over), expired (pat_expired), suspended by the account (pat_disabled, enable it first), pins no team while the caller is not a super-admin (pat_unpinned), or is pinned to a team its owner holds no membership in (pat_pin_unreachable)",
			},
		},
		"POST /api/me/tokens/{token_id}/disable": {
			response: patStateView{}, credentialAct: true,
			description: "Suspend a token: it authenticates nothing and the invitations it emailed are refused at accept until it is enabled — they are not swept. Idempotent: a disabled token keeps its first instant. Owner or super-admin.",
			errors: map[int]string{
				http.StatusNotFound: "No such token",
				http.StatusConflict: "The token is revoked (pat_revoked)",
			},
		},
		"POST /api/me/tokens/{token_id}/enable": {
			response: patStateView{}, credentialAct: true, replayReceipt: true,
			description: "Lift a disable: the token authenticates again and the invitations it emailed stand again. Owner only, from a session (a personal access token is refused 403). Idempotent.",
			errors: map[int]string{
				http.StatusNotFound: "No such token",
				http.StatusConflict: "The token is revoked (pat_revoked): a revocation is final",
			},
		},
		"POST /api/me/tokens/{token_id}/purge": {
			response:    patRevokedView{},
			description: "Remove the row of a REVOKED token; its audit lines stay (pat.purged is written). It finishes the revoke's invitation sweep first: 204 when that ended nothing, 200 naming what it ended, 409 pat_sweep_unfinished keeping the row when the sweep could not finish — its body names what it did end (invitations_revoked, invitations_error), and re-issuing the purge finishes it. 204 for a token already gone. Owner or super-admin.",
			errors: map[int]string{
				http.StatusNoContent: "Purged, and the sweep ended no invitation: no body",
				http.StatusConflict:  "The token is not revoked (pat_not_revoked): revoke it first; or the invitation sweep could not finish (pat_sweep_unfinished): the row is kept, the body names what ended",
			},
		},

		// Org administration (super-admin).
		"GET /api/admin/orgs": {
			response: struct {
				Orgs []orgView `json:"orgs"`
			}{},
		},
		"POST /api/admin/orgs":       {request: createOrgReq{}, response: orgView{}},
		"GET /api/admin/orgs/{id}":   {response: orgView{}},
		"PATCH /api/admin/orgs/{id}": {request: updateOrgReq{}, response: orgView{}},

		// Platform runs view (super-admin, #2148): the cross-org runs
		// list. Read-only; opening ONE run rides the ADR-103 choke
		// point, not this route.
		"GET /api/admin/runs": {
			response:    adminRunsResponse{},
			description: "Every org's runs in one super-admin view. Filters combine (org_id, team_id, status, since). Paginated server-side across orgs: pass the previous page's next_cursor back as cursor; an absent next_cursor is the last page.",
			query: []queryParam{
				{name: "org_id", description: "Narrow to the runs of one org (all its teams).", schemaType: "string"},
				{name: "team_id", description: "Narrow to one team's runs. Combines with org_id: a team outside the org answers an empty page.", schemaType: "string"},
				{name: "status", description: "Exact run status (running, queued, paused_waiting_human, paused_operator, finished, failed, failed_resumable, cancelled).", schemaType: "string"},
				{name: "since", description: "Only runs updated at or after this RFC3339 instant.", schemaType: "string"},
				{name: "limit", description: "Page size, 1..500 (default 50).", schemaType: "integer"},
				{name: "cursor", description: "Keyset token from the previous page's next_cursor. A malformed value is refused with 400.", schemaType: "string"},
			},
			errors: map[int]string{400: "Malformed limit, since or cursor", 401: "Authentication required", 403: "Super-admin required", 404: "Unknown org_id", 500: "Run store unavailable"},
		},

		// User administration (super-admin). The detail route is one
		// account's file — provenance, granted memberships, SSO links.
		"GET /api/admin/users": {
			response: struct {
				Users  []UserView `json:"users"`
				Offset int        `json:"offset"`
				Limit  int        `json:"limit"`
				Query  string     `json:"query,omitempty"`
			}{},
		},
		"GET /api/admin/users/{id}":   {response: adminUserDetailView{}},
		"PATCH /api/admin/users/{id}": {request: adminUpdateUserReq{}, response: adminUpdatedUserView{}, credentialAct: true, replayReceipt: true},
		"POST /api/admin/users/{id}/reset-password": {
			response: adminResetPasswordResponse{}, credentialAct: true, replayReceipt: true,
			description: "Issue a temporary password once. An exact replay confirms the reset without returning the password.",
		},
		"POST /api/admin/users/{id}/erase": {
			response:    adminEraseUserResponse{},
			description: "Erase an account by anonymization (GDPR art. 17): the row keeps its id under an erased-<id>@erased.invalid marker with status `erased`; name, password, GitHub orgs, SSO links, memberships, pending invitations, sessions, personal access tokens and push subscriptions go; the audit rows naming the account lose their IP, user agent and address (the invitation rows addressed to it lose the address); the account's personal org is scheduled for the nightly purge. Idempotent: a second call answers 200 with already_erased. Refused on the caller's own account (422 self_erasure) and when the account is the last owner of a shared org (409 last_org_owner).",
			errors:      map[int]string{401: "Authentication required", 403: "Super-admin required", 404: "No such user", 409: "The account is the last owner of an organization: transfer its ownership or delete the organization first", 422: "The caller's own account", 500: "A step of the erasure failed: the message names it; repeat the request"},
		},

		// One org / one team, for anyone who may view them. The pair is
		// what lets a console resolve a tenant by id instead of by the
		// caller's own membership tree.
		"GET /api/orgs/{id}":  {response: orgView{}},
		"GET /api/teams/{id}": {response: teamSummaryView{}},

		// The operator's legal pages (ADR-160) — public reads.
		"GET /api/legal/{slug}": {
			response:    legalDocumentView{},
			description: "Public. One of the operator's legal documents (mentions-legales, confidentialite, cgu, accessibilite) as markdown, with the contact address and the accessibility declaration. 404 for a slug that names no document or one this deployment did not configure; /api/server/info lists the configured ones.",
			errors:      map[int]string{404: "no such legal document, or not published on this deployment", 429: "Rate limit exceeded; Retry-After says when"},
		},

		// Platform LLM credentials (super-admin) — the DB-backed env fallback.
		"GET /api/admin/llm/api-keys": {
			response: struct {
				Keys []apiKeyView `json:"keys"`
			}{},
		},
		"POST /api/admin/llm/api-keys":            {request: createApiKeyReq{}, response: apiKeyView{}},
		"PATCH /api/admin/llm/api-keys/{key_id}":  {request: updateApiKeyReq{}, response: apiKeyView{}},
		"DELETE /api/admin/llm/api-keys/{key_id}": {},

		// Usage-window readings (super-admin) — forget one credential's
		// stored readings after a provider reset the ledger cannot see.
		"DELETE /api/admin/usage-readings/{fingerprint}": {response: usageReadingsClearedView{}},

		// The fleet registry (super-admin) — every live server and runner
		// record, and the engine floor they produce.
		"GET /api/admin/fleet": {response: adminFleetView{}},

		// The maintenance fence as every signed-in user reads it (the studio
		// banner); the full record stays on the super-admin route below.
		"GET /api/me/maintenance": {response: maintenanceNotice{},
			description: "Any signed-in user, with or without an active team. The maintenance fence as the studio banner shows it: fence_launches, and while it is armed the instant it was armed (since) and the operator's reason. Never who armed it. 503 when the maintenance record cannot be read — admission refuses new launches then too.",
			errors:      map[int]string{401: "Authentication required", 403: "X-Iterion-Team names a team the caller has no standing in", 503: "The maintenance record could not be read"}},

		// Platform runtime settings (super-admin) — DB-backed overrides of the
		// operational env vars, effective without restart. Each GET returns the
		// stored record + resolved effective + origin; each PUT applies MERGE
		// semantics with a raw-map body (left untyped) and answers with the GET
		// view.
		"GET /api/admin/settings/usage-caps":           {response: usageCapsView{}},
		"PUT /api/admin/settings/usage-caps":           {response: usageCapsView{}},
		"GET /api/admin/settings/maintenance":          {response: platformcfg.Maintenance{}},
		"PUT /api/admin/settings/maintenance":          {request: maintenanceRequest{}, response: platformcfg.Maintenance{}},
		"GET /api/admin/settings/bot-roles":            {response: botRolesSettingsView{}},
		"PUT /api/admin/settings/bot-roles":            {response: botRolesSettingsView{}},
		"GET /api/admin/settings/sandbox":              {response: sandboxSettingsView{}},
		"PUT /api/admin/settings/sandbox":              {response: sandboxSettingsView{}},
		"GET /api/admin/settings/bot-vars":             {response: botVarsSettingsView{}},
		"PUT /api/admin/settings/bot-vars":             {response: botVarsSettingsView{}},
		"GET /api/admin/settings/platform-credentials": {response: platformCredentialsSettingsView{}},
		"PUT /api/admin/settings/platform-credentials": {response: platformCredentialsSettingsView{}},

		// Tenant routing policies (ADR-121 delivery 2) — the org and team
		// levels of the adaptive-routing fold, org-admin / team-admin
		// managed, CAS on updated_at. The PUT declares NO request schema,
		// like the platform-credentials PUT: its routing field is a
		// one-of(object, null) the generator cannot type (a json.RawMessage
		// renders as a base64 string, which would teach every generated
		// client to send base64).
		"GET /api/orgs/{id}/routing-policy":         {response: routingPolicyView{}},
		"PUT /api/orgs/{id}/routing-policy":         {response: routingPolicyView{}},
		"GET /api/teams/{id}/routing-policy":        {response: routingPolicyView{}},
		"PUT /api/teams/{id}/routing-policy":        {response: routingPolicyView{}},
		"GET /api/admin/run-policy":                 {response: runPolicyView{}},
		"PUT /api/admin/run-policy":                 {response: runPolicyView{}},
		"GET /api/orgs/{id}/run-policy":             {response: runPolicyView{}},
		"PUT /api/orgs/{id}/run-policy":             {response: runPolicyView{}},
		"GET /api/teams/{id}/run-policy":            {response: runPolicyView{}},
		"PUT /api/teams/{id}/run-policy":            {response: runPolicyView{}},
		"GET /api/teams/{id}/bots/{bot}/run-policy": {response: runPolicyView{}},
		"PUT /api/teams/{id}/bots/{bot}/run-policy": {response: runPolicyView{}},

		// Shared-gateway status (super-admin, ADR-167 T2) — per gateway host,
		// the alive runs and subbot trees holding its capacity subject.
		"GET /api/admin/llm/gateway-alive-runs": {
			response:    gatewayAliveRunsView{},
			description: "Super-admin only. Per gateway host (sorted), the alive subbot trees (the iterion_gateway_alive_runs gauge) and alive runs (the run-admission ledger's count) holding its capacity subject gw:<host>, all teams together; the trees alive on the host whose subjects do not name it (unnamed_trees: the host read from the key row each stamped fingerprint names, never from content_boundary.gateway_host; a subbot child judged with its tree); per bot of the tree's root, its trees; and the trees that sealed a gateway key whose host cannot be read (unresolved_trees). Counts and bot ids only. Observe-only: nothing is reserved on a gateway.",
			errors:      map[int]string{401: "Authentication required", 403: "Super-admin required", 500: "The alive runs or the key rows could not be read", 501: "run_store_without_alive_capacity_listing or api_key_store_without_gateway_key_lookup: the instance does not host the reading"},
		},

		// Per-credential usage (super-admin) — cross-tenant spend by
		// tier/fingerprint/repo (query params, not typed by the generator).
		"GET /api/admin/credentials/usage": {response: credentialUsageListView{}},

		// Super-admin org → teams drill-down.
		"GET /api/admin/orgs/{id}/teams": {response: struct {
			Teams []teamSummaryView `json:"teams"`
		}{}},

		// Platform bot overrides (super-admin) — the DB-backed bot catalog.
		"GET /api/admin/bots":        {response: botSourceListView{}},
		"GET /api/admin/bots/{slug}": {response: botSourceView{}},
		"PUT /api/admin/bots/{slug}": {request: botSourcePutReq{}, response: botSourceView{}},
		// The whole-bot deletion takes the same two if-match tokens as the
		// per-file one below: the heaviest write of the family cannot be the
		// one with the weakest guarantee (#2689).
		"DELETE /api/admin/bots/{slug}":    {query: []queryParam{ifMatchVersionParam, botIDParam}},
		"POST /api/admin/bots/{slug}/fork": {request: botSourceForkReq{}, response: botSourceView{}},

		// The program a launch naming a bot runs. Typed because its sha256 is
		// a token of the launch contract: POST /api/runs takes it back as
		// expect_source_sha256, and a client that cannot see it launches
		// unpinned.
		// The bot list is typed: an entry's catalogue fields — `tier` (the
		// manifest's closed maturity set, read-only), category, tags —
		// reach a generated client only through the spec.
		"GET /api/v1/bots": {
			response:    botsListResponse{},
			description: "The discovered bots: the catalog overlaid with the deployment's platform overrides and, with an active team, the team's bots (team > platform > catalog), disabled ones included (enabled=false), each with its vars schema, origin and manifest metadata. `tier` is the manifest's declared maturity (stable, beta, alpha, internal), read-only, absent when the manifest declares none. discovery_errors names each skipped bot source and why.",
		},
		"GET /api/v1/bots/{name}/launch-source": {
			response:    botLaunchSourceResponse{},
			description: "The program a launch naming this bot runs, as the caller's active team resolves it (team row, then platform override, then baked catalog — the launch's own resolution and materialization): the canonical bot id, the tier that serves, the entry source and its parsed document, the preset set the launch applies (the program's presets block overlaid by the bundle's presets/<name>.md), and sha256 — the identity of the WHOLE program the launch compiles (entry source, bundle prompts and presets, fragments, included files: the workflow_hash a run records). A launch form renders its fields from it and, in cloud, pins its launch to that program by posting bot_id with expect_source_sha256 = sha256 to POST /api/runs, which runs that program or refuses 409 bot_source_changed; outside cloud a pin is refused (400 launch_pin_unsupported). The identity does not cover a child bot's program, the skills, the manifest or the bundle's other files. A team's own row is readable by those who may edit the team's bots; a platform override and the baked catalog are readable by any authenticated caller with an active team — nothing confidential belongs in a platform override — except where one is built on a team's own row, which a caller who may not edit that team's bots is refused.",
			errors: map[int]string{
				http.StatusForbidden:           "a bundle the answer draws on is not readable by the caller — the tier that serves the bot, or a bundle a launch freezes with it (the producer of a fragment or of a skill, a child, whether or not the answer carries its text): only a team's own row is refused, to a caller who may not edit that team's bots. The answer names the bundle; launching the bot by id with no pin is unaffected",
				http.StatusNotFound:            "the name resolves on no tier",
				http.StatusUnprocessableEntity: "the bot resolves but not to a launchable program — the refusal a launch of it would draw",
				http.StatusServiceUnavailable:  "a tier did not answer, or the server's concurrent DSL readings are at their bound (dsl_read_admission); retry",
				http.StatusInternalServerError: "the resolution or the reading itself failed",
			},
		},

		// Team bot sources — the SAME handler (listBotSourcesFor), so the same
		// payload, including the shadow fields docs/platform-bots.md promises
		// on this endpoint. Left untyped, that promise had no spec behind it:
		// documented-but-unverifiable is the exact shape this family exists
		// to end.
		"GET /api/teams/{id}/bot-sources": {response: botSourceListView{}},

		// Bot bindings (ADR-018, ADR-147) — the operator's per-bot policy
		// record. A binding of kind `secret` (or kind ABSENT — the pre-kinds
		// wire) makes a stored team-scoped secret resolvable under the name
		// the workflow declares in `secrets:`; a binding of kind `context`
		// pins a git source (context.git_url + context.ref — pin a tag or
		// sha — + context.path, read credential by reference in
		// context.secret_id) whose document materialises as a run attachment
		// of every run of the bot under the name the workflow declares in
		// `attachments:`. The record carries the launch-time readout
		// (degraded_reason / degraded_at): a context that cannot be
		// materialised is skipped loudly, never silently.
		"GET /api/teams/{id}/bots/{bot_id}/bindings": {response: struct {
			Bindings []secrets.BotSecretBinding `json:"bindings"`
		}{}},
		"POST /api/teams/{id}/bots/{bot_id}/bindings": {
			request:        botBindingReq{},
			response:       secrets.BotSecretBinding{},
			responseStatus: http.StatusCreated,
			description:    "Create a bot binding. One workflow name binds once per bot (secret or context alike). A context binding is refused 501 on a deployment that cannot materialise it. A binding chooses which stored team secret every unattended lane of the bot presents under the workflow name, so it takes a live session of a team admin: a personal access token is refused (403), the access token of a revoked session too (401).",
			errors: map[int]string{
				http.StatusBadRequest:     "the payload contradicts its kind (Validate), or secret_id / context.secret_id is not a team-scoped secret of this org",
				http.StatusForbidden:      "admin or owner required, or a personal access token presented",
				http.StatusConflict:       "a binding for this workflow name already exists on this bot",
				http.StatusNotImplemented: "context_binding_not_materialised — a context binding on a deployment with no pinned-source fetcher wired would be an operator-visible no-op",
			},
		},
		"PATCH /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}": {
			request:         botBindingPatchReq{},
			requestOptional: true, // every field is a partial update
			response:        secrets.BotSecretBinding{},
			description:     "Patch a binding's mutable payload (the name it resolves under, the secret or pinned source, the egress hosts). The merged record is re-validated against its kind. The kind itself is immutable — a kind in the request is ignored — and the degraded readout is the engine's: a PATCH neither sets nor clears it. Like the create, it takes a live session: a personal access token is refused (403), the access token of a revoked session too (401).",
			errors: map[int]string{
				http.StatusBadRequest: "the merged record contradicts its kind, or the referenced credential is not bindable",
				http.StatusForbidden:  "admin or owner required, or a personal access token presented",
				http.StatusNotFound:   "no binding with this id on this bot",
				http.StatusConflict:   "the new name is already bound on this bot",
			},
		},
		"DELETE /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}": {
			responseStatus: http.StatusNoContent,
			description:    "Delete a binding. 204 on success. The bot's lanes then present the team's own secret of that workflow name (a binding outranks it), so the delete re-aims them and takes a live session, like the create: a personal access token is refused (403), the access token of a revoked session too (401).",
			errors: map[int]string{
				http.StatusForbidden: "admin or owner required, or a personal access token presented",
				http.StatusNotFound:  "no binding with this id on this bot",
			},
		},

		// The per-file writes of a bundle, and the if-match token they read.
		// The PUT takes it in its body; the DELETE carries no body of its own
		// and takes it in the query. Both are declared: a client generated
		// from a spec that hid the token would fall back to last-write-wins
		// and overwrite a concurrent editor with no error anywhere.
		"PUT /api/teams/{id}/bot-sources/{slug}/files/{path...}": {
			request:  botSourceFilePutReq{},
			response: botSourceView{},
		},
		"DELETE /api/teams/{id}/bot-sources/{slug}/files/{path...}": {
			response: botSourceView{},
			query:    []queryParam{ifMatchVersionParam, botIDParam},
		},
		"PUT /api/admin/bots/{slug}/files/{path...}": {
			request:  botSourceFilePutReq{},
			response: botSourceView{},
		},
		"DELETE /api/admin/bots/{slug}/files/{path...}": {
			response: botSourceView{},
			query:    []queryParam{ifMatchVersionParam, botIDParam},
		},

		// The WHOLE-bot deletion, on the same two tokens as the per-file one
		// above: a bodyless route, so the tokens ride the query. A client
		// generated from a spec that hid them would delete a bot it never
		// read with no error anywhere (#2689).
		"DELETE /api/teams/{id}/bot-sources/{slug}": {
			query: []queryParam{ifMatchVersionParam, botIDParam},
		},

		// Forge integrations (connections + self-service OAuth/GitHub apps).
		"GET /api/teams/{id}/forge/connections": {
			response: struct {
				Connections []forge.Connection `json:"connections"`
			}{},
		},
		// Connector connections (ADR-098, #2759): a tenant's pkg/connection
		// records. The response DTO never carries a credential.
		"GET /api/teams/{id}/connections": {
			response: struct {
				Connections []connectionDTO `json:"connections"`
			}{},
			query: []queryParam{{
				name:        "connector",
				description: "Restrict the listing to one connector id (e.g. forgejo). Absent lists every connector's connections.",
				schemaType:  "string",
			}},
		},
		"POST /api/teams/{id}/connections": {request: connectionCreateReq{}, response: connectionDTO{}},
		"GET /api/teams/{id}/connections/{conn_id}": {
			response: connectionDTO{},
			errors:   map[int]string{404: "connection not found (including another tenant's)"},
		},
		// The two re-aims of a team token's channel: each asks the
		// derivation chokepoint what the token's mint asks
		// (gatedRouteChokepointCodes carries their 401 and 403).
		"PATCH /api/teams/{id}/webhooks/{webhook_id}": {
			description: "Team admin. Updates a webhook: its forge host (forge_base_url), the stored keys and secrets it spends (key_overrides, secret_overrides), its connector binding and its delivery settings. The update re-aims the channel the webhook token opened, so it takes a live session, as the create and the rotate do: a personal access token is refused (403), the access token of a revoked session too (401).",
		},
		"POST /api/teams/{id}/triggers": {
			description: "Member rung; a team admin for a subscription that pins a key or a secret (key_overrides, secret_overrides). A pin chooses which stored credential every fire spends, so a create that carries one takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). An unpinned subscription stays open to a personal access token.",
		},
		"PUT /api/teams/{id}/triggers/{sub}": {
			description: "Member rung; a team admin for a write that decides a subscription's credential pins (it changes the pins, or anything but the enabled flag of a pinned row). Such a write takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). Pausing or resuming, and editing an unpinned row, stay open to a personal access token.",
		},
		"POST /api/v1/triggers": {
			description: "Member rung; a team admin for a subscription that pins a key or a secret (key_overrides, secret_overrides). A pin chooses which stored credential every fire spends, so a create that carries one takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). An unpinned subscription stays open to a personal access token.",
		},
		"PUT /api/v1/triggers/{id}": {
			description: "Member rung; a team admin for a write that decides a subscription's credential pins (it changes the pins, or anything but the enabled flag of a pinned row). Such a write takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). Pausing or resuming, and editing an unpinned row, stay open to a personal access token.",
		},
		"PATCH /api/teams/{id}/secrets/{secret_id}": {
			description: "Team admin. Renames or rotates a team secret. A team secret's name is the workflow secret name every lane of the team resolves it under (forge_token for the webhook lanes), so a rename takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). Rotating the value of a secret a lane presents to a forge — named forge_token, gitlab_token, github_token or a forge.secret a bot of the team declares, or bound or pinned under one of those names — takes a live session too; every other rotation stays open to a personal access token.",
		},
		"POST /api/teams/{id}/secrets": {
			description: "Team admin. Creates a team secret. A secret named forge_token, gitlab_token, github_token or the forge.secret a bot of the team declares is what every lane with no pin or binding for that name presents to the forge, so creating one takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). Any other name stays open to a personal access token.",
		},
		"DELETE /api/teams/{id}/secrets/{secret_id}": {
			description: "Team admin. Deletes a team secret and clears the pins that named it. Every lane that pinned, bound or named the secret then falls through to the next candidate, so the delete takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). 404 on a row that is absent or tenant-hidden.",
		},
		"DELETE /api/me/secrets/{secret_id}": {
			description: "Deletes a secret the caller may mutate: a personal secret, or a team secret of a team the caller administers. Deleting a team secret takes a live session — a personal access token is refused (403), the access token of a revoked session too (401); a personal secret's delete stays open to a personal access token. 404 on a row that is absent or tenant-hidden.",
		},
		"PATCH /api/me/secrets/{secret_id}": {
			description: "Renames or rotates a secret the caller may mutate: a personal secret, or a team secret of a team the caller administers. The rename of a team secret takes a live session — a personal access token is refused (403), the access token of a revoked session too (401); so does the rotation of a team secret a lane presents to a forge (named, bound or pinned as forge_token, gitlab_token, github_token or a bot's forge.secret); a personal secret's rename and rotation, and every other rotation, stay open to a personal access token.",
		},
		"PATCH /api/teams/{id}/forge/connections/{conn_id}": {
			description: "Team admin. One of webhook_base_url, security_read_enabled or pat per request. Pinning a non-empty webhook_base_url takes a live session: the next reconcile re-registers every hook of the connection, durable secret included, at that base, so a personal access token is refused (403) and the access token of a revoked session too (401). Clearing the pin (\"\") and the two other fields stay open to a personal access token.",
		},
		"PATCH /api/teams/{id}/connections/{conn_id}": {
			request: connectionPatchReq{}, response: connectionDTO{}, requestOptional: true,
			errors: map[int]string{404: "connection not found (including another tenant's)"},
		},
		"DELETE /api/teams/{id}/connections/{conn_id}": {
			errors: map[int]string{404: "connection not found (including another tenant's)"},
		},
		"POST /api/teams/{id}/forge/connections": {request: forgeConnectReq{}, response: forgeConnectResp{}},
		"GET /api/teams/{id}/forge/connections/{conn_id}/repos": {
			response: struct {
				Repos []forge.RepoSummary `json:"repos"`
			}{},
		},
		// The team ⇄ project-board binding (ADR-097). Typed so the generated
		// client sees the effective status map and the coverage report, which
		// the settings card renders rather than re-deriving.
		"GET /api/teams/{id}/board-binding": {response: forge.BoardBinding{}},
		"PUT /api/teams/{id}/board-binding": {
			request: boardBindingReq{}, response: forge.BoardBinding{},
			description: "Team admin. Binds or re-binds the team to a forge project board, resolving the board with the named connection. The binding chooses which stored connection the sync worker writes through, and to which board, on every pass, so it takes a live session: a personal access token is refused (403), the access token of a revoked session too (401).",
		},
		"DELETE /api/teams/{id}/board-binding": {},

		"GET /api/teams/{id}/forge/oauth-apps": {
			response: struct {
				Apps []forge.ForgeOAuthApp `json:"apps"`
			}{},
		},
		"DELETE /api/admin/orgs/{id}":       {response: orgView{}},
		"POST /api/admin/orgs/{id}/restore": {response: orgView{}},
		"POST /api/admin/orgs/{id}/status":  {request: setOrgStatusReq{}, response: orgView{}},

		// Run console — the studio's run list / snapshot / child-subtree /
		// IR-overlay reads. Typed so the generated client sees the subbot
		// projection (WireNode.source/isolated, parent_node_id — C2/C3).
		"GET /api/runs": {
			response: struct {
				Runs []runview.RunSummary `json:"runs"`
			}{},
		},
		"GET /api/runs/{id}":            {response: runview.RunSnapshot{}},
		"GET /api/runs/{id}/diagnostic": {response: runview.DiagnosticProjection{}},
		"GET /api/runs/{id}/children": {
			response: struct {
				Runs []runview.RunSummary `json:"runs"`
			}{},
		},
		"GET /api/runs/{id}/workflow": {response: runview.WireWorkflow{},
			query:  []queryParam{{name: "attempt", schemaType: "string", description: "Immutable attempt snapshot ID; omitted selects the current attempt."}},
			errors: map[int]string{404: "Run, attempt snapshot, or legacy bot source is unavailable (error_code and source identify the missing provenance)."},
		},
		"POST /api/runs/preview-cost": {
			request:  previewCostRequest{},
			response: previewCostResponse{},
		},
		"POST /api/runs/{id}/resume": {request: resumeRunRequest{}},

		// Model registry — known x usable x capabilities x pricing. Typed so
		// the studio's picker (and every LaunchView node row) reads the same
		// shape the CLI prints.
		"GET /api/models":                  {response: modelcatalog.Catalog{}},
		"GET /api/v1/preferences/model":    {response: modelPrefResponse{}},
		"PUT /api/v1/preferences/model":    {request: modelPrefRequest{}, response: modelPrefResponse{}},
		"DELETE /api/v1/preferences/model": {response: modelPrefResponse{}},
		"GET /api/backends/detect":         {response: detect.Report{}},

		// Model capabilities — the limits and published prices a model
		// picker captions its selection with.
		"GET /api/model-capabilities": {response: modelCapabilitiesResponse{}},

		// Global pipeline board — a single execution projection of every
		// root pipeline (ADR-074). Additive to the native backlog (/board).
		"GET /api/v1/pipeline-board": {response: PipelineBoardResponse{}},
		"POST /api/v1/pipeline-board/tasks": {
			request:  pipelineBoardTaskRequest{},
			response: native.Issue{},
		},
		"POST /api/v1/pipeline-board/tasks/{id}/ready": {
			request:  pipelineBoardReadyRequest{},
			response: native.Issue{},
		},
		"PATCH /api/v1/pipeline-board/tasks/{id}": {
			request:  pipelineBoardUpdateRequest{},
			response: native.Issue{},
		},
		// The reset body is optional; `fresh` is what makes the restart
		// deterministic (the last-run pointer is dropped, so no launch
		// authority can resume the run being discarded).
		"POST /api/v1/pipeline-board/tasks/{id}/reset": {
			request:  pipelineBoardResetRequest{},
			response: native.Issue{},
		},
		"GET /api/v1/pipeline-board/tasks/{id}/dependency-graph": {response: DependencyGraphResponse{}},
		"GET /api/v1/native/issues/{id}/dependency-graph":        {response: DependencyGraphResponse{}},
		"POST /api/v1/pipeline-board/bulk/ready": {
			request:  pipelineBulkReadyRequest{},
			response: pipelineBulkReadyResponse{},
		},
		"POST /api/v1/pipeline-board/bulk/delete": {
			request:  pipelineBulkDeleteRequest{},
			response: pipelineBulkDeleteResponse{},
		},
		"POST /api/v1/pipeline-board/bulk/recompute-deps": {
			request:  pipelineRecomputeDepsRequest{},
			response: pipelineRecomputeDepsResponse{},
		},

		// Trigger subscriptions — the standing launch orders. Typed on the
		// READ routes because the record now reports the OUTCOME of the run
		// it launched (last_run_id/status/error/error_code/at, #1501) beside
		// the launch-time last_error: a subscription that fired and whose run
		// died must not read like one that fired and worked, and a client
		// generated from an untyped spec cannot see the difference at all.
		// The writes stay untyped — they carry no outcome, and their request
		// body (triggerSubscriptionReq) accepts matcher shapes the generator
		// would flatten into a wrong contract.
		"GET /api/v1/triggers": {
			response: struct {
				Subscriptions []trigger.Subscription `json:"subscriptions"`
			}{},
		},
		"GET /api/v1/triggers/{id}": {response: trigger.Subscription{}},

		"POST /api/teams/{id}/forge/oauth-apps": {
			request: forgeOAuthAppReq{}, response: forge.ForgeOAuthApp{},
			description: "Team admin. Registers the team's forge OAuth app (manual, auto or auto_from_connection). A non-empty webhook_base_url is the hook base every connection made through the app inherits, so it takes a live session: a personal access token is refused (403), the access token of a revoked session too (401). An app with no hook base stays open to a personal access token.",
		},
		// Platform forge OAuth apps (super-admin): the deployment's own
		// registrations, inherited by every team's connect flow.
		"GET /api/admin/forge/oauth-apps": {
			response: struct {
				Apps []forge.ForgeOAuthApp `json:"apps"`
			}{},
		},
		"POST /api/admin/forge/oauth-apps": {
			request: adminForgeOAuthAppReq{}, response: forge.ForgeOAuthApp{},
			description: "Super-admin. Registers a platform forge OAuth app every team's connect flow inherits. A non-empty webhook_base_url is the hook base every connection made through the app inherits, so it takes a live session: a personal access token is refused (403).",
		},
		"DELETE /api/admin/forge/oauth-apps/{app_id}": {},
		"POST /api/teams/{id}/forge/oauth-apps/github-manifest": {
			request: forgeOAuthAppReq{},
			response: struct {
				PostURL  string `json:"post_url"`
				Manifest any    `json:"manifest"`
				State    string `json:"state"`
			}{},
		},

		"GET /api/teams/{id}/forge/repos": {
			response: struct {
				Repos []forgeTeamRepo `json:"repos"`
			}{},
		},
		"POST /api/teams/{id}/forge/repos": {
			request: forgeCreateRepoReq{},
			response: struct {
				Repo     forge.RepoSummary `json:"repo"`
				CloneURL string            `json:"clone_url"`
			}{},
		},
		"GET /api/teams/{id}/forge/connections/{conn_id}/health": {
			response: forgeConnectionHealth{},
		},
		"POST /api/teams/{id}/forge/connections/{conn_id}/avatar": {request: forgeAvatarReq{}, response: forgeAvatarResp{}, requestOptional: true},
	}
	maps.Copy(out, agoraSchemas())
	maps.Copy(out, llmGatewaySchemas())
	return out
}

// schemaGen builds OpenAPI 3.1 schemas, collecting named struct schemas into a
// reusable components map and referencing them with $ref so generators emit
// named types. Anonymous structs are inlined.
type schemaGen struct {
	components map[string]any          // schema name → JSON Schema
	names      map[reflect.Type]string // type → assigned component name (dedupe + cycle guard)
}

func newSchemaGen() *schemaGen {
	return &schemaGen{components: map[string]any{}, names: map[reflect.Type]string{}}
}

var timeType = reflect.TypeOf(time.Time{})

// schema returns the JSON Schema for a value (passed as a zero value). For named
// structs it registers a component and returns a $ref.
func (g *schemaGen) schema(v any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	return g.schemaForType(reflect.TypeOf(v))
}

func (g *schemaGen) schemaForType(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.Pointer:
		// Unwrap; a pointer field is simply optional/nullable.
		return g.schemaForType(t.Elem())
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 { // []byte → base64 string
			return map[string]any{"type": "string", "format": "byte"}
		}
		return map[string]any{"type": "array", "items": g.schemaForType(t.Elem())}
	case reflect.Map:
		return map[string]any{
			"type":                 "object",
			"additionalProperties": g.schemaForType(t.Elem()),
		}
	case reflect.Struct:
		if t == timeType {
			return map[string]any{"type": "string", "format": "date-time"}
		}
		if t.Name() == "" { // anonymous struct → inline
			return g.objectSchema(t)
		}
		return g.refForStruct(t)
	case reflect.Interface:
		return map[string]any{} // any
	default:
		return map[string]any{}
	}
}

// refForStruct registers (once) a named struct as a component and returns a $ref
// to it. The placeholder registered before recursion makes recursive types safe.
func (g *schemaGen) refForStruct(t reflect.Type) map[string]any {
	name, ok := g.names[t]
	if !ok {
		name = g.uniqueName(t)
		g.names[t] = name
		g.components[name] = map[string]any{} // placeholder (cycle guard)
		g.components[name] = g.objectSchema(t)
	}
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

// uniqueName assigns a component name, disambiguating same-named types from
// different packages with a package-suffix.
func (g *schemaGen) uniqueName(t reflect.Type) string {
	base := t.Name()
	taken := false
	for _, n := range g.names {
		if n == base {
			taken = true
			break
		}
	}
	if !taken {
		return base
	}
	pkg := t.PkgPath()
	if i := strings.LastIndexByte(pkg, '/'); i >= 0 {
		pkg = pkg[i+1:]
	}
	if pkg != "" {
		pkg = strings.ToUpper(pkg[:1]) + pkg[1:]
	}
	return pkg + base
}

// objectSchema reflects a struct's exported fields into an object schema,
// honoring json tags (name, omitempty, "-") and flattening embedded structs.
func (g *schemaGen) objectSchema(t reflect.Type) map[string]any {
	props := map[string]any{}
	var required []string
	g.collectFields(t, props, &required)
	obj := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		obj["required"] = required
	}
	return obj
}

func (g *schemaGen) collectFields(t reflect.Type, props map[string]any, required *[]string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" { // unexported
			continue
		}
		tag := f.Tag.Get("json")
		name, opts := parseJSONTag(tag)
		if name == "-" {
			continue
		}
		// Embedded struct without a json name → flatten its fields (Go's
		// encoding/json promotion).
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct && ft != timeType {
				g.collectFields(ft, props, required)
				continue
			}
		}
		if name == "" {
			name = f.Name
		}
		props[name] = g.schemaForType(f.Type)
		// Required = no omitempty and not a pointer (pointers are optional).
		// A field tagged openapi:"optional" is optional in the generated
		// schema alone: the wire type keeps emitting it on the answers that
		// resolve it, and omits it only on the refusals that cannot.
		if !strings.Contains(opts, "omitempty") && f.Type.Kind() != reflect.Pointer && f.Tag.Get("openapi") != "optional" {
			*required = append(*required, name)
		}
	}
}

func parseJSONTag(tag string) (name, opts string) {
	if tag == "" {
		return "", ""
	}
	if i := strings.IndexByte(tag, ','); i >= 0 {
		return tag[:i], tag[i+1:]
	}
	return tag, ""
}
