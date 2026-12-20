package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// provisionLaunchIntent includes the public settings documented for the
// forge bots. Other operator variables can carry credentials, so only
// their names enter the keyed comparison. A nil map leaves the pins alone.
func provisionLaunchIntent(vars map[string]string) map[string]string {
	if vars == nil {
		return nil
	}
	inputs := make(map[string]string, len(vars))
	for k, v := range vars {
		switch k {
		case gateContextVar, "gate_enabled", "gate_severity", "arm_automerge", "forge_publish_mutations",
			"review_tier", "pr_review_mode", "post_to_board", "fixer_hint", "plan_review",
			"reviewers", "policy_path", "mode":
			inputs[k] = v
		default:
			inputs[k] = ""
		}
	}
	return inputs
}

// Only public settings enter the act binding. Keep the three states of a
// label list and the distinction between an omitted and a cleared block.
func provisionIntent(expected *forge.ProvisionExpectation, bots []string, crons, vars map[string]string, replace bool, overlap string, fix *bool, hold, labels []string, triggers map[string]forge.BotTrigger, routing *llmroute.Policy, routingSet bool, pool *credpool.Binding, poolSet bool) []string {
	fields := []any{expected, bots, crons, provisionLaunchIntent(vars), replace, overlap, fix, hold, labels, routingSet, routing, poolSet, pool}
	for _, bot := range slices.Sorted(maps.Keys(triggers)) {
		t := triggers[bot]
		fields = append(fields, bot, t.Labels, t.Enabled, t.Residual, provisionLaunchIntent(t.LaunchVars))
	}
	values, _ := json.Marshal(fields)
	return []string{string(values)}
}

var errProvisionReplay = errors.New("forge: provision already recorded")

// A provision has two durable checkpoints before the forge call. Neither
// checkpoint is a receipt for the requested activation. Only publication
// can consume the pending approval and answer a retry as done.
type forgeProvision struct {
	s           *Server
	r           *http.Request
	start       auth.Starter
	public      []string
	approval    *forge.ProvisionApproval
	req         forge.ProvisionRequest
	connection  forge.Connection
	base        forge.RepoIntegration
	review      bool
	drawsShared bool
	reserved    bool
	published   bool
}

func (s *Server) requireApprovalSnapshot(tx context.Context, a forge.ProvisionApproval) error {
	live, err := s.provisionApprovals.Get(tx, a.ID)
	if err != nil && !errors.Is(err, forge.ErrProvisionApprovalNotFound) {
		return err
	}
	if err != nil || !reflect.DeepEqual(live, a) {
		return errPlatformCAS
	}
	return nil
}

func (s *Server) requireForgeEpoch(tx context.Context, team, conn, repo string, before forge.RepoIntegration) error {
	live, err := s.forgeIntegrations.GetProvisionByConnRepo(tx, team, conn, repo)
	if errors.Is(err, forge.ErrIntegrationNotFound) && before.ID == "" {
		return nil
	}
	if err != nil && !errors.Is(err, forge.ErrIntegrationNotFound) {
		return err
	}
	if err != nil || live.ID != before.ID || live.Version != before.Version || live.WebhookID != before.WebhookID ||
		live.CandidateWebhookID != before.CandidateWebhookID || live.Retired != before.Retired {
		return errPlatformCAS
	}
	return nil
}

func (p *forgeProvision) target(tx context.Context, c forge.Connection, ri forge.RepoIntegration, phase forge.ProvisionPhase) error {
	q := p.req
	if c.ID != q.ConnectionID || c.TenantID != q.TenantID ||
		(!p.reserved && (!sameForgeTarget(c, p.connection) || ri.ID != p.base.ID || ri.Version != p.base.Version)) {
		return errPlatformCAS
	}
	if _, err := p.s.currentForgeTarget(tx, c); err != nil {
		return err
	}
	if err := p.s.requireForgeEpoch(tx, q.TenantID, c.ID, q.RepoFullName, ri); err != nil {
		return err
	}
	if phase == forge.NarrowRuntime {
		return nil
	}
	if p.approval != nil {
		if err := p.s.requireApprovalSnapshot(tx, *p.approval); err != nil {
			return err
		}
	} else if p.review {
		if err := p.s.checkProvisionGrant(tx, p.start, p.drawsShared); err != nil {
			return err
		}
	}
	if q.PoolSet && q.Pool != nil {
		if err := p.s.validatePoolBindingWrite(tx, q.TenantID, q.Pool); err != nil {
			return errPlatformCAS
		}
	}
	return nil
}

