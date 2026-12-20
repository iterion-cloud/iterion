package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Org-side ex-ante validation of repo-bot provisioning
// (Org.RequireProvisionApproval): a team admin's enable/update request is
// parked as a forge.ProvisionApproval — with ZERO forge-side surface
// created — until an org admin approves (replays the exact request through
// the orchestrator) or rejects (deletes it). Org admins and super-admins
// are never gated by the approval queue: they already hold the approval
// right.
//
// The approval REPLAYS the parked request through forge.Orchestrator.Provision,
// so it mints the repo's webhook token exactly as the enable it stands for
// does — when that enable mints one — and applies the bots, routing and pool
// it chose. Every approval answers to the derivation chokepoint
// (auth.MintTeamToken) before it replays anything, whether it stands for a
// new repo or an update: the approver's live session decides the credentials
// the parked request chose. The reject deletes the record and mints nothing.
func (s *Server) registerForgeApprovalRoutes() {
	s.mux.Handle("GET /api/orgs/{id}/provision-approvals", s.requireAuth(http.HandlerFunc(s.handleListOrgProvisionApprovals)))
	s.mux.Handle("POST /api/orgs/{id}/provision-approvals/{approval_id}/approve", s.requireAuth(http.HandlerFunc(s.handleApproveProvision)))
	s.mux.Handle("POST /api/orgs/{id}/provision-approvals/{approval_id}/reject", s.requireAuth(http.HandlerFunc(s.handleRejectProvision)))
	s.mux.Handle("GET /api/teams/{id}/provision-approvals", s.requireAuth(http.HandlerFunc(s.handleListTeamProvisionApprovals)))
}

// provisionOrgRequiringApproval returns the parent org's id when THIS
// caller's provisioning on THIS team must go through the approval queue:
// the approval store is wired, the org opted in, and the caller does not
// already hold the org-admin approval right. Empty string = provision
// directly.
//
// FAIL CLOSED: a store error reading the team or the org is returned as
// an error, never as "no approval needed" — otherwise a transient Mongo
// blip would silently bypass Org.RequireProvisionApproval. A team with no
// parent org (local mode, legacy rows) legitimately has no approval
// authority and provisions directly.
func (s *Server) provisionOrgRequiringApproval(ctx context.Context, id auth.Identity, teamID string, drawsShared bool) (string, error) {
	org, _, err := s.provisionDecision(ctx, id, teamID, drawsShared)
	return org, err
}

// Bypassing the queue on the strength of the org role is a separate
// authority, even when the actor also has a team membership.
func (s *Server) provisionDecision(ctx context.Context, id auth.Identity, teamID string, drawsShared bool) (string, string, error) {
	if s.provisionApprovals == nil || s.authSvc == nil {
		return "", mfa.Manage, nil
	}
	t, err := s.authStore().GetTeam(ctx, teamID)
	if err != nil {
		return "", mfa.Manage, fmt.Errorf("resolve team %s for the provision-approval gate: %w", teamID, err)
	}
	if t.OrgID == "" {
		return "", mfa.Manage, nil
	}
	o, err := s.authStore().GetOrg(ctx, t.OrgID)
	if err != nil {
		return "", mfa.Manage, fmt.Errorf("resolve org %s for the provision-approval gate: %w", t.OrgID, err)
	}
	if !o.RequireProvisionApproval {
		return "", mfa.Manage, nil
	}

	// A team that funds its OWN runs answers to nobody for what it spends,
	// so an org that scoped its gate to shared credentials lets it through
	// — unless THIS request binds the repo's runs to a shared key pool
	// (drawsShared, ADR-164): those runs are funded by the pool, not the
	// team, which is exactly what the scope exists to review. Same
	// fail-closed rule as the reads above: a store error parks the request
	// rather than waving it past the gate.
	if o.EffectiveProvisionApprovalScope() == identity.ProvisionApprovalSharedCredentials && !drawsShared {
		funded, err := s.teamFundsItsOwnRuns(ctx, teamID)
		if err != nil {
			return "", mfa.Manage, fmt.Errorf("resolve team %s credentials for the provision-approval gate: %w", teamID, err)
		}
		if funded {
			return "", mfa.Manage, nil
		}
	}
	if can, err := s.canManageOrgOrFail(ctx, id, t.OrgID); err != nil {
		return "", "", err
	} else if can {
		return "", mfa.ManageOrg, nil
	}
	return t.OrgID, mfa.Manage, nil
}

