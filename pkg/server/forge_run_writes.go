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

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// Run writes through the per-run publish grant.
//
// What a bot run used to write on the forge with its mounted forge_token it
// asks the server instead, bearer = the run's grant (X-Iterion-Run), like the
// run reads (forge_run_reads.go):
//
//   - POST /api/v1/forge/issue-comment — a comment on an issue or pull
//     request of the grant repository; on a pull-request lane, on the
//     grant's pull request only (publishCapIssueComment);
//   - POST /api/v1/forge/pr-thread-reply — a reply in the discussion of the
//     grant's pull request: inside a review thread, or on its conversation
//     (publishCapPRThreadReply);
//   - POST /api/v1/forge/issue-upsert — the bot's own issue, created or
//     updated: found by the marker the server writes into it, never by a
//     title a human could share (publishCapIssueUpsert);
//   - POST /api/v1/forge/pull-open — a pull request from a branch the run
//     may push onto the repository's default branch, or the open one of that
//     branch (publishCapPullOpen). Never a merge, never an auto-merge.
//
// Every capability here is a MUTATION (mutatingCapability), so the
// operator's kill switch strips them, and a grant loses them once every run
// holding it is over (retireRunWrites). A call passes the checks every grant
// surface shares (authorizeBoundCall: capability, repository, the run bound to
// the grant, trusted, of its tenant, still running), and the pull-request
// binding where the grant has one. The server writes with the connection's
// LIVE credential through the egress chokepoint: on a GitHub App connection,
// an installation token minted for the one call, narrowed to the one
// repository and the write permission the call needs (runGrantClientFor).
// Every text is bounded; a text past its bound is refused, never cut.
// ---------------------------------------------------------------------------

const (
	forgeIssueCommentPath  = "/api/v1/forge/issue-comment"
	forgePRThreadReplyPath = "/api/v1/forge/pr-thread-reply"
	forgeIssueUpsertPath   = "/api/v1/forge/issue-upsert"
	forgePullOpenPath      = "/api/v1/forge/pull-open"
)

// The bounds of a run write.
const (
	// runWriteMaxRequestBytes bounds a request body.
	runWriteMaxRequestBytes = 128 << 10
	// maxRunWriteBodyBytes bounds a comment's, an issue's or a pull
	// request's body: under the 65536 characters GitHub takes, with room for
	// the marker the server appends to an upserted issue.
	maxRunWriteBodyBytes = 60 << 10
	// maxRunWriteTitleBytes bounds an issue's or a pull request's title.
	maxRunWriteTitleBytes = 256
	// maxUpsertLabels / maxUpsertLabelBytes bound the labels of an upserted
	// issue; the first is the one its search lists by.
	maxUpsertLabels     = 10
	maxUpsertLabelBytes = 50
	// upsertPerPage / maxUpsertPages bound the search for the bot's own
	// issue. Past them the search is incomplete and the upsert refused: a
	// create on a partial search would duplicate the issue.
	upsertPerPage  = 100
	maxUpsertPages = 10
)

// The typed codes the run-write endpoints answer with, in `code` (a 4xx body)
// or `error_code` (a 5xx one).
const (
	runWriteRefusedNoToken      = "forge_write_no_grant_token"
	runWriteRefusedUnknownGrant = "forge_write_grant_unknown"
	runWriteRefusedNotEnabled   = "forge_write_not_enabled_on_server"
	runWriteRefusedBadRequest   = "forge_write_bad_request"
	runWriteRefusedNoCapability = "forge_write_no_capability"
	runWriteRefusedRepo         = "forge_write_repo_outside_grant"
	runWriteRefusedPull         = "forge_write_pull_outside_grant"
	runWriteRefusedRun          = "forge_write_run_not_grant_holder"
	runWriteRefusedRunOver      = "forge_write_run_over"
	runWriteRefusedNoConnection = "forge_write_connection_missing"
	runWriteRefusedHead         = "forge_write_head_outside_allowance"
	runWriteRefusedPushMode     = "forge_write_run_push_not_branches"
	runWriteRefusedNoBot        = "forge_write_grant_names_no_bot"
	runWriteUnsupported         = "forge_write_unsupported"
	runWritePermission          = "forge_write_permission_missing"
	runWriteCredential          = "forge_write_credential_unavailable"
	runWriteRateLimited         = "forge_write_rate_limited"
	runWriteIncomplete          = "forge_write_search_incomplete"
	runWriteNotFound            = "forge_write_not_found"
	runWriteForgeError          = "forge_write_forge_error"
	runWriteUnavailable         = "forge_write_unavailable"
)

