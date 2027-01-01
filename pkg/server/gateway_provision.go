package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// GatewayProvisionRequest binds a single catalog bot to one repository and model.
// Neither the gateway endpoint nor the credential owner is caller-selectable.
type GatewayProvisionRequest struct {
	RequestID string `json:"request_id"`
	Name      string `json:"name"`
	Bot       string `json:"bot"`
	Repo      string `json:"repo"`
	Model     string `json:"model"`
}

// GatewayProvisionResult contains references, never the issued bearer.
type GatewayProvisionResult struct {
	KeyID        string `json:"key_id"`
	CredentialID string `json:"credential_id"`
}

func (q GatewayProvisionRequest) valid() bool {
	for _, v := range []string{q.RequestID, q.Name, q.Bot, q.Repo, q.Model} {
		if v == "" || strings.TrimSpace(v) != v || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return false
		}
	}
	bots, err := normalizeBotAudience([]string{q.Bot})
	if err != nil || len(bots) != 1 || bots[0] != q.Bot {
		return false
	}
	repos, err := normalizeRepoAudience([]string{q.Repo})
	return err == nil && len(repos) == 1 && repos[0] == q.Repo
}

func (s *Server) handleProvisionGatewayBot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := auth.FromContext(ctx)
	switch id.Credential {
	case auth.CredentialAccessToken:
	case auth.CredentialPAT:
		if !id.GatewayProvision || id.TeamPin == "" || id.TeamPin != r.PathValue("id") {
			s.httpErrorCode(w, r, http.StatusForbidden, "gateway_provision_required", "use a dedicated provisioning token for this team")
			return
		}
	default:
		s.httpErrorCode(w, r, http.StatusForbidden, "gateway_provision_required", "a session or dedicated provisioning token is required")
		return
	}
	a, t, ok := s.enterTeamGateway(w, r)
	if !ok {
		return
	}
	allowed, err := s.canManageTeamOrFail(ctx, id, t.ID)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	if !allowed {
		s.httpErrorCode(w, r, http.StatusForbidden, "gateway_admin_required", "provisioning requires team administration as well as gateway administration")
		return
	}
	var q GatewayProvisionRequest
	if readJSONStrict(r, &q) != nil || !q.valid() {
		s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "expected request_id, name, canonical bot, owner/repo and model")
		return
	}
	hit, found, err := s.resolveBotTier(ctx, t.ID, q.Bot, "")
	if err != nil {
		s.httpErrorCode(w, r, http.StatusServiceUnavailable, "gateway_catalog_unavailable", "could not resolve the team's bot catalog")
		return
	}
	canonical := hit.row.Slug
	if hit.origin == "catalog" {
		canonical = hit.entry.Name
	}
	if !found || canonical != q.Bot {
		s.httpErrorCode(w, r, http.StatusConflict, "gateway_bot_unavailable", "the named bot is not available under this ID in the team catalog")
		return
	}
	accounts, err := a.Books.Accounts(ctx, ledger.Global, ledger.Org(t.OrgID), ledger.Team(t.ID))
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	offer, err := a.Offer(ctx)
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	callable := offer.Through(t.OrgID, accounts[ledger.Global].Holder, accounts[ledger.Org(t.OrgID)].Holder, accounts[ledger.Team(t.ID)].Holder)
	if !slices.ContainsFunc(callable, func(m gatewayadmin.GatewayCallable) bool { return m.Name == q.Model }) {
		s.httpErrorCode(w, r, http.StatusConflict, "gateway_model_unavailable", "the team cannot call the requested model")
		return
	}
	b := gatewayBudget{holder: ledger.Team(t.ID), by: mfa.ScopeForTeam(t.OrgID, t.ID), grant: mfa.Manage, org: t.OrgID, team: t.ID}
	asked := map[string]any{"name": q.Name, "bot": q.Bot, "repo": q.Repo, "model": q.Model, "request_id": q.RequestID}
	var result GatewayProvisionResult
	if s.gatewayWrite(w, r, "provision-bot", b, nil, asked, func(ctx context.Context, by string) error {
		var err error
		result.KeyID, result.CredentialID, err = s.provisionGatewayBot(ctx, t.ID, t.OrgID, by, q.RequestID, q.Name, q.Bot, q.Repo, q.Model)
		asked["key"], asked["credential_id"] = result.KeyID, result.CredentialID
		return err
	}) {
		writeJSON(w, result)
	}
}
