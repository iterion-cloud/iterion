package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
)

const (
	requestBodyTimeoutEnv     = "ITERION_REQUEST_BODY_TIMEOUT"
	defaultRequestBodyTimeout = 30 * time.Second
	defaultBodyBytes          = 10 << 20 // httpx.DecodeJSON's ceiling
)

// Every registrar (raw subtrees included) records its policy alongside
// the exact mux pattern. An unlisted body gets the JSON bound, never an
// unbounded read. A handler can impose a smaller semantic limit.
type requestPolicy struct {
	public, write, streaming bool
	policyEndpoint           bool
	limit                    int64
	target                   string
	category                 mfa.Category
	landing                  mfa.ScopeKind
	operation                mfa.Operation
}

func admissionPolicy(method, path string) requestPolicy {
	p := requestPolicy{public: isPublicPath(path), write: isStateChangingMethod(method), limit: defaultBodyBytes}
	// Exceptions are exact registered operations. The account-wide
	// revocation also guards its link delta inside the transaction.
	switch method + " " + path {
	case "GET /api/auth/me", "GET /api/me/mfa/policy":
		p.operation = mfa.ReadOwnProfile
	case "POST /api/me/sessions/revoke-all", "DELETE /api/me/tokens/{token_id}", "POST /api/me/tokens/{token_id}/disable", "POST /api/me/tokens/{token_id}/purge",
		"DELETE /api/me/agora/devices/{device_id}":
		p.operation = mfa.RevokeAccess
	case "POST /api/me/mfa/totp/begin", "POST /api/me/mfa/totp/finish", "GET /api/me/mfa/link-proofs", "POST /api/me/mfa/link-proofs":
		p.operation = mfa.EnrollFactor
	case "POST /api/me/mfa/step-up/verify", "POST /api/auth/mfa/verify", "GET /api/me/sso/{provider}/link/start",
		"POST /api/me/mfa/step-up/email-otp", "POST /api/auth/mfa/email-otp":
		p.operation = mfa.ProveHeldFactor
	case "POST /api/auth/logout":
		p.operation = mfa.SignOutCurrent
	}
	switch {
	case teamIDRoutePattern(path):
		p.landing = mfa.ScopeTeam
	case path == "/api/orgs/{id}" || strings.HasPrefix(path, "/api/orgs/{id}/"):
		p.landing = mfa.ScopeOrg
	case strings.HasPrefix(path, "/api/me/"):
		p.landing = mfa.ScopeAccount
	case path == "/api/gateway" || strings.HasPrefix(path, "/api/gateway/"):
		p.landing = mfa.ScopePlatform // its administrators are not all super-admins
	}
	switch path {
	case "/api/teams/{id}/mfa/policy", "/api/orgs/{id}/mfa/policy":
		p.policyEndpoint, p.category = true, mfa.SignInConfig
	case "/api/admin/mfa/policy", "/api/admin/users/{id}/mfa/exemption":
		p.policyEndpoint, p.category = true, mfa.Platform
		if p.write && path == "/api/admin/users/{id}/mfa/exemption" {
			p.target = "id"
		}
	case "/api/me/mfa/policy":
		p.policyEndpoint = true
	case "/api/orgs/{id}/sso/providers/{provider_id}/trust":
		p.policyEndpoint, p.category, p.limit = true, mfa.SignInConfig, maxTrustBodyBytes
	case "/api/admin/sso/providers", "/api/admin/sso/providers/{provider}/trust":
		p.policyEndpoint, p.category, p.limit = true, mfa.Platform, maxTrustBodyBytes
	}
	// A public caller can consume a flow or authenticate with the
	// request itself, including on GET (and the HEAD served by it).
	if p.public && strings.HasPrefix(path, "/api/") || strings.HasSuffix(path, "/start") || strings.HasSuffix(path, "/callback") {
		p.write = true
	}
	// A GET that upgrades into a state-changing stream is a write, not an
	// ordinary read: the run socket accepts mutating envelopes (cancel,
	// pause, answer, queue edits) after the upgrade, the shell opens a PTY
	// in the run worktree and the CDP bridge attaches to the run's browser.
	// Its automatic HEAD is counted as a write with it.
	switch method + " " + path {
	case "GET /api/ws/runs/{id}", "GET /api/ws/runs/{id}/shell", "GET /api/runs/{id}/browser/cdp":
		p.write = true
	}
	switch {
	case path == "/api/me/mfa" || strings.HasPrefix(path, "/api/me/mfa/") || path == "/api/auth/mfa/verify" || path == "/api/auth/mfa/email-otp":
		p.landing, p.category = mfa.ScopeAccount, mfa.AccountSecurity
	case path == "/api/auth/invitations/accept":
		p.public = false
		p.category = mfa.Members
		p.landing = mfa.ScopeTeam // invitation, not the current team
	case strings.HasPrefix(path, "/api/webhooks/deliveries/") && strings.HasSuffix(path, "/retry"):
		p.public = false
		p.category = mfa.Platform
		p.landing = mfa.ScopePlatform
	case strings.HasPrefix(path, "/api/webhooks/"):
		p.limit = maxWebhookBodyBytes
	case path == "/api/auth/desktop/exchange" || path == "/api/auth/agora/exchange":
		p.limit = 4 << 10
	case path == "/api/config-share/{id}/config":
		p.limit = 128 << 10
	case isAgoraPath(path):
		p.limit = agoraSmallBody
	case path == "/api/memory/doc" && method == "PUT":
		p.limit = knowledge.DefaultMaxDocumentSize
	case path == "/api/teams/{id}/bot-sources/{slug}" || path == "/api/teams/{id}/bot-sources/{slug}/files/{path...}":
		p.limit = maxBotSourceBody
	case path == "/api/teams/{id}/bot-sources/{slug}/import" || path == "/api/runs/uploads" || path == "/api/v1/bots/upload" || path == "/api/memory/import":
		p.streaming = method == "POST"
	}
	if !p.write {
		return p
	}
	switch method + " " + path {
	case "PUT /api/teams/{id}/bot-sources/{slug}",
		"DELETE /api/teams/{id}/bot-sources/{slug}",
		"PUT /api/teams/{id}/bot-sources/{slug}/files/{path...}",
		"DELETE /api/teams/{id}/bot-sources/{slug}/files/{path...}",
		"POST /api/teams/{id}/bot-sources/{slug}/fork",
		"POST /api/teams/{id}/bot-sources/{slug}/import",
		"POST /api/v1/bots",
		"POST /api/v1/assistant/authoring/commit",
		"POST /api/teams/{id}/forge/repo-bots",
		"PATCH /api/teams/{id}/forge/repo-bots/{integration_id}",
		"DELETE /api/teams/{id}/forge/repo-bots/{integration_id}",
		"PUT /api/teams/{id}/forge/repo-bots/{integration_id}/routing",
		"POST /api/teams/{id}/forge/repo-bots/{integration_id}/subscriptions/sync",
		"POST /api/orgs/{id}/provision-approvals/{approval_id}/approve",
		"POST /api/orgs/{id}/provision-approvals/{approval_id}/reject",
		"POST /api/teams/{id}/forge/connections/{conn_id}/refresh",
		"POST /api/teams/{id}/forge/oauth-apps",
		"DELETE /api/teams/{id}/forge/oauth-apps/{app_id}",
		"PATCH /api/orgs/{id}/credential-audience",
		"POST /api/teams/{id}/forge/connections",
		"POST /api/teams/{id}/forge/connections/{conn_id}/reauthorize",
		"PATCH /api/teams/{id}/forge/connections/{conn_id}",
		"DELETE /api/teams/{id}/forge/connections/{conn_id}",
		"POST /api/teams/{id}/forge/oauth-apps/github-manifest",
		"DELETE /api/me/pool/entries/{pledge}",
		"DELETE /api/me/pool/{source}/{ref}",
		"DELETE /api/orgs/{id}/pool-attachment",
		"DELETE /api/pools/{id}",
		"DELETE /api/pools/{id}/entries/{pledge}",
		"DELETE /api/teams/{id}/bots/{bot}/pool-attachment",
		"DELETE /api/teams/{id}/pool-attachment",
		"POST /api/me/pools",
		"POST /api/orgs/{id}/pools",
		"POST /api/pools/{id}/entries/import",
		"POST /api/pools/{id}/entries/{pledge}/reset",
		"PUT /api/me/pool/{source}/{ref}",
		"PUT /api/orgs/{id}/pool-attachment",
		"PUT /api/pools/{id}",
		"PUT /api/pools/{id}/entries",
		"PUT /api/teams/{id}/bots/{bot}/pool-attachment",
		"PUT /api/teams/{id}/pool",
		"PUT /api/teams/{id}/pool-attachment",
		"POST /api/teams/{id}/schedules",
		"PATCH /api/teams/{id}/schedules/{sid}",
		"DELETE /api/teams/{id}/schedules/{sid}",
		"PATCH /api/teams/{id}/config-editor/shares/{sid}/schedule",
		"POST /api/teams/{id}/triggers",
		"PUT /api/teams/{id}/triggers/{sub}",
		"DELETE /api/teams/{id}/triggers/{sub}",
		"POST /api/teams/{id}/bots/{name}/triggers/from-invocation",
		"POST /api/v1/triggers",
		"PUT /api/v1/triggers/{id}",
		"DELETE /api/v1/triggers/{id}",
		"POST /api/v1/bots/{name}/triggers/from-invocation",
		"DELETE /api/teams/{id}/board-binding",
		"DELETE /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}",
		"DELETE /api/teams/{id}/config-shares/{sid}",
		"DELETE /api/teams/{id}/connections/{conn_id}",
		"DELETE /api/teams/{id}/plugin-sources/{source_id}",
		"DELETE /api/teams/{id}/webhooks/{webhook_id}",
		"PATCH /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}",
		"PATCH /api/teams/{id}/connections/{conn_id}",
		"PATCH /api/teams/{id}/plugin-sources/{source_id}",
		"PATCH /api/teams/{id}/webhooks/{webhook_id}",
		"POST /api/teams/{id}/bots/{bot_id}/bindings",
		"POST /api/teams/{id}/config-shares",
		"POST /api/teams/{id}/config-shares/{sid}/rotate",
		"POST /api/teams/{id}/connections",
		"POST /api/teams/{id}/plugin-sources",
		"POST /api/teams/{id}/webhooks",
		"POST /api/teams/{id}/webhooks/{webhook_id}/rotate",
		"PUT /api/orgs/{id}/routing-policy",
		"PUT /api/teams/{id}/board-binding",
		"PUT /api/teams/{id}/routing-policy":
		p.category = mfa.Credentials
	}
	switch {
	case path == "/api/me/mfa/step-up/verify" || path == "/api/me/mfa/step-up/email-otp" || p.operation == mfa.RevokeAccess && path != "/api/me/sessions/revoke-all":
		p.category = ""
	case path == "/api/teams/{id}" && method == "DELETE" || path == "/api/teams" || path == "/api/orgs/{id}/teams":
		p.category = mfa.Members
	case path == "/api/teams/{id}" && method == "PATCH" || path == "/api/teams/{id}/status" && method == "POST" ||
		path == "/api/teams/{id}/run-visibility" && method == "PUT" || path == "/api/orgs/{id}/teams/{team_id}/caps" && method == "PATCH":
		p.category = mfa.Members
	case path == "/api/teams/{id}/forge/integrations/{iid}" && method == "PATCH":
		p.category = mfa.Credentials
	case method == "PUT" && (path == "/api/orgs/{id}/run-policy" || path == "/api/teams/{id}/run-policy" || path == "/api/teams/{id}/bots/{bot}/run-policy"):
		p.category = mfa.Platform // only on an override
	case path == "/api/orgs/{id}/settings" && method == "PATCH":
		p.category = mfa.OrgSettings
	case strings.HasPrefix(path, "/api/me/oauth/") || strings.HasPrefix(path, "/api/teams/{id}/oauth/") || strings.HasPrefix(path, "/api/orgs/{id}/oauth/"):
		p.category = mfa.Credentials
	case strings.HasPrefix(path, "/api/me/api-keys") || strings.HasPrefix(path, "/api/me/secrets") || strings.HasPrefix(path, "/api/teams/{id}/api-keys") || strings.HasPrefix(path, "/api/teams/{id}/secrets") || strings.HasPrefix(path, "/api/orgs/{id}/api-keys"):
		p.category = mfa.Credentials
	case path == "/api/teams/{id}/config-editor/shares/{sid}/config" || path == "/api/teams/{id}/config-editor/shares/{sid}/editorial/{turn}/approve":
		p.category = mfa.Platform // only on an override
	case path == "/api/orgs/{id}/price-feeds" || path == "/api/teams/{id}/price-feeds" || path == "/api/orgs/{id}/price-feeds/sync" || path == "/api/teams/{id}/price-feeds/sync":
		if p.write {
			p.category = mfa.Platform
		}
	case path == "/api/v1/marketplace/submit" || path == "/api/v1/marketplace/moderation/{slug}/approve" || path == "/api/v1/marketplace/moderation/{slug}/reject":
		// The listing determines whether a platform override is needed.
		p.category = mfa.Platform
	case path == "/api/gateway" || strings.HasPrefix(path, "/api/gateway/"):
		p.category = mfa.Platform
	case strings.HasPrefix(path, "/api/orgs/{id}/gateway/"):
		p.category = mfa.OrgSettings
	case strings.HasPrefix(path, "/api/teams/{id}/gateway/"):
		p.category = mfa.Credentials
	case path == "/api/admin/users/{id}" || path == "/api/admin/users/{id}/gateway-admin" || path == "/api/admin/users/{id}/reset-password" || path == "/api/admin/users/{id}/erase" || path == "/api/admin/users/{id}/sessions/revoke-all":
		p.landing, p.category = mfa.ScopePlatform, mfa.Platform
		p.target = "id"
	case path == "/api/teams/{id}/members/{user_id}" || path == "/api/orgs/{id}/members/{user_id}":
		p.target = "user_id"
		p.category = mfa.Members
	case method != "GET" && strings.Contains(path, "/invitations"):
		p.category = mfa.Members
	case strings.HasPrefix(path, "/api/orgs/{id}/sso/"):
		p.category = mfa.SignInConfig
	case path == "/api/me/gateway-provision-tokens" || strings.HasPrefix(path, "/api/me/tokens") || strings.HasPrefix(path, "/api/me/agora/"):
		p.landing, p.category = mfa.ScopeAccount, mfa.Credentials
	case strings.HasPrefix(path, "/api/me/sso/") || path == "/api/me/password" || path == "/api/me/email" || path == "/api/me/sessions/revoke-all" ||
		strings.HasPrefix(path, "/api/me/devices") ||
		path == "/api/auth/password/change" || path == "/api/auth/password/reset/confirm" || path == "/api/auth/email/confirm":
		p.landing, p.category = mfa.ScopeAccount, mfa.AccountSecurity
	}
	return p
}

