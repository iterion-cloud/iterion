package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// Run reads through the per-run publish grant.
//
// A bot run holds no long-lived forge credential: what it used to curl from
// the forge with its mounted forge_token it asks the server instead, bearer =
// the run's grant (X-Iterion-Run), run id in the body, like the security
// alerts:
//
//   - POST /api/v1/forge/read-issues — issues of the grant repository by
//     number (title, body, state, labels, bounded), and on a pull-request
//     grant the issues its pull request closes (publishCapIssuesRead);
//   - POST /api/v1/forge/pr-thread — the discussion of the grant's pull
//     request, bounded (publishCapPRThreadRead);
//   - POST /api/v1/forge/gate-history — what a gating bot decides a verdict
//     carry on: the identity the connection speaks as, the pull request's
//     reviews with their edit record and its check rollup, a commit's
//     statuses with their authors (publishCapGateHistoryRead; GitHub only).
//
// Every capability here is a READ (mutatingCapability answers false), so the
// operator's kill switch keeps them. A call is confined to the grant's
// repository, and the pull-request reads to the grant's pull request; the
// run presenting the grant must hold it, be trusted, of the grant's tenant
// and still running (authorizeScheduleGrantCall). The server reads with the
// connection's LIVE credential through the egress chokepoint: on a GitHub
// App connection, an installation token minted for the one call, narrowed
// to the one repository and the read permissions the call needs.
//
// Responses are bounded by the named constants below and paged server-side.
// An issue or comment text past its bound is cut and flagged; a gate history
// is read whole or refused, never truncated, because the bot decides a carry
// over sets.
// ---------------------------------------------------------------------------

const (
	forgeReadIssuesPath  = "/api/v1/forge/read-issues"
	forgePRThreadPath    = "/api/v1/forge/pr-thread"
	forgeGateHistoryPath = "/api/v1/forge/gate-history"
)

// The bounds of a run read.
const (
	// runReadMaxRequestBytes bounds a request body.
	runReadMaxRequestBytes = 4096
	// maxIssueReadNumbers bounds the issues one call names.
	maxIssueReadNumbers = 20
	// maxClosingIssues bounds the issues a pull request's closing read
	// returns.
	maxClosingIssues = 10
	// maxIssueTitleBytes / maxIssueBodyBytes / maxIssueLabels bound one
	// issue in the answer.
	maxIssueTitleBytes = 512
	maxIssueBodyBytes  = 16 << 10
	maxIssueLabels     = 50
	// maxThreadComments bounds the comments one thread read returns.
	maxThreadComments = 200
	// maxThreadCommentBytes bounds one comment's body.
	maxThreadCommentBytes = 8 << 10
	// maxThreadResponseBytes bounds the comments' bodies in one answer: the
	// read stops, flagged incomplete, before the comment that would cross it.
	maxThreadResponseBytes = 256 << 10
	// maxGateReviewPages / maxGateStatusPages / maxGateRollupPages bound a
	// gate-history walk, in pages of 100 — the dependency guard's own bounds.
	maxGateReviewPages = 10
	maxGateStatusPages = 10
	maxGateRollupPages = 20
	// maxGateHistoryBytes bounds a gate-history answer. Past it the read is
	// refused incomplete: a history read in part proves nothing.
	maxGateHistoryBytes = 4 << 20
)

// The typed codes the run-read endpoints answer with, in `code` (a 4xx body)
// or `error_code` (a 5xx one). grantUntrustedRunReason,
// grantTenantMismatchReason and grantNoPullRequestReason are the grant's own
// words, reused.
const (
	runReadRefusedNoToken      = "forge_read_no_grant_token"
	runReadRefusedUnknownGrant = "forge_read_grant_unknown"
	runReadRefusedNotEnabled   = "forge_read_not_enabled_on_server"
	runReadRefusedBadRequest   = "forge_read_bad_request"
	runReadRefusedNoCapability = "forge_read_no_capability"
	runReadRefusedRepo         = "forge_read_repo_outside_grant"
	runReadRefusedPull         = "forge_read_pull_outside_grant"
	runReadRefusedRun          = "forge_read_run_not_grant_holder"
	runReadRefusedRunOver      = "forge_read_run_over"
	runReadRefusedNoConnection = "forge_read_connection_missing"
	runReadUnsupported         = "forge_read_unsupported"
	runReadPermission          = "forge_read_permission_missing"
	runReadCredential          = "forge_read_credential_unavailable"
	runReadRateLimited         = "forge_read_rate_limited"
	runReadIncomplete          = "forge_read_incomplete"
	runReadNotFound            = "forge_read_not_found"
	runReadForgeError          = "forge_read_forge_error"
	runReadUnavailable         = "forge_read_unavailable"
)

const (
	auditActionRunRead = "forge.run_read"
	auditActorRunRead  = "forge-run-read"
)