// teamFundsItsOwnRuns reports whether the team holds a credential of its
// own — a team-scoped BYOK key or a team forfait — for ANY wire.
//
// Any wire, not the wires the requested bots will actually use, and that is
// a deliberate limit rather than an oversight: the gate holds bot IDs, and
// deciding which providers they resolve to would mean loading every bundle
// and re-deriving its routes at provisioning time, for an answer the next
// `--var model=…` invalidates. A team holding only an OpenAI key can
// therefore provision Anthropic-only automation without review.
//
// What that costs is bounded, because this flag governs REVIEW, not
// spending. Whether such a run may draw on the org's key is the org's
// CredentialAudience — which admits nobody by default and is the org
// admin's explicit act — and whether it may draw on the deployment's is the
// platform audience. Pairing `shared_credentials` with an enforced platform
// audience is what makes "BYOK is free, shared keys are reviewed" hold at
// the wire level; the flag alone expresses "brings a credential", which is
// coarser and says so.
//
// USER-scoped keys deliberately do not count. The owner of a webhook,
// board or schedule launch is a synthetic identity with no personal
// credential, so one member's key funds none of the automated runs the
// provisioning being reviewed would create; counting it would let a team
// pass the gate on a credential its repo integrations can never reach.
//
// Errors propagate: the caller parks on them. "I could not tell" must
// never read as "they pay their own way" — that is the direction in which
// a mistake spends the org's money.
func (s *Server) teamFundsItsOwnRuns(ctx context.Context, teamID string) (bool, error) {
	tctx := store.WithTenant(ctx, teamID)
	if s.apiKeys != nil {
		keys, err := s.apiKeys.ListByTeam(tctx, teamID, "")
		if err != nil {
			return false, fmt.Errorf("list team api keys: %w", err)
		}
		if len(keys) > 0 {
			return true, nil
		}
	}
	if s.oauthStore != nil {
		recs, err := s.oauthStore.ListByUser(tctx, secrets.OrgOwnerKey(teamID))
		if err != nil {
			return false, fmt.Errorf("list team forfaits: %w", err)
		}
		if len(recs) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// parkProvisionRequest records the pending request and answers the team
// admin with 202 + the approval id. The routing block is validated at the
// edge exactly as the direct path would refuse it; a block the decoder
// refused never reaches a park. The launch-vars admissibility check is
// NOT replayed here — a recorded request the stores refuse
// deterministically is consumed at approve with its reason
// (forge.provision.approval_refused), never left squatting in the queue
// as an unapprovable record. baseBotIDs / baseHoldLabels /
// baseLabelAllowlist snapshot the integration's live sets for update
// requests (nil for new repos) so the approver's card can render what the
// change replaces, lifts or widens. routing + routingSpoke replay the
// request's three-way voice (absent keeps / null clears / object
// replaces): the parked record stores both facts, so the approval applies
// what the org actually saw. The same for the spoken-empty switches: the
// three Set flags record that the body NAMED launch_vars / hold_labels /
// label_allowlist, the fact the empty value itself cannot carry across
// the json wire the approver's card reads.
func (s *Server) parkProvisionRequest(w http.ResponseWriter, r *http.Request, start auth.Starter, public []string, conn forge.Connection, base forge.RepoIntegration, id auth.Identity, orgID, teamID string, req forgeEnableReq, integrationID string, replace bool, baseBotIDs, baseHoldLabels, baseLabelAllowlist []string, routing *llmroute.Policy, routingSpoke bool, pool *credpool.Binding, poolSpoke bool) {
	a := forge.ProvisionApproval{
		Expected:           req.Expected,
		ID:                 uuid.NewString(),
		OrgID:              orgID,
		TenantID:           teamID,
		ConnectionID:       req.ConnectionID,
		RepoFullName:       req.Repo,
		BotIDs:             req.BotIDs,
		IntegrationID:      integrationID,
		Replace:            replace,
		BaseBotIDs:         baseBotIDs,
		BaseHoldLabels:     baseHoldLabels,
		BaseLabelAllowlist: baseLabelAllowlist,
		ScheduleCrons:      req.ScheduleCrons,
		LaunchVars:         req.LaunchVars,
		LaunchVarsReplace:  req.LaunchVarsReplace,
		LaunchVarsSet:      req.LaunchVars != nil,
		Overlap:            req.Overlap,
		AutoFix:            req.AutoFixOnGateFailure,
		HoldLabels:         req.HoldLabels,
		HoldLabelsSet:      req.HoldLabels != nil,
		LabelAllowlist:     req.LabelAllowlist,
		LabelAllowlistSet:  req.LabelAllowlist != nil,
		BotTriggers:        req.BotTriggers,
		Routing:            routing,
		RoutingSet:         routingSpoke,
		Pool:               pool,
		PoolSet:            poolSpoke,
		RequestedBy:        id.UserID,
		CreatedAt:          time.Now().UTC(),
	}
	if err, answered := s.commitDoor(w, r, start, public, func(tx context.Context) error {
		if start.Version != 0 {
			tx = store.WithTenant(tx, teamID)
			if start.Action.Destination.OrgID != orgID {
				return errPlatformCAS
			}
			if _, err := s.currentForgeTarget(tx, conn); err != nil {
				return err
			}
			if err := s.requireForgeEpoch(tx, teamID, conn.ID, a.RepoFullName, base); err != nil {
				return err
			}
			if err := s.forgeConnections.FenceProvision(tx, teamID, conn.ID); err != nil {
				return err
			}
		}
		return s.provisionApprovals.Create(tx, a)
	}); answered {
		return
	} else if err != nil {
		httpError(w, http.StatusConflict, "%s", err.Error())
		return
	}
	// Dual-write, like approve/reject: the team trail carries the request
	// for its members, and the ORG trail is what the approver reads — a
	// request only visible team-side never surfaces in Org → Audit.
	s.auditTenant(r, teamID, "forge.provision.approval_requested", "provision_approval", a.ID, map[string]any{
		"repo": a.RepoFullName, "bots": a.BotIDs, "org_id": orgID,
	})
	s.auditOrg(r, orgID, "forge.provision.approval_requested", "provision_approval", a.ID, map[string]any{
		"repo": a.RepoFullName, "bots": a.BotIDs, "team_id": teamID,
	})
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"pending_approval": true,
		"approval_id":      a.ID,
		"detail":           "this org requires an org admin to approve repo provisioning; the request is queued and nothing was created on the forge yet",
	})
}