const (
	auditActionRunWrite = "forge.run_write"
	auditActorRunWrite  = "forge-run-write"
)

// runWriteCodes are the run-write endpoints' codes for the shared grant
// checks. Which write a provider serves is decided per call, answered 501.
var runWriteCodes = grantCallCodes{
	what: "forge run write", noToken: runWriteRefusedNoToken, unknownGrant: runWriteRefusedUnknownGrant,
	notEnabled: runWriteRefusedNotEnabled, badRequest: runWriteRefusedBadRequest, noCapability: runWriteRefusedNoCapability,
	repo: runWriteRefusedRepo, run: runWriteRefusedRun, runOver: runWriteRefusedRunOver, noConnection: runWriteRefusedNoConnection,
	unsupported: runWriteUnsupported, unavailable: runWriteUnavailable, pull: runWriteRefusedPull,
	supported:         func(forge.Connection) error { return nil },
	capabilityOrigin:  "a repo-targeted run",
	unsupportedStatus: http.StatusNotImplemented,
}

// writeCapabilitiesOf is THE map from a manifest to the run-write
// capabilities a grant carries, sorted:
//
//   - issues at write: publishCapIssueComment, and on a lane bound to no
//     pull request publishCapIssueUpsert;
//   - on a pull-request lane, pull_requests at write: publishCapPRThreadReply;
//   - on a lane bound to no pull request, pull_requests AND repository at
//     write: publishCapPullOpen — a pull request opens from a branch the run
//     pushed, and pushing is the repository scope's.
//
// A nil manifest mints none.
func writeCapabilitiesOf(m *bundle.Manifest, pullRequest bool) []string {
	if m == nil || m.Forge == nil {
		return nil
	}
	atWrite := func(key string) bool { return permRank(m.Forge.TokenScopes[key]) >= permRank("write") }
	var caps []string
	if atWrite("issues") {
		caps = append(caps, publishCapIssueComment)
		if !pullRequest {
			caps = append(caps, publishCapIssueUpsert)
		}
	}
	if atWrite("pull_requests") {
		if pullRequest {
			caps = append(caps, publishCapPRThreadReply)
		} else if atWrite("repository") {
			caps = append(caps, publishCapPullOpen)
		}
	}
	slices.Sort(caps)
	return caps
}

// The GitHub App permission sets the run writes mint, each the write its
// endpoint is gated on plus the metadata baseline. GitHub gates a comment on
// the issues endpoint by the RESOURCE: issues for an issue, pull_requests for
// a pull request.
func issueWritePermissions() map[string]string {
	return map[string]string{"issues": "write", "metadata": "read"}
}

func pullWritePermissions() map[string]string {
	return map[string]string{"pull_requests": "write", "metadata": "read"}
}

// runWriteFailure types a write the forge did not take.
func runWriteFailure(err error) (int, string, string) {
	var perm *forge.PermissionError
	var st *forge.StatusError
	switch {
	case errors.Is(err, forge.ErrUnsupportedWrite):
		return http.StatusNotImplemented, runWriteUnsupported, err.Error()
	case errors.Is(err, forge.ErrIncompleteRead):
		return http.StatusBadGateway, runWriteIncomplete, err.Error()
	case errors.As(err, &perm), errors.Is(err, forge.ErrPermissionsNotGranted), errors.Is(err, forge.ErrForbidden):
		return http.StatusForbidden, runWritePermission, err.Error()
	case errors.As(err, &st) && st.Limit:
		return http.StatusTooManyRequests, runWriteRateLimited, err.Error()
	case errors.Is(err, forge.ErrNotFound):
		return http.StatusNotFound, runWriteNotFound, err.Error()
	default:
		return http.StatusBadGateway, runWriteForgeError, err.Error()
	}
}

