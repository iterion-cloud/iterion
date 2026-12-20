package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// registerBotBindingRoutes wires the per-org bot-secret-binding CRUD: a
// policy wrapper that makes a stored generic secret resolvable for a
// specific bot under the name its workflow declares.
//
// The create and the update choose which stored team secret every
// unattended lane of the bot presents under a workflow secret name — the
// webhook lane's forge_token included, where a binding outranks the team's
// own secret of that name — and the egress hosts it may reach. That choice
// outlives the credential that writes it exactly as a webhook's
// secret_overrides does, so both routes ask the derivation chokepoint the
// question the webhook update asks (auth.MintTeamToken): a personal access
// token re-aims no binding (403), the access token of a revoked session
// neither (401).
//
// The delete asks the same question: a binding outranks the team's own
// secret of the same name (secrets.ResolveGenericWithBindingsReport), so
// removing one makes every lane of the bot present the team-tier secret of
// that name instead — a re-aim, not a mere removal — and drops the
// binding's egress-host narrowing with it.
func (s *Server) registerBotBindingRoutes() {
	s.mux.Handle("GET /api/teams/{id}/bots/{bot_id}/bindings", s.requireAuth(http.HandlerFunc(s.handleListBotBindings)))
	s.mux.Handle("POST /api/teams/{id}/bots/{bot_id}/bindings", s.requireAuth(s.gateDerivation(auth.MintTeamToken, http.HandlerFunc(s.handleCreateBotBinding))))
	s.mux.Handle("PATCH /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}", s.requireAuth(s.gateDerivation(auth.MintTeamToken, http.HandlerFunc(s.handleUpdateBotBinding))))
	s.mux.Handle("DELETE /api/teams/{id}/bots/{bot_id}/bindings/{binding_id}", s.requireAuth(s.gateDerivation(auth.MintTeamToken, http.HandlerFunc(s.handleDeleteBotBinding))))
}

type botBindingReq struct {
	// Kind is optional: absent means the secret kind, which is what every
	// client sent before kinds existed (ADR-147 D2).
	Kind                  *string                `json:"kind,omitempty"`
	SecretID              *string                `json:"secret_id,omitempty"`
	SecretNameForWorkflow *string                `json:"secret_name_for_workflow,omitempty"`
	AllowedHosts          []string               `json:"allowed_hosts,omitempty"`
	Context               *secrets.ContextSource `json:"context,omitempty"`
}

// botBindingPatchReq is the PATCH's writable surface, declared for the
// OpenAPI registry: the handler decodes botBindingReq but IGNORES a kind in
// a PATCH — a binding's kind is immutable (changing it is a delete +
// create, so the change is an auditable act, not an edit) — and a spec that
// listed kind as writable would teach a generated client a write that
// silently does nothing.
type botBindingPatchReq struct {
	SecretID              *string                `json:"secret_id,omitempty"`
	SecretNameForWorkflow *string                `json:"secret_name_for_workflow,omitempty"`
	AllowedHosts          []string               `json:"allowed_hosts,omitempty"`
	Context               *secrets.ContextSource `json:"context,omitempty"`
}

// BindingContextNotMaterialisedCode is the stable code a client reads when it
// creates a context binding on a deployment that cannot materialise it into
// runs (no pinned-source fetcher wired): the only part of a 501 body that
// survives redaction.
const BindingContextNotMaterialisedCode = "context_binding_not_materialised"

// bindingStoreError maps what the store refuses onto what the caller is owed:
// a name already bound on that bot is a conflict, not a server fault. Both
// store twins return the same typed error, so this reads the same locally and
// in the cloud.
func bindingStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, secrets.ErrBindingNameConflict) {
		httpError(w, http.StatusConflict, "a binding for this workflow name already exists on this bot")
		return
	}
	httpError(w, http.StatusInternalServerError, "%s", err.Error())
}

// validateBindingSecret confirms the referenced generic secret is bindable
// for the route team. Bot bindings are shared org automation policy, so they
// may only reference team-scoped generic secrets in that team; personal
// (/api/me/secrets) credentials are intentionally not bindable by ID.
func (s *Server) validateBindingSecret(r *http.Request, teamID, secretID string) bool {
	if s.genericSecrets == nil {
		return true // can't validate; allow (binding still tenant-scoped)
	}
	sec, err := s.genericSecrets.Get(teamTenantCtx(r.Context(), teamID), secretID)
	if err != nil {
		return false
	}
	return sec.ScopeTeamID == teamID && sec.ScopeUserID == ""
}

// bindingCredentialsAreBindable checks EVERY generic secret a binding
// dereferences against the one tenancy predicate bindings have always used:
// the secret a `secret` kind exposes, and the read credential a `context`
// kind pins. A kind that skipped it would reopen the door
// bindableGenericSecretForBotBinding exists to close — a shared automation
// policy dereferencing somebody's personal credential.
func (s *Server) bindingCredentialsAreBindable(r *http.Request, teamID string, b secrets.BotSecretBinding) (string, bool) {
	if b.SecretID != "" && !s.validateBindingSecret(r, teamID, b.SecretID) {
		return "secret_id", false
	}
	if b.Context != nil && b.Context.SecretID != "" && !s.validateBindingSecret(r, teamID, b.Context.SecretID) {
		return "context.secret_id", false
	}
	return "", true
}

