package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

var errPlatformRefreshBusy = errors.New("platform OAuth refresh is already claimed or the connection has changed")

// A rotating issuer may have consumed the predecessor even when we lost
// the response. The normal worker must not spend that predecessor again.
// Only a matching completion or a deliberate reconnect clears the fence.
var awaitingPlatformRotation = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

type platformExchange func(context.Context, *secrets.OAuthRecord) error

func (s *Server) refreshPlatformConnection(w http.ResponseWriter, r *http.Request, rec secrets.OAuthRecord, exchange platformExchange) {
	ctx := r.Context()
	owner, err := secrets.NewRefreshClaimOwner()
	if err != nil {
		s.authError(w, r, err)
		return
	}
	inputs := []string{secrets.PlatformOwnerKey, rec.ID, string(rec.Kind), strconv.Itoa(rec.Rank)}
	replay, err := s.platformMutation(ctx, "platform-oauth-refresh", inputs, func(tx context.Context) error {
		claimed, err := secrets.ClaimRefreshRecord(tx, s.oauthStore, rec, owner, time.Now().UTC(), awaitingPlatformRotation)
		if err != nil {
			return err
		}
		if !claimed {
			return errPlatformRefreshBusy
		}
		return nil
	})
	if errors.Is(err, errPlatformRefreshBusy) {
		s.credentialError(w, r, http.StatusConflict, "refresh_claimed", "Check the renewal status before retrying. Reconnect if the exchange outcome is unknown.")
		return
	}
	if err != nil {
		s.authError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if replay {
		writeJSONStatus(w, http.StatusAccepted, map[string]any{"act_id": auth.ActID(ctx), "request_accepted": true, "replayed": true})
		return
	}

	// D4. This point is past a majority commit. No transaction retry,
	// disconnect or later actor revocation can re-issue this exchange.
	run, cancel := context.WithTimeout(context.WithoutCancel(ctx), secrets.RefreshClaimTTL)
	defer cancel()
	current, err := s.oauthStore.GetByID(run, rec.ID)
	if err != nil || current.RefreshClaimOwner != owner || current.UserID != secrets.PlatformOwnerKey || current.Kind != rec.Kind || current.Rank != rec.Rank {
		s.credentialError(w, r, http.StatusConflict, "refresh_claim_lost", "The requested connection is no longer claimed.")
		return
	}
	err = exchange(run, &current)
	if errors.Is(err, secrets.ErrNotRefreshable) {
		if e := s.authSvc.CompletePlatformRefresh(run, s.oauthStore, current.ID, secrets.OAuthTokenUpdate{NotRefreshable: true}.WithClaim(owner)); e != nil {
			s.uncertainRotation(w, r)
			return
		}
		s.credentialError(w, r, http.StatusConflict, "not_refreshable", "Reconnect this connection to renew it.")
		return
	}
	if err != nil {
		s.uncertainRotation(w, r)
		return
	}
	// This final store update retries only the local fenced write.
	err = s.authSvc.CompletePlatformRefresh(run, s.oauthStore, current.ID, secrets.OAuthTokenUpdateFrom(current).WithClaim(owner))
	if errors.Is(err, secrets.ErrRefreshClaimLost) {
		s.credentialError(w, r, http.StatusConflict, "refresh_claim_lost", "The connection changed during the exchange.")
		return
	}
	if err != nil {
		s.uncertainRotation(w, r)
		return
	}
	fresh, err := s.oauthStore.GetByID(ctx, rec.ID)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	if !s.platformAuthorityStands(w, r) {
		return
	}
	writeJSON(w, toOAuthView(fresh, s.oauthDescriptors(r, secrets.PlatformOwnerKey)))
}

func (s *Server) uncertainRotation(w http.ResponseWriter, r *http.Request) {
	if s.logger != nil {
		s.logger.Error("platform OAuth renewal outcome unknown act=%s; operator reconnection may be required", auth.ActID(r.Context()))
	}
	s.credentialError(w, r, http.StatusServiceUnavailable, "renewal_unknown", "Check the connection and reconnect if renewal was interrupted. The exchange will not be retried.")
}