func (s *Server) requestPolicy(r *http.Request) requestPolicy {
	pattern := s.routePattern(r)
	if pattern == "" || pattern == "/" || pattern == "GET /" {
		// Tests can supply an unregistered handler. A mux fallback such
		// as the SPA root must not open unknown /api paths.
		return admissionPolicy(r.Method, r.URL.Path)
	}
	s.mux.mu.RLock()
	p, ok := s.mux.policies[pattern]
	s.mux.mu.RUnlock()
	if !ok {
		return admissionPolicy(r.Method, r.URL.Path)
	}
	switch pattern {
	case "POST /api/agora/v0/logs/{log}/entries", "POST /api/agora/v0/key-packages":
		p.limit = s.agoraPayloadBody()
	}
	if p.streaming {
		max := applyUploadDefaults(s.cfg).MaxUploadSize
		switch pattern {
		case "POST /api/memory/import":
			p.limit = max
		case "POST /api/teams/{id}/bot-sources/{slug}/import":
			p.limit = botImportArchiveLimit(max) + (16 << 10)
		default:
			p.limit = max + (16 << 10)
		}
	}
	return p
}

type bodyPreparedKey struct{}

// prepareRequest runs exactly once in the outer pass, after verifying
// the presented credential and before resolving its owner or standing.
// A stream retains its bounds until the handler returns. A buffered body
// is replayed byte-for-byte, including webhook signature inputs.
func (s *Server) prepareRequest(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	done := func() {}
	if r.Context().Value(bodyPreparedKey{}) != nil {
		return r, done, true
	}
	policy := s.requestPolicy(r)
	// Every API request carries its sign-in observations for the adaptive
	// risk seam: the remember-device cookie, client network, user agent and
	// the TLS key-exchange class measured by the server.
	r = r.WithContext(auth.WithRiskInputs(r.Context(), auth.RiskInputs{
		DeviceToken: s.deviceCookie(r), Network: s.clientIP(r), UserAgent: r.UserAgent(), Transport: s.factorTransport(r),
	}))
	r = r.WithContext(context.WithValue(r.Context(), bodyPreparedKey{}, true))
	if r.Body != nil && r.Body != http.NoBody {
		finish, ok := s.readRequestBody(w, r, policy)
		if !ok {
			return r, done, false
		}
		done = finish
	}
	if policy.write && (!policy.public || policy.category != "" || strings.HasPrefix(r.URL.Path, "/api/auth/")) {
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) > 1 {
			done()
			s.authError(w, r, auth.ErrIdempotencyKeyMismatch)
			return r, func() {}, false
		}
		ctx, err := auth.WithActID(r.Context(), r.Header.Get("Idempotency-Key"))
		if err != nil {
			done()
			s.authError(w, r, err)
			return r, func() {}, false
		}
		r = r.WithContext(ctx)
		// Even a redirect or a 204 names the act. The standard header
		// also works across proxies that discard underscored field names.
		w.Header().Set("Idempotency-Key", auth.ActID(ctx))
		w.Header().Set("act_id", auth.ActID(ctx))
		w.Header().Add("Access-Control-Expose-Headers", "Idempotency-Key, act_id")
	}
	return r, done, true
}

