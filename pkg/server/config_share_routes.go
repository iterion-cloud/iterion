package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
)

const (
	shareCommitAuthorName  = "iterion-share-editor[bot]"
	shareCommitAuthorEmail = "iterion-share-editor@bot.iterion.invalid"
)

// registerConfigSharePublicRoutes wires the self-authenticating editor surface.
// Public to the JWT layer (isPublicPath); each handler is gated by
// configShareAuth (Bearer iws_ token → synthetic KindShare identity).
func (s *Server) registerConfigSharePublicRoutes() {
	s.mux.Handle("GET /api/config-share/{id}/meta", s.configShareAuth(http.HandlerFunc(s.handleConfigShareMeta)))
	s.mux.Handle("GET /api/config-share/{id}/config", s.configShareAuth(http.HandlerFunc(s.handleConfigShareGet)))
	s.mux.Handle("PATCH /api/config-share/{id}/config", s.configShareAuth(http.HandlerFunc(s.handleConfigSharePatch)))
}

func (s *Server) handleConfigShareMeta(w http.ResponseWriter, r *http.Request) {
	sh, ok := configShareFromContext(r.Context())
	if !ok {
		httpError(w, http.StatusUnauthorized, "invalid_share")
		return
	}
	writeJSON(w, map[string]any{
		"bot_id":        sh.BotID,
		"label":         sh.Label,
		"config_path":   sh.ConfigPath,
		"category":      sh.Category,
		"schema_ref":    sh.SchemaRef,
		"allowed_paths": sh.AllowedPaths,
		"visible_paths": sh.VisiblePaths,
		"read_only":     sh.ReadOnly,
	})
}

func (s *Server) handleConfigShareGet(w http.ResponseWriter, r *http.Request) {
	sh, ok := configShareFromContext(r.Context())
	if !ok {
		httpError(w, http.StatusUnauthorized, "invalid_share")
		return
	}
	fc, err := s.resolveShareFC(r.Context(), sh)
	if err != nil {
		httpError(w, http.StatusBadGateway, "config source unavailable")
		return
	}
	proj, sha, err := s.configShareSvc.ProjectedRead(r.Context(), fc, sh)
	if err != nil {
		httpError(w, http.StatusBadGateway, "read failed")
		return
	}
	writeJSON(w, map[string]any{"config": proj, "sha": sha})
}

type configSharePatchReq struct {
	interactionID string         // server-derived preview receipt, never accepted from JSON
	Patch         map[string]any `json:"patch"`
	SHA           string         `json:"sha"`
}

func (s *Server) handleConfigSharePatch(w http.ResponseWriter, r *http.Request) {
	sh, ok := configShareFromContext(r.Context())
	if !ok {
		httpError(w, http.StatusUnauthorized, "invalid_share")
		return
	}
	if sh.ReadOnly {
		httpError(w, http.StatusForbidden, "read_only")
		return
	}
	var req configSharePatchReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if len(req.Patch) == 0 {
		httpError(w, http.StatusBadRequest, "patch has no editable field")
		return
	}
	// The sha the editor read is mandatory — an omitted sha must not blind-write
	// over a concurrent change (e.g. the bot's own state commit to the file).
	if req.SHA == "" {
		httpError(w, http.StatusBadRequest, "sha required")
		return
	}
	// The share is named by its id, never by its token's last four
	// characters: the commit message lands in the repository, whose readers
	// do not all administer the share, and last4 is a descriptor of the token.
	msg := "chore(config-share): edit " + sh.ConfigPath + " via share " + sh.ID
	s.applyShareEditAndRespond(w, r, sh, req, msg, nil)
}

// applyShareEditAndRespond runs ApplyEdit for BOTH the public token path and
// the authenticated config-editor path (ADR-078), recording the delivery and
// writing the response identically so the two surfaces can never drift. The
// caller validates read_only / patch / sha and supplies the commit message.
func (s *Server) applyShareEditAndRespond(w http.ResponseWriter, r *http.Request, sh *configshare.Share, req configSharePatchReq, msg string, edit *standingEdit) {
	fc, err := s.resolveShareFC(r.Context(), sh)
	if err != nil {
		httpError(w, http.StatusBadGateway, "config source unavailable")
		return
	}
	if edit != nil {
		edit.FileClient = fc
		fc = edit
	}
	newSHA, changed, err := s.configShareSvc.ApplyEdit(r.Context(), fc, sh, req.Patch, req.SHA, msg, shareCommitAuthorName, shareCommitAuthorEmail)
	if edit != nil && !edit.release(w, r, err, newSHA, changed, req.interactionID) {
		return
	}
	switch {
	case errors.Is(err, forge.ErrFileConflict):
		// 409: return the fresh projection so the editor can diff — never clobber.
		s.recordShareDelivery(r, sh, http.StatusConflict, req.SHA, "", nil, "conflict")
		if proj, sha, rerr := s.configShareSvc.ProjectedRead(r.Context(), fc, sh); rerr == nil {
			if edit != nil {
				if err := edit.check(r.Context()); err != nil {
					s.editRefusal(w, r, err)
					return
				}
			}
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"error": "conflict", "config": proj, "sha": sha})
			return
		}
		httpError(w, http.StatusConflict, "conflict")
	case errors.Is(err, configshare.ErrValidation):
		// A field/patch rejection — 400. Never echo the offending path to the
		// client (recorded server-side in the delivery row for the audit).
		s.recordShareDelivery(r, sh, http.StatusBadRequest, req.SHA, "", nil, err.Error())
		httpError(w, http.StatusBadRequest, "field not editable")
	case err != nil:
		// A forge / transport failure (GitHub down, token invalid) — not the
		// visitor's fault, so 502 rather than a misleading "field not editable".
		s.recordShareDelivery(r, sh, http.StatusBadGateway, req.SHA, "", nil, err.Error())
		httpError(w, http.StatusBadGateway, "config write failed")
	default:
		if edit == nil {
			s.recordShareDelivery(r, sh, http.StatusOK, req.SHA, newSHA, changed, "", req.interactionID)
		}
		writeJSON(w, map[string]any{"sha": newSHA, "changed": changed})
	}
}