func (p *forgeProvision) Check(ctx context.Context, c forge.Connection, ri forge.RepoIntegration) error {
	phase := forge.PrepareHook
	if p.published {
		phase = forge.NarrowRuntime
	}
	return p.s.authSvc.CheckStarterTarget(ctx, p.start, func(tx context.Context) error { return p.target(tx, c, ri, phase) })
}

func (p *forgeProvision) Write(ctx context.Context, c forge.Connection, ri forge.RepoIntegration, phase forge.ProvisionPhase, write func(context.Context) error) error {
	if phase != forge.ActivateHook {
		var err error
		ctx, err = auth.WithActID(ctx, "")
		if err != nil {
			return err
		}
	}
	replay, err := p.s.authSvc.WriteStarter(ctx, p.start, p.public, func(w auth.Write) error {
		tx := w.Context()
		if e := p.target(tx, c, ri, phase); e != nil {
			return e
		}
		if e := p.s.forgeConnections.FenceProvision(tx, c.TenantID, c.ID); e != nil {
			return e
		}
		if phase == forge.ActivateHook && p.approval != nil {
			if e := p.s.provisionApprovals.Delete(tx, p.approval.ID); e != nil {
				return e
			}
		}
		return write(tx)
	})
	if err != nil {
		return err
	}
	if replay {
		return errProvisionReplay
	}
	switch phase {
	case forge.ReserveHook:
		p.reserved = true
	case forge.ActivateHook:
		p.published = true
	}
	return nil
}

func (p *forgeProvision) RevokeRuntime(ctx context.Context, conn forge.Connection, token string) error {
	if conn.Kind != forge.KindGitHubApp || conn.ID != p.connection.ID || conn.TenantID != p.connection.TenantID {
		return auth.ErrNotDerivable
	}
	cred := forgeCredentialForConnection(conn, token, p.s.outboundStrict())
	return forgegithub.RevokeInstallationToken(ctx, p.s.forgeEgressClient(cred), forgegithub.APIBaseFor(conn.BaseURL()), cred.token)
}

