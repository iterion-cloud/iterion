package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// registerOAuthForfaitRoutes wires the per-user OAuth subscription
// management endpoints. The team-scoped (org) mirror lives in
// oauth_team_routes.go; both delegate to the *ForOwner helpers below so
// the personal and org flows can never diverge.
func (s *Server) registerOAuthForfaitRoutes() {
	s.mux.Handle("GET /api/me/oauth/connections", s.requireAuth(http.HandlerFunc(s.handleListOAuthConnections)))
	// Browser OAuth (authorization-code + PKCE), the cloud-viable way to
	// connect without `claude login` or pasting a credentials.json file.
	s.mux.Handle("POST /api/me/oauth/{kind}/authorize/start", s.requireAuth(http.HandlerFunc(s.handleStartOAuthAuthorize)))
	s.mux.Handle("POST /api/me/oauth/{kind}/authorize/complete", s.requireAuth(http.HandlerFunc(s.handleCompleteOAuthAuthorize)))
	// Raw blob paste — kept as a fallback (power users / Codex).
	s.mux.Handle("POST /api/me/oauth/{kind}/credentials", s.requireAuth(http.HandlerFunc(s.handleUploadOAuthCredentials)))
	s.mux.Handle("POST /api/me/oauth/{kind}/refresh", s.requireAuth(http.HandlerFunc(s.handleRefreshOAuth)))
	s.mux.Handle("PATCH /api/me/oauth/{kind}", s.requireAuth(http.HandlerFunc(s.handleRenameOAuth)))
	s.mux.Handle("DELETE /api/me/oauth/{kind}", s.requireAuth(http.HandlerFunc(s.handleDeleteOAuth)))
}

