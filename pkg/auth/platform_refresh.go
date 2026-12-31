package auth

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

const OAuthRefreshOperation = "oauth-refresh"

// The operation targets the requested slot. The signed receipt additionally
// records the connection and ciphertext version that occupied it at admission.
// The public inputs contain neither provider material nor the claim owner.
type oauthReservation struct {
	Owner      string
	Kind       secrets.OAuthKind
	Rank       int
	Connection string
	Version    string
}

func (r oauthReservation) matches(b Starter) bool {
	if !r.Kind.Valid() || r.Rank < 0 || r.Connection == "" || r.Version == "" ||
		b.Action.Operation != OAuthRefreshOperation || b.Action.Target != secrets.OAuthRecordID(r.Owner, r.Kind, r.Rank) {
		return false
	}
	// Even another authorized action at this destination is not a
	// credentials grant. A platform override carries platform assurance.
	category := mfa.Credentials
	if b.Action.Scope == mfa.PlatformScope() {
		category = mfa.Platform
	}
	if b.Action.Category != category || b.Action.Use != mfa.StepUp || b.Action.Act != "" {
		return false
	}
	dest := b.Action.Destination
	switch dest.Kind {
	case mfa.ScopeAccount:
		return r.Owner == b.UserID && b.Action.Grant == ""
	case mfa.ScopePlatform:
		return r.Owner == secrets.PlatformOwnerKey && b.Action.Grant == ""
	case mfa.ScopeOrg:
		return r.Owner == secrets.OrgTierOwnerKey(dest.OrgID) && b.Action.Grant == mfa.Manage
	case mfa.ScopeTeam:
		return r.Owner == secrets.OrgOwnerKey(dest.TeamID) && b.Action.Grant == mfa.Manage
	}
	return false
}

// OAuthRedemptionID keeps the code claim distinct from the final publication.
// Retrying a failed exchange cannot consume a subsequent bare-code start.
func OAuthRedemptionID(ctx context.Context) (context.Context, error) {
	id := ActID(ctx)
	if id == "" {
		return WithActID(ctx, "")
	}
	sum := sha512.Sum384([]byte("iterion/oauth-redeem/v1/" + id))
	return WithActID(ctx, hex.EncodeToString(sum[:16]))
}

var ErrOAuthRefreshBusy = errors.New("OAuth refresh is already claimed or the connection has changed")

// OAuthRefreshReplay must precede the live connection lookup. A completed
// rotation changed its own version and a subsequent deletion or reconnect can
// have replaced the target entirely. Only a safe acceptance can be repeated.
func (s *Service) OAuthRefreshReplay(ctx context.Context, starter Starter) (bool, error) {
	id := ActID(ctx)
	if !s.RecordsEnabled() || id == "" || starter.Action.Operation != OAuthRefreshOperation {
		return false, ErrIdempotencyKeyMismatch
	}
	a := s.records.acts
	ctx, cancel := a.bounded(ctx)
	defer cancel()
	if _, err := s.CheckStarter(ctx, starter); err != nil {
		return false, err
	}
	for _, majority := range []bool{true, false} {
		row, ok, err := a.history.lookup(ctx, id, majority)
		if err != nil {
			return false, ErrCredentialNotDurable
		}
		if !ok {
			continue
		}
		d := row.Dispatch
		var reservation oauthReservation
		if d == nil || d.Request != id || d.Phase != DispatchAuthorized ||
			json.Unmarshal([]byte(d.Version), &reservation) != nil || !reservation.matches(starter) {
			return false, ErrIdempotencyKeyMismatch
		}
		if err := a.validateBinding(row, id, starter.binding([]string{d.Version}, d)); err != nil {
			return false, err
		}
		if !majority {
			return false, ErrCredentialNotDurable
		}
		return true, nil
	}
	return false, nil
}

// ReserveOAuthRefresh admits exactly one manual exchange. A crash or an
// uncertain issuer response leaves the claim closed to the scheduled worker.
// A local refusal before the send can release its own claim. Once sent,
// only a matching completion or a deliberate reconnect clears the fence.
func (s *Service) ReserveOAuthRefresh(ctx context.Context, starter Starter, store secrets.OAuthStore, rec secrets.OAuthRecord, owner string) (bool, error) {
	reservation := oauthReservation{Owner: rec.UserID, Kind: rec.Kind, Rank: rec.Rank, Connection: rec.ID, Version: rec.CredentialVersion()}
	if !s.RecordsEnabled() || ActID(ctx) == "" || owner == "" || !reservation.matches(starter) {
		return false, ErrNotDerivable
	}
	version, err := json.Marshal(reservation)
	if err != nil {
		return false, err
	}
	d := &dispatchRecord{Request: ActID(ctx), Version: string(version), Phase: DispatchAuthorized}
	replay, err := s.writeStarter(ctx, starter, []string{d.Version}, d, func(w Write) error {
		claimed, err := secrets.ClaimRefreshRecord(w.Context(), store, rec, owner, time.Now().UTC(), secrets.ManualRefreshFence())
		if err != nil {
			return err
		}
		if !claimed {
			return ErrOAuthRefreshBusy
		}
		return nil
	})
	// Another replica may have committed between preflight and admission,
	// changing the row that this attempt read.
	if errors.Is(err, ErrIdempotencyKeyMismatch) || errors.Is(err, ErrOAuthRefreshBusy) {
		if done, e := s.OAuthRefreshReplay(ctx, starter); done || e != nil {
			return done, e
		}
	}
	return replay, err
}

// CompleteOAuthRefresh is the service half of a D4/D6 reservation. Only
// the local fenced update can be retried. A concurrent rename survives.
func (s *Service) CompleteOAuthRefresh(ctx context.Context, store secrets.OAuthStore, original secrets.OAuthRecord, upd secrets.OAuthTokenUpdate) (secrets.OAuthRecord, error) {
	var result secrets.OAuthRecord
	err := s.finishOAuthReservation(ctx, store, original, upd.ClaimOwner, func(tx context.Context) error {
		if err := store.UpdateTokens(tx, original.ID, upd); err != nil {
			return err
		}
		var err error
		result, err = store.GetByID(tx, original.ID)
		return err
	})
	if err != nil {
		return secrets.OAuthRecord{}, err
	}
	return result, nil
}

// ReleaseUnsentOAuthRefresh releases a reservation only after a proven
// local refusal. The durable receipt still prevents replay of this request.
func (s *Service) ReleaseUnsentOAuthRefresh(ctx context.Context, store secrets.OAuthStore, original secrets.OAuthRecord, owner string) error {
	return s.finishOAuthReservation(ctx, store, original, owner, func(tx context.Context) error {
		return store.ReleaseRefreshClaim(tx, original.ID, owner, nil)
	})
}

func (s *Service) finishOAuthReservation(ctx context.Context, store secrets.OAuthStore, original secrets.OAuthRecord, owner string, finish func(context.Context) error) error {
	if !s.RecordsEnabled() || owner == "" {
		return ErrNotDerivable
	}
	acts := s.records.acts
	return credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
		return acts.runner.Run(attempt, func(tx context.Context) error {
			row, err := store.GetByID(tx, original.ID)
			if errors.Is(err, secrets.ErrOAuthNotFound) {
				return secrets.ErrRefreshClaimLost
			}
			if err != nil {
				return err
			}
			if !original.SameCredential(row) || !row.ManuallyReservedBy(owner) {
				return secrets.ErrRefreshClaimLost
			}
			return finish(tx)
		})
	})
}