func (p *forgeProvision) Avatar(ctx context.Context, c forge.Connection, ri forge.RepoIntegration, send func(context.Context) error) error {
	parent := p.start
	actor, _ := auth.FromContext(ctx)
	if !parent.Matches(actor) || parent.Action.Destination.TeamID != ri.TenantID ||
		(parent.Action.Operation != "forge-enable" && parent.Action.Operation != "forge-update" && parent.Action.Operation != "forge-approve") ||
		ri.ProjectBot == nil || ri.ProjectBot.TokenID == "" || ri.ManagedSecretID == "" || ri.ConnectionID != c.ID {
		return auth.ErrNotDerivable
	}
	ctx, err := auth.DocumentActID(ctx, 0)
	if err != nil {
		return err
	}
	bot := *ri.ProjectBot
	child := parent.Clone()
	child.Action.Operation = auth.ProjectBotAvatar.Operation()
	child.Action.Target = ri.ID
	version := strconv.FormatInt(ri.Version, 10)
	public := []string{parent.Action.Operation, parent.Action.Target, c.ID, c.WriteID, c.AccountID, ri.RepoFullName, ri.WebhookID, ri.ManagedSecretID, bot.TokenID, bot.UserID}
	check := func(tx context.Context) error {
		if _, err := p.s.currentForgeTarget(tx, c); err != nil {
			return err
		}
		live, err := p.s.forgeIntegrations.Get(tx, ri.ID)
		if err != nil || live.TenantID != c.TenantID || live.ConnectionID != c.ID || live.RepoFullName != ri.RepoFullName ||
			live.Version != ri.Version || live.WebhookID != ri.WebhookID || live.ManagedSecretID != ri.ManagedSecretID ||
			live.ProjectBot == nil || live.ProjectBot.TokenID != bot.TokenID || live.ProjectBot.UserID != bot.UserID {
			return errPlatformCAS
		}
		return nil
	}
	work := auth.DispatchWork{Check: check, Send: func(call context.Context) auth.DispatchPhase {
		if err := send(call); err != nil {
			bot.AvatarError = "avatar upload failed"
			return auth.DispatchUncertain
		}
		now := time.Now().UTC()
		bot.AvatarAppliedAt = &now
		return auth.DispatchComplete
	}, Book: func(tx context.Context) error {
		if err := check(tx); err != nil {
			return err
		}
		return p.s.forgeIntegrations.RecordProjectBot(tx, ri.ID, ri.ManagedSecretID, bot.TokenID, &bot, time.Now().UTC())
	}}
	_, _, err = p.s.authSvc.DispatchEffect(ctx, child, auth.ProjectBotAvatar, version, public, work, func(phase auth.DispatchPhase) {
		audit := p.s.auditTenant
		if child.Action.Authority == "platform" {
			audit = p.s.auditPlatform
		}
		audit(p.r, c.TenantID, "forge.dispatch."+string(phase), string(auth.ProjectBotAvatar), ri.ID, map[string]any{"act_id": auth.ActID(ctx)})
	})
	return err
}

func (s *Server) provisionErrorAnswered(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, errProvisionReplay):
		actDone(w, r)
	case errors.Is(err, errPlatformCAS), errors.Is(err, auth.ErrDispatchHeld):
		s.httpErrorFor(w, r, http.StatusConflict, "provisioning target or approval changed")
	case isGrantRefusal(err):
		s.authError(w, r, err)
	default:
		return false
	}
	return true
}

// The orchestrator cannot admit another connection or another integration
// version after the route has evaluated the request against these records.
func (s *Server) applyProvision(w http.ResponseWriter, r *http.Request, start auth.Starter, public []string, request forge.ProvisionRequest, c forge.Connection, base forge.RepoIntegration, review, drawsShared bool, a *forge.ProvisionApproval) (forge.ProvisionResult, error, bool) {
	ctx := store.WithTenant(r.Context(), request.TenantID)
	if start.Version == 0 {
		actor, _ := auth.FromContext(ctx)
		if !s.authSvc.RecordsEnabled() || s.cfg.DisableAuth && actor.Credential == auth.CredentialDevMode {
			res, err := s.forgeOrchestrator.Provision(ctx, request)
			return res, err, false
		}
		s.authError(w, r, auth.ErrNotDerivable)
		return forge.ProvisionResult{}, nil, true
	}
	p := &forgeProvision{s: s, r: r, start: start, public: public, req: request, approval: a, connection: c, base: base, review: review, drawsShared: drawsShared}
	res, err := s.forgeOrchestrator.ProvisionAuthorized(ctx, request, p)
	// A provider's rejected response may also reveal protected data.
	if _, lost := s.authSvc.CheckStarter(ctx, start); lost != nil {
		s.authError(w, r, lost)
		return forge.ProvisionResult{}, nil, true
	}
	if err != nil && s.provisionErrorAnswered(w, r, err) {
		return forge.ProvisionResult{}, nil, true
	}
	return res, err, false
}

func (s *Server) checkProvisionGrant(tx context.Context, b auth.Starter, shared bool) error {
	if b.Action.Grant == mfa.ManageOrg {
		return nil
	}
	id, _ := auth.FromContext(tx)
	org, grant, err := s.provisionDecision(tx, id, b.Action.Destination.TeamID, shared)
	if err != nil {
		return err
	}
	if org != "" || grant != b.Action.Grant {
		return errPlatformCAS
	}
	return nil
}