// oauthConnectionView is the safe-to-display projection of an
// OAuthRecord. Plaintext / sealed payload never leave the server.
type oauthConnectionView struct {
	Kind string `json:"kind"`
	// Rank is which link of the owner's chain for this kind this is: 0 the
	// primary, 1 and up the fallbacks tried in order. Not omitempty — a
	// listing where the primary alone has no rank would be read as a
	// different KIND of entry, and this value is exactly what every write
	// takes as `?rank=`, so withholding it makes a chain unmanageable
	// through the API that reports it.
	Rank int `json:"rank"`
	// AccountLabel is the operator's name for the account behind this
	// credential ("jothedev"). Empty on records connected before labels
	// existed — rename them with PATCH.
	AccountLabel     string  `json:"account_label,omitempty"`
	AccountEmail     string  `json:"account_email,omitempty"`
	AccountCheckedAt *string `json:"account_checked_at,omitempty"`
	AccountError     string  `json:"account_error,omitempty"`
	AccountVerified  bool    `json:"account_verified"`
	SameAccountRanks []int   `json:"same_account_ranks,omitempty"`
	// Fingerprint is the credential's stable id, and the SAME value the
	// runtime prints when it picks a credential
	// ("oauth-forfait(org) used … fp=700acc7b…"). Exposing it is what
	// lets an operator answer "whose subscription served that run?"
	// from the API instead of grepping server logs. A hash, never the
	// token — still a descriptor that confirms the account, so it is served
	// to the admins of the connection's scope and to its owner only
	// (credentialDescriptorsFor).
	Fingerprint          string   `json:"fingerprint,omitempty"`
	Scopes               []string `json:"scopes,omitempty"`
	AccessTokenExpiresAt *string  `json:"access_token_expires_at,omitempty"`
	LastRefreshedAt      *string  `json:"last_refreshed_at,omitempty"`
	// Refreshable is false when the sealed payload has no refresh token:
	// the token will expire and only a manual re-connect renews it.
	Refreshable bool   `json:"refreshable"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// toOAuthView projects r for a caller whose descriptor verdict is d: the
// Fingerprint and the account's email are served only where d makes them
// visible.
func toOAuthView(r secrets.OAuthRecord, d credentialDescriptors) oauthConnectionView {
	if !secrets.IsAccountFingerprint(r.Fingerprint) {
		// Older binaries replace known token fields but cannot clear profile
		// metadata introduced during a rolling upgrade.
		if r.AccountLabel == r.AccountEmail {
			r.AccountLabel = ""
		}
		r.AccountEmail, r.AccountCheckedAt = "", nil
	}
	v := oauthConnectionView{
		Kind:                 string(r.Kind),
		Rank:                 r.Rank,
		AccountLabel:         r.AccountLabel,
		AccountEmail:         r.AccountEmail,
		AccountCheckedAt:     optRFC3339(r.AccountCheckedAt),
		AccountError:         r.AccountError,
		AccountVerified:      secrets.IsAccountFingerprint(r.Fingerprint),
		Fingerprint:          r.Fingerprint,
		Scopes:               r.Scopes,
		CreatedAt:            r.CreatedAt.Format(time.RFC3339),
		UpdatedAt:            r.UpdatedAt.Format(time.RFC3339),
		AccessTokenExpiresAt: optRFC3339(r.AccessTokenExpiresAt),
		LastRefreshedAt:      optRFC3339(r.LastRefreshedAt),
		Refreshable:          !r.NotRefreshable,
	}
	d.apply(r.UserID, nil, &v.Fingerprint)
	// The provider-verified email names the account as surely as its
	// fingerprint does: served on the same verdict, and so is a label that
	// merely repeats it. same_account_ranks stays — it says which ranks of
	// this one chain share an account, never which account.
	if !d.visible(r.UserID) {
		if v.AccountLabel != "" && strings.EqualFold(v.AccountLabel, r.AccountEmail) {
			v.AccountLabel = ""
		}
		v.AccountEmail = ""
	}
	return v
}

// oauthDescriptors is the descriptor verdict of the request's caller over
// the records of ownerKey.
func (s *Server) oauthDescriptors(r *http.Request, ownerKey string) credentialDescriptors {
	id, _ := auth.FromContext(r.Context())
	return s.credentialDescriptorsFor(r.Context(), id, oauthDescriptorScope(ownerKey))
}

// ---- per-user (/me) HTTP handlers ----

func (s *Server) handleListOAuthConnections(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.listOAuthForOwner(w, r, id.UserID)
}

func (s *Server) handleStartOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.startOAuthForOwner(w, r, id.UserID, secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleCompleteOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.completeOAuthForOwner(w, r, id.UserID, secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleUploadOAuthCredentials(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.uploadOAuthForOwner(w, r, id.UserID, secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleRefreshOAuth(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.refreshOAuthForOwner(w, r, id.UserID, secrets.OAuthKind(r.PathValue("kind")))
}

// handleRenameOAuth names the account behind the caller's own forfait.
func (s *Server) handleRenameOAuth(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.renameOAuthForOwner(w, r, id.UserID, secrets.OAuthKind(r.PathValue("kind")))
}

func (s *Server) handleDeleteOAuth(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	s.deleteOAuthForOwner(w, r, id.UserID, secrets.OAuthKind(r.PathValue("kind")))
}

// oauthRankParam reads the `rank` query parameter: which link of the owner's
// credential chain for this kind the request addresses. Absent means 0, the
// primary — so every caller written before chains existed keeps its meaning.
func oauthRankParam(r *http.Request) (int, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["rank"]) > 1 {
		return 0, errors.New("invalid or duplicate rank")
	}
	raw := strings.TrimSpace(query.Get("rank"))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("rank must be a non-negative integer, got %q", raw)
	}
	return n, nil
}

// resolveOAuthRecord returns the record at `rank` in this owner's chain for
// `kind`. It exists because the four write paths address a record by id now:
// (owner, kind) stopped being unique the day a chain became possible, and a
// handler that still keyed on it would land on the primary whatever rank the
// operator asked for — renaming, refreshing or deleting the wrong credential
// while reporting success.
func (s *Server) resolveOAuthRecord(ctx context.Context, ownerKey string, kind secrets.OAuthKind, rank int) (secrets.OAuthRecord, error) {
	if rank == 0 {
		return s.oauthStore.Get(ctx, ownerKey, kind)
	}
	recs, err := s.oauthStore.ListByUser(ctx, ownerKey)
	if err != nil {
		return secrets.OAuthRecord{}, err
	}
	for _, rec := range recs {
		if rec.Kind == kind && rec.Rank == rank {
			return rec, nil
		}
	}
	return secrets.OAuthRecord{}, secrets.ErrOAuthNotFound
}

// ---- owner-keyed helpers (shared by /me and /teams) ----
//
// ownerKey is the OAuthStore "user_id" partition: the authenticated
// user's id for the personal scope, secrets.OrgOwnerKey(teamID) for the
// org scope, or secrets.PlatformOwnerKey for the platform scope.
// Everything below is owner-agnostic.

// auditOAuthByOwner records an oauth-forfait mutation in the log the owner
// key belongs to — and ONLY on the store-write success path, so a rejected
// connect/delete never forges a "connected"/"deleted" event (the log used
// to check on admins must not lie). Placed inside the shared helpers,
// after the write, so team AND platform surfaces audit identically:
// keeping the audit at each caller meant it fired even on a 400/404/500
// return from the helper. verb is "connected", "deleted" or "refused".
//
// A personal (/me) owner key is audited for a REFUSAL only, on the
// caller's active team — pkg/audit has no user scope, and the sibling
// personal credential door already writes there (/api/me/api-keys
// refuses through refuseApiKey -> auditApiKey(r, id.TeamID, "refused")).
// A refusal is an operational signal an org admin needs: a personal
// forfait can be pledged to the org's credential pool, and a refused
// rotation of it stops funding runs the org depends on. The row names
// the field and the reason class, never the material — and a successful
// personal connect stays the user's own business, unaudited. With no
// active team there is no tenant to key the row on (a tenant-less row is
// readable by nobody), so the Warn at the refusal site is the trace.
func (s *Server) auditOAuthByOwner(r *http.Request, ownerKey, verb string, kind secrets.OAuthKind, meta map[string]any) {
	switch {
	case ownerKey == secrets.PlatformOwnerKey:
		s.auditPlatform(r, "", "platform.llm_oauth."+verb, "platform_llm_oauth", string(kind), meta)
	case secrets.IsOrgTierScope(ownerKey):
		// The ORG's own shared forfait. Without this case it matched none of
		// the branches: a successful mutation produced NO event at all, and a
		// refusal fell through to the personal one and was keyed on the
		// actor's active team — an org credential filed as somebody's own.
		// (No collision with OrgOwnerPrefix below: that is "org:", this is
		// "orgtier:".) The api-key twin routes the same way in auditApiKey.
		orgID, _ := secrets.OrgIDFromTierScope(ownerKey)
		s.auditOrg(r, orgID, "org.llm_oauth."+verb, "org_llm_oauth", string(kind), meta)
	case strings.HasPrefix(ownerKey, secrets.OrgOwnerPrefix):
		s.auditTenant(r, strings.TrimPrefix(ownerKey, secrets.OrgOwnerPrefix), "oauth.org."+verb, "oauth_forfait", string(kind), meta)
	case verb == "refused":
		id, _ := auth.FromContext(r.Context())
		if id.TeamID == "" {
			return
		}
		s.auditTenant(r, id.TeamID, "oauth.personal.refused", "oauth_forfait", string(kind), meta)
	}
}

type oauthConnectionsView struct {
	Connections []oauthConnectionView `json:"connections"`
}

func (s *Server) listOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string) {
	records, err := s.oauthStore.ListByUser(r.Context(), ownerKey)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	d := s.oauthDescriptors(r, ownerKey)
	views := make([]oauthConnectionView, 0, len(records))
	for _, rec := range records {
		view := toOAuthView(rec, d)
		if view.AccountVerified {
			for _, other := range records {
				if other.Kind == rec.Kind && other.Rank != rec.Rank && other.Fingerprint == rec.Fingerprint {
					view.SameAccountRanks = append(view.SameAccountRanks, other.Rank)
				}
			}
		}
		views = append(views, view)
	}
	writeJSON(w, oauthConnectionsView{Connections: views})
}

// startOAuthForOwner kicks off the browser OAuth flow: it mints PKCE +
// state, stashes them server-side, and returns the claude.ai authorize
// URL for the studio to open. Only claude_code supports the browser flow
// today (Codex keeps the paste fallback).
func (s *Server) startOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind) {
	if !kind.Valid() {
		httpError(w, http.StatusBadRequest, "unknown oauth kind")
		return
	}
	if kind != secrets.OAuthKindClaudeCode {
		httpError(w, http.StatusBadRequest, "browser oauth is only supported for claude_code; use the credentials paste for %s", kind)
		return
	}
	if s.oauthPending == nil {
		httpError(w, http.StatusServiceUnavailable, "browser oauth not configured")
		return
	}
	clientID := s.cfg.AnthropicOAuthClientID
	if clientID == "" {
		httpError(w, http.StatusServiceUnavailable, "anthropic oauth client id not configured")
		return
	}
	rank, err := oauthRankParam(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid rank")
		return
	}
	slot := oauthSlot{ownerKey, kind, rank}
	starter, ok := s.oauthAdmit(w, r, slot, "oauth-start", nil)
	if !ok {
		return
	}
	verifier, challenge, err := secrets.NewPKCE()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "pkce: %v", err)
		return
	}
	state, err := secrets.NewOAuthState()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "state: %v", err)
		return
	}
	sealedVerifier, err := secrets.SealOAuthVerifier(s.sealer, ownerKey, kind, verifier)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "seal verifier: %v", err)
		return
	}
	state = oauthStartPrefix + state
	redirectURI := secrets.AnthropicRedirectURI()
	now := time.Now().UTC().Truncate(time.Millisecond)
	pending := secrets.OAuthPending{
		OwnerKey:       ownerKey,
		Kind:           kind,
		SealedVerifier: sealedVerifier,
		State:          state,
		RedirectURI:    redirectURI,
		CreatedAt:      now,
		ExpiresAt:      now.Add(secrets.DefaultOAuthPendingTTL),
	}
	replay, err := s.oauthMutation(r.Context(), starter, nil, func(tx secrets.OAuthWrite) error {
		if err := s.bindOAuthStart(tx.Context(), slot, starter, &pending); err != nil {
			return err
		}
		return tx.Put(pending)
	})
	if !s.oauthCommitted(w, r, starter, replay, err) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}{
		AuthorizeURL: secrets.AnthropicAuthorizeURL(clientID, redirectURI, challenge, state),
		State:        state,
	})
}

// completeOAuthForOwner finishes the browser flow: it consumes the
// pending PKCE state, exchanges the pasted code for tokens, builds the
// credentials.json blob, and seals it into the OAuthRecord — the exact
// same stored shape the paste path produces.
func (s *Server) completeOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind) {
	if !kind.Valid() || kind != secrets.OAuthKindClaudeCode {
		httpError(w, http.StatusBadRequest, "browser oauth is only supported for claude_code")
		return
	}
	if s.oauthPending == nil {
		httpError(w, http.StatusServiceUnavailable, "browser oauth not configured")
		return
	}
	code, pasteState, ok := oauthCompletion(r.Body)
	if !ok {
		httpError(w, http.StatusBadRequest, "invalid authorization code or conflicting state")
		return
	}
	// Validate the name BEFORE consuming the pending authorization: a
	// refused label must not cost the operator a restarted connect.
	accountLabel, err := normalizeOAuthAccountLabel(r.URL.Query().Get("account_label"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	// Which link of the chain this upload occupies. Absent = 0 = the
	// primary, so connecting a first credential is unchanged; a fallback is
	// an explicit `?rank=1`, never something an operator lands on by
	// accident.
	rank, err := oauthRankParam(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	slot := oauthSlot{ownerKey, kind, rank}
	inputs := oauthInputs(kind, rank, accountLabel, credentialServerBuilt)
	presenter, ok := s.oauthAdmit(w, r, slot, "oauth-connect", inputs)
	if !ok {
		return
	}
	ctx := r.Context()
	pending, err := s.oauthPending.Inspect(ctx, ownerKey, kind)
	if err != nil {
		s.oauthCommitted(w, r, presenter, false, err)
		return
	}
	if pasteState != "" && pasteState != pending.State {
		httpError(w, http.StatusBadRequest, "state mismatch")
		return
	}
	start, err := s.openOAuthStart(ctx, slot, pending, presenter)
	if err != nil {
		s.oauthCommitted(w, r, presenter, false, err)
		return
	}
	verifier, err := secrets.OpenOAuthVerifier(s.sealer, ownerKey, kind, pending.SealedVerifier)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid pending authorization")
		return
	}
	// The request id belongs to publication. The one-time claim must be
	// acknowledged separately before any provider I/O.
	claim, err := auth.OAuthRedemptionID(ctx)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	taker := start.Actor.Clone()
	taker.Action.Operation = "oauth-redeem"
	replay, err := s.oauthMutation(claim, taker, inputs, func(tx secrets.OAuthWrite) error {
		if err := s.checkOAuthStart(tx.Context(), pending, start); err != nil {
			return err
		}
		return tx.TakeIf(pending)
	})
	if replay && err == nil {
		err = secrets.ErrOAuthPendingNotFound
	}
	if !s.oauthCommitted(w, r, taker, false, err) {
		return
	}
	if err = s.checkOAuthStart(ctx, pending, start); err != nil {
		s.oauthCommitted(w, r, taker, false, err)
		return
	}
	res, err := secrets.ExchangeAnthropicCode(r.Context(), s.httpClient, s.cfg.AnthropicOAuthClientID, code, verifier, pending.RedirectURI, pending.State)
	if err != nil {
		httpError(w, http.StatusBadGateway, "authorization exchange failed. Restart the connect")
		return
	}
	blob, err := secrets.BuildAnthropicCredentials(res)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "build credentials: %v", err)
		return
	}
	rec, err := s.sealOAuthRecord(r.Context(), ownerKey, kind, blob, accountLabel, credentialServerBuilt, rank)
	if err != nil {
		if s.refuseOAuthCredential(w, r, ownerKey, kind, "browser", err) {
			return
		}
		httpError(w, http.StatusInternalServerError, "%s", err.Error())
		return
	}
	rec.ID = start.Revision.ID
	replay, err = s.oauthMutation(ctx, start.Actor, inputs, func(tx secrets.OAuthWrite) error {
		if err := s.checkOAuthStart(tx.Context(), pending, start); err != nil {
			return err
		}
		if err := tx.FinishIf(pending); err != nil {
			if errors.Is(err, secrets.ErrOAuthPendingNotFound) {
				return errOAuthTargetChanged
			}
			return err
		}
		return tx.Upsert(rec)
	})
	if !s.oauthCommitted(w, r, start.Actor, replay, err) {
		return
	}
	s.refreshExpiredCredential(rec)
	s.auditOAuthByOwner(r, ownerKey, "connected", kind, map[string]any{"flow": "browser", "account_label": rec.AccountLabel, "fingerprint": rec.Fingerprint})
	writeJSON(w, toOAuthView(rec, s.oauthDescriptors(r, ownerKey)))
}

// uploadOAuthForOwner ingests a raw credentials.json / auth.json blob
// (the fallback to the browser flow).
func (s *Server) uploadOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind) {
	if !kind.Valid() {
		httpError(w, http.StatusBadRequest, "unknown oauth kind")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		httpError(w, http.StatusBadRequest, "read body: %v", err)
		return
	}
	if len(body) == 0 {
		httpError(w, http.StatusBadRequest, "empty body — paste the credentials.json / auth.json content")
		return
	}
	accountLabel, err := normalizeOAuthAccountLabel(r.URL.Query().Get("account_label"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	rank, err := oauthRankParam(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	slot := oauthSlot{ownerKey, kind, rank}
	inputs := oauthInputs(kind, rank, accountLabel, credentialPasted)
	starter, ok := s.oauthAdmit(w, r, slot, "oauth-connect", inputs)
	if !ok {
		return
	}
	revision, err := s.oauthRevision(r.Context(), slot)
	if err != nil {
		s.oauthCommitted(w, r, starter, false, err)
		return
	}
	rec, err := s.sealOAuthRecord(r.Context(), ownerKey, kind, body, accountLabel, credentialPasted, rank)
	if err != nil {
		if s.refuseOAuthCredential(w, r, ownerKey, kind, "paste", err) {
			return
		}
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	rec.ID = revision.ID
	replay, err := s.oauthMutation(r.Context(), starter, inputs, func(tx secrets.OAuthWrite) error {
		if err := s.checkOAuthRevision(tx.Context(), slot, revision); err != nil {
			return err
		}
		return tx.Upsert(rec)
	})
	if !s.oauthCommitted(w, r, starter, replay, err) {
		return
	}
	s.refreshExpiredCredential(rec)
	s.auditOAuthByOwner(r, ownerKey, "connected", kind, map[string]any{"flow": "paste", "account_label": rec.AccountLabel, "fingerprint": rec.Fingerprint})
	writeJSON(w, toOAuthView(rec, s.oauthDescriptors(r, ownerKey)))
}

// maxOAuthAccountLabel bounds the account name. It is a display string —
// a handle a human recalls ("jothedev", "SocialGouv Revi") — and the
// connect paths take it as a query parameter, where nothing but the
// server's header limit would otherwise bound it.
const maxOAuthAccountLabel = 120

// normalizeOAuthAccountLabel is the one place a label is accepted from a
// caller (both connect paths and the rename), so the bound holds everywhere.
func normalizeOAuthAccountLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if n := utf8.RuneCountInString(label); n > maxOAuthAccountLabel {
		return "", fmt.Errorf("account_label is %d characters, max %d", n, maxOAuthAccountLabel)
	}
	return label, nil
}

// credentialOrigin says who built the blob sealOAuthRecord is gating: a
// human paste, or the server itself out of a token exchange. The
// presence rules differ — a pasted claude_code record must carry what
// the CLI needs to consider itself logged in (expiresAt, scopes), while
// the exchange legitimately omits an expiry or a scope (the refresh
// tests model scope-less responses) and the server-built blob only gets
// the token-shape check.
type credentialOrigin int

const (
	credentialPasted credentialOrigin = iota
	credentialServerBuilt
)

// pastedBlobParseError gives a blob that is not even JSON the same typed
// refusal a bad FIELD gets, so the paste path's Warn + audit cover the
// shape #627 was filed on: a terminal transcript pasted whole, which
// ParseAnthropicView/ParseCodexView reject as a plain parse error and the
// refusal branch therefore let through with no trace at all. A
// server-built blob keeps the raw error — nobody pasted it, and the token
// exchange's own failure is the interesting one.
func pastedBlobParseError(file string, origin credentialOrigin, err error) error {
	var se *secrets.ShapeError
	if origin != credentialPasted || errors.As(err, &se) {
		return err
	}
	return &secrets.ShapeError{
		Field:  file,
		Reason: fmt.Sprintf("is not a JSON object (%v) — paste the file itself, not a terminal transcript or a fragment of it", err),
	}
}

// refuseOAuthCredential is the refusal branch both connect paths share:
// a typed shape refusal answers 400 with the reason, and leaves a trace —
// a Warn and an audit event naming the field and the reason, never the
// value — so a paste that would have burned a fleet of runs on 401s is
// findable after the fact. Reports whether it handled the error.
func (s *Server) refuseOAuthCredential(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind, flow string, err error) bool {
	var se *secrets.ShapeError
	if !errors.As(err, &se) {
		return false
	}
	s.logger.Warn("oauth: owner=%s kind=%s credential REFUSED at ingestion (flow=%s field=%s): %s", ownerKey, kind, flow, se.Field, se.Reason)
	s.auditOAuthByOwner(r, ownerKey, "refused", kind, map[string]any{"flow": flow, "field": se.Field, "reason": se.Reason})
	httpError(w, http.StatusBadRequest, "%s", err.Error())
	return true
}

// sealOAuthRecord validates a credentials blob, extracts expiry/scope
// metadata and seals it bound to (ownerKey, kind). The caller must commit it.
// Shared by the browser flow and the paste path; accountLabel arrives
// already normalized by the handler. Every refusal of the blob's SHAPE is
// a *secrets.ShapeError; anything else is a parse, seal or store failure.
func (s *Server) sealOAuthRecord(ctx context.Context, ownerKey string, kind secrets.OAuthKind, blob []byte, accountLabel string, origin credentialOrigin, rank int) (secrets.OAuthRecord, error) {
	now := time.Now().UTC()
	rec := secrets.OAuthRecord{
		// The caller preserves an existing connection id. The store
		// derives an id only for a new connection.
		UserID:    ownerKey,
		Kind:      kind,
		Rank:      rank,
		CreatedAt: now,
		UpdatedAt: now,
	}
	// What the fingerprint is taken over. Only the claude_code branch moves
	// it off the blob, and only when it wraps a bare setup token.
	identity := blob
	switch kind {
	case secrets.OAuthKindClaudeCode:
		nb, err := secrets.NormalizeAnthropicBlob(blob, now)
		if err != nil {
			return secrets.OAuthRecord{}, err
		}
		if nb.Wrapped {
			// Said out loud, because the expiry below is iterion's
			// assumption and not something the provider stated.
			s.logger.Info("oauth: owner=%s kind=%s ingested a bare setup token — wrapped as credentials.json, scope %q, assumed validity %s (the token carries no expiry of its own)",
				ownerKey, kind, "user:inference", secrets.SetupTokenAssumedLifetime)
		}
		blob, identity = nb.Payload, nb.Identity
		v, err := secrets.ParseAnthropicView(blob)
		if err != nil {
			return secrets.OAuthRecord{}, pastedBlobParseError("credentials.json", origin, err)
		}
		if v.ClaudeAIOauth.AccessToken == "" {
			return secrets.OAuthRecord{}, &secrets.ShapeError{Field: "claudeAiOauth.accessToken", Reason: "is missing from credentials.json"}
		}
		// Ingestion gate — the runtime backstop is #624's evidence-based skip,
		// this end catches the garbage before it ever reaches a run: an
		// accessToken with a newline/tab/ANSI escape is a transcript, not a
		// bearer token, and every downstream call would die with a legible
		// "Header has invalid value" for hours before the cause was found.
		if err := secrets.ValidateTokenShape("claudeAiOauth.accessToken", v.ClaudeAIOauth.AccessToken); err != nil {
			return secrets.OAuthRecord{}, err
		}
		rec.NotRefreshable = v.ClaudeAIOauth.RefreshToken == ""
		rec.Scopes = v.ClaudeAIOauth.Scopes
		if v.ClaudeAIOauth.ExpiresAt > 0 {
			exp := time.UnixMilli(v.ClaudeAIOauth.ExpiresAt).UTC()
			rec.AccessTokenExpiresAt = &exp
		}
		if origin == credentialPasted {
			// A pasted claude_code record without an expiresAt or scopes is
			// what the CLI reads as "Not logged in" — the credential exists
			// server-side and can never serve a run. Refuse it at paste
			// time, not on a paid fleet of dead-on-arrival runs.
			if rec.AccessTokenExpiresAt == nil {
				return secrets.OAuthRecord{}, &secrets.ShapeError{Field: "claudeAiOauth.expiresAt", Reason: "is missing from credentials.json — a claude_code record without it is read by the CLI as 'Not logged in'; paste the current credentials.json of a logged-in Claude Code (run any `claude` command first so it is fresh)"}
			}
			if len(rec.Scopes) == 0 {
				return secrets.OAuthRecord{}, &secrets.ShapeError{Field: "claudeAiOauth.scopes", Reason: "is missing from credentials.json — a claude_code record without any scope is read by the CLI as 'Not logged in'; paste the current credentials.json of a logged-in Claude Code"}
			}
		}
		// An EXPIRED access token is only dead when nothing can renew it.
		// With a refreshToken the record is exactly what the refresh worker
		// exists for (DueForRefresh lists expired records too, and RunOnce
		// refreshes every refreshable one), so a stale export from a
		// logged-in machine connects and heals on the worker's next pass.
		// Without one, only a fresh paste can help — and `claude login` is
		// the wrong advice for a machine that IS logged in and merely
		// exported a stale file.
		if rec.AccessTokenExpiresAt != nil && !rec.AccessTokenExpiresAt.After(now) {
			if rec.NotRefreshable {
				return secrets.OAuthRecord{}, &secrets.ShapeError{Field: "claudeAiOauth.accessToken", Reason: fmt.Sprintf("already expired at %s and the record carries no refreshToken, so nothing can renew it — paste the current credentials.json of a logged-in Claude Code (it carries a refreshToken), or connect through the browser flow", rec.AccessTokenExpiresAt.Format(time.RFC3339))}
			}
			s.logger.Info("oauth: owner=%s kind=%s accessToken expired at %s but refreshable — accepted; the refresh worker renews it on its next pass", ownerKey, kind, rec.AccessTokenExpiresAt.Format(time.RFC3339))
		}
	case secrets.OAuthKindCodex:
		v, err := secrets.ParseCodexView(blob)
		if err != nil {
			return secrets.OAuthRecord{}, pastedBlobParseError("auth.json", origin, err)
		}
		if v.Tokens.AccessToken == "" {
			return secrets.OAuthRecord{}, &secrets.ShapeError{Field: "tokens.access_token", Reason: "is missing from auth.json"}
		}
		// Same shape gate as claude_code — a whitespace/control char in a
		// bearer token is a paste accident, not a legal credential.
		if err := secrets.ValidateTokenShape("tokens.access_token", v.Tokens.AccessToken); err != nil {
			return secrets.OAuthRecord{}, err
		}
		// Stamp the access token's own `exp` claim in preference to
		// expires_in. The field is what schedules the record: the refresh
		// worker sweeps DueForRefresh, which renews a record whose
		// deadline is within its lead — and, for one whose deadline is
		// unknown, on the very next pass. A stamped record is renewed once
		// per token lifetime instead of once per sweep.
		//
		// expires_in alone left a hole that was far worse while the sweep
		// still required the field to exist — an unstamped record was
		// invisible to the worker for good. Real ~/.codex/auth.json
		// blobs carry access_token/refresh_token/account_id/id_token and
		// last_refresh, and nothing writes expires_in (see
		// delegate.piCodexExpiry), so the branch was never taken in
		// practice. Where it IS present it is also the weaker answer —
		// relative to an exchange that may be days old, which stamps an
		// optimistic future expiry over an already-dead token. The claim
		// is absolute and describes this very token.
		//
		// Measured cost, back when an unstamped record was also an
		// unsweepable one: a platform forfait sat unrefreshed for ten days,
		// surfacing only as a run failing its first LLM call with
		// "authentication token is expired".
		if t := v.AccessTokenExpiry(); !t.IsZero() {
			rec.AccessTokenExpiresAt = &t
		} else if v.Tokens.ExpiresIn > 0 {
			t := time.Now().Add(time.Duration(v.Tokens.ExpiresIn) * time.Second).UTC()
			rec.AccessTokenExpiresAt = &t
		}
		rec.NotRefreshable = v.Tokens.RefreshToken == ""
		// An unstampable record is accepted — it serves runs perfectly well
		// until its token dies — and the sweep does reach it: an unknown
		// deadline reads as due. What that costs depends on whether anything
		// can renew it, so say which, here, where the cause is still visible.
		// Learning it later means reading it off a run's first LLM call
		// failing on an expired token, which names neither the credential nor
		// the reason.
		if rec.AccessTokenExpiresAt == nil {
			if rec.NotRefreshable {
				s.logger.Warn("oauth: owner=%s kind=%s stored WITHOUT an access-token expiry and NO refresh token — the "+
					"token states no deadline (no readable `exp` claim, no expires_in) and nothing can renew it, so "+
					"nothing can ever stamp one either: it needs a manual re-connect, and no one can say when",
					ownerKey, kind)
			} else {
				s.logger.Warn("oauth: owner=%s kind=%s stored WITHOUT an access-token expiry — the token states none "+
					"(no readable `exp` claim, no expires_in), so the refresh worker treats it as due and renews it on "+
					"its next pass, which is when the record learns its own deadline", ownerKey, kind)
			}
		}
		// Now that the deadline is readable, the dead-on-arrival case can be
		// named at last: an expired token with nothing to renew it serves no
		// run, and every one that draws this credential dies on its first
		// LLM call. Said, not refused — the operator keeps the choice
		// (uploading first and logging in after is a legitimate order), and
		// the claude_code path already refuses the same shape only because
		// its own "Not logged in" symptom is unreadable.
		if rec.NotRefreshable && rec.AccessTokenExpiresAt != nil && !rec.AccessTokenExpiresAt.After(now) {
			s.logger.Warn("oauth: owner=%s kind=%s stored with an access token that expired at %s and NO refresh "+
				"token — nothing can renew it, so every run drawing this credential fails its first LLM call; "+
				"re-run `codex login` and upload the fresh ~/.codex/auth.json",
				ownerKey, kind, rec.AccessTokenExpiresAt.Format(time.RFC3339))
		}
	}
	sealed, err := secrets.SealOAuthPayload(s.sealer, ownerKey, kind, blob)
	if err != nil {
		return secrets.OAuthRecord{}, fmt.Errorf("seal: %w", err)
	}
	rec.SealedPayload = sealed
	// A human connecting/pasting credentials is the act that says "this
	// subscription": stamp its audit identity here, once. The refresh
	// worker rewrites tokens for the SAME subscription and preserves it.
	// Derived from the account the payload names where it names one, so
	// connecting ONE subscription twice does not open two meters.
	rec.Fingerprint = secrets.SubscriptionFingerprint(kind, identity)
	s.identifyOAuthAccount(ctx, &rec, blob)
	// The name follows the fingerprint. A re-connect that names no account
	// keeps the previous label ONLY when it provably re-connects the same
	// subscription (codex: same account id; claude_code: the same setup
	// token, or the same credentials.json byte for byte).
	// Any other re-connect may be an account SWAP — the same owner key
	// re-pointed at somebody else's forfait — and inheriting the old name
	// there would answer "whose subscription paid?" with the wrong person.
	// Absent beats wrong: the operator names it (`account_label`) or the
	// listing shows no name.
	rec.AccountLabel = accountLabel
	if rec.AccountLabel == "" {
		// The link being replaced, not the primary: comparing a fallback's
		// fingerprint against rank 0's never matches, so rotating a named
		// fallback would drop its name on every rotation.
		if prev, err := s.resolveOAuthRecord(ctx, ownerKey, kind, rank); err == nil && prev.Fingerprint == rec.Fingerprint && (prev.AccountEmail == "" || prev.AccountLabel != prev.AccountEmail) {
			rec.AccountLabel = prev.AccountLabel
		}
	}
	if rec.AccountLabel == "" {
		rec.AccountLabel = rec.AccountEmail
	}
	return rec, nil
}

func (s *Server) refreshExpiredCredential(rec secrets.OAuthRecord) {
	// An expired credential that CAN be renewed is accepted on the promise
	// that the refresh worker renews it — so make that promise immediate
	// rather than up to a ticker period away. Off the request, bounded,
	// best-effort: the upload has already succeeded either way.
	if !rec.NotRefreshable && rec.AccessTokenExpiresAt != nil && !rec.AccessTokenExpiresAt.After(time.Now()) {
		s.kickOAuthRefresh(rec.UserID, rec.Kind)
	}
}

func (s *Server) refreshOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind) {
	if !kind.Valid() {
		httpError(w, http.StatusBadRequest, "unknown oauth kind")
		return
	}
	// Which link of the chain to renew. A refresh is the write where reading
	// the primary regardless costs the most: the provider RETIRES the refresh
	// token it is handed, so renewing "the fallback" would spend the primary's
	// and leave the fallback to expire anyway.
	rank, rerr := oauthRankParam(r)
	if rerr != nil {
		httpError(w, http.StatusBadRequest, "%s", rerr.Error())
		return
	}
	s.refreshOAuthConnection(w, r, oauthSlot{ownerKey, kind, rank}, func(ctx context.Context, rec *secrets.OAuthRecord) error {
		return secrets.RefreshRecordOnce(ctx, s.sealer, s.credentialUses(), s.httpClient, s.cfg.AnthropicOAuthClientID, s.cfg.CodexOAuthClientID, rec)
	})
}

// refreshClaimRefusal explains a refused claim to the operator who clicked
// Refresh. Two states refuse it and they are NOT the same news:
//
//   - another refresh holds the lease — seconds away, "retry in a moment"
//     is exactly right;
//   - a cool-down left by a refresh that succeeded without a readable
//     deadline — up to an hour, during which "retry in a moment" sends the
//     operator back to a button that answers 409 every time.
//
// The two share one field on the record (the cool-down IS the lease
// instant, with no owner), so only the stored record can tell them apart.
// Best-effort: a read that fails falls back to the generic answer rather
// than turning a 409 into a 500.
func (s *Server) refreshClaimRefusal(ctx context.Context, ownerKey string, kind secrets.OAuthKind, rank int) string {
	const inFlight = "a refresh of this connection is already in flight — retry in a moment"
	cur, err := s.resolveOAuthRecord(ctx, ownerKey, kind, rank)
	if err == nil && cur.RefreshClaimOwner != "" && cur.RefreshNotBefore != nil && cur.RefreshNotBefore.Equal(secrets.ManualRefreshFence()) {
		return "Check the renewal status before retrying. Reconnect if the exchange outcome is unknown."
	}
	if err != nil || cur.RefreshClaimOwner != "" || cur.RefreshNotBefore == nil {
		return inFlight
	}
	if !cur.RefreshNotBefore.After(time.Now()) {
		// The cool-down lapsed between the CAS and this read: whatever holds
		// the record now took it in that gap.
		return inFlight
	}
	return fmt.Sprintf("this connection is in a refresh cool-down until %s — its last refresh succeeded but the "+
		"token it returned states no readable deadline, so the sweep backs off instead of re-running the exchange "+
		"every tick; re-connect the credential to refresh it now",
		cur.RefreshNotBefore.UTC().Format(time.RFC3339))
}

// renameOAuthForOwner sets (or clears) the account label on an existing
// connection. It exists because the label is the only thing that maps a
// credential back to a human account, and every record connected before
// labels existed carries none — so the feature would be inert on exactly
// the credentials an operator most needs to identify today. Renaming
// touches metadata only: the sealed payload, fingerprint and expiry are
// untouched, so a rename can never rotate or invalidate a live key.
func (s *Server) renameOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind) {
	if !kind.Valid() {
		httpError(w, http.StatusBadRequest, "unknown oauth kind")
		return
	}
	var req struct {
		AccountLabel *string `json:"account_label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "decode body: %v", err)
		return
	}
	if req.AccountLabel == nil {
		httpError(w, http.StatusBadRequest, "account_label required (send \"\" to clear it)")
		return
	}
	label, err := normalizeOAuthAccountLabel(*req.AccountLabel)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%s", err.Error())
		return
	}
	// Store-level metadata write, not Get → Upsert: the latter would carry
	// the sealed payload this handler read back over whatever a concurrent
	// refresh committed in between.
	rank, rerr := oauthRankParam(r)
	if rerr != nil {
		httpError(w, http.StatusBadRequest, "%s", rerr.Error())
		return
	}
	slot := oauthSlot{ownerKey, kind, rank}
	inputs := []string{label}
	starter, ok := s.oauthAdmit(w, r, slot, "oauth-rename", inputs)
	if !ok {
		return
	}
	revision, err := s.oauthRevision(r.Context(), slot)
	if err != nil {
		s.oauthCommitted(w, r, starter, false, err)
		return
	}
	if revision.ID == "" {
		httpError(w, http.StatusNotFound, "no %s connection at rank %d", kind, rank)
		return
	}
	var rec secrets.OAuthRecord
	replay, err := s.oauthMutation(r.Context(), starter, inputs, func(tx secrets.OAuthWrite) error {
		if err := s.checkOAuthRevision(tx.Context(), slot, revision); err != nil {
			return err
		}
		if err := tx.SetAccountLabel(revision.ID, label); err != nil {
			return err
		}
		var err error
		rec, err = s.oauthStore.GetByID(tx.Context(), revision.ID)
		return err
	})
	if errors.Is(err, secrets.ErrOAuthNotFound) {
		httpError(w, http.StatusNotFound, "no %s connection at rank %d", kind, rank)
		return
	}
	if !s.oauthCommitted(w, r, starter, replay, err) {
		return
	}
	s.auditOAuthByOwner(r, ownerKey, "renamed", kind, map[string]any{"account_label": label, "fingerprint": rec.Fingerprint})
	writeJSON(w, toOAuthView(rec, s.oauthDescriptors(r, ownerKey)))
}