// provisionApprovalView is a parked request as the approval queue answers
// it: the record, and the credential choices approving it makes
// (provisionCredentialChoices), so the approver sees them before deciding.
type provisionApprovalView struct {
	forge.ProvisionApproval
	// CredentialChoices names what approving the request decides about the
	// stored credentials the repo's launches spend: "bots" (each bot's
	// forge secret binding and token scopes), "routing" and "pool" when the
	// request set those blocks. The approval asks the approver's live
	// session for them, whoever parked the request.
	CredentialChoices []string `json:"credential_choices"`
}

// provisionCredentialChoices names the credential choices a parked request
// makes once approved: its bot set always, its routing and pool blocks when
// the request spoke them.
func provisionCredentialChoices(a forge.ProvisionApproval) []string {
	choices := []string{"bots"}
	if a.RoutingSet {
		choices = append(choices, "routing")
	}
	if a.PoolSet {
		choices = append(choices, "pool")
	}
	return choices
}

// provisionApprovalViews wraps each record with its credential choices.
func provisionApprovalViews(list []forge.ProvisionApproval) []provisionApprovalView {
	out := make([]provisionApprovalView, 0, len(list))
	for _, a := range list {
		out = append(out, provisionApprovalView{ProvisionApproval: a, CredentialChoices: provisionCredentialChoices(a)})
	}
	return out
}