func (s *Server) provisionBase(ctx context.Context, team, conn, repo string) (forge.RepoIntegration, error) {
	if s.forgeIntegrations == nil {
		return forge.RepoIntegration{}, nil
	}
	base, err := s.forgeIntegrations.GetProvisionByConnRepo(store.WithTenant(ctx, team), team, conn, repo)
	if errors.Is(err, forge.ErrIntegrationNotFound) {
		return forge.RepoIntegration{}, nil
	}
	return base, err
}

// Retire the captured epochs before deleting any remote hook or revoking
// any bot. A disconnect needs a second standing write after cleanup, so a
// new integration or a replacement connection cannot be deleted with it.
func (s *Server) retireForge(w http.ResponseWriter, r *http.Request, team, connID, integrationID string) (error, bool) {
	disconnect := integrationID == ""
	op, target := "forge-disable", integrationID
	if disconnect {
		op, target = "forge-disconnect", connID
	}
	start, ok := s.prepareTeamDoor(w, r, team, mfa.Manage, op, target, nil)
	if !ok {
		return nil, true
	}
	ctx := store.WithTenant(r.Context(), team)
	o := s.forgeOrchestrator
	if start.Version == 0 {
		if disconnect {
			return o.DeprovisionConnection(ctx, team, connID), false
		}
		return o.Deprovision(ctx, team, integrationID), false
	}
	var snapshots []forge.RepoIntegration
	if !disconnect {
		ri, err := s.forgeIntegrations.GetProvision(ctx, integrationID)
		if err != nil {
			return err, false
		}
		if ri.TenantID != team {
			return forge.ErrIntegrationNotFound, false
		}
		connID = ri.ConnectionID
		snapshots = []forge.RepoIntegration{ri}
	}
	conn, err := s.forgeConnections.Get(ctx, team, connID)
	if err != nil {
		return err, false
	}
	retireCtx := ctx
	if disconnect {
		snapshots, err = s.forgeIntegrations.ListProvisionsByConnection(ctx, team, connID)
		if err != nil {
			return err, false
		}
		retireCtx, err = auth.WithActID(ctx, "")
		if err != nil {
			return err, false
		}
	}
	for _, row := range snapshots {
		locked, release, err := o.LockRetirement(retireCtx, row)
		if err != nil {
			return err, false
		}
		defer release()
		retireCtx = locked
	}
	var retired []forge.Retirement
	replay, err := s.authSvc.WriteStarter(retireCtx, start, nil, func(write auth.Write) error {
		tx := write.Context()
		if _, e := s.currentForgeTarget(tx, conn); e != nil {
			return e
		}
		if e := s.forgeConnections.FenceProvision(tx, team, connID); e != nil {
			return e
		}
		retired = nil
		for _, row := range snapshots {
			result, e := o.Retire(write, conn, row)
			if e != nil {
				return e
			}
			retired = append(retired, result)
		}
		return nil
	})
	if err == nil && replay {
		err = errProvisionReplay
	}
	if err != nil {
		return err, s.provisionErrorAnswered(w, r, err)
	}
	for _, epoch := range retired {
		if err := o.FinishRetirement(ctx, epoch); err != nil {
			if _, lost := s.authSvc.CheckStarter(ctx, start); lost != nil {
				s.authError(w, r, lost)
				return nil, true
			}
			return err, false
		}
	}
	if disconnect {
		replay, err = s.authSvc.WriteStarter(ctx, start, nil, func(write auth.Write) error {
			if _, e := s.currentForgeTarget(write.Context(), conn); e != nil {
				return e
			}
			return o.Disconnect(write, conn, retired)
		})
		if err == nil && replay {
			err = errProvisionReplay
		}
		if err != nil {
			return err, s.provisionErrorAnswered(w, r, err)
		}
	}
	if _, err := s.authSvc.CheckStarter(ctx, start); err != nil {
		s.authError(w, r, err)
		return nil, true
	}
	return nil, false
}
