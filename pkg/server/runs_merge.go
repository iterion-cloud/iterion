package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// mergeRunRequest is the body of POST /api/runs/{id}/merge. Fields map
// directly onto runview.MergeRequest; the indirection keeps the wire
// shape decoupled from the internal type so we can add UI-only fields
// (e.g. dryRun preview) without leaking them through the service.
type mergeRunRequest struct {
	MergeStrategy string `json:"merge_strategy,omitempty"`
	MergeInto     string `json:"merge_into,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`
}

// mergeRequestOverBoundCode is the stable code of the 400 refusing a merge
// request whose commit message or target exceeds what a run records of it
// (runview.ErrMergeRequestOverBound).
const mergeRequestOverBoundCode = "merge_request_over_bound"

// mergeRunResponse echoes the persisted state after a successful merge,
// so the studio can update its local snapshot without an extra GET.
type mergeRunResponse struct {
	RunID         string              `json:"run_id"`
	MergedCommit  string              `json:"merged_commit"`
	MergedInto    string              `json:"merged_into"`
	MergeStrategy store.MergeStrategy `json:"merge_strategy"`
	MergeStatus   store.MergeStatus   `json:"merge_status"`
}

// handleMergeRun applies a UI-driven squash/merge against the run's
// persisted storage branch. Preconditions are validated by the service
// (FinalCommit/FinalBranch present, not already merged) and surface as
// 4xx; merge guards (target == current branch, clean working tree, FF
// ancestry) surface as 409 — the storage branch is preserved in either
// case so the user can retry after fixing the underlying repo state.
func (s *Server) handleMergeRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	var req mergeRunRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid request: %v", err)
		return
	}

	// A request the gate admitted on its expected birth merges that run
	// only: every store access of the merge is bound to it (actionOrigin).
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	res, err := s.runs.PerformMergeCtx(ctx, id, runview.MergeRequest{
		Strategy:      store.MergeStrategy(req.MergeStrategy),
		MergeInto:     req.MergeInto,
		CommitMessage: req.CommitMessage,
	})
	if err != nil {
		if s.writeActionFailure(w, r, a, err) || s.writeBotTreeWait(w, r, err) {
			return
		}
		if errors.Is(err, runview.ErrMergeRequestOverBound) {
			s.httpErrorCode(w, r, http.StatusBadRequest, mergeRequestOverBoundCode, "merge: %v", err)
			return
		}
		// The service's error messages are descriptive enough to surface
		// directly; the studio renders them as a toast. 409 conveys
		// "preconditions not met / guard rejected" — the storage branch
		// still exists, so the failure is recoverable.
		s.httpErrorFor(w, r, http.StatusConflict, "merge: %v", err)
		return
	}
	s.maybeTransitionMergedIssue(r.Context(), id, res.SourceIssueID)
	s.writeJSONFor(w, r, mergeRunResponse{
		RunID:         id,
		MergedCommit:  res.MergedCommit,
		MergedInto:    res.MergedInto,
		MergeStrategy: res.MergeStrategy,
		MergeStatus:   res.MergeStatus,
	})
}

// commitAndFinalizeRequest is the body of POST
// /api/runs/{id}/commit-and-finalize. Mirrors mergeRunRequest's
// shape — the operator supplies the commit message; everything
// else is derived from the run record.
type commitAndFinalizeRequest struct {
	CommitMessage string `json:"commit_message"`
}

// handleCommitAndFinalize stages and commits a run's uncommitted
// workdir changes, then promotes the new HEAD onto a persistent
// branch via the standard finalize path. After it returns the
// existing /merge endpoint takes over — the response shape carries
// enough state for the studio to pivot to its merge UX without an
// extra GET. Preconditions surface as 409 (the workdir is preserved
// in every failure mode so retries are safe).
func (s *Server) handleCommitAndFinalize(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	var req commitAndFinalizeRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid request: %v", err)
		return
	}
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	res, err := s.runs.CommitAndFinalizeCtx(ctx, id, req.CommitMessage)
	if err != nil {
		if s.writeActionFailure(w, r, a, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusConflict, "commit-and-finalize: %v", err)
		return
	}
	// When finalize auto-FF'd the commit straight onto the target branch
	// (MergeStatus="merged"), there's no follow-up /merge click — so this
	// is the only place that can close the source issue. The common path
	// (status flips to "pending") leaves the issue alone; /merge handles
	// it after the operator confirms.
	if res.MergeStatus == store.MergeStatusMerged {
		s.maybeTransitionMergedIssue(r.Context(), id, res.SourceIssueID)
	}
	s.writeJSONFor(w, r, res)
}

