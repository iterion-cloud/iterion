package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func (s *Server) registerGenericSecretRoutes() {
	s.mux.Handle("GET /api/teams/{id}/secrets", s.requireAuth(http.HandlerFunc(s.handleListTeamSecrets)))
	s.mux.Handle("POST /api/teams/{id}/secrets", s.requireAuth(http.HandlerFunc(s.handleCreateTeamSecret)))
	s.mux.Handle("PATCH /api/teams/{id}/secrets/{secret_id}", s.requireAuth(http.HandlerFunc(s.handleUpdateGenericSecret)))
	s.mux.Handle("DELETE /api/teams/{id}/secrets/{secret_id}", s.requireAuth(http.HandlerFunc(s.handleDeleteGenericSecret)))

	s.mux.Handle("GET /api/me/secrets", s.requireAuth(http.HandlerFunc(s.handleListMySecrets)))
	s.mux.Handle("POST /api/me/secrets", s.requireAuth(http.HandlerFunc(s.handleCreateMySecret)))
	s.mux.Handle("PATCH /api/me/secrets/{secret_id}", s.requireAuth(http.HandlerFunc(s.handleUpdateGenericSecret)))
	s.mux.Handle("DELETE /api/me/secrets/{secret_id}", s.requireAuth(http.HandlerFunc(s.handleDeleteGenericSecret)))
}

type genericSecretView struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Last4       string  `json:"last4,omitempty"`
	Fingerprint string  `json:"fingerprint,omitempty"`
	ScopeUserID string  `json:"scope_user_id,omitempty"`
	CreatedAt   string  `json:"created_at"`
	LastUsedAt  *string `json:"last_used_at,omitempty"`
}

type createGenericSecretReq struct {
	Name   string `json:"name"`
	Secret string `json:"secret"`
}

type updateGenericSecretReq struct {
	Name   *string `json:"name,omitempty"`
	Secret *string `json:"secret,omitempty"`
}

// toGenericSecretView projects rec for a caller whose descriptor verdict is
// d: Last4 and Fingerprint are served only where d makes them visible.
func toGenericSecretView(rec secrets.GenericSecret, d credentialDescriptors) genericSecretView {
	v := genericSecretView{
		ID:          rec.ID,
		Name:        rec.Name,
		Last4:       rec.Last4,
		Fingerprint: rec.Fingerprint,
		ScopeUserID: rec.ScopeUserID,
		CreatedAt:   rec.CreatedAt.Format(time.RFC3339),
		LastUsedAt:  optRFC3339(rec.LastUsedAt),
	}
	d.apply(rec.ScopeUserID, &v.Last4, &v.Fingerprint)
	return v
}

func writeGenericSecretList(w http.ResponseWriter, records []secrets.GenericSecret, d credentialDescriptors, err error) bool {
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return false
	}
	views := make([]genericSecretView, 0, len(records))
	for _, rec := range records {
		views = append(views, toGenericSecretView(rec, d))
	}
	writeJSON(w, struct {
		Secrets []genericSecretView `json:"secrets"`
	}{Secrets: views})
	return true
}

func (s *Server) handleListTeamSecrets(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "not a member")
		return
	}
	records, err := s.genericSecrets.ListByTeam(teamPathTenantCtx(r), teamID, id.UserID)
	writeGenericSecretList(w, records, s.credentialDescriptorsFor(r.Context(), id, teamID), err)
}

func (s *Server) handleCreateTeamSecret(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		httpError(w, http.StatusForbidden, "admin or owner required")
		return
	}
	s.handleCreateGenericSecret(w, r, teamID, "")
}

func (s *Server) handleListMySecrets(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	if id.TeamID == "" {
		httpError(w, http.StatusBadRequest, "no active team")
		return
	}
	records, err := s.genericSecrets.ListByUser(r.Context(), id.TeamID, id.UserID)
	writeGenericSecretList(w, records, s.credentialDescriptorsFor(r.Context(), id, id.TeamID), err)
}