// runWriteMintFailure types a client that could not be resolved.
func runWriteMintFailure(err error) (int, string, string) {
	var perm *forge.PermissionError
	if errors.Is(err, forge.ErrPermissionsNotGranted) || errors.As(err, &perm) {
		return http.StatusForbidden, runWritePermission, err.Error()
	}
	return http.StatusBadGateway, runWriteCredential, err.Error()
}

// runWriteRefusal is a run write's typed refusal body (below 500), or the
// shared error shape (at or above).
type runWriteRefusal struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
	Repo   string `json:"repo,omitempty"`
}

// runWriteText checks one text of a write: required or not, within max
// bytes. A text past its bound is refused, never cut: a write carries what
// its run decided, or nothing.
func runWriteText(name, v string, max int, required bool) error {
	if required && strings.TrimSpace(v) == "" {
		return fmt.Errorf("%s is required", name)
	}
	if len(v) > max {
		return fmt.Errorf("%s is %d bytes, past the %d-byte bound", name, len(v), max)
	}
	return nil
}

// runWriteBody checks a write's body as runWriteText does and returns the
// text the forge receives: inert to every iterion slash command
// (inertSlashCommand). It is the one place every comment-writing run write —
// issue_comment, pr_thread_reply, issue_upsert, pull_open — reads its body
// through: the forge shows the text under the identity iterion's command
// lanes answer, and a prompt-injected run would otherwise launch a bot by
// writing its command. GitLab quick actions are made inert by the GitLab
// client itself (forge.InertGitLabQuickActions), whatever the caller.
func runWriteBody(v string, max int, required bool) (string, error) {
	if err := runWriteText("body", v, max, required); err != nil {
		return "", err
	}
	return inertSlashCommand(v), nil
}

// inertSlashCommand returns text with the line webhooks.ParseSlashCommand
// reads a command from — the first line neither blank nor a quote — made
// inert when it opens with a slash: a backslash before the slash, which
// markdown renders as the slash alone and the command grammar no longer
// reads. Any other text is returned as given.
func inertSlashCommand(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ">") {
			continue
		}
		if strings.HasPrefix(trimmed, "/") {
			at := strings.Index(line, "/")
			lines[i] = line[:at] + "\\" + line[at:]
			return strings.Join(lines, "\n")
		}
		return text
	}
	return text
}

// runWriteHandler holds what every run write shares: the refusal and the
// audit.
type runWriteHandler struct {
	s     *Server
	w     http.ResponseWriter
	what  string
	runID string
	repo  string
}

func (h *runWriteHandler) refuse(status int, code, reason string) {
	h.s.logWarn("forge run write: %s on %q by run %q refused (%s): %s", h.what, h.repo, h.runID, code, reason)
	runReadAnswer(h.w, status, code, reason, runWriteRefusal{Code: code, Reason: reason, Repo: h.repo})
}

// fail answers a call that passed the checks and was not done, and audits it.
func (h *runWriteHandler) fail(call securityAlertsCall, status int, code, reason string) {
	h.s.auditRunWrite(call, h.what, "", code)
	h.refuse(status, code, reason)
}

// auditRunWrite records one run write on the grant's tenant.
func (s *Server) auditRunWrite(call securityAlertsCall, what, target, code string) {
	s.auditSystem(call.grant.TeamID, auditActorRunWrite, auditActionRunWrite, "run", call.run.ID, map[string]any{
		"repo": call.grant.Repo, "what": what, "target": target, "code": code, "bot": call.grant.Bot,
	})
}