// judgeContextBindingSecret refuses a context binding whose read credential
// the shared plugin-source fetcher would not present to its git_url
// (bindPluginSourceSecret). It writes the error and reports false.
func (s *Server) judgeContextBindingSecret(w http.ResponseWriter, r *http.Request, teamID string, b secrets.BotSecretBinding) bool {
	if b.Context == nil || b.Context.SecretID == "" {
		return true
	}
	if _, err := s.bindPluginSourceSecret(r.Context(), teamID, b.Context.SecretID, b.Context.GitURL, false); err != nil {
		httpError(w, pluginSourceSecretStatus(err), "context.secret_id: %s", err.Error())
		return false
	}
	return true
}

// judgeManagedSecretBinding refuses a secret binding that exposes a forge
// connection's managed token under a name that is no clone credential name
// (secrets.CloneCredentialNames): a connection's token reaches a run only as
// the run's forge credential, and the run vetter refuses it under any other
// name (vetRunForgeSecrets) — refusing it here names the cause at the write.
// It writes the error and reports false.
func (s *Server) judgeManagedSecretBinding(w http.ResponseWriter, r *http.Request, teamID string, b secrets.BotSecretBinding) bool {
	if b.EffectiveKind() != secrets.BindingKindSecret || b.SecretID == "" || slices.Contains(secrets.CloneCredentialNames, b.SecretNameForWorkflow) {
		return true
	}
	owner, managed, err := s.forgeSecretOwner(r.Context(), teamID, b.SecretID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "secret_id: check whether a forge connection manages secret %s: %s", b.SecretID, err.Error())
		return false
	}
	if managed {
		httpError(w, http.StatusBadRequest, "secret_id: secret %s is the token forge connection %s manages, bindable only under a clone credential name (%s), not %q — a connection's token reaches a run only as its forge credential",
			b.SecretID, owner.ID, strings.Join(secrets.CloneCredentialNames, ", "), b.SecretNameForWorkflow)
		return false
	}
	return true
}

func (s *Server) bindingForTenantBot(w http.ResponseWriter, r *http.Request, teamID, botID, bindingID string) (secrets.BotSecretBinding, bool) {
	b, err := s.botBindings.Get(teamTenantCtx(r.Context(), teamID), bindingID)
	if err != nil || b.TenantID != teamID || b.BotID != botID {
		httpError(w, http.StatusNotFound, "binding not found")
		return secrets.BotSecretBinding{}, false
	}
	return b, true
}

func (s *Server) handleListBotBindings(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID, botID := r.PathValue("id"), r.PathValue("bot_id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	list, err := s.botBindings.ListByTenantBot(teamPathTenantCtx(r), teamID, botID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	if list == nil {
		list = []secrets.BotSecretBinding{}
	}
	writeJSON(w, struct {
		Bindings []secrets.BotSecretBinding `json:"bindings"`
	}{Bindings: list})
}

