package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The prefix cannot occur in a legacy base64url state. A missing starter on
// a new state therefore cannot turn into a legacy admission, even mid-roll.
const (
	forgeStateV1     = "f1."
	forgeAuthorize   = "forge-authorize"
	forgeReauthorize = "forge-reauthorize"
	forgeInstall     = "forge-install"
	forgeManifest    = "forge-manifest"
	forgeProfile     = "forge-profile"
)

type forgeFlowOrigin struct {
	Starter                            auth.Starter
	AppWrite, ConnectionWrite          string
	ActID                              string
	AppOwner, AppClient, AppProviderID string
	AppUpdated                         int64
	Shared                             bool
	AccountID, AccountLogin            string
	ConnectionUpdated                  int64
}

// The state writer emits a fixed wire shape. Require explicit zeroes for
// the initial generation and version counters, just as in memory.
func (o *forgeFlowOrigin) UnmarshalJSON(data []byte) error {
	type wire forgeFlowOrigin
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	normalized, err := json.Marshal(decoded)
	if err != nil || !bytes.Equal(normalized, data) {
		return auth.ErrNotDerivable
	}
	*o = forgeFlowOrigin(decoded)
	return nil
}

func (p forgePending) clone() forgePending {
	if p.Origin != nil {
		copy := *p.Origin
		copy.Starter = copy.Starter.Clone()
		p.Origin = &copy
	}
	return p
}

func (p forgePending) resource() string {
	// No verifier, agent cookie, provider assertion or bearer.
	fields := []string{p.Purpose, string(p.Provider), p.ForgeBaseURL, p.TenantID, p.OAuthAppID, p.ConnectionID, p.BotIdentity, strconv.FormatBool(p.SecurityReadOnly)}
	if o := p.Origin; o != nil {
		fields = append(fields, o.AppWrite, o.ConnectionWrite, o.AppOwner, o.AppClient, o.AppProviderID, strconv.FormatInt(o.AppUpdated, 10), strconv.FormatBool(o.Shared), o.AccountID, o.AccountLogin, strconv.FormatInt(o.ConnectionUpdated, 10))
	}
	b, _ := json.Marshal(fields)
	return string(b)
}

func (p forgePending) validStart(purpose string) bool {
	o := p.Origin
	if o == nil || o.ActID == "" || p.Purpose != purpose || !strings.HasPrefix(p.State, forgeStateV1) || p.TenantID == "" || p.UserID == "" || p.AgentBinding == "" || !p.Provider.Valid() || p.ForgeBaseURL == "" {
		return false
	}
	b := o.Starter
	a := b.Action
	if b.UserID != p.UserID || b.Version != 1 || b.Root == "" || b.Credential == auth.CredentialAccessToken && b.ExpiresAt.IsZero() || a.Operation != purpose || a.Target != p.resource() || a.Destination.TeamID != p.TenantID || a.Grant != mfa.Manage || a.Use != mfa.StepUp || a.Act != "" || a.Always {
		return false
	}
	if a.Authority == "platform" {
		if a.Category != mfa.Platform || a.Scope != mfa.PlatformScope() {
			return false
		}
	} else if a.Category != mfa.Credentials || a.Scope != a.Destination {
		return false
	}
	switch purpose {
	case forgeAuthorize, forgeReauthorize:
		return (p.ConnectionID != "") == (purpose == forgeReauthorize) && p.OAuthAppID != "" && p.CodeVerifier != "" && !o.Shared
	case forgeInstall:
		return p.Provider == forge.ProviderGitHub && p.ConnectionID == "" && (p.OAuthAppID == "") == o.Shared && o.AppProviderID != ""
	case forgeManifest:
		return p.Provider == forge.ProviderGitHub && p.ConnectionID == "" && p.OAuthAppID == "" && !o.Shared
	}
	return false
}