// authorizeRunWrite decodes a run write's body strictly and bounded, then runs
// the shared grant checks (authorizeBoundCall) with the run-write codes.
// number > 0 binds the call to the grant's pull request.
func (s *Server) authorizeRunWrite(h *runWriteHandler, r *http.Request, into any, runID, repo *string, capability string, number func() int) (securityAlertsCall, bool) {
	token := strings.TrimSpace(r.Header.Get("X-Iterion-Run"))
	if token == "" || s.forgePublishTokens == nil {
		_, ref := s.authorizeBoundCall(r, token, "", "", capability, 0, runWriteCodes)
		h.refuse(ref.status, ref.code, ref.reason)
		return securityAlertsCall{}, false
	}
	if err := decodeRunWrite(h.w, r, into); err != nil {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, "invalid request body: "+err.Error())
		return securityAlertsCall{}, false
	}
	*runID, *repo = strings.TrimSpace(*runID), strings.TrimSpace(*repo)
	h.runID, h.repo = *runID, *repo
	call, ref := s.authorizeBoundCall(r, token, *runID, *repo, capability, number(), runWriteCodes)
	if ref != nil {
		h.refuse(ref.status, ref.code, ref.reason)
		return securityAlertsCall{}, false
	}
	return call, true
}

// decodeRunWrite decodes a run write's body strictly, bounded.
func decodeRunWrite(w http.ResponseWriter, r *http.Request, into any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, runWriteMaxRequestBytes))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/issue-comment

type runIssueCommentRequest struct {
	RunID  string `json:"run_id,omitempty"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// PullRequest says Number is a pull request (a merge request on GitLab,
	// whose notes are not an issue's). Implied on a pull-request lane.
	PullRequest bool   `json:"pull_request,omitempty"`
	Body        string `json:"body"`
}

type runWriteCommentResponse struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	ID      string `json:"id"`
	URL     string `json:"url,omitempty"`
	Created bool   `json:"created"`
}

// issueCommenter is the one issue method the comment needs.
type issueCommenter interface {
	CommentIssue(ctx context.Context, repo string, number int, body string) (forge.CommentRef, error)
}

// handleForgeIssueComment is POST /api/v1/forge/issue-comment.
func (s *Server) handleForgeIssueComment(w http.ResponseWriter, r *http.Request) {
	var req runIssueCommentRequest
	h := &runWriteHandler{s: s, w: w, what: "issue comment"}
	call, ok := s.authorizeRunWrite(h, r, &req, &req.RunID, &req.Repo, publishCapIssueComment, func() int { return 0 })
	if !ok {
		return
	}
	if req.Number <= 0 {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, "number is the issue or pull request to comment on")
		return
	}
	body, err := runWriteBody(req.Body, maxRunWriteBodyBytes, true)
	if err != nil {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, err.Error())
		return
	}
	req.Body = body
	// A grant bound to a pull request comments on that pull request only;
	// one bound to none, on any issue or pull request of its repository. The
	// binding is the one the authorization read (call.grant), never a second
	// read of the registry, whose miss would read as "bound to none".
	if g := call.grant; pullRequestBinding(g) == nil {
		if g.PullNumber <= 0 || req.Number != g.PullNumber {
			h.refuse(http.StatusForbidden, runWriteRefusedPull,
				fmt.Sprintf("the run token is scoped to pull request %s#%d, not #%d", g.Repo, g.PullNumber, req.Number))
			return
		}
		req.PullRequest = true
	}
	repo := call.grant.Repo
	perms := issueWritePermissions()
	if req.PullRequest {
		perms = pullWritePermissions()
	}
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, perms)
	if err != nil {
		status, code, reason := runWriteMintFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	var ref forge.CommentRef
	if req.PullRequest {
		rp, ok := client.(forge.PullThreadReplier)
		if !ok {
			h.fail(call, http.StatusNotImplemented, runWriteUnsupported, fmt.Sprintf("provider %s comments on no pull request", call.conn.Provider))
			return
		}
		ref, err = rp.ReplyPullThread(r.Context(), repo, req.Number, "", req.Body)
	} else {
		ic, ok := client.(issueCommenter)
		if !ok {
			h.fail(call, http.StatusNotImplemented, runWriteUnsupported, fmt.Sprintf("provider %s comments on no issue", call.conn.Provider))
			return
		}
		ref, err = ic.CommentIssue(r.Context(), repo, req.Number, req.Body)
	}
	if err != nil {
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	s.auditRunWrite(call, h.what, fmt.Sprintf("#%d", req.Number), "")
	writeJSONStatus(w, http.StatusOK, runWriteCommentResponse{Repo: repo, Number: req.Number, ID: ref.ID, URL: ref.URL, Created: true})
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/pr-thread-reply

type runPRThreadReplyRequest struct {
	RunID  string `json:"run_id,omitempty"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// DiscussionID is the review thread to reply in (a GitHub review
	// comment id, a GitLab discussion id); empty replies on the pull
	// request's conversation.
	DiscussionID string `json:"discussion_id,omitempty"`
	Body         string `json:"body"`
}