func (s *Server) handleCreateMySecret(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	if id.TeamID == "" {
		httpError(w, http.StatusBadRequest, "no active team")
		return
	}
	s.handleCreateGenericSecret(w, r, id.TeamID, id.UserID)
}

func (s *Server) handleCreateGenericSecret(w http.ResponseWriter, r *http.Request, teamID, userID string) {
	id, _ := auth.FromContext(r.Context())
	var req createGenericSecretReq
	if !decodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validGenericSecretName(name) || req.Secret == "" {
		httpError(w, http.StatusBadRequest, "name + secret required")
		return
	}
	if userID == "" && !s.forgeSecretNameAdmitted(w, r, id, teamID, name) {
		return
	}
	secretID := secrets.NewGenericSecretID()
	sealed, err := secrets.SealGenericSecret(s.sealer, secretID, []byte(req.Secret))
	if err != nil {
		httpError(w, http.StatusInternalServerError, "seal: %v", err)
		return
	}
	now := time.Now().UTC()
	rec := secrets.GenericSecret{
		ID:           secretID,
		ScopeTeamID:  teamID,
		ScopeUserID:  userID,
		Name:         name,
		Last4:        secrets.Last4(req.Secret),
		SealedSecret: sealed,
		CreatedBy:    id.UserID,
		CreatedAt:    now,
		Fingerprint:  secrets.FingerprintSHA256(req.Secret),
	}
	// The row must land in the team it is CREATED FOR, not in the caller's
	// active one (#997) — see teamPathTenantCtx.
	if err := s.genericSecrets.Create(teamTenantCtx(r.Context(), teamID), rec); err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	s.auditTenant(r, teamID, "secret.created", "secret", secretID, map[string]any{"name": name, "user_scoped": userID != ""})
	writeJSON(w, toGenericSecretView(rec, s.credentialDescriptorsFor(r.Context(), id, teamID)))
}

func (s *Server) handleUpdateGenericSecret(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	secretID := r.PathValue("secret_id")
	ctx := teamPathTenantCtx(r)
	rec, err := s.genericSecrets.Get(ctx, secretID)
	if err != nil {
		if errors.Is(err, secrets.ErrGenericSecretNotFound) {
			httpError(w, http.StatusNotFound, "secret not found")
			return
		}
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	if !s.canMutateGenericSecret(r.Context(), id, rec) {
		httpError(w, http.StatusForbidden, "cannot mutate this secret")
		return
	}
	nameBefore := rec.Name
	var req updateGenericSecretReq
	if !decodeJSON(w, r, &req) {
		return
	}
	// A managed forge secret keeps its name and value: restating the name it
	// holds is no rename, and an empty secret writes nothing.
	rename := req.Name != nil && strings.TrimSpace(*req.Name) != rec.Name
	rewrite := req.Secret != nil && *req.Secret != ""
	if rename || rewrite {
		if err := s.refuseManagedSecretGesture(ctx, rec, "renamed nor rewritten"); err != nil {
			httpError(w, managedSecretGestureStatus(err), "%s", err.Error())
			return
		}
	}
	derived := false
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if !validGenericSecretName(name) {
			httpError(w, http.StatusBadRequest, "invalid secret name")
			return
		}
		// A team secret's name is the workflow secret name every lane of
		// the team resolves it under when no pin or binding answers first
		// (the team tier of secrets.ResolveGenericWithBindings): renaming
		// one onto forge_token makes every webhook lane present it. That
		// re-aims a stored credential as a binding does, so the rename asks
		// the derivation chokepoint the same question (auth.MintTeamToken):
		// a personal access token renames no team secret (403), the access
		// token of a revoked session neither (401). A personal secret
		// reaches no team lane — bindings refuse it, and the unattended
		// lanes resolve with no user — and its rename stays open.
		if name != rec.Name && rec.ScopeUserID == "" {
			if _, err := s.checkDerivation(r.Context(), id, auth.MintTeamToken); err != nil {
				s.derivationError(w, r, err)
				return
			}
			derived = true
		}
		rec.Name = name
	}
	if rewrite && rec.ScopeUserID == "" && !derived {
		if !s.forgeSecretRotationAdmitted(w, r, id, rec) {
			return
		}
	}
	if rewrite {
		sealed, err := secrets.SealGenericSecret(s.sealer, rec.ID, []byte(*req.Secret))
		if err != nil {
			httpError(w, http.StatusInternalServerError, "seal: %v", err)
			return
		}
		rec.SealedSecret = sealed
		rec.Last4 = secrets.Last4(*req.Secret)
		rec.Fingerprint = secrets.FingerprintSHA256(*req.Secret)
		rec.ForgeTokenProof = nil
	}
	if err := s.genericSecrets.Update(ctx, rec); err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	// The name is what a lane resolves the secret by (forge_token is the
	// tier-3 pin): a rename re-aims the secret, so the line keeps the old one.
	updateMeta := map[string]any{"name": rec.Name, "rotated": req.Secret != nil && *req.Secret != ""}
	if rec.Name != nameBefore {
		updateMeta["name_before"] = nameBefore
	}
	s.auditTenant(r, rec.ScopeTeamID, "secret.updated", "secret", rec.ID, updateMeta)
	writeJSON(w, toGenericSecretView(rec, s.credentialDescriptorsFor(r.Context(), id, rec.ScopeTeamID)))
}

