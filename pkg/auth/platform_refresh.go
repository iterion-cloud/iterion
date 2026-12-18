package auth

import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// CompletePlatformRefresh is the service half of a previously admitted
// rotating exchange. A replaced or deleted connection is never upserted.
func (s *Service) CompletePlatformRefresh(ctx context.Context, store secrets.OAuthStore, id string, upd secrets.OAuthTokenUpdate) error {
	if !s.RecordsEnabled() || upd.ClaimOwner == "" {
		return ErrNotDerivable
	}
	acts := s.records.acts
	return credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
		return acts.runner.Run(attempt, func(tx context.Context) error {
			row, err := store.GetByID(tx, id)
			if err != nil {
				return err
			}
			if row.UserID != secrets.PlatformOwnerKey || row.RefreshClaimOwner != upd.ClaimOwner {
				return secrets.ErrRefreshClaimLost
			}
			return store.UpdateTokens(tx, id, upd)
		})
	})
}