// runReadCodes are the run-read endpoints' codes for the shared grant checks.
// Every provider passes the connection check: which read a provider serves
// is decided per call, answered 501 runReadUnsupported.
var runReadCodes = grantCallCodes{
	what: "forge run read", noToken: runReadRefusedNoToken, unknownGrant: runReadRefusedUnknownGrant,
	notEnabled: runReadRefusedNotEnabled, badRequest: runReadRefusedBadRequest, noCapability: runReadRefusedNoCapability,
	repo: runReadRefusedRepo, run: runReadRefusedRun, runOver: runReadRefusedRunOver, noConnection: runReadRefusedNoConnection,
	unsupported: runReadUnsupported, unavailable: runReadUnavailable, pull: runReadRefusedPull,
	supported:         func(forge.Connection) error { return nil },
	capabilityOrigin:  "a repo-targeted run",
	unsupportedStatus: http.StatusNotImplemented,
}

// readCapabilitiesOf is THE map from a manifest to the run-read capabilities
// a grant carries, sorted:
//
//   - issues at read or above: publishCapIssuesRead;
//   - on a pull-request lane, pull_requests at read or above:
//     publishCapPRThreadRead;
//   - on a pull-request lane, statuses AND pull_requests at read or above:
//     publishCapGateHistoryRead.
//
// A grant bound to no pull request never carries the two pull-request reads:
// it has no pull request to read. A nil manifest mints none.
func readCapabilitiesOf(m *bundle.Manifest, pullRequest bool) []string {
	if m == nil || m.Forge == nil {
		return nil
	}
	atRead := func(key string) bool { return permRank(m.Forge.TokenScopes[key]) >= permRank("read") }
	var caps []string
	if atRead("issues") {
		caps = append(caps, publishCapIssuesRead)
	}
	if pullRequest && atRead("pull_requests") {
		caps = append(caps, publishCapPRThreadRead)
		if atRead(bundle.ForgeScopeStatuses) {
			caps = append(caps, publishCapGateHistoryRead)
		}
	}
	slices.Sort(caps)
	return caps
}

// injectRepoGrant mints the grant of a repo-targeted launch that names no
// pull request — an issue lane, a board card, a studio or API launch on a
// repository — for a bot whose manifest declares a run read or a run write a
// grant bound to no pull request may carry (readCapabilitiesOf,
// writeCapabilitiesOf). A launch
// naming a pull request is the pull-request lane's (injectForgePublishVars).
//
// (host, repo) are the launch's target as the SERVER decided it — the
// webhook's verified project, a card's repository on its integration, the
// reach-checked launch target — never a launch var: the grant is confined to
// that one
// repository and bound to no pull request, so the pull-request surfaces
// refuse it. preferredConnID pins the connection as injectForgePublishVars
// does.
//
// An untrusted launch, and an evaluation launch (publish_mode=off), get no
// grant: the minted vars are withdrawn, like on the pull-request lane. A
// launch already carrying a grant token mints none. Nothing to mint (no
// manifest, no read capability, no connection covering the target, no public
// URL) launches without a grant and logs why; a registry that refuses the
// grant refuses the launch (errForgePublishGrantUnavailable).
func (s *Server) injectRepoGrant(ctx context.Context, teamID, preferredConnID, botID, host, repo string, vars map[string]string, r *http.Request, trust store.RunTrust) (map[string]string, mintedGrant, error) {
	if strings.TrimSpace(vars["pr_url"]) != "" {
		return vars, "", nil
	}
	if !trust.Trusted() || forge.PublishModeWithholds(vars[forge.PublishModeVar]) {
		for _, k := range forgePublishVars() {
			delete(vars, k)
		}
		return vars, "", nil
	}
	if s == nil || s.forgePublishTokens == nil || s.forgeConnections == nil {
		return vars, "", nil
	}
	if pinned := strings.TrimSpace(vars[forgePublishVarToken]); pinned != "" {
		// The launch pins a grant it did not mint: never another team's —
		// the same door injectForgePublishVars keeps on the pull-request
		// lane.
		if grant, ok := s.forgePublishTokens.lookup(pinned); ok &&
			!strings.EqualFold(strings.TrimSpace(grant.TeamID), strings.TrimSpace(teamID)) {
			return vars, "", fmt.Errorf("%w: the launch pins a forge publish grant minted for team %q, but this launch belongs to team %q",
				errForgePublishGrantTenant, grant.TeamID, teamID)
		}
		return vars, "", nil
	}
	host, repo = strings.TrimSpace(host), strings.TrimSpace(repo)
	if host == "" || repo == "" {
		return vars, "", nil
	}
	m, err := s.servingBotManifest(ctx, teamID, strings.TrimSpace(botID))
	if err != nil {
		s.logWarn("forge run read: the manifest of bot %q for team %s could not be resolved — no repo grant minted for %s: %v", botID, teamID, repo, err)
		return vars, "", nil
	}
	caps := append(readCapabilitiesOf(m, false), writeCapabilitiesOf(m, false)...)
	slices.Sort(caps)
	if len(caps) == 0 {
		return vars, "", nil
	}
	conn, ok := s.forgeConnectionForPR(ctx, teamID, preferredConnID, host, repo)
	if !ok {
		s.logWarn("forge run read: no team %s connection covers %s/%s — bot %q launches without its read grant %v", teamID, host, repo, botID, caps)
		return vars, "", nil
	}
	base := s.publicBaseURL(r)
	if base == "" {
		s.logWarn("forge run read: no public base URL (set PublicURL) — bot %q on %s launches without its read grant %v", botID, repo, caps)
		return vars, "", nil
	}
	return s.registerRunGrant(ctx, ForgePublishGrant{
		TeamID: teamID, Bot: strings.TrimSpace(botID), ConnectionID: conn.ID, Repo: repo,
		Capabilities: caps, NoPullRequest: true,
	}, host, conn.Provider, vars, base)
}