// forgeTokenForRun is the runview.ForgeTokenResolver for repo-targeted
// merges: it opens the managed forge secret the launch pinned on the run
// (SecretOverrides["forge_token"]), re-minting it first when it belongs to
// a github_app connection — those installation tokens live one hour, so a
// stored value is usually dead by merge time (same point-of-use re-mint
// the launch path does).
// It is also the SECOND carrier of that token, and the one the sealed-bundle
// withdrawal does not cover: the bundle is built per run by the publisher,
// while this opens the pinned secret id off the run document, server-side, at
// merge time. A run whose workspace holds code the tenant did not write never
// gets it — the merge would push that tree into the tenant's own branch under
// the tenant's forge identity, which is the whole thing the fork lane exists
// not to do.
func (s *Server) forgeTokenForRun(ctx context.Context, r *store.Run) (string, error) {
	if r == nil || r.RepoURL == "" {
		return "", nil
	}
	if !r.Trust.Trusted() {
		return "", fmt.Errorf("run %s runs on an untrusted workspace (trust=%q): the tenant's forge token is never opened for it", r.ID, string(r.Trust))
	}
	secID := r.SecretOverrides[repoLaunchSecretName]
	if secID == "" {
		return "", fmt.Errorf("run %s is repo-targeted but pins no forge_token secret — its connection could not be resolved at launch", r.ID)
	}
	o := s.forgeOrchestrator
	if o == nil || o.Secrets == nil || o.Sealer == nil {
		return "", fmt.Errorf("forge integrations are not wired on this server — cannot open the run's forge token")
	}
	tctx := store.WithTenant(ctx, r.TenantID)
	// Bind the token before opening it, through the same provenance rule
	// every lane applies (forgeSecretOwner): a connection's managed secret,
	// or a per-repository bot's secret, reaches the owning connection's
	// base; a secret its integration names a connection the team no longer
	// holds reaches nothing; a pinned secret nothing manages any more (forge
	// re-linked since launch) is a hand-entered secret, bound to the SaaS
	// origins and the operator's ITERION_WEBHOOK_FORGE_HOSTS.
	owner, managed, err := s.forgeSecretOwner(tctx, r.TenantID, secID)
	if err != nil {
		// A listing failure would silently skip the re-mint and the host
		// check — fail here, with the cause.
		return "", fmt.Errorf("bind the forge token of the merge of %s: %w", r.ID, err)
	}
	strict := s.outboundStrict()
	var conn *forge.Connection
	// A per-repository bot's secret is the integration's, not the
	// connection's own: the merge does not use it (see below).
	projectBot := false
	var cred boundForgeCredential
	switch {
	case managed && owner.Provider == "":
		return "", fmt.Errorf("run %s: forge token secret %s is managed through connection %s, which the team no longer holds — refusing to open the token", r.ID, secID, owner.ID)
	case managed:
		cred = forgeCredentialForManagedSecret(owner, "", secID, "", strict)
		conn = &owner
		projectBot = owner.ManagedSecretID != secID
	default:
		s.logWarn("merge: no connection backs forge token secret %s (run %s) — binding the stored token as a hand-entered secret, without re-mint", secID, r.ID)
		cred, err = forgeCredentialForHandEnteredSecret(secID, "", strict, forge.ProviderGitHub, forge.ProviderGitLab, forge.ProviderForgejo)
		if err != nil {
			return "", fmt.Errorf("bind the forge token of the merge of %s: %w", r.ID, err)
		}
	}
	// The merge presents the token to the http(s) RepoURL's origin only
	// (gitlib.AuthEnv scopes it there, and sends nothing for an ssh or
	// scp-like remote): refuse to open it for an origin cred is not bound
	// to. A non-http(s) remote still has to name the connection's host — a
	// mismatch means the run doc drifted from what launch resolved.
	lower := strings.ToLower(strings.TrimSpace(r.RepoURL))
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		if err := cred.permits(r.RepoURL, strict); err != nil {
			return "", fmt.Errorf("run %s targets %s: refusing to open its forge token: %w", r.ID, r.RepoURL, err)
		}
	} else if conn != nil && !sameForgeHost(conn.BaseURL(), r.RepoURL) {
		return "", fmt.Errorf("run %s targets %s but its pinned forge connection authenticates to %s — refusing to open the token", r.ID, r.RepoURL, conn.BaseURL())
	}
	if projectBot {
		// A member's merge goes out under the repository's project bot —
		// the narrowest credential that may merge — never escalated to the
		// connection's admin grant (a group token, a person's OAuth): a bot
		// whose role may not merge refuses the merge, naming the remedy
		// (forge_merge_credential.go).
		ri, err := s.integrationManagingSecret(tctx, r.TenantID, secID)
		if err != nil {
			return "", fmt.Errorf("run %s: %w", r.ID, err)
		}
		if err := projectBotMergeRefusal(ri); err != nil {
			return "", fmt.Errorf("run %s: %w", r.ID, err)
		}
	}
	if conn != nil && !projectBot {
		// Best-effort: a mint failure keeps the stored token,
		// which may still be live within its hour.
		_, _ = o.EnsureManagedSecret(tctx, conn, "merge")
	}
	gs, err := o.Secrets.Get(tctx, secID)
	if err != nil {
		return "", fmt.Errorf("forge token secret %s: %w", secID, err)
	}
	// The use is committed once the token passes the refusal below: a
	// refused token is not handed on, so it records nothing.
	pending, err := secrets.NewPendingUses(o.CredentialUses())
	if err != nil {
		return "", fmt.Errorf("run %s: %w", r.ID, err)
	}
	raw, err := secrets.UseGenericSecret(tctx, pending, o.Sealer, gs)
	if err != nil {
		return "", fmt.Errorf("unseal forge token %s: %w", secID, err)
	}
	// The binding above ran before the value was known; a pat connection's
	// managed secret copies its token, and a token the pasted-token policy
	// refuses is not presented — the refusal forgeCredentialForManagedSecret
	// and connection.ForgeAdminToken apply to every other opener.
	if conn != nil {
		if err := connection.StoredPATRefusal(*conn, string(raw)); err != nil {
			clear(raw)
			return "", fmt.Errorf("run %s: refusing to open its forge token: %w", r.ID, err)
		}
	}
	pending.Commit(tctx)
	return string(raw), nil
}