func (s *Server) shareDelivery(r *http.Request, sh *configshare.Share, status int, beforeSHA, afterSHA string, changed []string, errMsg string, interactionID ...string) *configshare.Delivery {
	// Attribute the edit from the request principal: the token middleware
	// stamps a "share:<id>" UserID (KindShare); an authenticated config-editor
	// is a real user (ADR-078).
	actor := ""
	if id, ok := auth.FromContext(r.Context()); ok {
		if id.Kind == auth.KindShare {
			actor = id.UserID
		} else if id.UserID != "" {
			actor = configshare.ActorUser(id.UserID)
		}
	}
	d := &configshare.Delivery{
		ID: uuid.NewString(), ShareID: sh.ID, TenantID: sh.TenantID, At: time.Now().UTC(),
		SourceIP: s.clientIP(r), UserAgent: r.UserAgent(), Method: r.Method, Actor: actor,
		Status: status, BeforeSHA: beforeSHA, AfterSHA: afterSHA, ChangedPaths: changed, Error: errMsg,
	}
	if len(interactionID) > 0 {
		d.InteractionID = interactionID[0]
	}
	return d
}

func (s *Server) recordShareDelivery(r *http.Request, sh *configshare.Share, status int, beforeSHA, afterSHA string, changed []string, errMsg string, interactionID ...string) {
	d := s.shareDelivery(r, sh, status, beforeSHA, afterSHA, changed, errMsg, interactionID...)
	// Synchronous + detached ctx: the audit trail is the forensic record after
	// a token leak, so it must land even if the client disconnects.
	if err := s.configShares.RecordDelivery(context.Background(), d); err != nil {
		s.logger.Warn("configshare: record delivery for share %s: %v", sh.ID, err)
	}
}

// resolveShareFC returns the forge FileClient for a share — the test hook when
// set, else the real forge_token-backed client.
func (s *Server) resolveShareFC(ctx context.Context, sh *configshare.Share) (forge.FileClient, error) {
	if s.configShareFC != nil {
		return s.configShareFC(ctx, sh)
	}
	return s.shareFileClient(ctx, sh)
}

// shareFileClient resolves the team's forge_token (the same PAT the bot pushes
// with), bound to its origins, and builds a FileClient for the share's repo.
// MVP: GitHub over the team generic secret; a repo-narrowed github-app token
// is a follow-up hardening.
func (s *Server) shareFileClient(ctx context.Context, sh *configshare.Share) (forge.FileClient, error) {
	if s.genericSecrets == nil || s.sealer == nil {
		return nil, fmt.Errorf("forge credentials not configured")
	}
	cred, base, ok, err := s.shareForgeCredential(ctx, sh)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no forge_token bound for team/bot")
	}
	return forgegithub.New(s.forgeEgressClient(cred), base, cred.token), nil
}

// errShareRepoURL is the identity of a share repo_url refused on its shape or
// scheme, before any credential is resolved.
var errShareRepoURL = errors.New("config share repo url refused")

// shareForgeCredential checks a share's repo_url and binds the bot's
// forge_token to it, sending nothing. The URL must have the configshare shape
// (no userinfo, query or fragment), be https (plain http only outside strict
// outbound mode), and its origin must be one the credential is bound to. ok
// is false when no forge_token resolves for the share's team and bot: no
// credential, nothing to present. A refused URL wraps errShareRepoURL, a
// refused origin errForgeEgressRefused; any other error is a store failure.
// Every refusal returns the zero credential none: a boundForgeCredential is
// built only by the constructors of forge_egress.go.
func (s *Server) shareForgeCredential(ctx context.Context, sh *configshare.Share) (none boundForgeCredential, base string, ok bool, err error) {
	strict := s.outboundStrict()
	base, err = shareRepoBase(sh.RepoURL, strict)
	if err != nil {
		return none, "", false, err
	}
	if s.genericSecrets == nil || s.sealer == nil {
		return none, base, false, nil
	}
	cred, ok, err := s.resolveBotForgeCredential(ctx, sh.TenantID, sh.BotID, forge.ProviderGitHub, nil)
	if err != nil || !ok {
		return none, base, false, err
	}
	if err := cred.permits(base, strict); err != nil {
		return none, base, true, err
	}
	return cred, base, true, nil
}

// shareRepoBase is the forge web origin of a share's repository URL, through
// the configshare shape check and the egress chokepoint's canonicalisation
// under the server's scheme policy. Errors wrap errShareRepoURL and never
// echo the raw URL.
func shareRepoBase(repoURL string, strict bool) (string, error) {
	if _, err := configshare.ValidateRepoURL(repoURL); err != nil {
		return "", fmt.Errorf("%w: %v", errShareRepoURL, err)
	}
	o, err := parseForgeOrigin(repoURL, strict)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errShareRepoURL, err)
	}
	return o.String(), nil
}