func (s *Server) checkForgeResource(tx context.Context, p forgePending) error {
	o := p.Origin
	if o.Shared {
		if !s.forgeGitHubApp.Configured() || strconv.FormatInt(s.forgeGitHubApp.AppID, 10) != o.AppProviderID || s.forgeGitHubApp.ClientID != o.AppClient {
			return errPlatformCAS
		}
	} else if p.OAuthAppID != "" {
		app, found, err := s.forgeOAuthAppRecordByID(tx, p.TenantID, p.OAuthAppID)
		if err != nil {
			return err
		}
		if !found || app.ID != p.OAuthAppID || app.Provider != p.Provider || app.TenantID != o.AppOwner || app.ClientID != o.AppClient || app.ProviderAppID != o.AppProviderID || app.WriteID != o.AppWrite || app.UpdatedAt.UnixMilli() != o.AppUpdated || forge.CanonicalBaseURL(app.Provider, app.ForgeBaseURL) != forge.CanonicalBaseURL(p.Provider, p.ForgeBaseURL) {
			return errPlatformCAS
		}
	}
	if p.ConnectionID != "" {
		if s.forgeConnections == nil {
			return errPlatformCAS
		}
		conn, err := s.forgeConnections.Get(store.WithTenant(tx, p.TenantID), p.TenantID, p.ConnectionID)
		if err != nil {
			return err
		}
		if conn.ID != p.ConnectionID || conn.TenantID != p.TenantID || conn.Kind != forge.KindOAuthApp || conn.Provider != p.Provider || conn.BaseURL() != p.ForgeBaseURL || conn.OAuthAppID != "" && conn.OAuthAppID != p.OAuthAppID || conn.AccountID != o.AccountID || conn.AccountLogin != o.AccountLogin || conn.WriteID != o.ConnectionWrite || conn.UpdatedAt.UnixMilli() != o.ConnectionUpdated {
			return errPlatformCAS
		}
	}
	return nil
}

func (s *Server) startForgeFlow(w http.ResponseWriter, r *http.Request, state *string, purpose string, p forgePending, app forge.ForgeOAuthApp, conn forge.Connection) bool {
	id, _ := auth.FromContext(r.Context())
	if s.storedStanding(r.Context()) {
		if id.UserID != p.UserID || auth.ActID(r.Context()) == "" {
			s.authError(w, r, auth.ErrNotDerivable)
			return false
		}
		p.State = forgeStateV1 + p.State
		p.Purpose = purpose
		o := &forgeFlowOrigin{ActID: auth.ActID(r.Context())}
		p.Origin = o
		if purpose == forgeInstall && p.OAuthAppID == "" {
			o.Shared = true
			o.AppProviderID = strconv.FormatInt(s.forgeGitHubApp.AppID, 10)
			o.AppClient = s.forgeGitHubApp.ClientID
		} else if p.OAuthAppID != "" {
			if purpose == forgeInstall {
				var err error
				var found bool
				app, found, err = s.forgeOAuthAppRecordByID(r.Context(), p.TenantID, p.OAuthAppID)
				if err != nil || !found || app.TenantID != p.TenantID {
					s.authError(w, r, auth.ErrNotDerivable)
					return false
				}
			}
			o.AppWrite = app.WriteID
			o.AppOwner, o.AppClient, o.AppProviderID, o.AppUpdated = app.TenantID, app.ClientID, app.ProviderAppID, app.UpdatedAt.UnixMilli()
		}
		if p.ConnectionID != "" {
			o.ConnectionWrite = conn.WriteID
			o.AccountID, o.AccountLogin, o.ConnectionUpdated = conn.AccountID, conn.AccountLogin, conn.UpdatedAt.UnixMilli()
		}
		action := mfa.Action{Operation: purpose, Target: p.resource(), Scope: mfa.ScopeForTeam("", p.TenantID), Grant: mfa.Manage, Category: mfa.Credentials}
		starter, err := s.authSvc.PlanAction(r.Context(), id, action)
		if err != nil {
			s.authError(w, r, err)
			return false
		}
		o.Starter = starter
		if !p.validStart(purpose) || s.checkForgeFlow(r.Context(), p, purpose) != nil {
			s.authError(w, r, auth.ErrNotDerivable)
			return false
		}
	}
	if err := s.forgeStates.put(p); err != nil {
		httpError(w, http.StatusBadGateway, "could not persist OAuth state — try again")
		return false
	}
	*state = p.State
	return true
}