// runGrantClientFor is the client a run read or write on (conn, repo) goes
// through. On a GitHub App connection it is a client of its own, backed by an
// installation token minted for this one call with perms, narrowed to the
// one repository. Every other connection calls with the client every
// server-mediated forge call on the repository uses (forgeWriterFor). Both
// leave through the credential's egress client.
func (s *Server) runGrantClientFor(ctx context.Context, conn forge.Connection, repo string, perms map[string]string) (forge.Admin, error) {
	if conn.Kind != forge.KindGitHubApp {
		return s.forgeWriterFor(ctx, conn, repo)
	}
	tok, err := s.mintRunGrantToken(ctx, conn, repo, perms)
	if err != nil {
		return nil, err
	}
	cred := forgeCredentialForConnection(conn, tok, s.outboundStrict())
	return &forgegithub.AdminClient{
		HTTP:    forge.InstallationClient(s.forgeEgressClient(cred), conn.InstallationID),
		APIBase: forgegithub.APIBaseFor(conn.BaseURL()),
		Token:   cred.token,
	}, nil
}

// mintRunGrantToken mints a run read's or write's per-call token: perms,
// narrowed to the one repository. An installation that does not grant perms refuses the mint
// (forge.ErrPermissionsNotGranted).
func (s *Server) mintRunGrantToken(ctx context.Context, conn forge.Connection, repo string, perms map[string]string) (string, error) {
	if len(perms) == 0 {
		return "", errors.New("forge run call: no permission set to mint")
	}
	name := shortRepoName(repo)
	if name == "" {
		return "", fmt.Errorf("forge run call: %q names no repository", repo)
	}
	cfg, _, err := s.githubAppConfigForConnection(ctx, conn)
	if err != nil {
		return "", err
	}
	tok, _, err := forgegithub.MintInstallationToken(ctx, s.forgeConnectionEgressClient(conn),
		forgegithub.APIBaseFor(conn.BaseURL()), cfg, conn.InstallationID, time.Now().UTC(),
		&forgegithub.InstallationTokenOptions{Repositories: []string{name}, Permissions: perms})
	return tok, err
}

// The GitHub App permission sets the run reads mint, each the read its
// endpoint is gated on plus the metadata baseline.
func gateViewerPermissions() map[string]string { return map[string]string{"metadata": "read"} }

func gateStatusPermissions() map[string]string {
	return map[string]string{forgegithub.PermissionStatuses: "read", "metadata": "read"}
}

func gateRollupPermissions() map[string]string {
	return map[string]string{
		forgegithub.PermissionChecks: "read", forgegithub.PermissionStatuses: "read",
		"pull_requests": "read", "metadata": "read",
	}
}

// runReadMintFailure types a client that could not be resolved.
func runReadMintFailure(err error) (int, string, string) {
	var perm *forge.PermissionError
	switch {
	case errors.Is(err, forge.ErrPermissionsNotGranted), errors.As(err, &perm):
		return http.StatusForbidden, runReadPermission, err.Error()
	default:
		return http.StatusBadGateway, runReadCredential, err.Error()
	}
}

// runReadFailure types a read the forge did not serve.
func runReadFailure(err error) (int, string, string) {
	var perm *forge.PermissionError
	var st *forge.StatusError
	switch {
	case errors.Is(err, forge.ErrUnsupportedRead):
		return http.StatusNotImplemented, runReadUnsupported, err.Error()
	case errors.Is(err, forge.ErrIncompleteRead):
		return http.StatusBadGateway, runReadIncomplete, err.Error()
	case errors.As(err, &perm), errors.Is(err, forge.ErrPermissionsNotGranted):
		return http.StatusForbidden, runReadPermission, err.Error()
	case errors.As(err, &st) && st.Limit:
		return http.StatusTooManyRequests, runReadRateLimited, err.Error()
	case errors.Is(err, forge.ErrNotFound):
		return http.StatusNotFound, runReadNotFound, err.Error()
	default:
		return http.StatusBadGateway, runReadForgeError, err.Error()
	}
}