func (s *Server) handleListOrgProvisionApprovals(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "org admin or owner required")
		return
	}
	if s.provisionApprovals == nil {
		writeJSON(w, struct {
			Approvals []provisionApprovalView `json:"approvals"`
		}{Approvals: []provisionApprovalView{}})
		return
	}
	all, err := s.provisionApprovals.ListByOrg(r.Context(), orgID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	// A credential pinned to one team reads that team's requests only, as
	// the team route answers it.
	list := make([]forge.ProvisionApproval, 0, len(all))
	for _, a := range all {
		if !id.PinRefusesTeam(a.TenantID) {
			list = append(list, a)
		}
	}
	writeJSON(w, struct {
		Approvals []provisionApprovalView `json:"approvals"`
	}{Approvals: provisionApprovalViews(list)})
}

func (s *Server) handleListTeamProvisionApprovals(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	if s.provisionApprovals == nil {
		writeJSON(w, struct {
			Approvals []provisionApprovalView `json:"approvals"`
		}{Approvals: []provisionApprovalView{}})
		return
	}
	list, err := s.provisionApprovals.ListByTenant(r.Context(), teamID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	if list == nil {
		list = []forge.ProvisionApproval{}
	}
	writeJSON(w, struct {
		Approvals []provisionApprovalView `json:"approvals"`
	}{Approvals: provisionApprovalViews(list)})
}

// The route supplies the immutable approval ID and any rejection reason.
// Only the original team and parent must survive consumption of the request.
// Recheck the approver's grant, mint eligibility and freshness on that team.
func (s *Server) replayProvisionDecision(w http.ResponseWriter, r *http.Request, id auth.Identity, op string, public []string) bool {
	if !s.storedStanding(r.Context()) {
		return false
	}
	kinds := []string{op}
	if op == "forge-approve" {
		kinds = append(kinds, "forge-approval-refused")
	}
	refused := false
	done, err := s.authSvc.ReplayRemoval(r.Context(), id, kinds, func(ctx context.Context, kind string, scope auth.RemovalScope) (auth.Starter, []string, error) {
		if scope.Destination.Kind != mfa.ScopeTeam || scope.Destination.OrgID != r.PathValue("id") {
			return auth.Starter{}, nil, auth.ErrIdempotencyKeyMismatch
		}
		if op == "forge-approve" {
			if _, err := s.checkDerivation(ctx, id, auth.MintTeamToken); err != nil {
				return auth.Starter{}, nil, err
			}
		}
		refused = kind == "forge-approval-refused"
		start, err := s.authSvc.PlanAction(ctx, id, mfa.Action{
			Operation: kind, Target: r.PathValue("approval_id"), Scope: scope.Destination, Grant: mfa.ManageOrg, Category: mfa.Credentials,
		})
		return start, public, err
	})
	switch {
	case err != nil:
		s.authError(w, r, err)
	case !done:
		return false
	case refused:
		approvalRefused(w)
	default:
		actDone(w, r)
	}
	return true
}

func approvalRefused(w http.ResponseWriter) {
	httpError(w, http.StatusConflict, "the recorded request was refused and removed from the queue. The team must resubmit it")
}

// approvalForOrg loads the record and confirms it belongs to the route org
// and to a team the credential reaches: a credential pinned to one team
// decides that team's requests only, and a sibling team's is one it cannot
// even read.
func (s *Server) approvalForOrg(w http.ResponseWriter, r *http.Request, id auth.Identity, op string, public []string) (forge.ProvisionApproval, bool) {
	if s.replayProvisionDecision(w, r, id, op, public) {
		return forge.ProvisionApproval{}, false
	}
	orgID, approvalID := r.PathValue("id"), r.PathValue("approval_id")
	if s.provisionApprovals == nil {
		httpError(w, http.StatusNotFound, "approval not found")
		return forge.ProvisionApproval{}, false
	}
	a, err := s.provisionApprovals.Get(r.Context(), approvalID)
	// A concurrent decision can consume it between the two reads.
	if errors.Is(err, forge.ErrProvisionApprovalNotFound) && s.replayProvisionDecision(w, r, id, op, public) {
		return forge.ProvisionApproval{}, false
	}
	if err != nil || a.OrgID != orgID || id.PinRefusesTeam(a.TenantID) {
		httpError(w, http.StatusNotFound, "approval not found")
		return forge.ProvisionApproval{}, false
	}
	return a, true
}

func (s *Server) handleApproveProvision(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "org admin or owner required")
		return
	}
	var public []string
	a, ok := s.approvalForOrg(w, r, id, "forge-approve", public)
	if !ok {
		return
	}
	// An approval replays the parked request whole: its bot set (the forge
	// secret each bot is bound under, the token scopes requested), its
	// routing and pool blocks — the credentials every launch of the repo
	// spends. A request parked before its own route asked the chokepoint
	// for those blocks may have been parked by a personal access token, so
	// the approval itself asks it, every time (auth.MintTeamToken): the
	// approver's live session is what decides them, and a personal access
	// token approves nothing (403). What the approval decides is named on
	// the record (provisionApprovalView.CredentialChoices) and on the org's
	// audit entry.
	if _, err := s.checkDerivation(r.Context(), id, auth.MintTeamToken); err != nil {
		s.derivationError(w, r, err)
		return
	}
	if s.forgeOrchestrator == nil {
		httpError(w, http.StatusServiceUnavailable, "forge orchestrator not configured")
		return
	}
	start, ok := s.prepareTeamDoor(w, r, a.TenantID, mfa.ManageOrg, "forge-approve", a.ID, public)
	if !ok {
		return
	}
	if start.Version != 0 && start.Action.Destination.OrgID != orgID {
		s.authError(w, r, auth.ErrNotDerivable)
		return
	}
	base, err := s.provisionBase(r.Context(), a.TenantID, a.ConnectionID, a.RepoFullName)
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, "provisioning snapshot unavailable")
		return
	}
	// Staleness chokepoint: the record replays a request captured earlier,
	// and the team may have moved since. Approving must never resurrect
	// state the team tore down — verify the referenced integration (for an
	// update request) and the connection still exist, and answer 409 with
	// the reason so the admin rejects the stale record instead of
	// re-provisioning it by surprise.
	ctx := store.WithTenant(r.Context(), a.TenantID)
	if a.IntegrationID != "" && s.forgeIntegrations != nil {
		ri, err := s.forgeIntegrations.Get(ctx, a.IntegrationID)
		if err != nil || ri.TenantID != a.TenantID {
			httpError(w, http.StatusConflict,
				"the integration this request updates no longer exists (the team removed it) — reject the request instead of approving it")
			return
		}
		// A PARTIAL teardown counts too: replaying the recorded bot set over
		// an integration whose bots changed since park time would silently
		// re-add whatever the team removed meanwhile.
		if !equalStringSets(ri.BotIDs, a.BaseBotIDs) {
			httpError(w, http.StatusConflict,
				"the integration's bot set changed since this request was parked — reject it and have the team re-submit against the current state")
			return
		}
	}
	// A NEW-repo request whose repo got provisioned meanwhile (e.g. by an
	// org admin directly) must not silently REPLACE that integration.
	if a.IntegrationID == "" && s.forgeIntegrations != nil {
		if _, err := s.forgeIntegrations.GetByConnRepo(ctx, a.TenantID, a.ConnectionID, a.RepoFullName); err == nil {
			httpError(w, http.StatusConflict,
				"this repo was provisioned after the request was parked — reject the request; the team can submit an update against the existing integration")
			return
		}
	}
	var conn forge.Connection
	if s.forgeConnections != nil {
		if conn, err = s.forgeConnections.Get(ctx, a.TenantID, a.ConnectionID); err != nil {
			httpError(w, http.StatusConflict,
				"the forge connection this request uses no longer exists — reject the request instead of approving it")
			return
		}
	}
	// The pool block's consent is RE-VALIDATED at apply time (ADR-164):
	// the pool's owner may have narrowed its audience, disabled or deleted
	// it since the team parked the request — what the org approves must
	// still be admissible, or the approval would grant a pool no current
	// consent covers.
	if a.PoolSet && a.Pool != nil {
		if err := s.validatePoolBindingWrite(ctx, a.TenantID, a.Pool); err != nil {
			httpError(w, http.StatusConflict,
				"the pool block this request parked is no longer admissible (%s) — reject the request; the team can re-submit against the pool's current consent", err.Error())
			return
		}
	}
	res, err, answered := s.applyProvision(w, r, start, public, forge.ProvisionRequest{
		Expected:          a.Expected,
		TenantID:          a.TenantID,
		ConnectionID:      a.ConnectionID,
		RepoFullName:      a.RepoFullName,
		BotIDs:            a.BotIDs,
		ScheduleCrons:     a.ScheduleCrons,
		LaunchVars:        a.LaunchVars,
		LaunchVarsReplace: a.LaunchVarsReplace,
		Overlap:           a.Overlap,
		AutoFix:           a.AutoFix,
		HoldLabels:        a.HoldLabels,
		LabelAllowlist:    a.LabelAllowlist,
		BotTriggers:       a.BotTriggers,
		Routing:           a.Routing,
		RoutingSet:        a.RoutingSet,
		Pool:              a.Pool,
		PoolSet:           a.PoolSet,
		ActorID:           id.UserID,
		Replace:           a.Replace,
	}, conn, base, false, false, &a)
	if answered {
		return
	}
	if err != nil {
		// A DETERMINISTIC refusal: the recorded request is inadmissible, and
		// NO retry of this record can land it — the launch-vars drop names
		// pins whose only remedy is an echo the record cannot amend itself
		// with, the auto-provision refusal is a static property of the
		// recorded bot set, and the diverged-stores detections resolve only
		// by the explicit gesture a RE-SUBMISSION carries. The baseline those
		// refusals read is store state, so it can move between replays — but
		// only by another actor's write, and the re-submission is then the
		// remedy too. Consuming the record — the reject path's delete, with
		// the reason on both audit trails — keeps the queue free of records
		// only their requester can fix. The stay-pending below remains for
		// everything a retry CAN land: the transient failures (forge down,
		// hook refused, token rejected) AND the retry-convergent divergence
		// flavors, whose remedy text — re-run the same request — is exactly
		// what consuming the record would destroy.
		if deterministicProvisionRefusal(err) {
			// Deleting an inadmissible request must never acknowledge activation.
			start.Action.Operation = "forge-approval-refused"
			if derr, answered := s.consumeProvisionApproval(w, r, start, public, a); answered {
				return
			} else if derr != nil {
				// The record stays: say so, instead of a 409 claiming a
				// removal that did not happen.
				s.logWarn("forge: provision approval %s refused deterministically but not deleted: %v", a.ID, derr)
				httpError(w, http.StatusConflict,
					"this request cannot land as recorded: %v — the refusal is deterministic, but the record could not be removed from the queue (%v): reject it instead", err, derr)
				return
			}
			s.auditOrg(r, orgID, "forge.provision.approval_refused", "provision_approval", a.ID, map[string]any{
				"repo": a.RepoFullName, "team_id": a.TenantID, "requested_by": a.RequestedBy, "reason": err.Error(),
			})
			s.auditTenant(r, a.TenantID, "forge.provision.approval_refused", "provision_approval", a.ID, map[string]any{
				"repo": a.RepoFullName, "reason": err.Error(),
			})
			httpError(w, http.StatusConflict,
				"this request cannot land as recorded: %v — it has been removed from the queue; the team must re-submit it with the remedy the refusal names", err)
			return
		}
		// The request stays pending: a retryable failure must not silently
		// consume the approval — the admin retries or rejects.
		s.writeForgeProvisionError(w, r, err)
		return
	}
	if start.Version == 0 {
		// In local mode there is no standing transaction to consume it.
		if derr, answered := s.consumeProvisionApproval(w, r, start, public, a); answered {
			return
		} else if derr != nil && s.logger != nil {
			s.logger.Warn("forge: provision approval %s executed but not deleted", a.ID)
		}
	}
	s.auditOrg(r, orgID, "forge.provision.approved", "provision_approval", a.ID, map[string]any{
		"repo": a.RepoFullName, "bots": res.BotIDs, "team_id": a.TenantID, "requested_by": a.RequestedBy,
		"credential_choices": provisionCredentialChoices(a), "approved_with_session": true,
	})
	s.auditTenant(r, a.TenantID, "forge.integration.provisioned", "forge_integration", res.IntegrationID, map[string]any{
		"repo": a.RepoFullName, "bots": res.BotIDs, "connection_id": a.ConnectionID, "approved_by": id.UserID,
	})
	writeJSON(w, res)
}