// integrationManagingSecret is the repository integration whose minted
// project bot secret is secretID.
func (s *Server) integrationManagingSecret(ctx context.Context, tenantID, secretID string) (forge.RepoIntegration, error) {
	if s.forgeIntegrations == nil {
		return forge.RepoIntegration{}, errors.New("no integration store is wired")
	}
	ints, err := s.forgeIntegrations.ListByTenant(ctx, tenantID)
	if err != nil {
		return forge.RepoIntegration{}, fmt.Errorf("list the forge integrations of team %s: %w", tenantID, err)
	}
	for _, ri := range ints {
		if ri.ManagedSecretID == secretID {
			return ri, nil
		}
	}
	return forge.RepoIntegration{}, fmt.Errorf("no repository integration manages secret %s", secretID)
}

// maybeTransitionMergedIssue fires the dispatcher's MergedState
// transition for a run's source issue when the merge succeeds. Silent
// no-op when:
//   - no Dispatcher is wired (CLI/cloud variants without an actor),
//   - issueID is empty (run wasn't dispatcher-spawned),
//   - or the dispatcher's MergedState config is empty / "none".
//
// The caller supplies issueID from MergeResponse.SourceIssueID so this
// path never hits the store — the merge handler already loaded and
// persisted the run.
//
// Tracker errors are logged but never propagated — the merge response
// stays clean, and the operator can move the issue manually if the
// auto-transition didn't land.
func (s *Server) maybeTransitionMergedIssue(ctx context.Context, runID, issueID string) {
	if s.cfg.Dispatcher == nil || issueID == "" {
		return
	}
	if err := s.cfg.Dispatcher.TransitionMergedIssue(ctx, issueID); err != nil {
		s.logger.Warn("server: post-merge issue transition (run=%s, issue=%s): %v", runID, issueID, err)
	}
}