func (s *Server) handleCreateBotBinding(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID, botID := r.PathValue("id"), r.PathValue("bot_id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	var req botBindingReq
	if !decodeJSON(w, r, &req) {
		return
	}
	now := time.Now().UTC()
	b := secrets.BotSecretBinding{
		ID:           uuid.NewString(),
		TenantID:     teamID,
		BotID:        botID,
		AllowedHosts: req.AllowedHosts,
		Context:      req.Context,
		CreatedBy:    id.UserID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if req.Kind != nil {
		b.Kind = *req.Kind
	}
	if req.SecretID != nil {
		b.SecretID = *req.SecretID
	}
	if req.SecretNameForWorkflow != nil {
		b.SecretNameForWorkflow = *req.SecretNameForWorkflow
	}
	if err := b.Validate(); err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	if field, ok := s.bindingCredentialsAreBindable(r, teamID, b); !ok {
		httpError(w, http.StatusBadRequest, "%s is not a team-scoped secret in this org", field)
		return
	}
	if !s.judgeContextBindingSecret(w, r, teamID, b) {
		return
	}
	if !s.judgeManagedSecretBinding(w, r, teamID, b) {
		return
	}
	// The context kind is stored and served, and this server materialises it
	// into every launch of the bot when it has the two ingredients (the
	// binding store and the pinned-source fetcher — botContextResolver). On
	// a deployment missing either, accepting the binding would store an
	// operator-visible no-op — the very defect the kind exists to fix
	// (#1908, ADR-147) — so the refusal stays, by name. The reason travels
	// as an error_code, the only field a 5xx body keeps
	// (httpx.WriteErrorJSON redacts the message), so a client can say what
	// is missing.
	if b.EffectiveKind() == secrets.BindingKindContext && s.botContextResolver() == nil {
		s.httpErrorCode(w, r, http.StatusNotImplemented, BindingContextNotMaterialisedCode,
			"this deployment does not materialise context bindings into runs (no pinned-source fetcher wired)")
		return
	}
	// The binding must land in the team it is created FOR — a binding
	// stamped with the caller's active tenant is invisible to that team's
	// runs, so the bot silently runs without the credential (#997).
	if err, answered := s.teamDoor(w, r, teamID, "create-bot-binding", botID, []string{botID, b.EffectiveKind(), b.SecretID, b.SecretNameForWorkflow, rosterInput(b.AllowedHosts), rosterInput(b.Context)}, func(tx context.Context) error { return s.botBindings.Create(teamPathTenantCtx(r.WithContext(tx)), b) }); answered {
		return
	} else if err != nil {
		bindingStoreError(w, err)
		return
	}
	createMeta := map[string]any{"bot_id": botID, "kind": b.EffectiveKind(), "secret_name": b.SecretNameForWorkflow}
	bindingPinAudit(b).put(createMeta, nil)
	s.auditTenant(r, teamID, "binding.created", "binding", b.ID, createMeta)
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, b)
}

func (s *Server) handleUpdateBotBinding(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID, botID := r.PathValue("id"), r.PathValue("bot_id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	var req botBindingReq
	if !decodeJSON(w, r, &req) {
		return
	}
	// The receipt names the patch as sent, never the row it was merged
	// into. It is asked before the row is read, so the retry of a committed
	// edit is answered even when the row has since gone.
	bindingID := r.PathValue("binding_id")
	receipt := []string{rosterInput(req)}
	starter, prepared := s.prepareTeamDoor(w, r, teamID, mfa.Manage, "update-bot-binding", bindingID, receipt)
	if !prepared {
		return
	}
	b, ok := s.bindingForTenantBot(w, r, teamID, botID, bindingID)
	if !ok {
		return
	}
	pinsBefore := bindingPinAudit(b)
	if req.SecretID != nil && *req.SecretID != "" {
		if !s.validateBindingSecret(r, teamID, *req.SecretID) {
			httpError(w, http.StatusBadRequest, "secret_id is not a team-scoped secret in this org")
			return
		}
		b.SecretID = *req.SecretID
	}
	if req.SecretNameForWorkflow != nil && *req.SecretNameForWorkflow != "" {
		b.SecretNameForWorkflow = *req.SecretNameForWorkflow
	}
	if req.AllowedHosts != nil {
		b.AllowedHosts = req.AllowedHosts
	}
	if req.Context != nil {
		b.Context = req.Context
		if b.Context.SecretID != "" && !s.validateBindingSecret(r, teamID, b.Context.SecretID) {
			httpError(w, http.StatusBadRequest, "context.secret_id is not a team-scoped secret in this org")
			return
		}
	}
	// A patch cannot turn a binding into a shape its kind forbids: the stored
	// record is what the resolver reads, so it is validated after the merge,
	// not field by field.
	if err := b.Validate(); err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	if req.Context != nil && !s.judgeContextBindingSecret(w, r, teamID, b) {
		return
	}
	if !s.judgeManagedSecretBinding(w, r, teamID, b) {
		return
	}
	b.UpdatedAt = time.Now().UTC()
	if err, answered := s.commitDoor(w, r, starter, receipt, func(tx context.Context) error { return s.botBindings.Update(teamPathTenantCtx(r.WithContext(tx)), b) }); answered {
		return
	} else if err != nil {
		bindingStoreError(w, err)
		return
	}
	updateMeta := map[string]any{"bot_id": botID, "kind": b.EffectiveKind(), "secret_name": b.SecretNameForWorkflow}
	bindingPinAudit(b).put(updateMeta, pinsBefore)
	s.auditTenant(r, teamID, "binding.updated", "binding", b.ID, updateMeta)
	writeJSON(w, b)
}

func (s *Server) handleDeleteBotBinding(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID, botID := r.PathValue("id"), r.PathValue("bot_id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	// The receipt is asked before the row is read: the retry of a committed
	// deletion is answered, although the row is gone.
	bindingID := r.PathValue("binding_id")
	starter, prepared := s.prepareTeamDoor(w, r, teamID, mfa.Manage, "delete-bot-binding", bindingID, []string{botID})
	if !prepared {
		return
	}
	b, ok := s.bindingForTenantBot(w, r, teamID, botID, bindingID)
	if !ok {
		return
	}
	if err, answered := s.commitDoor(w, r, starter, []string{botID}, func(tx context.Context) error {
		return s.botBindings.Delete(teamPathTenantCtx(r.WithContext(tx)), bindingID)
	}); answered {
		return
	} else if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	deleteMeta := map[string]any{"bot_id": botID, "kind": b.EffectiveKind(), "secret_name": b.SecretNameForWorkflow}
	bindingPinAudit(b).put(deleteMeta, nil)
	s.auditTenant(r, teamID, "binding.deleted", "binding", b.ID, deleteMeta)
	w.WriteHeader(http.StatusNoContent)
}
