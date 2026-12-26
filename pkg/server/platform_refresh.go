package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

type oauthExchange func(context.Context, *secrets.OAuthRecord) error

func (s *Server) refreshOAuthConnection(w http.ResponseWriter, r *http.Request, slot oauthSlot, exchange oauthExchange) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	starter, err := s.oauthStarter(ctx, slot, auth.OAuthRefreshOperation)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	accepted := func() {
		writeJSONStatus(w, http.StatusAccepted, map[string]any{"act_id": auth.ActID(ctx), "request_accepted": true, "replayed": true})
	}
	if s.storedStanding(ctx) {
		replay, err := s.authSvc.OAuthRefreshReplay(ctx, starter)
		if err != nil {
			s.authError(w, r, err)
			return
		}
		if replay {
			accepted()
			return
		}
	}
	rec, err := s.resolveOAuthRecord(ctx, slot.Owner, slot.Kind, slot.Rank)
	if errors.Is(err, secrets.ErrOAuthNotFound) {
		httpError(w, http.StatusNotFound, "no %s connection at rank %d", slot.Kind, slot.Rank)
		return
	}
	if err != nil {
		s.authError(w, r, err)
		return
	}
	if !slot.matches(rec) {
		s.authError(w, r, auth.ErrCredentialConflict)
		return
	}
	owner, err := secrets.NewRefreshClaimOwner()
	if err != nil {
		s.authError(w, r, err)
		return
	}

	if s.storedStanding(ctx) {
		var replay bool
		replay, err = s.authSvc.ReserveOAuthRefresh(ctx, starter, s.oauthStore, rec, owner)
		if replay && err == nil {
			accepted()
			return
		}
	} else {
		var claimed bool
		claimed, err = secrets.ClaimRefreshRecord(ctx, s.oauthStore, rec, owner, time.Now().UTC(), secrets.ManualRefreshFence())
		if !claimed && err == nil {
			err = auth.ErrOAuthRefreshBusy
		}
	}
	if errors.Is(err, auth.ErrOAuthRefreshBusy) {
		if s.oauthStands(w, r, starter) {
			s.credentialError(w, r, http.StatusConflict, "refresh_claimed", s.refreshClaimRefusal(ctx, slot.Owner, slot.Kind, slot.Rank))
		}
		return
	}
	if err != nil {
		s.authError(w, r, err)
		return
	}

	// D4/D6. Past majority acknowledgement the service can spend only
	// this reservation. Never exchange inside a retryable transaction.
	run, cancel := context.WithTimeout(context.WithoutCancel(ctx), secrets.RefreshClaimTTL)
	defer cancel()
	unsent := func() {
		// The receipt remains spent. A fresh request may try again only if
		// the service could release this exact, demonstrably unused claim.
		var releaseErr error
		if s.storedStanding(ctx) {
			releaseErr = s.authSvc.ReleaseUnsentOAuthRefresh(run, s.oauthStore, rec, owner)
		} else {
			releaseErr = s.oauthStore.ReleaseRefreshClaim(run, rec.ID, owner, nil)
		}
		if !s.oauthStands(w, r, starter) {
			return
		}
		if releaseErr != nil {
			s.credentialError(w, r, http.StatusServiceUnavailable, "renewal_unavailable", "Renewal could not start. Check the reservation before retrying.")
			return
		}
		s.credentialError(w, r, http.StatusServiceUnavailable, "renewal_unavailable", "Renewal could not start. Check the connection and server configuration.")
	}
	current, err := s.oauthStore.GetByID(run, rec.ID)
	if err != nil && !errors.Is(err, secrets.ErrOAuthNotFound) {
		unsent()
		return
	}
	if err != nil || !current.ManuallyReservedBy(owner) || !rec.SameCredential(current) {
		s.credentialError(w, r, http.StatusConflict, "refresh_claim_lost", "The requested connection is no longer claimed.")
		return
	}
	err = exchange(run, &current)
	local := secrets.OAuthRefreshNotSent(err)
	missing := local && errors.Is(err, secrets.ErrNotRefreshable)
	if local && !missing {
		unsent()
		return
	}
	if err != nil && !missing {
		s.uncertainRotation(w, r)
		return
	}
	update := secrets.OAuthTokenUpdateFrom(current)
	if missing {
		update = secrets.OAuthTokenUpdate{NotRefreshable: true}
	}
	var fresh secrets.OAuthRecord
	if s.storedStanding(ctx) {
		fresh, err = s.authSvc.CompleteOAuthRefresh(run, s.oauthStore, rec, update.WithClaim(owner))
	} else {
		err = s.oauthStore.UpdateTokens(run, rec.ID, update.WithClaim(owner))
		if err == nil {
			fresh, err = s.oauthStore.GetByID(run, rec.ID)
		}
	}
	if errors.Is(err, secrets.ErrRefreshClaimLost) {
		s.credentialError(w, r, http.StatusConflict, "refresh_claim_lost", "The connection changed during the exchange.")
		return
	}
	if err != nil {
		s.uncertainRotation(w, r)
		return
	}
	if !s.oauthStands(w, r, starter) {
		return
	}
	if missing {
		s.credentialError(w, r, http.StatusConflict, "not_refreshable", "Reconnect this connection to renew it.")
		return
	}
	writeJSON(w, toOAuthView(fresh, s.oauthDescriptors(r, slot.Owner)))
}

func (s *Server) uncertainRotation(w http.ResponseWriter, r *http.Request) {
	if s.logger != nil {
		s.logger.Error("OAuth renewal outcome unknown act=%s. Reconnection may be required", auth.ActID(r.Context()))
	}
	s.credentialError(w, r, http.StatusServiceUnavailable, "renewal_unknown", "Check the connection and reconnect if renewal was interrupted. The exchange will not be retried.")
}