// runReadAnswer writes a run read's answer: the body itself below 500, the
// error shape the other grant surfaces use at or above.
func runReadAnswer(w http.ResponseWriter, status int, code, reason string, body any) {
	if status >= 500 {
		writeJSONStatus(w, status, map[string]any{"error_code": code, "error": reason, "retryable": status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests})
		return
	}
	writeJSONStatus(w, status, body)
}

// decodeRunRead decodes a run read's body strictly, bounded.
func decodeRunRead(w http.ResponseWriter, r *http.Request, into any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, runReadMaxRequestBytes))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

// authorizeRunRead runs the grant checks every run read shares
// (authorizeBoundCall) with the run-read codes.
func (s *Server) authorizeRunRead(r *http.Request, token, runID, repo, capability string, number int) (securityAlertsCall, *securityAlertsRefusal) {
	return s.authorizeBoundCall(r, token, runID, repo, capability, number, runReadCodes)
}

// authorizeBoundCall runs the grant checks every grant surface shares
// (authorizeScheduleGrantCall), and, for a call bound to a pull request
// (number > 0), the pull-request binding: the grant must be bound to one
// (pullRequestGrant) and to this one. A grant a pre-binding record left at
// PullNumber zero is bound to none it may act on.
func (s *Server) authorizeBoundCall(r *http.Request, token, runID, repo, capability string, number int, c grantCallCodes) (securityAlertsCall, *securityAlertsRefusal) {
	call, ref := s.authorizeScheduleGrantCall(r, token, runID, repo, capability, c)
	if ref != nil || number <= 0 {
		return call, ref
	}
	g, ok, err := s.pullRequestGrant(token)
	switch {
	case err != nil:
		return securityAlertsCall{}, &securityAlertsRefusal{status: http.StatusForbidden, code: grantNoPullRequestReason, reason: err.Error()}
	case !ok:
		return securityAlertsCall{}, &securityAlertsRefusal{status: http.StatusUnauthorized, code: c.unknownGrant, reason: "unknown or expired run token"}
	case g.PullNumber != number:
		return securityAlertsCall{}, &securityAlertsRefusal{status: http.StatusForbidden, code: c.pull,
			reason: fmt.Sprintf("the run token is scoped to pull request %s#%d, not #%d", g.Repo, g.PullNumber, number)}
	}
	return call, nil
}

// boundText cuts s to at most max bytes on a rune boundary, and says whether
// it cut.
func boundText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/read-issues

type runReadIssuesRequest struct {
	RunID string `json:"run_id"`
	Repo  string `json:"repo"`
	// Numbers are the issues of the grant repository to read.
	Numbers []int `json:"numbers,omitempty"`
	// ClosingOf, when set, is the grant's pull request: its closing issues
	// are named (Closing) and read with Numbers.
	ClosingOf int `json:"closing_of,omitempty"`
}

