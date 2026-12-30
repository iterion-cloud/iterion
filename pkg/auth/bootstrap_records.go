package auth

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// NoRecordsClaim is only called on a successful, majority-committed boot
// read proving there is no apply claim. A failed read cannot permit issuance.
func (s *Service) NoRecordsClaim() {
	if s.records != nil {
		s.records.noRecordsClaim.Store(true)
	}
}

// ArmRecords publishes the epoch only after protecting the declared
// administrator. A failed or uncertain commit leaves this process dormant.
func (s *Service) ArmRecords(ctx context.Context, claimTime time.Time, roles map[string]bool) error {
	r := s.records
	if r == nil || claimTime.IsZero() || roles == nil {
		return errors.New("auth: cannot arm without the records claim and role snapshot")
	}
	r.bootstrap.Lock()
	defer r.bootstrap.Unlock()
	if r.Armed() {
		return nil
	}
	if s.bootstrapAdminEmail != "" {
		user, err := s.store.GetUserByEmail(ctx, s.bootstrapAdminEmail)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return err
		}
		if err == nil {
			if err = s.armAdmin(ctx, user.ID, claimTime, roles[user.ID]); err != nil {
				return err
			}
		}
	}
	return r.publish(claimTime, roles)
}

func (s *Service) armAdmin(ctx context.Context, id string, claim time.Time, held bool) error {
	r := s.records
	bounded, release, err := s.claimCredentialChange(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	// The deployment's bindings are not set yet: providers are judged on their
	// records alone. This read may be the first to meet a vanished link.
	b := r.backfill
	b.trust.kept = s.reportKept
	_, err = r.acts.run(bounded, func(read context.Context) (actBinding, prepareAct, error) {
		user, _, err := b.LoadProvenance(read, s.store, id, claim, held)
		if err != nil {
			return actBinding{}, nil, err
		}
		if user.Email != s.bootstrapAdminEmail {
			return actBinding{}, nil, ErrCredentialConflict
		}
		binding := actBinding{actor: "bootstrap", target: id, kind: "bootstrap.mark"}
		return binding, func(prepare context.Context) (func(context.Context) error, error) {
			p := user.Provenance.Clone()
			if err := s.markBootstrap(prepare, user, p); err != nil {
				return nil, err
			}
			return func(tx context.Context) error {
				// Read again in the act: it commits the loss state the
				// admission folded without writing it, which the
				// compare-and-set below then meets.
				_, a, err := b.LoadProvenance(tx, s.store, id, claim, held)
				if err != nil {
					return err
				}
				if a.Enrolled() {
					return nil
				}
				if reflect.DeepEqual(user.Provenance, p) {
					return nil
				}
				if _, err = s.store.WriteCredential(tx, id, identity.CredentialWrite{
					IfVersion: &user.CredentialVersion, Advance: true, Protection: true, Standing: true,
				}); err != nil {
					return err
				}
				_, err = s.store.PatchUser(tx, id, identity.UserPatch{IfPasswordHash: &user.PasswordHash,
					IfProvenance: &user.Provenance, Provenance: p})
				return bootstrapConflict(err)
			}, nil
		}, nil
	})
	return err
}

// markBootstrap runs on arming, and inside the act removing the last
// protection. A previous empty designation is deliberate. Only a declared
// password that is still installed can fill it during reconciliation.
func (s *Service) markBootstrap(ctx context.Context, u identity.User, p *identity.AccountProvenance) error {
	if s.bootstrapAdminEmail == "" || identity.NormalizeEmail(u.Email) != s.bootstrapAdminEmail {
		return nil
	}
	if p == nil {
		return errors.New("auth: missing bootstrap password annotation")
	}
	previouslyMarked := p.Marked
	p.Mark()
	if u.PasswordHash == "" || !p.PasswordStamp.Matches("password", u.PasswordHash) || p.Password.Anchors == nil || len(p.Password.Anchors) > 0 {
		p.Password.Designated = false
		return nil
	}
	declared := s.bootstrapAdminPassword
	if declared == "" {
		if !previouslyMarked {
			p.Password.Designated = true
		}
		return nil
	}
	ok, _, err := s.passwords.Verify(ctx, u.ID, declared, u.PasswordHash)
	if err != nil && !unreadablePassword(err) {
		return err
	}
	if !ok {
		if !previouslyMarked {
			p.Password.Designated = false
		}
		return nil
	}
	err = s.checkReplaced(ctx, u, declared)
	if err != nil && !errors.Is(err, ErrBootstrapReplaced) {
		return err
	}
	p.Password.Designated = err == nil
	return nil
}

func unreadablePassword(err error) bool {
	return errors.Is(err, ErrPasswordKeyUnavailable) || errors.Is(err, ErrInvalidPasswordHash)
}

func bootstrapConflict(err error) error {
	if errors.Is(err, identity.ErrProvenanceChanged) || errors.Is(err, identity.ErrUserPasswordChanged) || errors.Is(err, identity.ErrGrantRevocationMarkChanged) {
		return ErrCredentialConflict
	}
	return err
}