// readRequestBody owns the connection read deadline only while consuming
// the request. In-process transports without a deadline use Request.Body's
// contract that a concurrent Close unblocks a pending Read.
func (s *Server) readRequestBody(w http.ResponseWriter, r *http.Request, p requestPolicy) (func(), bool) {
	noop := func() {}
	refuse := func(status int, format string, args ...any) {
		if !s.agoraBodyRefused(w, r, p, status) {
			httpError(w, status, format, args...)
		}
	}
	if r.ContentLength > p.limit {
		refuse(http.StatusRequestEntityTooLarge, "request body exceeds %d bytes", p.limit)
		return noop, false
	}
	timeout := s.requestBodyTimeout
	if timeout <= 0 {
		timeout = defaultRequestBodyTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	deadline, _ := ctx.Deadline()
	ctl := http.NewResponseController(w)
	body := r.Body
	finish := func() {
		if ctx.Err() == nil {
			_ = ctl.SetReadDeadline(time.Time{})
		}
		cancel()
	}
	if err := ctl.SetReadDeadline(deadline); err != nil {
		closed := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(closed)
			_ = body.Close()
		})
		finish = func() {
			if !stop() {
				<-closed
			}
			cancel()
		}
	}
	r.Body = http.MaxBytesReader(w, body, p.limit)
	if p.streaming {
		return finish, true
	}
	buf, err := io.ReadAll(r.Body)
	timedOut := errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Before(deadline)
	finish()
	var tooLarge *http.MaxBytesError
	switch {
	case timedOut:
		refuse(http.StatusRequestTimeout, "request body timed out")
	case errors.As(err, &tooLarge):
		refuse(http.StatusRequestEntityTooLarge, "request body exceeds %d bytes", p.limit)
	case err != nil || r.Context().Err() != nil:
		refuse(http.StatusBadRequest, "could not read request body")
	default:
		r.Body = io.NopCloser(bytes.NewReader(buf))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf)), nil }
		return noop, true
	}
	return noop, false
}

// targetAdmission runs only once path values exist. Preserve the route's
// own authorization and missing-account response, without letting a missing
// account supply an admission to a later transaction.
func (s *Server) targetAdmission(w http.ResponseWriter, r *http.Request, actor auth.Identity) (*http.Request, bool) {
	if r.Pattern == "" {
		return r, true
	}
	p := s.requestPolicy(r)
	if p.target == "" || p.category == mfa.Platform && !actor.IsSuperAdmin {
		return r, true
	}
	userID := r.PathValue(p.target)
	if userID == "" || userID == actor.UserID {
		return r, true
	}
	u, err := s.authStore().GetUser(r.Context(), userID)
	if errors.Is(err, identity.ErrNotFound) {
		return r, true
	}
	if err != nil {
		s.identityFailure(w, r, err)
		return r, false
	}
	return r.WithContext(auth.WithTarget(r.Context(), u)), true
}
