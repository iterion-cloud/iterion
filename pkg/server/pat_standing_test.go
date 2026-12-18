package server

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

// identityFromPAT resolves an `iap_` bearer into an authenticated
// Identity: hash lookup → usable (not revoked/disabled/expired, the
// ITERION_PAT_MAX_TTL ceiling read against created_at) → owning user
// must be active → team resolution (pin or default team) with the
// membership re-checked at every use so a removed member's PAT dies
// with the membership. Inherits the user's role + super-admin flag —
// the v1 PAT security model documented on pkg/pat.
//
// Four rows are read, and each read has two outcomes the caller must keep
// apart: a row the store says is NOT THERE (or a hash that does not verify,
// a revoked token, an inactive owner) refuses the credential; a row the
// store could not READ is a patIdentityFailure, the server's own failure.
func (s *Server) identityFromPAT(ctx context.Context, presented string) (auth.Identity, error) {
	row, err := s.verifyPAT(ctx, presented)
	if err != nil {
		return auth.Identity{}, err
	}
	id, _, err := s.patStanding(ctx, row)
	if err == nil {
		_, err = s.authSvc.CheckStanding(ctx, id)
	}
	return id, err
}

// accessTokenStanding is the identity projection used by older route tests.
func (s *Server) accessTokenStanding(ctx context.Context, id auth.Identity) (auth.Identity, error) {
	id, _, err := s.accessTokenAdmission(ctx, id)
	if err == nil && s.authSvc.RecordsEnabled() {
		_, err = s.authSvc.CheckStanding(ctx, id)
	}
	return id, err
}