func (s *Server) handleDeleteGenericSecret(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	secretID := r.PathValue("secret_id")
	ctx := teamPathTenantCtx(r)
	rec, err := s.genericSecrets.Get(ctx, secretID)
	if err != nil {
		if errors.Is(err, secrets.ErrGenericSecretNotFound) {
			// Not a 204, as on the api-key twin (handleDeleteApiKeyIn): a
			// revoke that found nothing — a row gone, or one the tenant
			// filter hid — is no success (#1687). A row gone is also the
			// shape of a delete whose sweep half failed on an earlier
			// attempt: the retry must finish that sweep —
			// retryCredentialPinSweep — before the 404 answers, never
			// answer 404 over pins that may still stand.
			tenantID := pinSweepTenant(ctx)
			healed, healErr := s.retryCredentialPinSweep(r, tenantID, secretID)
			if healErr != nil {
				httpError(w, http.StatusInternalServerError, "secret %s is deleted, but clearing the pins that name it still fails: %v — a surviving pin keeps its workflow secret unfilled until it is cleared", secretID, healErr)
				return
			}
			if len(healed) > 0 {
				s.auditTenant(r, tenantID, "secret.deleted", "secret", secretID, map[string]any{"pins_cleared": healed})
			}
			httpError(w, http.StatusNotFound, "secret not found")
			return
		}
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	if !s.canMutateGenericSecret(r.Context(), id, rec) {
		httpError(w, http.StatusForbidden, "cannot delete this secret")
		return
	}
	// A team secret is a candidate of every tier a lane resolves: the pin
	// or binding naming it, and the team tier under its own name. Deleting
	// it makes each of those lanes fall through to the next candidate
	// (secrets.ResolveGenericWithBindingsReport, and the pin sweep below
	// clears the pins that named it) — a re-aim of what the lane presents,
	// as a rename is. So the delete asks the derivation chokepoint the same
	// question (auth.MintTeamToken): a personal access token deletes no team
	// secret (403), the access token of a revoked session neither (401). A
	// personal secret reaches no team lane, and its delete stays open.
	if rec.ScopeUserID == "" {
		if _, err := s.checkDerivation(r.Context(), id, auth.MintTeamToken); err != nil {
			s.derivationError(w, r, err)
			return
		}
	}
	if err := s.refuseManagedSecretGesture(ctx, rec, "deleted"); err != nil {
		httpError(w, managedSecretGestureStatus(err), "%s", err.Error())
		return
	}
	if err := s.genericSecrets.Delete(ctx, rec.ID); err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	// The chokepoint's half of the pin guards (see handleDeleteApiKeyIn):
	// a secret_overrides pin naming this record would outlive it and leave
	// the workflow secret unfilled in silence — on every fire, forever, on
	// a cron subscription. The sweep outlives the request (pinGuardCtx).
	sweepCtx, sweepCancel := pinGuardCtx(r)
	defer sweepCancel()
	swept, sweepErr := s.sweepCredentialPins(sweepCtx, pinSweepTenant(ctx), rec.ID)
	meta := map[string]any{"name": rec.Name}
	if len(swept) > 0 {
		meta["pins_cleared"] = swept
	}
	s.auditTenant(r, rec.ScopeTeamID, "secret.deleted", "secret", rec.ID, meta)
	if sweepErr != nil {
		httpError(w, http.StatusInternalServerError, "secret %s deleted, but clearing the pins that name it failed: %v — a surviving pin keeps its workflow secret unfilled until it is cleared", rec.ID, sweepErr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) canMutateGenericSecret(ctx context.Context, id auth.Identity, rec secrets.GenericSecret) bool {
	return s.canMutateScopedRecord(ctx, id, rec.ScopeUserID, rec.ScopeTeamID)
}

// canMutateScopedRecord authorizes a mutation on a user/team-scoped record:
// super-admins always may; a user-scoped record requires ownership; a
// team-scoped record takes the same right as CREATING one there. Shared by
// canMutateApiKey and canMutateGenericSecret.
func (s *Server) canMutateScopedRecord(ctx context.Context, id auth.Identity, scopeUserID, scopeTeamID string) bool {
	if id.IsSuperAdmin {
		return true
	}
	// A user-scoped record is personal: it is its owner's, and no one
	// administers it on their behalf.
	if scopeUserID != "" {
		return scopeUserID == id.UserID
	}
	// An ORG-tier record is scoped to a reserved literal, not a team id, so
	// a membership read can only ever miss — and a miss reads as
	// "forbidden", which would leave the org's own shared credentials
	// mutable by super-admins alone. Its owner is the ORG's admins.
	if orgID, ok := secrets.OrgIDFromTierScope(scopeTeamID); ok {
		return s.canManageOrg(ctx, id, orgID)
	}
	// canManageTeam, not a membership read: the create routes for both of
	// these records gate on it, and revoking a credential cannot take a
	// NARROWER right than installing one — an org admin who could plant a
	// key in a team of their org but not pull it back would be left with a
	// live credential and no way to revoke it.
	return s.canManageTeam(ctx, id, scopeTeamID)
}

func validGenericSecretName(name string) bool {
	return secrets.ValidGenericSecretName(name)
}

// forgeSecretNameAdmitted asks the derivation chokepoint whether the
// request's credential may create a team secret under name, when name is one
// a lane presents to a forge (forgeSecretNames). The team tier answers a
// workflow secret name no pin or binding answers first
// (secrets.ResolveGenericWithBindingsReport), so a team secret created under
// forge_token is what every such lane presents from then on — the re-aim a
// rename onto that name is, asked the same question (auth.MintTeamToken): a
// personal access token creates none (403), the access token of a revoked
// session neither (401). Any other name stays open. Reports whether the
// write may proceed, having answered the refusal when it may not.
func (s *Server) forgeSecretNameAdmitted(w http.ResponseWriter, r *http.Request, id auth.Identity, teamID, name string) bool {
	names, err := s.forgeSecretNames(r.Context(), teamID)
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, "read the forge secret names the team's bots declare, to judge the name %q: %v", name, err)
		return false
	}
	if !names[name] {
		return true
	}
	if _, err := s.checkDerivation(r.Context(), id, auth.MintTeamToken); err != nil {
		s.derivationError(w, r, err)
		return false
	}
	return true
}

// forgeSecretNames answers the workflow secret names a lane of teamID
// presents to a forge: the names a run reads its forge token by
// (secrets.ForgeTokenSecretNames) and the forge.secret every bot the team's
// launches resolve declares (bundle.ForgeRequirements.SecretName) — the
// team's own rows over the platform and baked catalog, the tier that serves
// those launches (effectiveEntriesForTeam).
func (s *Server) forgeSecretNames(ctx context.Context, teamID string) (map[string]bool, error) {
	names := make(map[string]bool, len(secrets.ForgeTokenSecretNames)+1)
	for _, n := range secrets.ForgeTokenSecretNames {
		names[n] = true
	}
	names[bundle.DefaultForgeSecretName] = true
	entries, err := s.effectiveEntriesForTeam(ctx, teamID)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Forge != nil {
			names[e.Forge.SecretName()] = true
		}
	}
	return names, nil
}

