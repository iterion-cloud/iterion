package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

// registerLLMGatewayRoutes mounts the administration of the LLM gateway (ADR-196).
// Three scopes decide, each on what is under it: the platform on its own budget and
// on the organizations', an organization on its teams', a team on its members' and
// its keys'. Every budget takes the same three gestures.
func (s *Server) registerLLMGatewayRoutes() {
	s.mux.Handle("GET /api/gateway", s.requireAuth(http.HandlerFunc(s.handleGetGateway)))
	s.mux.Handle("DELETE /api/gateway", s.requireSuperAdmin(http.HandlerFunc(s.handleRetireGateway)))
	s.mux.Handle("PUT /api/gateway/limits", s.requireAuth(s.handleGatewayLimits(s.gatewayPlatform)))
	s.mux.Handle("PUT /api/gateway/pause", s.requireAuth(s.handleGatewayPause(s.gatewayPlatform)))
	s.mux.Handle("PUT /api/gateway/top-up", s.requireAuth(s.handleGatewayTopUp(s.gatewayPlatform)))
	s.mux.Handle("PUT /api/gateway/orgs/{id}/limits", s.requireAuth(s.handleGatewayLimits(s.gatewayOrg)))
	s.mux.Handle("PUT /api/gateway/orgs/{id}/pause", s.requireAuth(s.handleGatewayPause(s.gatewayOrg)))
	s.mux.Handle("PUT /api/gateway/orgs/{id}/top-up", s.requireAuth(s.handleGatewayTopUp(s.gatewayOrg)))
	s.mux.Handle("PUT /api/admin/users/{id}/gateway-admin", s.requireSuperAdmin(s.handleSetGatewayAdmin(true)))
	s.mux.Handle("DELETE /api/admin/users/{id}/gateway-admin", s.requireSuperAdmin(s.handleSetGatewayAdmin(false)))

	s.mux.Handle("GET /api/orgs/{id}/gateway", s.requireAuth(http.HandlerFunc(s.handleGetOrgGateway)))
	s.mux.Handle("PUT /api/orgs/{id}/gateway/teams/{team_id}/limits", s.requireAuth(s.handleGatewayLimits(s.gatewayTeam)))
	s.mux.Handle("PUT /api/orgs/{id}/gateway/teams/{team_id}/pause", s.requireAuth(s.handleGatewayPause(s.gatewayTeam)))
	s.mux.Handle("PUT /api/orgs/{id}/gateway/teams/{team_id}/top-up", s.requireAuth(s.handleGatewayTopUp(s.gatewayTeam)))

	s.mux.Handle("GET /api/teams/{id}/gateway", s.requireAuth(http.HandlerFunc(s.handleGetTeamGateway)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/member-keys", s.requireAuth(http.HandlerFunc(s.handleGatewayMemberKeys)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/member-limits", s.requireAuth(http.HandlerFunc(s.handleGatewayMemberLimits)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/members/{user_id}/limits", s.requireAuth(s.handleGatewayLimits(s.gatewayMember)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/members/{user_id}/pause", s.requireAuth(s.handleGatewayPause(s.gatewayMember)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/members/{user_id}/top-up", s.requireAuth(s.handleGatewayTopUp(s.gatewayMember)))
	s.mux.Handle("POST /api/teams/{id}/gateway/members/{user_id}/reopen", s.requireAuth(http.HandlerFunc(s.handleReopenGatewayMember)))

	s.mux.Handle("GET /api/teams/{id}/gateway/keys", s.requireAuth(http.HandlerFunc(s.handleListGatewayKeys)))
	s.mux.Handle("POST /api/teams/{id}/gateway/keys/provision", s.requireAuth(http.HandlerFunc(s.handleProvisionGatewayBot)))
	// Only a session can receive a bearer. Dedicated agent tokens receive references only.
	s.mux.Handle("POST /api/teams/{id}/gateway/keys", s.requireAuth(s.gateDerivation(auth.MintTeamToken, s.handleCreateGatewayKey)))
	s.mux.Handle("POST /api/teams/{id}/gateway/keys/{key_id}/rotate", s.requireAuth(s.gateDerivation(auth.MintTeamToken, s.handleRotateGatewayKey)))
	s.mux.Handle("POST /api/teams/{id}/gateway/keys/{key_id}/end-overlap", s.requireAuth(http.HandlerFunc(s.handleEndGatewayKeyOverlap)))
	s.mux.Handle("PATCH /api/teams/{id}/gateway/keys/{key_id}", s.requireAuth(http.HandlerFunc(s.handleEditGatewayKey)))
	s.mux.Handle("DELETE /api/teams/{id}/gateway/keys/{key_id}", s.requireAuth(http.HandlerFunc(s.handleRevokeGatewayKey)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/keys/{key_id}/limits", s.requireAuth(s.handleGatewayLimits(s.gatewayKeyBudget)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/keys/{key_id}/pause", s.requireAuth(s.handleGatewayPause(s.gatewayKeyBudget)))
	s.mux.Handle("PUT /api/teams/{id}/gateway/keys/{key_id}/top-up", s.requireAuth(s.handleGatewayTopUp(s.gatewayKeyBudget)))

	s.mux.Handle("GET /api/me/gateway", s.requireAuth(http.HandlerFunc(s.handleGetMyGateway)))
	s.registerLLMGatewayCatalogRoutes()
	s.registerLLMGatewayUsageRoutes()
}

// gatewayBudget is one budget and who decides on it.
type gatewayBudget struct {
	holder ledger.HolderID
	// entry is what a gesture is on when it is not a budget, and kind what the audit
	// calls it.
	entry, kind string
	// by is the scope whose administrators decide. grant is what they need there:
	// mfa.ManageGateway, or mfa.Participate for the key of one's own.
	by    mfa.Scope
	grant string
	// org and team it belongs to, for the audit.
	org, team string
}

// target is what a gesture is on, for the second factor and the audit.
func (b gatewayBudget) target() (kind, id string) {
	if b.entry != "" {
		return b.kind, b.entry
	}
	return "llm_gateway_budget", string(b.holder)
}

// gatewayFinder names the budget of a request once the caller may administer it,
// or answers why not. What belongs to another organization or team does not exist
// for them.
type gatewayFinder func(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool)

func (s *Server) gatewayMissing(w http.ResponseWriter, r *http.Request) {
	s.httpErrorCode(w, r, http.StatusNotFound, "not_found", "not found")
}

// gatewayRight is the judge of every route here. It reads the right now, and
// answers when there is none.
func (s *Server) gatewayRight(w http.ResponseWriter, r *http.Request, by mfa.Scope, grant string) bool {
	id, _ := auth.FromContext(r.Context())
	err := s.authSvc.GatewayRight(r.Context(), id, by, grant)
	switch {
	case err == nil:
		return true
	case errors.Is(err, identity.ErrNotFound):
		s.gatewayMissing(w, r)
	case !errors.Is(err, auth.ErrNotDerivable):
		s.authError(w, r, err)
	case by.Kind == mfa.ScopeOrg && !s.canViewOrg(r.Context(), id, by.OrgID), by.Kind == mfa.ScopeTeam && !s.canViewTeam(r.Context(), id, by.TeamID):
		s.gatewayMissing(w, r)
	default:
		s.httpErrorCode(w, r, http.StatusForbidden, "gateway_admin_required", "only an administrator of the LLM gateway at this level may do this")
	}
	return false
}

// gateway returns the administration of the gateway, or answers that there is none
// or that it does not answer.
func (s *Server) gateway(w http.ResponseWriter, r *http.Request) *gatewayadmin.Admin {
	var a *gatewayadmin.Admin
	var err error
	if s.cfg.LLMGateway != nil {
		a, err = s.cfg.LLMGateway.Admin(r.Context())
	}
	switch {
	case err != nil:
		s.gatewayError(w, r, err)
	case a == nil:
		s.httpErrorCode(w, r, http.StatusNotFound, "gateway_not_configured", "this iterion has no LLM gateway")
	}
	return a
}

// enterGateway judges the caller, then opens the gateway.
func (s *Server) enterGateway(w http.ResponseWriter, r *http.Request, by mfa.Scope) *gatewayadmin.Admin {
	if s.cfg.LLMGateway != nil && !s.gatewayRight(w, r, by, mfa.ManageGateway) {
		return nil
	}
	return s.gateway(w, r)
}

func (s *Server) gatewayPlatform(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool) {
	a := s.enterGateway(w, r, mfa.PlatformScope())
	return a, gatewayBudget{holder: ledger.Global, by: mfa.PlatformScope(), grant: mfa.ManageGateway}, a != nil
}

// gatewayOrg is the budget of an organization, which only the platform decides on.
func (s *Server) gatewayOrg(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool) {
	org := r.PathValue("id")
	a := s.enterGateway(w, r, mfa.PlatformScope())
	return a, gatewayBudget{holder: ledger.Org(org), by: mfa.PlatformScope(), grant: mfa.ManageGateway, org: org}, a != nil
}

// gatewayTeam is the budget of a team, which its organization decides on. The
// organization is the one of the team's own record.
func (s *Server) gatewayTeam(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool) {
	org, team := r.PathValue("id"), r.PathValue("team_id")
	b := gatewayBudget{holder: ledger.Team(team), by: mfa.ScopeForOrg(org), grant: mfa.ManageGateway, org: org, team: team}
	a := s.enterGateway(w, r, b.by)
	if a == nil {
		return nil, b, false
	}
	t, err := s.authStore().GetTeam(r.Context(), team)
	if err != nil && !errors.Is(err, identity.ErrNotFound) {
		s.identityFailure(w, r, err)
		return nil, b, false
	}
	// A token bound to a team of the organization reaches no other through it.
	if id, _ := auth.FromContext(r.Context()); err != nil || t.OrgID != org || id.PinRefusesTeam(team) {
		s.gatewayMissing(w, r)
		return nil, b, false
	}
	return a, b, true
}

// enterTeamGateway opens the gateway for the administrators of the team of the path. They
// are judged in the organization of the record it returns, which another one may
// administer a moment later.
func (s *Server) enterTeamGateway(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, identity.Team, bool) {
	if s.cfg.LLMGateway == nil {
		return s.gateway(w, r), identity.Team{}, false
	}
	t, err := s.authStore().GetTeam(r.Context(), r.PathValue("id"))
	if err != nil {
		s.authError(w, r, err)
		return nil, t, false
	}
	a := s.enterGateway(w, r, mfa.ScopeForTeam(t.OrgID, t.ID))
	return a, t, a != nil
}

func (s *Server) gatewayMember(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool) {
	a, t, ok := s.enterTeamGateway(w, r)
	return a, gatewayBudget{holder: ledger.Member(t.ID, r.PathValue("user_id")), by: mfa.ScopeForTeam(t.OrgID, t.ID), grant: mfa.ManageGateway, org: t.OrgID, team: t.ID}, ok
}

func (s *Server) gatewayKeyBudget(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool) {
	a, _, b, ok := s.gatewayKey(w, r, false)
	return a, b, ok
}

// gatewayKey is the key of the path. Its team's administrators reach it, and with
// own the member it was issued to.
func (s *Server) gatewayKey(w http.ResponseWriter, r *http.Request, own bool) (*gatewayadmin.Admin, catalog.Key, gatewayBudget, bool) {
	ctx, team := r.Context(), r.PathValue("id")
	id, _ := auth.FromContext(ctx)
	by, grant := mfa.ScopeForTeam("", team), mfa.ManageGateway
	fail := func() (*gatewayadmin.Admin, catalog.Key, gatewayBudget, bool) {
		return nil, catalog.Key{}, gatewayBudget{}, false
	}
	if s.cfg.LLMGateway != nil {
		if own && errors.Is(s.authSvc.GatewayRight(ctx, id, by, grant), auth.ErrNotDerivable) {
			grant = mfa.Participate
		}
		if !s.gatewayRight(w, r, by, grant) {
			return fail()
		}
	}
	a := s.gateway(w, r)
	if a == nil {
		return fail()
	}
	k, err := a.Catalog.Key(ctx, r.PathValue("key_id"))
	if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		s.gatewayError(w, r, err)
		return fail()
	}
	if err != nil || k.Team != team || grant == mfa.Participate && k.Member != id.UserID {
		s.gatewayMissing(w, r)
		return fail()
	}
	return a, k, gatewayBudget{holder: ledger.Key(k.ID), by: by, grant: grant, org: k.Org, team: team}, true
}

// gatewayError answers what the gateway's administration refused, or that its
// database did not answer, which only the log explains: the cause names it.
func (s *Server) gatewayError(w http.ResponseWriter, r *http.Request, err error) {
	conflict := func(code, why string) { s.httpErrorCode(w, r, http.StatusConflict, code, "%s", why) }
	switch {
	case errors.Is(err, gatewayadmin.ErrInvalid), errors.Is(err, catalog.ErrInvalid), errors.Is(err, usage.ErrQuery):
		s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "%s", err.Error())
	case errors.Is(err, ledger.ErrConflict), errors.Is(err, catalog.ErrConflict):
		conflict("gateway_conflict", "it changed since you read it: read it again")
	case errors.Is(err, ledger.ErrWindowOver):
		conflict("gateway_window_over", "this period is over: read the budget again")
	case errors.Is(err, gatewayadmin.ErrGone):
		conflict("gateway_not_active", "the organization, the team or the member is not active in iterion")
	case errors.Is(err, gatewayadmin.ErrNoAccess):
		conflict("gateway_not_open", "the LLM gateway is not open to this team: its organization needs a budget, then the team")
	case errors.Is(err, gatewayadmin.ErrClosed):
		conflict("gateway_member_closed", "this member's access was closed when they left: open it again first")
	case errors.Is(err, gatewayadmin.ErrMemberKeys):
		s.httpErrorCode(w, r, http.StatusForbidden, "gateway_member_keys_off", "this team does not let its members issue keys: ask one of its administrators")
	case errors.Is(err, gatewayadmin.ErrExists):
		conflict("gateway_key_exists", err.Error())
	case errors.Is(err, gatewayadmin.ErrOpen):
		conflict("gateway_open", "pause the whole gateway first: a call can still leave through it")
	case errors.Is(err, gatewayadmin.ErrModelOn):
		conflict("gateway_model_on", err.Error())
	case errors.Is(err, gatewayadmin.ErrNarrower):
		conflict("gateway_model_narrower", err.Error())
	case errors.Is(err, gatewayadmin.ErrNotReady):
		conflict("gateway_model_not_ready", err.Error())
	case errors.Is(err, gatewayadmin.ErrCertifying):
		conflict("gateway_certifying", err.Error())
	case errors.Is(err, gatewayadmin.ErrDearer):
		conflict("gateway_certification_dearer", err.Error())
	case errors.Is(err, gatewayadmin.ErrDisabled):
		conflict("gateway_key_disabled", "this key is disabled since its team changed organization: create another one")
	case errors.Is(err, catalog.ErrRevoked):
		conflict("gateway_key_revoked", "this key is revoked")
	case errors.Is(err, catalog.ErrNotFound), errors.Is(err, ledger.ErrNoHolder), errors.Is(err, identity.ErrNotFound):
		s.gatewayMissing(w, r)
	default:
		s.warnf("LLM gateway: %s %s: %v", r.Method, r.URL.Path, err)
		s.httpErrorCode(w, r, http.StatusServiceUnavailable, "llm_gateway_unavailable", "the LLM gateway's administration does not answer, and what you asked may have been done: read it again before you retry")
	}
}

// gatewayWrite makes one gesture on b, which gatewayRight admitted. Right before
// the write it asks the right again, with the second factor the gesture owes. It
// audits the gesture with what was there before, and reports whether it was made;
// if not, it answered.
func (s *Server) gatewayWrite(w http.ResponseWriter, r *http.Request, gesture string, b gatewayBudget, before, asked map[string]any, write func(ctx context.Context, by string) error) bool {
	ctx := r.Context()
	id, _ := auth.FromContext(ctx)
	kind, target := b.target()
	may := func() error { return s.authSvc.GatewayRight(ctx, id, b.by, b.grant) }
	if s.authSvc.RecordsEnabled() && id.Credential != auth.CredentialDevMode {
		category := map[mfa.ScopeKind]mfa.Category{mfa.ScopePlatform: mfa.Platform, mfa.ScopeOrg: mfa.OrgSettings, mfa.ScopeTeam: mfa.Credentials}[b.by.Kind]
		may = func() error {
			_, err := s.authSvc.PlanAction(ctx, id, mfa.Action{Operation: "llm-gateway-" + gesture, Target: target, Scope: b.by, Grant: b.grant, Category: category})
			return err
		}
	}
	if err := may(); err != nil {
		s.authError(w, r, err)
		return false
	}
	err := write(ctx, id.UserID)
	if err != nil && !gatewayUnclear(err) {
		s.gatewayError(w, r, err)
		return false
	}
	meta := map[string]any{"before": before, "asked": asked}
	if err != nil {
		meta["unclear"] = true // it may have been made
	}
	action := "llm_gateway." + strings.ReplaceAll(gesture, "-", "_")
	switch b.by.Kind {
	case mfa.ScopePlatform:
		s.auditPlatform(r, b.org, action, kind, target, meta)
	case mfa.ScopeOrg:
		s.auditOrg(r, b.org, action, kind, target, meta)
	default:
		s.auditTenant(r, b.team, action, kind, target, meta)
	}
	if err != nil {
		s.gatewayError(w, r, err)
	}
	return err == nil
}

// gatewayUnclear reports whether a write that failed may have been made: its
// database did not say.
func gatewayUnclear(err error) bool {
	for _, refused := range []error{
		gatewayadmin.ErrInvalid, gatewayadmin.ErrGone, gatewayadmin.ErrNoAccess, gatewayadmin.ErrClosed, gatewayadmin.ErrMemberKeys, gatewayadmin.ErrExists, gatewayadmin.ErrOpen,
		gatewayadmin.ErrModelOn, gatewayadmin.ErrNarrower, gatewayadmin.ErrNotReady, gatewayadmin.ErrCertifying, gatewayadmin.ErrDearer, catalog.ErrInvalid,
		ledger.ErrConflict, ledger.ErrWindowOver, ledger.ErrNoHolder, catalog.ErrConflict, catalog.ErrRevoked, catalog.ErrNotFound,
	} {
		if errors.Is(err, refused) {
			return false
		}
	}
	return true
}

// gatewayAccount reads one budget, the zero one if nobody opened it.
func gatewayAccount(ctx context.Context, a *gatewayadmin.Admin, id ledger.HolderID) (ledger.Account, error) {
	found, err := a.Books.Accounts(ctx, id)
	return found[id], err
}

// decideGateway makes one of the gestures every budget takes and answers with the
// budget as it is now.
func (s *Server) decideGateway(w http.ResponseWriter, r *http.Request, find gatewayFinder, gesture string, asked map[string]any, write func(ctx context.Context, a *gatewayadmin.Admin, id ledger.HolderID, by string) error) {
	a, b, ok := find(w, r)
	if !ok {
		return
	}
	before, err := gatewayAccount(r.Context(), a, b.holder)
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	if !s.gatewayWrite(w, r, gesture, b, gatewayadmin.Audited(before.Holder), asked, func(ctx context.Context, by string) error { return write(ctx, a, b.holder, by) }) {
		return
	}
	s.answerGateway(w, r, func(ctx context.Context) (any, error) {
		team := ledger.Team(b.team)
		now, err := a.Books.Accounts(ctx, b.holder, team)
		if strings.HasPrefix(string(b.holder), string(ledger.Member(b.team, ""))) {
			return gatewayadmin.MemberBudgetOf(now[team].Holder, now[b.holder]), err
		}
		return gatewayadmin.BudgetOf(now[b.holder]), err
	})
}

// answerGateway answers a write that was made with what is there now.
func (s *Server) answerGateway(w http.ResponseWriter, r *http.Request, read func(context.Context) (any, error)) {
	v, err := read(r.Context())
	if err != nil {
		s.warnf("LLM gateway: %s %s was done and cannot be read: %v", r.Method, r.URL.Path, err)
		s.httpErrorCode(w, r, http.StatusServiceUnavailable, "gateway_done_unread", "it was done, and the LLM gateway's administration does not answer any more: read it again")
		return
	}
	writeJSON(w, v)
}

// saysLimits refuses a request without its limits, which would remove them all: one
// that names quotas alone may not know it.
func (s *Server) saysLimits(w http.ResponseWriter, r *http.Request, field string, limits map[ledger.Period]ledger.Micros) bool {
	if limits == nil {
		s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "%s is missing: send those there are to keep them, or {} to remove them", field)
	}
	return limits != nil
}

func (s *Server) handleGatewayLimits(find gatewayFinder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req gatewayadmin.GatewayLimitsRequest
		if !decodeJSON(w, r, &req) || !s.saysLimits(w, r, "limits", req.Limits) {
			return
		}
		asked := map[string]any{"rev": req.Rev, "limits": gatewayadmin.AuditedLimits(req.Limits), "models": append([]string{}, req.Models...)}
		if req.Quotas != nil {
			asked["quotas"] = req.Quotas
		}
		s.decideGateway(w, r, find, "limits", asked, func(ctx context.Context, a *gatewayadmin.Admin, id ledger.HolderID, _ string) error {
			return a.Decide(ctx, id, req.Rev, func(d *ledger.Settings) {
				d.Limits, d.Models = maps.Clone(req.Limits), req.Models
				if req.Quotas != nil {
					d.Quotas = maps.Clone(req.Quotas)
				}
			})
		})
	}
}

func (s *Server) handleGatewayPause(find gatewayFinder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req gatewayadmin.GatewayPauseRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		gesture := "resume"
		if req.Paused {
			gesture = "pause"
		}
		s.decideGateway(w, r, find, gesture, map[string]any{"rev": req.Rev},
			func(ctx context.Context, a *gatewayadmin.Admin, id ledger.HolderID, by string) error {
				if req.Paused {
					return a.Pause(ctx, id, by)
				}
				return a.Resume(ctx, id, req.Rev)
			})
	}
}