func (s *Server) deleteOAuthForOwner(w http.ResponseWriter, r *http.Request, ownerKey string, kind secrets.OAuthKind) {
	if !kind.Valid() {
		httpError(w, http.StatusBadRequest, "unknown oauth kind")
		return
	}
	rank, err := oauthRankParam(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid rank")
		return
	}
	slot := oauthSlot{ownerKey, kind, rank}
	starter, ok := s.oauthAdmit(w, r, slot, "oauth-delete", nil)
	if !ok {
		return
	}
	revision, err := s.oauthRevision(r.Context(), slot)
	if err != nil {
		s.oauthCommitted(w, r, starter, false, err)
		return
	}
	actor, _ := auth.FromContext(r.Context())
	replay, err := s.oauthMutation(r.Context(), starter, nil, func(tx secrets.OAuthWrite) error {
		if err := s.checkOAuthRevision(tx.Context(), slot, revision); err != nil {
			return err
		}
		// Record an acknowledged no-op too. Otherwise a lost 204 could
		// turn a retry into deletion of a newly connected subscription.
		if revision.ID == "" {
			return nil
		}
		// Withdraw consent for a personal subscription in the same commit.
		if s.credPoolPledges != nil && actor.UserID == ownerKey {
			if err := s.credPoolPledges.Delete(tx.Context(), credpool.OAuthPledgeID(ownerKey, string(kind))); err != nil && !errors.Is(err, credpool.ErrNotFound) {
				return err
			}
		}
		return tx.Delete(revision.ID)
	})
	if !s.oauthCommitted(w, r, starter, replay, err) {
		return
	}
	if revision.ID != "" {
		s.auditOAuthByOwner(r, ownerKey, "deleted", kind, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

func oauthInputs(kind secrets.OAuthKind, rank int, label string, origin credentialOrigin) []string {
	return []string{string(kind), strconv.Itoa(rank), label, strconv.Itoa(int(origin))}
}

// oauthCompletion permits either the headless page's code#state or a
// pre-split code, including a bare code for the one authenticated binding.
// A second JSON field, object or fragment cannot override the first one.
func oauthCompletion(body io.Reader) (string, string, bool) {
	reader := &io.LimitedReader{R: body, N: (64 << 10) + 1}
	d := json.NewDecoder(reader)
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return "", "", false
	}
	values := map[string]string{}
	for d.More() {
		t, err := d.Token()
		key, _ := t.(string)
		if err != nil || key != "code" && key != "state" {
			return "", "", false
		}
		if _, exists := values[key]; exists {
			return "", "", false
		}
		var value *string
		if d.Decode(&value) != nil || value == nil {
			return "", "", false
		}
		values[key] = *value
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return "", "", false
	}
	if _, err := d.Token(); err != io.EOF || reader.N == 0 {
		return "", "", false
	}
	code, fragment := secrets.SplitAnthropicCode(values["code"])
	state, provided := values["state"]
	if code == "" || provided && state == "" || strings.Contains(fragment, "#") || strings.Contains(values["code"], "#") && fragment == "" || fragment != "" && provided && fragment != state {
		return "", "", false
	}
	if !provided {
		state = fragment
	}
	return code, state, true
}