// ---------------------------------------------------------------------------
// Conflict-resolution endpoints
// ---------------------------------------------------------------------------

// handleGetMergeConflicts returns the structured conflict state for a
// run whose squash merge hit content conflicts. 404 when the run
// isn't conflicted (the studio shouldn't be calling here unless
// merge_status === "conflicted").
func (s *Server) handleGetMergeConflicts(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	adm, ok := s.admitConflictListing(w, r, false)
	if !ok {
		return
	}
	defer adm.release()
	res, err := s.runs.GetMergeConflicts(r.Context(), id)
	if err != nil {
		if s.writeConflictPendingRefusal(w, r, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusNotFound, "conflicts: %v", err)
		return
	}
	s.writeConflictListing(w, r, adm, res)
}

// resolveMergeConflictRequest carries one file's resolved content. The
// path identifies which conflicted file to resolve; the service-side
// validation rejects paths outside the current conflict set so this
// endpoint cannot be used to overwrite arbitrary files.
type resolveMergeConflictRequest struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// handleResolveMergeConflict accepts a resolved file payload and
// stages it via `git add`. 200 with a fresh conflict snapshot on
// success so the studio can update its accordion without a separate
// GET.
func (s *Server) handleResolveMergeConflict(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	var req resolveMergeConflictRequest
	if err := readJSON(r, &req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid request: %v", err)
		return
	}
	if req.Path == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "path required")
		return
	}
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	adm, ok := s.admitConflictListing(w, r, false)
	if !ok {
		return
	}
	defer adm.release()
	if err := s.runs.ResolveMergeConflictFile(ctx, id, req.Path, req.Content); err != nil {
		if s.writeActionFailure(w, r, a, err) || s.writeBotTreeWait(w, r, err) || s.writeConflictPendingRefusal(w, r, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusConflict, "resolve: %v", err)
		return
	}
	// Return the fresh state so the UI can reflect the now-staged file
	// without polling.
	res, err := s.runs.GetMergeConflicts(ctx, id)
	if err != nil {
		if s.writeActionFailure(w, r, a, err) || s.writeConflictPendingRefusal(w, r, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "refresh: %v", err)
		return
	}
	s.writeConflictListing(w, r, adm, res)
}

// resolveConflictWithAgentRequest is the body of the "resolve all
// with agent" endpoint. Empty body invokes the default resolver bot;
// callers can pin a specific model for the resolution.
type resolveConflictWithAgentRequest struct {
	// Model overrides the resolver bot's default. Empty uses the
	// bot's pinned model. Format: "<provider>/<model>" (claw spec).
	Model string `json:"model,omitempty"`
}

// writeContentBoundaryRefusedError answers an auxiliary LLM surface's
// refusal to send a stamped run's content through a server-side model
// (runview.ErrPoolContentRefused, the pool stamp and the content boundary
// alike): 403 with the stable code and the refusal's own sentence, which
// names the remedy.
func (s *Server) writeContentBoundaryRefusedError(w http.ResponseWriter, r *http.Request, operation string, err error) bool {
	if !errors.Is(err, runview.ErrPoolContentRefused) {
		return false
	}
	s.writeJSONError(w, r, http.StatusForbidden, map[string]any{
		"error":      fmt.Sprintf("%s: %v", operation, err),
		"error_code": runview.ContentBoundaryRefusedErrorCode,
	})
	return true
}