// deterministicProvisionRefusal reports whether a Provision refusal is one a
// replay of the SAME record can never satisfy, so approving it can only
// consume the record (the arm's class) rather than leave it pending for a
// retry that never lands: the launch-vars drop names pins whose remedy is an
// echo the record cannot amend itself with, the auto-provision refusal is a
// static property of the recorded bot set, and the pre-write divergence
// detections resolve only by the explicit gesture a RE-SUBMISSION carries.
// The RETRY-CONVERGENT divergence flavors (a mid-write two-store failure, a
// read-back blip after the writes landed) are excluded: their remedy is the
// retry itself, which consuming the record would destroy.
func deterministicProvisionRefusal(err error) bool {
	if errors.Is(err, forge.ErrLaunchVarsDrop) || errors.Is(err, forge.ErrBotNotProvisionable) {
		return true
	}
	return errors.Is(err, forge.ErrProvisionDiverged) && !errors.Is(err, forge.ErrProvisionDivergedRetry)
}

// equalStringSets compares two string slices as SETS (order-insensitive,
// duplicates collapsed).
func equalStringSets(a, b []string) bool {
	as := make(map[string]bool, len(a))
	for _, s := range a {
		as[s] = true
	}
	bs := make(map[string]bool, len(b))
	for _, s := range b {
		bs[s] = true
	}
	if len(as) != len(bs) {
		return false
	}
	for s := range as {
		if !bs[s] {
			return false
		}
	}
	return true
}