func (s *Server) handleGatewayTopUp(find gatewayFinder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req gatewayadmin.GatewayTopUpRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		s.decideGateway(w, r, find, "top-up", map[string]any{"rev": req.Rev, "period": string(req.Period), "window": req.Window, "amount": int64(req.Amount)},
			func(ctx context.Context, a *gatewayadmin.Admin, id ledger.HolderID, _ string) error {
				return a.TopUp(ctx, id, req.Rev, req.Period, req.Window, req.Amount)
			})
	}
}

// handleRetireGateway forgets that iterion has a gateway.
func (s *Server) handleRetireGateway(w http.ResponseWriter, r *http.Request) {
	if s.cfg.LLMGateway == nil {
		s.gateway(w, r)
		return
	}
	lost := r.URL.Query().Get("lost") == "true"
	b := gatewayBudget{holder: ledger.Global, by: mfa.PlatformScope(), grant: mfa.RequirePlatform}
	if s.gatewayWrite(w, r, "retire", b, nil, map[string]any{"lost": lost}, func(ctx context.Context, _ string) error { return s.cfg.LLMGateway.Retire(ctx, lost) }) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleSetGatewayAdmin gives or takes the role that administers the gateway, over
// ?org_id= or over the whole platform.
func (s *Server) handleSetGatewayAdmin(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, org := r.Context(), r.URL.Query().Get("org_id")
		u, err := s.authStore().GetUser(ctx, r.PathValue("id"))
		if err != nil {
			s.authError(w, r, err)
			return
		}
		if u.Status == identity.UserStatusErased {
			s.httpErrorCode(w, r, http.StatusConflict, "user_erased", "user %s is erased", u.ID)
			return
		}
		actor, _ := auth.FromContext(ctx)
		replayed, err := s.authSvc.SetGatewayAdmin(ctx, actor, u, org, on)
		if errors.Is(err, identity.ErrNotFound) {
			s.httpErrorCode(w, r, http.StatusNotFound, "not_a_member", "user %s is not a member of organization %s", u.ID, org)
			return
		}
		if err != nil {
			s.authError(w, r, err)
			return
		}
		if replayed {
			actDone(w, r)
			return
		}
		action := "llm_gateway.admin_revoked"
		if on {
			action = "llm_gateway.admin_granted"
		}
		meta := map[string]any{"scope": "platform"}
		if org != "" {
			meta["scope"] = "org"
			s.auditOrg(r, org, action, "user", u.ID, meta)
		}
		s.auditPlatform(r, org, action, "user", u.ID, meta)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleGatewayMemberKeys(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayMemberKeysRequest
	if decodeJSON(w, r, &req) {
		s.decideForMembers(w, r, "member-keys", map[string]any{"rev": req.Rev, "member_keys": req.MemberKeys}, req.Rev, func(d *ledger.Settings) { d.MemberKeys = req.MemberKeys })
	}
}

func (s *Server) handleGatewayMemberLimits(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayMemberLimitsRequest
	if decodeJSON(w, r, &req) && s.saysLimits(w, r, "member_limits", req.MemberLimits) {
		asked := map[string]any{"rev": req.Rev, "member_limits": gatewayadmin.AuditedLimits(req.MemberLimits)}
		if req.MemberQuotas != nil {
			asked["member_quotas"] = req.MemberQuotas
		}
		s.decideForMembers(w, r, "member-limits", asked, req.Rev, func(d *ledger.Settings) {
			d.MemberLimits = maps.Clone(req.MemberLimits)
			if req.MemberQuotas != nil {
				d.MemberQuotas = maps.Clone(req.MemberQuotas)
			}
		})
	}
}

// decideForMembers changes what a team decides for its members, on its own budget,
// whose limits stay its organization's to set.
func (s *Server) decideForMembers(w http.ResponseWriter, r *http.Request, gesture string, asked map[string]any, rev int64, change func(*ledger.Settings)) {
	s.decideGateway(w, r, func(w http.ResponseWriter, r *http.Request) (*gatewayadmin.Admin, gatewayBudget, bool) {
		a, t, ok := s.enterTeamGateway(w, r)
		return a, gatewayBudget{holder: ledger.Team(t.ID), by: mfa.ScopeForTeam(t.OrgID, t.ID), grant: mfa.ManageGateway, org: t.OrgID, team: t.ID}, ok
	}, gesture, asked, func(ctx context.Context, a *gatewayadmin.Admin, id ledger.HolderID, _ string) error {
		if rev == 0 { // it would open the team, which its organization does
			return gatewayadmin.ErrNoAccess
		}
		return a.Decide(ctx, id, rev, change)
	})
}

func (s *Server) handleReopenGatewayMember(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayRevRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	s.decideGateway(w, r, s.gatewayMember, "reopen", map[string]any{"rev": req.Rev},
		func(ctx context.Context, a *gatewayadmin.Admin, _ ledger.HolderID, _ string) error {
			return a.ReopenMember(ctx, r.PathValue("id"), r.PathValue("user_id"), req.Rev)
		})
}

// gatewayPage is how many lines one page has.
const gatewayPage = 100

func (s *Server) handleGetGateway(w http.ResponseWriter, r *http.Request) {
	a := s.enterGateway(w, r, mfa.PlatformScope())
	if a == nil {
		return
	}
	ctx := r.Context()
	page, err := a.Ledger.HoldersFrom(ctx, string(ledger.Org("")), ledger.HolderID(r.URL.Query().Get("after")), gatewayPage)
	ids, orgs := []ledger.HolderID{ledger.Global}, []string{}
	for _, h := range page {
		ids, orgs = append(ids, h.ID), append(orgs, strings.TrimPrefix(string(h.ID), string(ledger.Org(""))))
	}
	var accounts map[ledger.HolderID]ledger.Account
	if err == nil {
		accounts, err = a.Books.Accounts(ctx, ids...)
	}
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	named, err := s.authStore().GetOrgsByIDs(ctx, orgs)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	v := gatewayadmin.GatewayPlatformView{Budget: gatewayadmin.BudgetOf(accounts[ledger.Global]), Orgs: []gatewayadmin.GatewayOrgLine{}}
	for _, org := range orgs {
		v.Orgs = append(v.Orgs, gatewayadmin.GatewayOrgLine{OrgID: org, Name: named[org].Name, Budget: gatewayadmin.BudgetOf(accounts[ledger.Org(org)])})
	}
	if len(page) == gatewayPage {
		v.Next = string(page[len(page)-1].ID)
	}
	writeJSON(w, v)
}

func (s *Server) handleGetOrgGateway(w http.ResponseWriter, r *http.Request) {
	ctx, org := r.Context(), r.PathValue("id")
	a := s.enterGateway(w, r, mfa.ScopeForOrg(org))
	if a == nil {
		return
	}
	teams, err := s.authStore().ListTeamsByOrg(ctx, org)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	ids := []ledger.HolderID{ledger.Global, ledger.Org(org)}
	for _, t := range teams {
		ids = append(ids, ledger.Team(t.ID))
	}
	accounts, err := a.Books.Accounts(ctx, ids...)
	var offer gatewayadmin.Offer
	if err == nil {
		offer, err = a.Offer(ctx)
	}
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	id, _ := auth.FromContext(ctx)
	v := gatewayadmin.GatewayOrgView{OrgID: org, Offered: offer.To(org), Above: gatewayadmin.GatewayAbove{Platform: gatewayadmin.AboveOf(accounts[ledger.Global])}, Budget: gatewayadmin.BudgetOf(accounts[ledger.Org(org)]), Teams: []gatewayadmin.GatewayTeamLine{}}
	for _, t := range teams {
		if id.PinRefusesTeam(t.ID) {
			continue
		}
		h := accounts[ledger.Team(t.ID)]
		v.Teams = append(v.Teams, gatewayadmin.GatewayTeamLine{TeamID: t.ID, Name: t.Name, MemberKeys: h.MemberKeys, Budget: gatewayadmin.BudgetOf(h)})
	}
	writeJSON(w, v)
}

func (s *Server) handleGetTeamGateway(w http.ResponseWriter, r *http.Request) {
	a, t, ok := s.enterTeamGateway(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	members, err := s.authStore().ListMembershipsByTeam(ctx, t.ID)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	ids, users := []ledger.HolderID{ledger.Global, ledger.Org(t.OrgID), ledger.Team(t.ID)}, []string{}
	for _, m := range members {
		ids, users = append(ids, ledger.Member(t.ID, m.UserID)), append(users, m.UserID)
	}
	people, err := s.authStore().GetUsersByIDs(ctx, users)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	accounts, err := a.Books.Accounts(ctx, ids...)
	var offer gatewayadmin.Offer
	if err == nil {
		offer, err = a.Offer(ctx)
	}
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	platform, org, h := accounts[ledger.Global], accounts[ledger.Org(t.OrgID)], accounts[ledger.Team(t.ID)]
	v := gatewayadmin.GatewayTeamView{
		TeamID: t.ID, Name: t.Name, OrgID: t.OrgID, BaseURL: s.cfg.LLMGateway.BaseURL(), Offered: offer.To(t.OrgID), Callable: offer.Through(t.OrgID, platform.Holder, org.Holder, h.Holder),
		MemberKeys: h.MemberKeys, MemberLimits: gatewayadmin.LimitsOf(h.MemberLimits), MemberQuotas: gatewayadmin.QuotasOf(h.MemberQuotas), Budget: gatewayadmin.BudgetOf(h), Members: []gatewayadmin.GatewayMemberLine{},
		Above: gatewayadmin.GatewayAbove{Platform: gatewayadmin.AboveOf(platform), Org: gatewayadmin.AboveOf(org)},
	}
	for _, user := range users {
		v.Members = append(v.Members, gatewayadmin.GatewayMemberLine{UserID: user, Name: people[user].Name, Email: people[user].Email, Budget: gatewayadmin.MemberBudgetOf(h.Holder, accounts[ledger.Member(t.ID, user)])})
	}
	writeJSON(w, v)
}

// gatewayKeyViews reads the budgets of keys.
func gatewayKeyViews(ctx context.Context, a *gatewayadmin.Admin, keys []catalog.Key) ([]gatewayadmin.GatewayKeyView, error) {
	ids := make([]ledger.HolderID, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, ledger.Key(k.ID))
	}
	now, err := a.Books.Now()
	if err != nil {
		return nil, err
	}
	accounts, err := a.Books.Accounts(ctx, ids...)
	if err != nil {
		return nil, err
	}
	out := make([]gatewayadmin.GatewayKeyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, gatewayadmin.KeyOf(k, accounts[ledger.Key(k.ID)], now))
	}
	return out, nil
}

func (s *Server) handleListGatewayKeys(w http.ResponseWriter, r *http.Request) {
	a, t, ok := s.enterTeamGateway(w, r)
	if !ok {
		return
	}
	keys, err := a.Catalog.Keys(r.Context(), catalog.Owner{Team: t.ID}, r.URL.Query().Get("after"), gatewayPage)
	var views []gatewayadmin.GatewayKeyView
	if err == nil {
		views, err = gatewayKeyViews(r.Context(), a, keys)
	}
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	v := gatewayadmin.GatewayKeysView{Keys: views}
	if len(keys) == gatewayPage {
		v.Next = keys[len(keys)-1].ID
	}
	writeJSON(w, v)
}

// handleCreateGatewayKey issues a key. An administrator of the team issues any; a
// member one for themselves, if the team lets them, whose limits are the member's.
func (s *Server) handleCreateGatewayKey(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayCreateKeyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, team := r.Context(), r.PathValue("id")
	id, _ := auth.FromContext(ctx)
	b := gatewayBudget{by: mfa.ScopeForTeam("", team), grant: mfa.ManageGateway, team: team}
	if s.cfg.LLMGateway != nil {
		if errors.Is(s.authSvc.GatewayRight(ctx, id, b.by, b.grant), auth.ErrNotDerivable) {
			b.grant = mfa.Participate
		}
		if !s.gatewayRight(w, r, b.by, b.grant) {
			return
		}
	}
	a := s.gateway(w, r)
	if a == nil {
		return
	}
	if b.grant == mfa.Participate {
		if req.Member == "" {
			req.Member = id.UserID
		}
		if req.Member != id.UserID || req.Bot != "" || len(req.Limits) > 0 || len(req.Models) > 0 || len(req.Quotas) > 0 {
			s.httpErrorCode(w, r, http.StatusForbidden, "gateway_admin_required", "a member issues a key for themselves only, without limits of its own")
			return
		}
	}
	n := gatewayadmin.NewKey{Request: req.Request, Name: req.Name, Team: team, Member: req.Member, Bot: req.Bot, Own: b.grant == mfa.Participate, Settings: ledger.Settings{Limits: req.Limits, Models: req.Models, Quotas: req.Quotas}}
	if req.ExpiresAt != nil {
		n.Expires = req.ExpiresAt.UTC().Truncate(time.Millisecond)
	}
	// The key has no id yet: the gesture is on the team, or on the member.
	if b.holder = ledger.Team(team); req.Member != "" {
		b.holder = ledger.Member(team, req.Member)
	}
	asked := map[string]any{"name": req.Name, "member": req.Member, "bot": req.Bot, "limits": gatewayadmin.AuditedLimits(req.Limits), "models": append([]string{}, req.Models...), "quotas": gatewayadmin.QuotasOf(req.Quotas)}
	var k catalog.Key
	var secret string
	made := s.gatewayWrite(w, r, "key-create", b, nil, asked, func(ctx context.Context, by string) (err error) {
		k, secret, err = a.CreateKey(ctx, n, by)
		asked["key"] = k.ID
		if errors.Is(err, gatewayadmin.ErrExists) && k.ID != "" {
			err = fmt.Errorf("%w: %s, whose secret was shown then; rotate it to get another", err, k.ID)
		}
		return err
	})
	if made {
		s.answerSecret(w, r, a, k, secret)
	}
}

// answerSecret answers with a key's secret, which nobody can read again. The key
// was written: a budget that cannot be read any more keeps nothing back.
func (s *Server) answerSecret(w http.ResponseWriter, r *http.Request, a *gatewayadmin.Admin, k catalog.Key, secret string) {
	views, err := gatewayKeyViews(r.Context(), a, []catalog.Key{k})
	if err != nil {
		s.warnf("LLM gateway: the budget of the new key %s cannot be read: %v", k.ID, err)
		views = []gatewayadmin.GatewayKeyView{gatewayadmin.KeyOf(k, ledger.Account{}, k.Created)}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, gatewayadmin.GatewayIssuedView{Key: views[0], Secret: secret})
}

// changeGatewayKey makes one gesture on the key of the path.
func (s *Server) changeGatewayKey(w http.ResponseWriter, r *http.Request, gesture string, own bool, asked map[string]any, change func(ctx context.Context, a *gatewayadmin.Admin, id, by string) (catalog.Key, string, error)) {
	a, k, b, ok := s.gatewayKey(w, r, own)
	if !ok {
		return
	}
	now, err := a.Books.Now()
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	var secret string
	if !s.gatewayWrite(w, r, gesture, b, gatewayadmin.KeyAudited(k, now), asked, func(ctx context.Context, by string) (err error) {
		k, secret, err = change(ctx, a, k.ID, by)
		return err
	}) {
		return
	}
	if secret != "" {
		s.answerSecret(w, r, a, k, secret)
		return
	}
	s.answerGateway(w, r, func(ctx context.Context) (any, error) {
		views, err := gatewayKeyViews(ctx, a, []catalog.Key{k})
		if err != nil {
			return nil, err
		}
		return views[0], nil
	})
}

func (s *Server) handleEditGatewayKey(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayEditKeyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var expires time.Time
	asked := map[string]any{"rev": req.Rev, "name": req.Name}
	if req.ExpiresAt != nil {
		expires = req.ExpiresAt.UTC().Truncate(time.Millisecond)
		asked["expires_at"] = expires.Format(time.RFC3339)
	}
	s.changeGatewayKey(w, r, "key-edit", false, asked, func(ctx context.Context, a *gatewayadmin.Admin, id, _ string) (catalog.Key, string, error) {
		k, err := a.EditKey(ctx, id, req.Rev, req.Name, expires)
		return k, "", err
	})
}

// gatewayOverlapMost is the longest a replaced secret goes on working.
const gatewayOverlapMost = 30 * 24 * time.Hour

func (s *Server) handleRotateGatewayKey(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayRotateKeyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.OverlapSeconds < 0 || req.OverlapSeconds > int64(gatewayOverlapMost/time.Second) {
		s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "overlap_seconds is outside 0..%d", int64(gatewayOverlapMost/time.Second))
		return
	}
	s.changeGatewayKey(w, r, "key-rotate", true, map[string]any{"rev": req.Rev, "overlap_seconds": req.OverlapSeconds},
		func(ctx context.Context, a *gatewayadmin.Admin, id, _ string) (catalog.Key, string, error) {
			return a.RotateKey(ctx, id, req.Rev, time.Duration(req.OverlapSeconds)*time.Second)
		})
}