// handleForgePRThreadReply is POST /api/v1/forge/pr-thread-reply.
func (s *Server) handleForgePRThreadReply(w http.ResponseWriter, r *http.Request) {
	var req runPRThreadReplyRequest
	h := &runWriteHandler{s: s, w: w, what: "pull-request thread reply"}
	call, ok := s.authorizeRunWrite(h, r, &req, &req.RunID, &req.Repo, publishCapPRThreadReply, func() int { return req.Number })
	if !ok {
		return
	}
	if req.Number <= 0 {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, "number is the grant's pull request number")
		return
	}
	req.DiscussionID = strings.TrimSpace(req.DiscussionID)
	body, err := runWriteBody(req.Body, maxRunWriteBodyBytes, true)
	if err != nil {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, err.Error())
		return
	}
	req.Body = body
	if err := runWriteText("discussion_id", req.DiscussionID, 128, false); err != nil {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, err.Error())
		return
	}
	repo := call.grant.Repo
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, pullWritePermissions())
	if err != nil {
		status, code, reason := runWriteMintFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	rp, ok := client.(forge.PullThreadReplier)
	if !ok {
		h.fail(call, http.StatusNotImplemented, runWriteUnsupported, fmt.Sprintf("provider %s replies in no pull-request thread", call.conn.Provider))
		return
	}
	ref, err := rp.ReplyPullThread(r.Context(), repo, req.Number, req.DiscussionID, req.Body)
	if err != nil {
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	s.auditRunWrite(call, h.what, fmt.Sprintf("#%d/%s", req.Number, req.DiscussionID), "")
	writeJSONStatus(w, http.StatusOK, runWriteCommentResponse{Repo: repo, Number: req.Number, ID: ref.ID, URL: ref.URL, Created: true})
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/issue-upsert

// upsertKey is the key a bot names one of its issues by.
var upsertKey = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// upsertMarkerPrefix opens the marker the server writes into an upserted
// issue. A body carrying it is refused: a run never writes a marker, so no
// run can make another bot's search find an issue it wrote.
const upsertMarkerPrefix = "<!-- iterion:issue-upsert "

// upsertMarker is the marker of bot's issue key: the one thing the search
// recognises an issue by.
func upsertMarker(bot, key string) string {
	return upsertMarkerPrefix + "bot=" + bot + " key=" + key + " -->"
}

type runIssueUpsertRequest struct {
	RunID string `json:"run_id,omitempty"`
	Repo  string `json:"repo"`
	// Key names the issue among the bot's own.
	Key   string `json:"key"`
	Title string `json:"title"`
	Body  string `json:"body"`
	// Labels are set on a created issue; the first is the one the search
	// lists by. An update leaves the issue's labels alone.
	Labels []string `json:"labels"`
}

type runIssueUpsertResponse struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
	// Action is "created" or "updated".
	Action string `json:"action"`
	// Duplicates are other open issues carrying the same marker, left
	// untouched: the lowest number is the one updated.
	Duplicates []int `json:"duplicates,omitempty"`
}

// handleForgeIssueUpsert is POST /api/v1/forge/issue-upsert.
func (s *Server) handleForgeIssueUpsert(w http.ResponseWriter, r *http.Request) {
	var req runIssueUpsertRequest
	h := &runWriteHandler{s: s, w: w, what: "issue upsert"}
	call, ok := s.authorizeRunWrite(h, r, &req, &req.RunID, &req.Repo, publishCapIssueUpsert, func() int { return 0 })
	if !ok {
		return
	}
	req.Key, req.Title = strings.TrimSpace(req.Key), strings.TrimSpace(req.Title)
	bad := func(reason string) { h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, reason) }
	switch {
	case !upsertKey.MatchString(req.Key):
		bad("key must match " + upsertKey.String())
		return
	case len(req.Labels) == 0 || len(req.Labels) > maxUpsertLabels:
		bad(fmt.Sprintf("labels: 1 to %d, the first the one the issue is searched by", maxUpsertLabels))
		return
	case strings.Contains(req.Body, upsertMarkerPrefix) || strings.Contains(req.Title, upsertMarkerPrefix):
		bad("the issue text carries an upsert marker: the server writes it, a run never does")
		return
	}
	for i, l := range req.Labels {
		req.Labels[i] = strings.TrimSpace(l)
		if err := runWriteText("label", req.Labels[i], maxUpsertLabelBytes, true); err != nil {
			bad(err.Error())
			return
		}
	}
	if err := runWriteText("title", req.Title, maxRunWriteTitleBytes, true); err != nil {
		bad(err.Error())
		return
	}
	marker := upsertMarker(strings.TrimSpace(call.grant.Bot), req.Key)
	body, err := runWriteBody(req.Body, maxRunWriteBodyBytes-len(marker)-3, false)
	if err != nil {
		bad(err.Error())
		return
	}
	req.Body = body
	if strings.TrimSpace(call.grant.Bot) == "" || !upsertKey.MatchString(strings.TrimSpace(call.grant.Bot)) {
		h.refuse(http.StatusForbidden, runWriteRefusedNoBot, fmt.Sprintf("the grant names bot %q: an upserted issue is a bot's own, found by its slug", call.grant.Bot))
		return
	}
	repo := call.grant.Repo
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, issueWritePermissions())
	if err != nil {
		status, code, reason := runWriteMintFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	ic, ok := client.(forge.IssueClient)
	if !ok {
		h.fail(call, http.StatusNotImplemented, runWriteUnsupported, fmt.Sprintf("provider %s writes no issue", call.conn.Provider))
		return
	}
	author, err := s.grantWriterLogin(r.Context(), call.conn, repo)
	if err != nil {
		h.fail(call, http.StatusServiceUnavailable, runWriteUnavailable, "the identity the upserted issue is written under cannot be told, so the bot's own issue cannot be found: "+err.Error())
		return
	}
	mine, err := findOwnIssues(r.Context(), ic, repo, req.Labels[0], marker, author)
	if err != nil {
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	body = req.Body + "\n\n" + marker
	out := runIssueUpsertResponse{Repo: repo}
	var is forge.IssueRef
	if len(mine) > 0 {
		title := req.Title
		is, err = ic.UpdateIssue(r.Context(), repo, mine[0], forge.IssuePatch{Title: &title, Body: &body})
		out.Action, out.Duplicates = "updated", mine[1:]
	} else {
		is, err = ic.CreateIssue(r.Context(), repo, forge.NewIssue{Title: req.Title, Body: body, Labels: req.Labels})
		out.Action = "created"
	}
	if err != nil {
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	out.Number, out.URL = is.Number, is.URL
	s.auditRunWrite(call, h.what, fmt.Sprintf("%s #%d", out.Action, is.Number), "")
	writeJSONStatus(w, http.StatusOK, out)
}

// findOwnIssues lists the open issues of repo labelled label and returns,
// sorted, the numbers of those whose body carries marker and that author
// opened — the identity the grant writes under (grantWriterLogin). The
// marker is text any author can write: an outsider's issue carrying it is
// never the bot's own, and is never rewritten. A search that does not end
// within its bound is forge.ErrIncompleteRead: the caller would otherwise
// create a duplicate of an issue it did not reach.
func findOwnIssues(ctx context.Context, ic forge.IssueClient, repo, label, marker, author string) ([]int, error) {
	var mine []int
	for page := 1; page <= maxUpsertPages; page++ {
		list, err := ic.ListIssues(ctx, repo, forge.IssueListOptions{State: "open", Labels: []string{label}, Page: page, PerPage: upsertPerPage})
		if err != nil {
			return nil, err
		}
		for _, is := range list {
			if !is.IsPullRequest && strings.Contains(is.Body, marker) && strings.EqualFold(strings.TrimSpace(is.Author), author) {
				mine = append(mine, is.Number)
			}
		}
		if len(list) < upsertPerPage {
			slices.Sort(mine)
			return mine, nil
		}
	}
	return nil, fmt.Errorf("%w: more than %d open issues labelled %q: the bot's own issue cannot be told absent", forge.ErrIncompleteRead, maxUpsertPages*upsertPerPage, label)
}

// grantWriterLogin is the forge login a run write on (conn, repo) is
// authored under (forgeWriterFor): the repository's minted project bot on a
// connection that posts as one, else the connection's own account — on a
// GitHub App connection the App's bot ("<slug>[bot]"). An identity that
// cannot be told is an error: no issue is then the bot's own.
func (s *Server) grantWriterLogin(ctx context.Context, conn forge.Connection, repo string) (string, error) {
	if conn.MintsProjectBots() {
		if s.forgeIntegrations == nil {
			return "", fmt.Errorf("connection %s posts as per-repository bots but no integration store is wired", conn.ID)
		}
		ri, err := s.forgeIntegrations.GetByConnRepo(store.WithTenant(ctx, conn.TenantID), conn.TenantID, conn.ID, repo)
		if err != nil {
			return "", fmt.Errorf("resolve the project bot of %s on connection %s: %w", repo, conn.ID, err)
		}
		if ri.ProjectBot == nil || strings.TrimSpace(ri.ProjectBot.Login) == "" {
			return "", fmt.Errorf("%s on connection %s carries no minted bot login", repo, conn.ID)
		}
		return strings.TrimSpace(ri.ProjectBot.Login), nil
	}
	if login := strings.TrimSpace(conn.AccountLogin); login != "" {
		return login, nil
	}
	return "", fmt.Errorf("connection %s records no account login", conn.ID)
}

// ---------------------------------------------------------------------------
// POST /api/v1/forge/pull-open

type runPullOpenRequest struct {
	RunID string `json:"run_id,omitempty"`
	Repo  string `json:"repo"`
	// Head is the branch to open the pull request from, pushed by the run.
	Head  string `json:"head"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Draft bool   `json:"draft,omitempty"`
}

type runPullOpenResponse struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
	Head   string `json:"head"`
	Base   string `json:"base"`
	// Created is false when the head already had an open pull request: it is
	// answered, nothing is opened.
	Created bool `json:"created"`
}

// pullOpenHeadAllowed is the rule of the branches push allowance a pull
// request opens from: a valid branch name, never the default branch, never
// the engine's own namespaces (iterion/state/*, iterion/run-*).
func pullOpenHeadAllowed(head, defaultBranch string) error {
	switch {
	case strings.HasPrefix(head, "refs/"):
		return fmt.Errorf("head %q is a ref: name the branch", head)
	case head == defaultBranch:
		return fmt.Errorf("head %q is the default branch", head)
	case strings.HasPrefix(head, "iterion/state/"), strings.HasPrefix(head, "iterion/run-"):
		return fmt.Errorf("head %q is in the engine's own namespace (iterion/state/*, iterion/run-*)", head)
	}
	if err := git.ValidateBranchName(head); err != nil {
		return fmt.Errorf("head %q: %v", head, err)
	}
	return nil
}

// pullOpenPushAllowed refuses a pull request for a run whose stored push
// allowance is not branches: none, pr_head and state_ref push no branch a
// pull request could open from, and a run without a stored allowance pushes
// nothing.
func pullOpenPushAllowed(run *store.Run) error {
	if run == nil {
		return errors.New("the run is unknown: its push allowance cannot be read")
	}
	if run.GitPush == nil {
		return fmt.Errorf("run %s has no push allowance: it pushed no branch to open a pull request from", run.ID)
	}
	if secrets.GitPushMode(run.GitPush.Mode) != secrets.GitPushBranches {
		return fmt.Errorf("run %s may push %q, not %q: it pushed no branch to open a pull request from", run.ID, run.GitPush.Mode, secrets.GitPushBranches)
	}
	return nil
}

// handleForgePullOpen is POST /api/v1/forge/pull-open.
func (s *Server) handleForgePullOpen(w http.ResponseWriter, r *http.Request) {
	var req runPullOpenRequest
	h := &runWriteHandler{s: s, w: w, what: "pull open"}
	call, ok := s.authorizeRunWrite(h, r, &req, &req.RunID, &req.Repo, publishCapPullOpen, func() int { return 0 })
	if !ok {
		return
	}
	// A pull request opens from a branch the run pushed: only a run whose
	// sealed push allowance (store.Run.GitPush, decided at launch) is
	// branches can have pushed one. The capability alone, minted from the
	// manifest, does not say the run was allowed to push.
	if err := pullOpenPushAllowed(call.run); err != nil {
		h.refuse(http.StatusForbidden, runWriteRefusedPushMode, err.Error())
		return
	}
	req.Head, req.Title = strings.TrimSpace(req.Head), strings.TrimSpace(req.Title)
	if err := runWriteText("title", req.Title, maxRunWriteTitleBytes, true); err != nil {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, err.Error())
		return
	}
	body, err := runWriteBody(req.Body, maxRunWriteBodyBytes, false)
	if err != nil {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, err.Error())
		return
	}
	req.Body = body
	if req.Head == "" {
		h.refuse(http.StatusBadRequest, runWriteRefusedBadRequest, "head is the branch to open the pull request from")
		return
	}
	// Decided before the forge is asked; the default branch is checked
	// once it is read.
	if err := pullOpenHeadAllowed(req.Head, ""); err != nil {
		h.refuse(http.StatusForbidden, runWriteRefusedHead, err.Error())
		return
	}
	repo := call.grant.Repo
	client, err := s.runGrantClientFor(r.Context(), call.conn, repo, pullWritePermissions())
	if err != nil {
		status, code, reason := runWriteMintFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	po, ok1 := client.(forge.PullOpener)
	pc, ok2 := client.(forge.PullClient)
	if !ok1 || !ok2 {
		h.fail(call, http.StatusNotImplemented, runWriteUnsupported, fmt.Sprintf("provider %s opens no pull request", call.conn.Provider))
		return
	}
	ctx := r.Context()
	base, err := po.DefaultBranch(ctx, repo)
	if err != nil {
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	if err := pullOpenHeadAllowed(req.Head, base); err != nil {
		h.fail(call, http.StatusForbidden, runWriteRefusedHead, err.Error())
		return
	}
	answer := func(pr forge.PullRef, created bool) {
		s.auditRunWrite(call, h.what, fmt.Sprintf("%s→%s #%d created=%v", req.Head, base, pr.Number, created), "")
		writeJSONStatus(w, http.StatusOK, runPullOpenResponse{Repo: repo, Number: pr.Number, URL: pr.URL, Head: req.Head, Base: base, Created: created})
	}
	if pr, found, err := po.FindOpenPull(ctx, repo, req.Head, base); err != nil {
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	} else if found {
		answer(pr, false)
		return
	}
	pr, err := pc.CreatePull(ctx, repo, forge.NewPull{Title: req.Title, Body: req.Body, SourceBranch: req.Head, TargetBranch: base, Draft: req.Draft})
	if err != nil {
		// A concurrent call may have opened it between the search and the
		// create: the forge refuses the second, and the open one answers.
		if existing, found, ferr := po.FindOpenPull(ctx, repo, req.Head, base); ferr == nil && found {
			answer(existing, false)
			return
		}
		status, code, reason := runWriteFailure(err)
		h.fail(call, status, code, reason)
		return
	}
	answer(pr, true)
}