func (s *Server) handleRejectProvision(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		httpError(w, http.StatusForbidden, "org admin or owner required")
		return
	}
	var req struct {
		Reason string `json:"reason,omitempty"`
	}
	// Body is optional on reject.
	_ = decodeJSONOptional(r, &req)
	public := []string{req.Reason}
	a, ok := s.approvalForOrg(w, r, id, "forge-reject", public)
	if !ok {
		return
	}
	start, ok := s.prepareTeamDoor(w, r, a.TenantID, mfa.ManageOrg, "forge-reject", a.ID, public)
	if !ok {
		return
	}
	if err, answered := s.consumeProvisionApproval(w, r, start, public, a); answered {
		return
	} else if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	s.auditOrg(r, orgID, "forge.provision.rejected", "provision_approval", a.ID, map[string]any{
		"repo": a.RepoFullName, "bots": a.BotIDs, "team_id": a.TenantID,
		"requested_by": a.RequestedBy, "reason": req.Reason,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) consumeProvisionApproval(w http.ResponseWriter, r *http.Request, start auth.Starter, public []string, a forge.ProvisionApproval) (error, bool) {
	write := func(tx context.Context) error {
		if start.Version != 0 {
			if start.Action.Destination.OrgID != a.OrgID {
				return errPlatformCAS
			}
			if err := s.requireApprovalSnapshot(tx, a); err != nil {
				return err
			}
		}
		return s.provisionApprovals.Delete(tx, a.ID)
	}
	if start.Version == 0 || start.Action.Operation != "forge-approval-refused" {
		return s.commitDoor(w, r, start, public, write)
	}
	replay, err := s.authSvc.WriteStarter(r.Context(), start, public, func(tx auth.Write) error { return write(tx.Context()) })
	if err == nil && replay {
		approvalRefused(w)
		return nil, true
	}
	if err == nil {
		if _, err = s.authSvc.CheckStarter(r.Context(), start); err != nil {
			s.authError(w, r, err)
			return nil, true
		}
	}
	if err != nil && s.provisionErrorAnswered(w, r, err) {
		return nil, true
	}
	return err, false
}