func (s *Server) handleEndGatewayKeyOverlap(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayRevRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	s.changeGatewayKey(w, r, "key-end-overlap", true, map[string]any{"rev": req.Rev}, func(ctx context.Context, a *gatewayadmin.Admin, id, _ string) (catalog.Key, string, error) {
		k, err := a.EndOverlap(ctx, id, req.Rev)
		return k, "", err
	})
}

func (s *Server) handleRevokeGatewayKey(w http.ResponseWriter, r *http.Request) {
	s.changeGatewayKey(w, r, "key-revoke", true, nil, func(ctx context.Context, a *gatewayadmin.Admin, id, by string) (catalog.Key, string, error) {
		if err := a.RevokeKey(ctx, id, by); err != nil {
			return catalog.Key{}, "", err
		}
		k, err := a.Catalog.Key(ctx, id)
		return k, "", err
	})
}

// handleGetMyGateway is what the caller may spend, in each team the gateway is
// open to or in ?team_id=, and a page of their own keys.
func (s *Server) handleGetMyGateway(w http.ResponseWriter, r *http.Request) {
	a := s.gateway(w, r)
	if a == nil {
		return
	}
	ctx := r.Context()
	id, _ := auth.FromContext(ctx)
	mine, err := s.authStore().ListMembershipsByUser(ctx, id.UserID)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	var teams []string
	for _, m := range mine {
		if only := r.URL.Query().Get("team_id"); !id.PinRefusesTeam(m.TeamID) && (only == "" || only == m.TeamID) {
			teams = append(teams, m.TeamID)
		}
	}
	rows, err := s.authStore().GetTeamsByIDs(ctx, teams)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	ids := []ledger.HolderID{ledger.Global}
	for _, t := range rows {
		ids = append(ids, ledger.Org(t.OrgID), ledger.Team(t.ID), ledger.Member(t.ID, id.UserID))
	}
	accounts, err := a.Books.Accounts(ctx, ids...)
	var offer gatewayadmin.Offer
	if err == nil {
		offer, err = a.Offer(ctx)
	}
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	v := gatewayadmin.GatewayMyView{BaseURL: s.cfg.LLMGateway.BaseURL(), Teams: []gatewayadmin.GatewayMyTeamView{}}
	for _, team := range teams {
		t, there := rows[team]
		platform, org, h, own := accounts[ledger.Global], accounts[ledger.Org(t.OrgID)], accounts[ledger.Team(team)], accounts[ledger.Member(team, id.UserID)]
		if !there || !h.Opened() || !org.Opened() {
			continue
		}
		keys, err := a.Catalog.Keys(ctx, catalog.Owner{Team: team, Member: id.UserID}, r.URL.Query().Get("after"), gatewayPage)
		var views []gatewayadmin.GatewayKeyView
		if err == nil {
			views, err = gatewayKeyViews(ctx, a, keys)
		}
		if err != nil {
			s.gatewayError(w, r, err)
			return
		}
		line := gatewayadmin.GatewayMyTeamView{
			TeamID: team, Name: t.Name, OrgID: t.OrgID, Callable: offer.Through(t.OrgID, platform.Holder, org.Holder, h.Holder, own.Holder),
			MemberKeys: h.MemberKeys, Budget: gatewayadmin.MemberBudgetOf(h.Holder, own), Keys: views,
			Above: gatewayadmin.GatewayAbove{Platform: gatewayadmin.AboveOf(platform), Org: gatewayadmin.AboveOf(org), Team: gatewayadmin.AboveOf(h)},
		}
		if len(keys) == gatewayPage {
			line.Next = keys[len(keys)-1].ID
		}
		v.Teams = append(v.Teams, line)
	}
	writeJSON(w, v)
}