// handleResolveConflictWithAgent runs the LLM resolver against every
// conflicted file and returns the refreshed snapshot. 500 when no
// LLM credential is reachable — the studio surfaces the error
// verbatim so the operator knows to sign in. 409 when the conflict
// changed while the model answered (runview.ErrConflictSetChanged): a
// manual resolution, an edit or an abort made meanwhile stands, and
// nothing of the answer was staged.
func (s *Server) handleResolveConflictWithAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	var req resolveConflictWithAgentRequest
	_ = readJSON(r, &req) // body is optional
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	// The agent's resolution is admitted for its first phase (the listing
	// and the prompt), then resizes its share to each later one — the
	// model call, the staging, its answer (runview.ConflictHold).
	adm, ok := s.admitConflictListing(w, r, true)
	if !ok {
		return
	}
	defer adm.release()
	res, err := s.runs.ResolveAllConflictsWithAgent(runview.WithConflictHold(ctx, adm), id, req.Model)
	if err != nil {
		if s.writeActionFailure(w, r, a, err) || s.writeContentBoundaryRefusedError(w, r, "agent resolve", err) || s.writeBotTreeWait(w, r, err) ||
			s.writeConflictAdmissionRefusal(w, r, err) || s.writeConflictPendingRefusal(w, r, err) {
			return
		}
		if errors.Is(err, runview.ErrConflictSetChanged) {
			s.httpErrorFor(w, r, http.StatusConflict, "agent resolve: %v", err)
			return
		}
		s.httpErrorFor(w, r, http.StatusInternalServerError, "agent resolve: %v", err)
		return
	}
	s.writeConflictListing(w, r, adm, res)
}

// finalizeMergeConflictRequest accepts an optional message override
// that, when empty, falls back to the message captured on the run at
// conflict-time.
type finalizeMergeConflictRequest struct {
	Message string `json:"message,omitempty"`
}

// handleFinalizeMergeConflict commits the resolved squash merge.
// Returns the same shape as the conflict-free /merge endpoint so the
// studio can reuse its post-merge update path.
func (s *Server) handleFinalizeMergeConflict(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	var req finalizeMergeConflictRequest
	_ = readJSON(r, &req)
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	res, err := s.runs.FinalizeMergeAfterConflict(ctx, id, req.Message)
	if err != nil {
		if s.writeActionFailure(w, r, a, err) || s.writeBotTreeWait(w, r, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusConflict, "finalize: %v", err)
		return
	}
	s.maybeTransitionMergedIssue(r.Context(), id, res.SourceIssueID)
	s.writeJSONFor(w, r, mergeRunResponse{
		RunID:         id,
		MergedCommit:  res.MergedCommit,
		MergedInto:    res.MergedInto,
		MergeStrategy: res.MergeStrategy,
		MergeStatus:   res.MergeStatus,
	})
}

// handleAbortMergeConflict resets the worktree, clearing the
// conflict state. The run's merge_status flips back to "failed" so
// the operator can retry via the normal merge flow.
func (s *Server) handleAbortMergeConflict(w http.ResponseWriter, r *http.Request) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.rejectCrossStoreWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.httpErrorFor(w, r, http.StatusBadRequest, "missing run id")
		return
	}
	a := s.admittedAction(r, id)
	ctx, ok := s.actionContext(w, r, a)
	if !ok {
		return
	}
	if err := s.runs.AbortMergeConflict(ctx, id); err != nil {
		if s.writeActionFailure(w, r, a, err) || s.writeBotTreeWait(w, r, err) {
			return
		}
		s.httpErrorFor(w, r, http.StatusConflict, "abort: %v", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sameForgeHost reports whether two git URLs point at the same forge
// host (case-insensitive; ports and paths ignored — a connection's
// base URL is canonicalised to scheme+host at connect time). Uses the
// shared extractor so the scp-like form a schedule can carry
// ([user@]host:path) matches instead of being refused as hostless.
func sameForgeHost(baseURL, repoURL string) bool {
	b, err := gitlib.RepoHost(baseURL)
	if err != nil {
		return false
	}
	r, err := gitlib.RepoHost(repoURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(b, r)
}