func (s *Server) checkForgeFlow(ctx context.Context, p forgePending, purpose string) error {
	if !p.live(10 * time.Minute) {
		return auth.ErrNotDerivable
	}
	if p.Origin == nil {
		if p.Purpose != "" || strings.HasPrefix(p.State, forgeStateV1) || p.TenantID == "" || s.authSvc.RecordsEnabled() && (!s.authSvc.MFAAvailable() || s.authSvc.StepUpArmed()) {
			return auth.ErrNotDerivable
		}
		return nil
	}
	if !s.authSvc.RecordsEnabled() || !p.validStart(purpose) {
		return auth.ErrNotDerivable
	}
	return s.authSvc.CheckStarterTarget(ctx, p.Origin.Starter, func(tx context.Context) error { return s.checkForgeResource(tx, p) })
}

func (s *Server) resumeForgeFlow(w http.ResponseWriter, r *http.Request, p forgePending, purpose string) (*http.Request, bool) {
	if err := s.checkForgeFlow(r.Context(), p, purpose); err != nil {
		httpError(w, http.StatusForbidden, "this connection request is no longer authorized — start again")
		return r, false
	}
	if p.Origin == nil {
		return r, true
	}
	ctx, err := auth.WithActID(r.Context(), p.Origin.ActID)
	if err != nil {
		s.authError(w, r, err)
		return r, false
	}
	w.Header().Set("Idempotency-Key", auth.ActID(ctx))
	w.Header().Set("act_id", auth.ActID(ctx))
	// Attribute audit to the original user. The callback never borrows a
	// bearer or an administrator role from the browser receiving the redirect.
	ctx = auth.WithIdentity(ctx, auth.Identity{UserID: p.UserID, TeamID: p.TenantID})
	return r.WithContext(ctx), true
}

func (s *Server) commitForgeFlow(ctx context.Context, p forgePending, inputs []string, fn func(context.Context) error) (bool, error) {
	if p.Origin == nil {
		if err := s.checkForgeFlow(ctx, p, p.Purpose); err != nil {
			return false, err
		}
		return false, fn(store.WithTenant(ctx, p.TenantID))
	}
	if !p.validStart(p.Purpose) || p.Origin.ActID != auth.ActID(ctx) {
		return false, auth.ErrNotDerivable
	}
	return s.authSvc.WriteStarter(ctx, p.Origin.Starter, inputs, func(w auth.Write) error {
		tx := store.WithTenant(w.Context(), p.TenantID)
		if !p.live(10 * time.Minute) {
			return auth.ErrNotDerivable
		}
		if err := s.checkForgeResource(tx, p); err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			return err
		}
		// A concurrent delete checks the inverse reference. A snapshot read
		// alone would let both transactions commit on different documents.
		if p.OAuthAppID != "" {
			return s.forgeOAuthApps.FencePublication(tx, p.Origin.AppOwner, p.OAuthAppID)
		}
		return nil
	})
}

func (s *Server) completeForgeFlow(w http.ResponseWriter, r *http.Request, p forgePending, conn forge.Connection, fn func(context.Context) error) bool {
	replay, err := s.writeForgeConnection(r, p, conn, fn)
	return s.forgeFlowCommitted(w, r, p, replay, err)
}

func (s *Server) writeForgeConnection(r *http.Request, p forgePending, conn forge.Connection, fn func(context.Context) error) (bool, error) {
	return s.commitForgeFlow(r.Context(), p, []string{conn.AccountID, conn.AccountLogin, strconv.FormatInt(conn.InstallationID, 10)}, fn)
}

func (s *Server) forgeFlowCommitted(w http.ResponseWriter, r *http.Request, p forgePending, replay bool, err error) bool {
	switch {
	case errors.Is(err, errPlatformCAS):
		httpError(w, http.StatusConflict, "the connection changed — start again")
	case err != nil && p.Origin == nil:
		httpError(w, http.StatusInternalServerError, "persist connection: %v", err)
	case err != nil:
		s.authError(w, r, err)
	case replay:
		actDone(w, r)
	default:
		if p.Origin != nil {
			if _, err = s.authSvc.CheckStarter(r.Context(), p.Origin.Starter); err != nil {
				s.authError(w, r, err)
				return false
			}
		}
		return true
	}
	return false
}
