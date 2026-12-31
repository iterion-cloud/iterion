package auth

import (
	"context"
	"errors"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// A marked account can never regain standing. This cut is the only
// credential act; the subsequent cross-store scrub is resumable.
func (s *Service) beginErasure(ctx context.Context, u identity.User, res *EraseResult) (identity.User, error) {
	actor, ok := FromContext(ctx)
	if !ok || actor.UserID == u.ID || s.offline {
		return identity.User{}, ErrNotDerivable
	}
	if u.Status == identity.UserStatusErased {
		var cancel context.CancelFunc
		ctx, cancel = s.records.acts.bounded(ctx)
		defer cancel()
		if err := s.adminAuthority(ctx, actor, u, ""); err != nil {
			return identity.User{}, err
		}
		if !res.AlreadyErased && ActID(ctx) != "" {
			// A previous attempt can be ours or another authorized erasure.
			// Never take a collision with a different operation as a success.
			b := actBinding{actor: actor.UserID, target: u.ID, kind: "erase-account"}
			if _, err := s.records.acts.prior(ctx, b); err != nil {
				return identity.User{}, err
			}
		}
	} else {
		p := adminPlan{kind: "erase-account", write: identity.CredentialWrite{Advance: true, Standing: true, Protection: true, RevokeTokens: true},
			operation: func(live identity.User) mfa.Act {
				if live.HasPlatformRole() {
					return mfa.EraseAdmin
				}
				return ""
			}}
		var removed int64
		p.prepare = func(context.Context, identity.User) (func(context.Context, identity.User) error, error) {
			return func(tx context.Context, live identity.User) error {
				removed = 0
				orgs, err := s.store.ListOrgMembershipsByUser(tx, u.ID)
				if err != nil {
					return err
				}
				for _, m := range orgs {
					org, k, err := s.classifyOwnership(tx, m)
					if err != nil {
						return err
					}
					if k != sharedOwnership {
						continue
					}
					// The membership and its shared org are written together.
					if err = s.store.DeleteOrgMembership(tx, u.ID, m.OrgID); err != nil {
						return err
					}
					n, err := s.otherOrgOwners(tx, m.OrgID, u.ID)
					if err != nil {
						return err
					}
					if n == 0 {
						return lastOwnerRefusal(org)
					}
					removed++
				}
				if _, err = s.raiseInTransaction(tx, u.ID, true); err != nil {
					return err
				}
				if err = s.records.store.DeleteByUser(tx, u.ID); err != nil {
					return err
				}
				if err := s.records.store.EraseTimeline(tx, u.ID); err != nil {
					return err
				}
				role := false
				p := live.Provenance.Clone()
				if p == nil {
					p = &identity.AccountProvenance{}
				}
				p.ErasureRevoked = true
				if _, err = s.store.PatchUser(tx, u.ID, identity.UserPatch{IsSuperAdmin: &role, Provenance: p, IfProvenance: &live.Provenance}); err != nil {
					return err
				}
				_, err = s.store.MarkUserErased(tx, u.ID)
				return err
			}, nil
		}
		replayed, err := s.adminAct(ctx, actor, u, p)
		if err != nil {
			return identity.User{}, err
		}
		res.Marked = true // The act or its receipt has majority acknowledgement.
		if !replayed {
			res.OrgMembershipsRemoved += removed
		}
	}
	marked, err := s.store.DurableErasure(ctx, u.ID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) {
			return identity.User{}, ErrCredentialNotDurable
		}
		return identity.User{}, err
	}
	res.Marked = true
	return marked, nil
}

func (s *Service) finishErasure(ctx context.Context, id string) (identity.User, error) {
	if !s.RecordsEnabled() {
		return s.store.EraseUser(ctx, id)
	}
	acts := s.records.acts
	var result identity.User
	err := credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
		return acts.runner.Run(attempt, func(tx context.Context) error {
			// An old process could mark the account and stop before revoking.
			// Complete that cut once, in the same commit as anonymization.
			current, readErr := s.store.GetUser(tx, id)
			if readErr != nil {
				return readErr
			}
			if !identity.IsErasedEmail(current.Email) && (current.Provenance == nil || !current.Provenance.ErasureRevoked) {
				if _, err := s.raiseInTransaction(tx, id, true); err != nil {
					return err
				}
				if err := s.records.store.DeleteByUser(tx, id); err != nil {
					return err
				}
				if err := s.records.store.EraseTimeline(tx, id); err != nil {
					return err
				}
			}
			if err := s.endPasswordResets(tx, id); err != nil {
				return err
			}
			if _, err := s.DeleteEmailChanges(tx, id); err != nil {
				return err
			}
			if err := acts.history.erase(tx, id); err != nil {
				return err
			}
			var err error
			result, err = s.store.EraseUser(tx, id)
			return err
		})
	})
	if err != nil {
		return identity.User{}, err
	}
	return result, nil
}