type runReadIssue struct {
	Number         int      `json:"number"`
	Title          string   `json:"title,omitempty"`
	TitleTruncated bool     `json:"title_truncated,omitempty"`
	Body           string   `json:"body,omitempty"`
	BodyTruncated  bool     `json:"body_truncated,omitempty"`
	State          string   `json:"state,omitempty"`
	Labels         []string `json:"labels,omitempty"`
	URL            string   `json:"url,omitempty"`
	IsPullRequest  bool     `json:"is_pull_request,omitempty"`
	// Code and Reason say why this one issue was not read; the others are.
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type runReadIssuesResponse struct {
	Code     string `json:"code,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Closing names the issues the pull request closes, when asked;
	// ClosingComplete is false when it closes more than maxClosingIssues.
	Closing         *[]int         `json:"closing,omitempty"`
	ClosingComplete *bool          `json:"closing_complete,omitempty"`
	Issues          []runReadIssue `json:"issues,omitempty"`
}

// handleForgeReadIssues is POST /api/v1/forge/read-issues.
func (s *Server) handleForgeReadIssues(w http.ResponseWriter, r *http.Request) {
	var req runReadIssuesRequest
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	refuse := func(status int, code, reason string) {
		s.logWarn("forge run read: issues of %q read by run %q refused (%s): %s", req.Repo, req.RunID, code, reason)
		runReadAnswer(w, status, code, reason, runReadIssuesResponse{Code: code, Reason: reason, Repo: req.Repo})
	}
	if token == "" || s.forgePublishTokens == nil {
		_, ref := s.authorizeRunRead(r, token, "", "", publishCapIssuesRead, 0)
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	if err := decodeRunRead(w, r, &req); err != nil {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "invalid request body (want {run_id, repo, numbers?, closing_of?}): "+err.Error())
		return
	}
	req.RunID, req.Repo = strings.TrimSpace(req.RunID), strings.TrimSpace(req.Repo)
	if len(req.Numbers) == 0 && req.ClosingOf == 0 {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "name issues to read (numbers) or the pull request whose closing issues to read (closing_of)")
		return
	}
	if len(req.Numbers) > maxIssueReadNumbers {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, fmt.Sprintf("at most %d issues per call", maxIssueReadNumbers))
		return
	}
	for _, n := range req.Numbers {
		if n <= 0 {
			refuse(http.StatusBadRequest, runReadRefusedBadRequest, "issue numbers are positive")
			return
		}
	}
	if req.ClosingOf < 0 {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "closing_of is a pull request number")
		return
	}
	call, ref := s.authorizeRunRead(r, token, req.RunID, req.Repo, publishCapIssuesRead, req.ClosingOf)
	if ref != nil {
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	repo := call.grant.Repo
	out := runReadIssuesResponse{Repo: repo, Provider: string(call.conn.Provider)}
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, forgegithub.IssueReadOrPullInstallationPermissions())
	if err != nil {
		status, code, reason := runReadMintFailure(err)
		s.auditRunRead(call, "issues", 0, code)
		runReadAnswer(w, status, code, reason, runReadIssuesResponse{Code: code, Reason: reason, Repo: repo})
		return
	}
	numbers := slices.Clone(req.Numbers)
	if req.ClosingOf > 0 {
		cr, ok := client.(forge.ClosingIssuesReader)
		if !ok {
			reason := fmt.Sprintf("provider %s names no closing issues of a pull request; read its referenced issues by number", call.conn.Provider)
			s.auditRunRead(call, "issues", 0, runReadUnsupported)
			runReadAnswer(w, http.StatusNotImplemented, runReadUnsupported, reason, nil)
			return
		}
		closing, complete, err := cr.ClosingIssueNumbers(r.Context(), repo, req.ClosingOf, maxClosingIssues)
		if err != nil {
			status, code, reason := runReadFailure(err)
			s.auditRunRead(call, "issues", 0, code)
			runReadAnswer(w, status, code, reason, runReadIssuesResponse{Code: code, Reason: reason, Repo: repo})
			return
		}
		if closing == nil {
			closing = []int{}
		}
		out.Closing, out.ClosingComplete = &closing, &complete
		numbers = append(numbers, closing...)
	}
	ic, ok := client.(issueGetter)
	if !ok && len(numbers) > 0 {
		reason := fmt.Sprintf("provider %s reads no issue", call.conn.Provider)
		s.auditRunRead(call, "issues", 0, runReadUnsupported)
		runReadAnswer(w, http.StatusNotImplemented, runReadUnsupported, reason, nil)
		return
	}
	seen := map[int]bool{}
	for _, n := range numbers {
		if seen[n] {
			continue
		}
		seen[n] = true
		is, err := ic.GetIssue(r.Context(), repo, n)
		if err != nil {
			_, code, reason := runReadFailure(err)
			out.Issues = append(out.Issues, runReadIssue{Number: n, Code: code, Reason: reason})
			continue
		}
		item := runReadIssue{Number: n, State: is.State, URL: is.URL, IsPullRequest: is.IsPullRequest}
		item.Title, item.TitleTruncated = boundText(is.Title, maxIssueTitleBytes)
		item.Body, item.BodyTruncated = boundText(is.Body, maxIssueBodyBytes)
		labels := is.Labels
		if len(labels) > maxIssueLabels {
			labels = labels[:maxIssueLabels]
		}
		for _, l := range labels {
			l, _ = boundText(l, maxIssueTitleBytes)
			item.Labels = append(item.Labels, l)
		}
		out.Issues = append(out.Issues, item)
	}
	s.auditRunRead(call, "issues", len(out.Issues), "")
	writeJSONStatus(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/pr-thread

type runReadThreadRequest struct {
	RunID  string `json:"run_id"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// DiscussionID narrows the read to one thread (forge.PullThreadQuery).
	DiscussionID string `json:"discussion_id,omitempty"`
}

type runReadThreadResponse struct {
	Code     string                `json:"code,omitempty"`
	Reason   string                `json:"reason,omitempty"`
	Repo     string                `json:"repo,omitempty"`
	Number   int                   `json:"number,omitempty"`
	Provider string                `json:"provider,omitempty"`
	Comments []forge.ThreadComment `json:"comments,omitempty"`
	Count    *int                  `json:"count,omitempty"`
	// Complete is false when the thread holds more than the answer carries.
	Complete *bool `json:"complete,omitempty"`
}

// handleForgePRThread is POST /api/v1/forge/pr-thread.
func (s *Server) handleForgePRThread(w http.ResponseWriter, r *http.Request) {
	var req runReadThreadRequest
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	refuse := func(status int, code, reason string) {
		s.logWarn("forge run read: thread of %s#%d read by run %q refused (%s): %s", req.Repo, req.Number, req.RunID, code, reason)
		runReadAnswer(w, status, code, reason, runReadThreadResponse{Code: code, Reason: reason, Repo: req.Repo, Number: req.Number})
	}
	if token == "" || s.forgePublishTokens == nil {
		_, ref := s.authorizeRunRead(r, token, "", "", publishCapPRThreadRead, 0)
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	if err := decodeRunRead(w, r, &req); err != nil {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "invalid request body (want {run_id, repo, number, discussion_id?}): "+err.Error())
		return
	}
	req.RunID, req.Repo, req.DiscussionID = strings.TrimSpace(req.RunID), strings.TrimSpace(req.Repo), strings.TrimSpace(req.DiscussionID)
	if req.Number <= 0 {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "number is the grant's pull request number")
		return
	}
	call, ref := s.authorizeRunRead(r, token, req.RunID, req.Repo, publishCapPRThreadRead, req.Number)
	if ref != nil {
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	repo := call.grant.Repo
	perms := forgegithub.IssueReadOrPullInstallationPermissions()
	if req.DiscussionID != "" {
		perms = forgegithub.PRReviewCommentsInstallationPermissions()
	}
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, perms)
	if err != nil {
		status, code, reason := runReadMintFailure(err)
		s.auditRunRead(call, "thread", 0, code)
		runReadAnswer(w, status, code, reason, runReadThreadResponse{Code: code, Reason: reason, Repo: repo, Number: req.Number})
		return
	}
	tr, ok := client.(forge.PullThreadReader)
	if !ok {
		reason := fmt.Sprintf("provider %s reads no pull-request thread", call.conn.Provider)
		s.auditRunRead(call, "thread", 0, runReadUnsupported)
		runReadAnswer(w, http.StatusNotImplemented, runReadUnsupported, reason, nil)
		return
	}
	comments, complete, err := tr.ListPullThread(r.Context(), repo, req.Number, forge.PullThreadQuery{DiscussionID: req.DiscussionID, MaxComments: maxThreadComments})
	if err != nil {
		status, code, reason := runReadFailure(err)
		s.auditRunRead(call, "thread", 0, code)
		runReadAnswer(w, status, code, reason, runReadThreadResponse{Code: code, Reason: reason, Repo: repo, Number: req.Number})
		return
	}
	kept := make([]forge.ThreadComment, 0, len(comments))
	total := 0
	for _, c := range comments {
		c.Body, c.BodyTruncated = boundText(c.Body, maxThreadCommentBytes)
		if total+len(c.Body) > maxThreadResponseBytes {
			complete = false
			break
		}
		total += len(c.Body)
		kept = append(kept, c)
	}
	s.auditRunRead(call, "thread", len(kept), "")
	writeJSONStatus(w, http.StatusOK, runReadThreadResponse{
		Repo: repo, Number: req.Number, Provider: string(call.conn.Provider),
		Comments: kept, Count: intPtr(len(kept)), Complete: &complete,
	})
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/gate-history

// The gate-history kinds.
const (
	gateHistoryViewer         = "viewer"
	gateHistoryReviews        = "reviews"
	gateHistoryCommitStatus   = "commit_status"
	gateHistoryCommitStatuses = "commit_statuses"
	gateHistoryCheckRollup    = "check_rollup"
	// gateHistoryMergeState is the merge state of the grant's pull request
	// (forge.PullMergeState): head, mergeability, auto-merge, merge queue,
	// allowed methods — what the merge gestures decide on
	// (forge_run_merge.go). Served wherever the provider reads it, GitLab
	// included.
	gateHistoryMergeState = "merge_state"
)

// gateHistorySHA is a full commit id: the statuses of a commit are read by
// its full id, never by a ref a caller could aim elsewhere.
var gateHistorySHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

type runReadGateHistoryRequest struct {
	RunID  string `json:"run_id"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Kind   string `json:"kind"`
	// SHA is the commit of kinds commit_status and commit_statuses.
	SHA string `json:"sha,omitempty"`
}

type runReadGateHistoryResponse struct {
	Code           string                `json:"code,omitempty"`
	Reason         string                `json:"reason,omitempty"`
	Repo           string                `json:"repo,omitempty"`
	Number         int                   `json:"number,omitempty"`
	Kind           string                `json:"kind,omitempty"`
	Viewer         *forge.GateViewer     `json:"viewer,omitempty"`
	Reviews        *[]forge.GateReview   `json:"reviews,omitempty"`
	CombinedStatus *forge.CombinedStatus `json:"combined_status,omitempty"`
	Statuses       *[]forge.GateStatus   `json:"statuses,omitempty"`
	CheckRollup    *forge.CheckRollup    `json:"check_rollup,omitempty"`
	MergeState     *forge.PullMergeState `json:"merge_state,omitempty"`
	Count          *int                  `json:"count,omitempty"`
	// Publishers, on the commit kinds, is this server's own record of which
	// bot and run published the newest verdict it posted in each check the
	// statuses name (gatePublishersFor). The forge shows every grant's status
	// under one identity: a reader decides whose verdict a status is from
	// this record, never from the status's author.
	Publishers *[]gatePublisherView `json:"iterion_publishers,omitempty"`
	// Publications, on kind commit_statuses, is this server's record of who
	// published each status of the history: per check and linked review
	// (target_url), the bot and run of the verdict it posted there, whatever
	// verdict the check holds now (gatePublicationsFor). A reader asks it
	// whose verdict a past review was; Publishers says whose verdict stands.
	Publications *[]gatePublisherView `json:"iterion_publications,omitempty"`
	// GrantBot is the bot the grant presenting the read was minted for, and
	// GrantTenant, GrantBotSourceTenant and GrantBotSourceTier which bot of
	// that slug it is (gatePublisherOf): the server's own word for the
	// reader, which a bot compares a publisher record against, all four
	// fields. A slug alone names no bot: another team's grant on the same
	// forge may publish under it, and one team may run its fork and the
	// catalog's bot under it. Present on every answer given after the grant
	// was authorised (the botsource fields only when the run has them).
	GrantBot             string `json:"grant_bot,omitempty"`
	GrantTenant          string `json:"grant_tenant,omitempty"`
	GrantBotSourceTenant string `json:"grant_bot_source_tenant,omitempty"`
	GrantBotSourceTier   string `json:"grant_bot_source_tier,omitempty"`
}

// withGrant is a stamped with the reading grant's bot (gatePublisherOf).
func (a runReadGateHistoryResponse) withGrant(call securityAlertsCall) runReadGateHistoryResponse {
	p := gatePublisherOf(call.grant, call.run)
	a.GrantBot, a.GrantTenant, a.GrantBotSourceTenant, a.GrantBotSourceTier = p.Bot, p.Tenant, p.BotSourceTenant, p.BotSourceTier
	return a
}

// handleForgeGateHistory is POST /api/v1/forge/gate-history. Every kind is
// bound to the grant's pull request (number), and the commit kinds to a full
// commit id of the grant repository. Kind merge_state is the merge state the
// merge gestures decide on (serveMergeStateRead).
func (s *Server) handleForgeGateHistory(w http.ResponseWriter, r *http.Request) {
	var req runReadGateHistoryRequest
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	refuse := func(status int, code, reason string) {
		s.logWarn("forge run read: gate history (%s) of %s#%d read by run %q refused (%s): %s", req.Kind, req.Repo, req.Number, req.RunID, code, reason)
		runReadAnswer(w, status, code, reason, runReadGateHistoryResponse{Code: code, Reason: reason, Repo: req.Repo, Number: req.Number, Kind: req.Kind})
	}
	if token == "" || s.forgePublishTokens == nil {
		_, ref := s.authorizeRunRead(r, token, "", "", publishCapGateHistoryRead, 0)
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	if err := decodeRunRead(w, r, &req); err != nil {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "invalid request body (want {run_id, repo, number, kind, sha?}): "+err.Error())
		return
	}
	req.RunID, req.Repo, req.Kind, req.SHA = strings.TrimSpace(req.RunID), strings.TrimSpace(req.Repo), strings.TrimSpace(req.Kind), strings.ToLower(strings.TrimSpace(req.SHA))
	if req.Number <= 0 {
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, "number is the grant's pull request number")
		return
	}
	var perms map[string]string
	switch req.Kind {
	case gateHistoryViewer:
		perms = gateViewerPermissions()
	case gateHistoryReviews:
		perms = forgegithub.PullListInstallationPermissions()
	case gateHistoryCheckRollup:
		perms = gateRollupPermissions()
	case gateHistoryMergeState:
		perms = mergeStateReadPermissions()
	case gateHistoryCommitStatus, gateHistoryCommitStatuses:
		if !gateHistorySHA.MatchString(req.SHA) {
			refuse(http.StatusBadRequest, runReadRefusedBadRequest, "sha must be a full 40-hex commit id")
			return
		}
		perms = gateStatusPermissions()
	default:
		refuse(http.StatusBadRequest, runReadRefusedBadRequest, fmt.Sprintf("kind must be one of %q, %q, %q, %q, %q, %q",
			gateHistoryViewer, gateHistoryReviews, gateHistoryCommitStatus, gateHistoryCommitStatuses, gateHistoryCheckRollup, gateHistoryMergeState))
		return
	}
	call, ref := s.authorizeRunRead(r, token, req.RunID, req.Repo, publishCapGateHistoryRead, req.Number)
	if ref != nil {
		refuse(ref.status, ref.code, ref.reason)
		return
	}
	repo := call.grant.Repo
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, perms)
	if err != nil {
		status, code, reason := runReadMintFailure(err)
		s.auditRunRead(call, "gate_history:"+req.Kind, 0, code)
		runReadAnswer(w, status, code, reason, runReadGateHistoryResponse{Code: code, Reason: reason, Repo: repo, Number: req.Number, Kind: req.Kind}.withGrant(call))
		return
	}
	if req.Kind == gateHistoryMergeState {
		s.serveMergeStateRead(w, r, call, client, req)
		return
	}
	gh, ok := client.(forge.GateHistoryReader)
	if !ok {
		reason := fmt.Sprintf("provider %s has no gate history in iterion: the gate carry is GitHub's", call.conn.Provider)
		s.auditRunRead(call, "gate_history:"+req.Kind, 0, runReadUnsupported)
		runReadAnswer(w, http.StatusNotImplemented, runReadUnsupported, reason, nil)
		return
	}
	out := runReadGateHistoryResponse{Repo: repo, Number: req.Number, Kind: req.Kind}.withGrant(call)
	ctx := r.Context()
	switch req.Kind {
	case gateHistoryViewer:
		var v forge.GateViewer
		if v, err = gh.GateViewer(ctx); err == nil {
			out.Viewer, out.Count = &v, intPtr(1)
		}
	case gateHistoryReviews:
		var rv []forge.GateReview
		if rv, err = gh.PullReviewHistory(ctx, repo, req.Number, maxGateReviewPages); err == nil {
			if rv == nil {
				rv = []forge.GateReview{}
			}
			out.Reviews, out.Count = &rv, intPtr(len(rv))
		}
	case gateHistoryCommitStatus:
		var cs forge.CombinedStatus
		if cs, err = gh.CombinedCommitStatus(ctx, repo, req.SHA); err == nil {
			out.CombinedStatus, out.Count = &cs, intPtr(len(cs.Statuses))
			out.Publishers, err = s.gateHistoryPublishers(ctx, call.conn, repo, req.SHA, call.grant.TeamID, cs.Statuses)
		}
	case gateHistoryCommitStatuses:
		var st []forge.GateStatus
		if st, err = gh.CommitStatusHistory(ctx, repo, req.SHA, maxGateStatusPages); err == nil {
			if st == nil {
				st = []forge.GateStatus{}
			}
			out.Statuses, out.Count = &st, intPtr(len(st))
			out.Publishers, err = s.gateHistoryPublishers(ctx, call.conn, repo, req.SHA, call.grant.TeamID, st)
			if err == nil {
				var pubs []gatePublisherView
				if pubs, err = s.gatePublicationsFor(ctx, call.conn, repo, req.SHA, call.grant.TeamID, st); err != nil {
					err = fmt.Errorf("read this server's verdict publications on %s: %w", shortSHA(req.SHA), err)
				} else {
					out.Publications = &pubs
				}
			}
		}
	case gateHistoryCheckRollup:
		var cr forge.CheckRollup
		if cr, err = gh.PullCheckRollup(ctx, repo, req.Number, maxGateRollupPages); err == nil {
			out.CheckRollup, out.Count = &cr, intPtr(len(cr.Contexts))
		}
	}
	if err != nil {
		status, code, reason := runReadFailure(err)
		s.auditRunRead(call, "gate_history:"+req.Kind, 0, code)
		runReadAnswer(w, status, code, reason, runReadGateHistoryResponse{Code: code, Reason: reason, Repo: repo, Number: req.Number, Kind: req.Kind}.withGrant(call))
		return
	}
	raw, err := json.Marshal(out)
	if err != nil {
		runReadAnswer(w, http.StatusInternalServerError, runReadUnavailable, "encode the gate history: "+err.Error(), nil)
		return
	}
	if len(raw) > maxGateHistoryBytes {
		reason := fmt.Sprintf("the gate history (%s) of %s#%d is %d bytes, past the %d-byte bound: a history read in part proves nothing", req.Kind, repo, req.Number, len(raw), maxGateHistoryBytes)
		s.auditRunRead(call, "gate_history:"+req.Kind, 0, runReadIncomplete)
		runReadAnswer(w, http.StatusBadGateway, runReadIncomplete, reason, nil)
		return
	}
	s.auditRunRead(call, "gate_history:"+req.Kind, *out.Count, "")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// gateHistoryPublishers is the publisher record of every check statuses name
// on sha, as a reader of tenant sees it (gatePublishersFor).
func (s *Server) gateHistoryPublishers(ctx context.Context, conn forge.Connection, repo, sha, tenant string, statuses []forge.GateStatus) (*[]gatePublisherView, error) {
	contexts := make([]string, 0, len(statuses))
	for _, st := range statuses {
		contexts = append(contexts, st.Context)
	}
	pubs, err := s.gatePublishersFor(ctx, conn, repo, sha, tenant, contexts)
	if err != nil {
		return nil, fmt.Errorf("read this server's verdict publishers on %s: %w", shortSHA(sha), err)
	}
	return &pubs, nil
}

// issueGetter is the one issue method the issue read needs.
type issueGetter interface {
	GetIssue(ctx context.Context, repo string, number int) (forge.IssueRef, error)
}

// auditRunRead records one run read on the grant's tenant.
func (s *Server) auditRunRead(call securityAlertsCall, what string, count int, code string) {
	s.auditSystem(call.grant.TeamID, auditActorRunRead, auditActionRunRead, "run", call.run.ID, map[string]any{
		"repo": call.grant.Repo, "what": what, "count": count, "code": code, "bot": call.grant.Bot,
	})
}