// forgeSecretRotationAdmitted asks the derivation chokepoint whether the
// request's credential may rotate the value of team secret rec, when rec is
// one a lane presents to a forge (teamSecretPresentedToForge): the new value
// is the token every such lane authenticates its clone, pushes and comments
// with from then on — a swap of the stored credential the lane spends, which
// outlives the credential writing it as a binding does, so it asks the same
// question (auth.MintTeamToken): a personal access token rotates no forge
// secret (403), the access token of a revoked session neither (401). Every
// other rotation stays open. Reports whether the write may proceed, having
// answered the refusal when it may not.
func (s *Server) forgeSecretRotationAdmitted(w http.ResponseWriter, r *http.Request, id auth.Identity, rec secrets.GenericSecret) bool {
	presented, err := s.teamSecretPresentedToForge(r.Context(), rec)
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, "judge whether secret %s is presented to a forge before rotating it: %v", rec.ID, err)
		return false
	}
	if !presented {
		return true
	}
	if _, err := s.checkDerivation(r.Context(), id, auth.MintTeamToken); err != nil {
		s.derivationError(w, r, err)
		return false
	}
	return true
}

// teamSecretPresentedToForge reports whether a lane of rec's team presents
// rec to a forge: its own name is a forge secret name (forgeSecretNames — the
// team tier serves it under that name), or a bot binding, a webhook's secret
// pin or a trigger subscription's secret pin names rec under one (the tiers
// that outrank the team's own, secrets.ResolveGenericWithBindingsReport). A
// store that cannot be read is an error: the caller refuses rather than
// guess.
func (s *Server) teamSecretPresentedToForge(ctx context.Context, rec secrets.GenericSecret) (bool, error) {
	teamID := rec.ScopeTeamID
	names, err := s.forgeSecretNames(ctx, teamID)
	if err != nil {
		return false, fmt.Errorf("read the forge secret names the team's bots declare: %w", err)
	}
	if names[rec.Name] {
		return true, nil
	}
	pinsUnderForgeName := func(pins map[string]string) bool {
		for name, secretID := range pins {
			if secretID == rec.ID && names[name] {
				return true
			}
		}
		return false
	}
	tenantCtx := store.WithTenant(ctx, teamID)
	if s.botBindings != nil {
		bindings, err := s.botBindings.ListByTenant(tenantCtx, teamID)
		if err != nil {
			return false, fmt.Errorf("list the bot bindings of team %s: %w", teamID, err)
		}
		for _, b := range bindings {
			if b.SecretID == rec.ID && names[b.SecretNameForWorkflow] {
				return true, nil
			}
		}
	}
	if s.webhookConfigs != nil {
		cfgs, err := s.webhookConfigs.ListByTenant(tenantCtx, teamID)
		if err != nil {
			return false, fmt.Errorf("list the webhooks of team %s: %w", teamID, err)
		}
		for _, c := range cfgs {
			if pinsUnderForgeName(c.SecretOverrides) {
				return true, nil
			}
		}
	}
	if subs := s.cfg.TriggerStore; subs != nil {
		rows, err := subs.ListByTenant(tenantCtx, teamID)
		if err != nil {
			return false, fmt.Errorf("list the trigger subscriptions of team %s: %w", teamID, err)
		}
		for _, sub := range rows {
			if pinsUnderForgeName(sub.SecretOverrides) {
				return true, nil
			}
		}
	}
	return false, nil
}
