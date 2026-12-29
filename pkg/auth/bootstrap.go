package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// BootstrapResult contains only durable event metadata. Temporary values
// are never delivered by a server boot, including the first one.
type BootstrapResult struct {
	UserID                                              string
	Created, Installed, Rotated, Temporary, AddressHeld bool
}

// BootstrapRecordsEnabled identifies the transaction-capable service.
func (s *Service) BootstrapRecordsEnabled() bool { return s.records != nil }

// ReconcileBootstrap serializes issuance with this pod's arming. Until
// then, also take the old credential-change claim for rolling upgrades.
func (s *Service) ReconcileBootstrap(ctx context.Context) (BootstrapResult, error) {
	r := s.records
	if r == nil {
		return BootstrapResult{}, errors.New("auth: bootstrap requires records")
	}
	r.bootstrap.Lock()
	defer r.bootstrap.Unlock()
	address := s.bootstrapAdminEmail
	if address == "" {
		return BootstrapResult{}, nil
	}
	if _, err := identity.ValidateEmail(address); err != nil {
		return BootstrapResult{}, err
	}
	user, err := s.store.GetUserByEmail(ctx, address)
	if errors.Is(err, identity.ErrNotFound) {
		result, createErr := s.createBootstrap(ctx)
		if !errors.Is(createErr, identity.ErrEmailAlreadyTaken) {
			return result, createErr
		}
		user, err = s.store.GetUserHoldingEmail(ctx, address)
		if err == nil && identity.NormalizeEmail(user.Email) != address {
			return BootstrapResult{AddressHeld: true}, nil
		}
	}
	if err != nil {
		return BootstrapResult{}, err
	}
	if !r.Armed() {
		bounded, release, err := s.claimCredentialChange(ctx, user.ID)
		if err != nil {
			return BootstrapResult{}, err
		}
		defer release()
		ctx = bounded
	}
	var result BootstrapResult
	_, err = r.acts.run(ctx, func(read context.Context) (actBinding, prepareAct, error) {
		u, a, err := s.facts(read, user)
		if err != nil {
			return actBinding{}, nil, err
		}
		if identity.NormalizeEmail(u.Email) != address {
			return actBinding{}, nil, ErrCredentialConflict
		}
		b := actBinding{actor: "bootstrap", target: u.ID, kind: "bootstrap.reconcile"}
		return b, func(prepare context.Context) (func(context.Context) error, error) {
			plan, err := s.planBootstrap(prepare, u, a)
			if err != nil {
				return nil, err
			}
			result = plan.result
			return func(tx context.Context) error {
				if err := s.writeBootstrap(tx, u, plan); err != nil {
					return err
				}
				if plan.patch.Empty() {
					return nil
				}
				return s.reportRecovery(tx, u, a)
			}, nil
		}, nil
	})
	if err != nil {
		return BootstrapResult{}, err
	}
	return result, nil
}

// createBootstrap commits the account, its password, the verifier and
// the personal space together. Re-enter through reconciliation on a race.
func (s *Service) createBootstrap(ctx context.Context) (BootstrapResult, error) {
	r := s.records
	id := uuid.NewString()
	declared := s.bootstrapAdminPassword
	result := BootstrapResult{}
	_, err := r.acts.run(ctx, func(read context.Context) (actBinding, prepareAct, error) {
		b := actBinding{actor: "bootstrap", target: id, kind: "bootstrap.create"}
		return b, func(prepare context.Context) (func(context.Context) error, error) {
			pw := declared
			status := identity.UserStatusActive
			if pw == "" {
				status = identity.UserStatusPendingPasswordChange
				temporary, raw, err := GenerateRandomToken(32)
				clear(raw)
				if err != nil {
					return nil, err
				}
				pw = temporary
			}
			now := s.now().UTC().Truncate(time.Millisecond)
			hash, err := s.passwords.Hash(prepare, id, pw)
			if err != nil {
				return nil, err
			}
			p := &identity.AccountProvenance{Marked: r.Armed(), StandIn: mfa.Anchors{}}

			p.SetPlatformRole(true, now)
			p.SetPassword(hash, bootstrapPassword(1, r.Armed()), now)
			if declared != "" {
				p.BootstrapVerifier, err = s.newVerifier(prepare, id, declared)
				if err != nil {
					return nil, err
				}
			}
			user := identity.User{ID: id, Email: s.bootstrapAdminEmail, Name: "Bootstrap admin",
				PasswordHash: hash, IsSuperAdmin: true, Status: status, CreatedAt: now, UpdatedAt: now, Provenance: p}
			return func(tx context.Context) error {
				result = BootstrapResult{}
				if declared == "" {
					count, err := s.store.UserCount(tx)
					if err != nil || count != 0 {
						return err
					}
				}
				if err := s.records.store.FencePolicy(tx, []string{"admin-primaries"}); err != nil {
					return err
				}
				u, err := s.store.CreateUser(tx, user)
				if err != nil {
					return err
				}
				space, err := s.createPersonalTeam(tx, u)
				if err != nil {
					return err
				}
				if _, err = s.store.PatchUser(tx, id, identity.UserPatch{DefaultOrgID: &space.orgID, DefaultTeamID: &space.team.ID}); err != nil {
					return err
				}
				if _, err = s.store.WriteCredential(tx, id, identity.CredentialWrite{
					IfVersion: &u.CredentialVersion, Advance: true, Standing: true, Protection: p.Marked,
				}); err != nil {
					return err
				}
				result = BootstrapResult{UserID: id, Created: true, Installed: true, Temporary: declared == ""}
				return nil
			}, nil
		}, nil
	})
	if err != nil {
		return BootstrapResult{}, err
	}
	return result, nil
}

func bootstrapPassword(version int64, designated bool) mfa.Credential {
	return mfa.Credential{ID: "password", Version: version, Method: mfa.KindPassword, Level: mfa.AAL1,
		Anchors: mfa.Anchors{}, Designated: designated}
}

type bootstrapPlan struct {
	result                BootstrapResult
	patch                 identity.UserPatch
	end, protect, advance bool
	// loss is the links the reconcile removes, nil when it removes none. The
	// transaction judges it: a provider's flag moves without the account.
	loss *mfa.ProtectionLoss
}

func (s *Service) planBootstrap(ctx context.Context, u identity.User, a mfa.Account) (bootstrapPlan, error) {
	r := s.records
	now := s.now().UTC().Truncate(time.Millisecond)
	p := u.Provenance.Clone()
	plan := bootstrapPlan{result: BootstrapResult{UserID: u.ID}}
	patch := &plan.patch
	if u.GrantRevocationPending != "" {
		empty := ""
		patch.GrantRevocationPending = &empty
		plan.end = true
	}
	declared := s.bootstrapAdminPassword
	switch {
	case declared != "":
		if err := s.judgeDeclaration(ctx, u, p, &plan, now); err != nil {
			return bootstrapPlan{}, err
		}
	case u.Status == identity.UserStatusPendingPasswordChange && !r.Armed() && r.noRecordsClaim.Load():
		temp, raw, err := GenerateRandomToken(32)
		clear(raw)
		if err != nil {
			return bootstrapPlan{}, err
		}
		hash, err := s.passwords.Hash(ctx, u.ID, temp)
		if err != nil {
			return bootstrapPlan{}, err
		}
		patch.PasswordHash = &hash
		p.SetPassword(hash, bootstrapPassword(p.Password.Version+1, false), now)
		plan.result.Temporary = true
		plan.result.Installed = true
		plan.end = true
	}
	if plan.result.Installed {
		patch.Lockout = &identity.UserLockout{}
	}
	if r.Armed() && (!a.Enrolled() || plan.result.Rotated) {
		if declared != "" {
			// judgeDeclaration checked all replaced verifiers before installing
			// or confirming the untainted declaration.
			p.Mark()
			p.Password.Designated = true
		} else if err := s.markBootstrap(ctx, u, p); err != nil {
			return bootstrapPlan{}, err
		}
	}
	if plan.end && len(p.Links) > 0 {
		// No proof of the account authorizes the removal.
		loss := mfa.ProtectionLoss{Cause: mfa.ProtectionBootstrap}
		for _, link := range slices.Clone(p.Links) {
			loss.Taken = append(loss.Taken, identity.LinkCredentialID(link.Provider, link.Subject))
			p.RemoveLink(link.Provider, link.Subject, false, now)
		}
		plan.loss = &loss
	}
	if !reflect.DeepEqual(p, u.Provenance) {
		patch.Provenance = p
	}
	plan.protect = plan.result.Rotated || p.Marked != u.Provenance.Marked || p.Password.Designated != u.Provenance.Password.Designated
	plan.advance = plan.end || plan.protect
	return plan, nil
}

// judgeDeclaration compares against the verifier read on admission,
// before writing its successor. A drift alone is not evidence of rotation.
func (s *Service) judgeDeclaration(ctx context.Context, u identity.User, p *identity.AccountProvenance, plan *bootstrapPlan, now time.Time) error {
	declared := s.bootstrapAdminPassword
	if err := s.checkReplaced(ctx, u, declared); err != nil {
		return err
	}
	open, same, err := s.readVerifier(ctx, u.ID, declared, p.BootstrapVerifier)
	if err != nil {
		return err
	}
	aligned, rewrite := false, ""
	if u.PasswordHash != "" {
		aligned, rewrite, err = s.ReviewPassword(ctx, u.ID, declared, u.PasswordHash)
		if err != nil && !unreadablePassword(err) {
			return err
		}
		aligned = aligned && err == nil && p.PasswordStamp.Matches("password", u.PasswordHash) && p.Password.Anchors != nil && len(p.Password.Anchors) == 0
	}
	patch := &plan.patch
	granting := !u.IsSuperAdmin || u.Status != identity.UserStatusActive
	rotation := open && !same || !open && (!aligned || granting)
	install := !aligned || rotation
	if !u.IsSuperAdmin {
		admin := true
		patch.IsSuperAdmin = &admin
		p.SetPlatformRole(true, now)
	}
	if u.Status != identity.UserStatusActive {
		active := identity.UserStatusActive
		patch.Status = &active
	}
	if install {
		hash, err := s.passwords.Hash(ctx, u.ID, declared)
		if err != nil {
			return err
		}
		patch.PasswordHash = &hash
		p.SetPassword(hash, bootstrapPassword(p.Password.Version+1, p.Marked), now)
	} else if rewrite != "" {
		if !p.RebindPassword(u.PasswordHash, rewrite) {
			return ErrCredentialConflict
		}
		patch.PasswordHash = &rewrite
	}
	if !same {
		verifier, err := s.newVerifier(ctx, u.ID, declared)
		if err != nil {
			return err
		}
		if rotation && p.BootstrapVerifier != "" {
			p.ReplacedVerifiers = append(p.ReplacedVerifiers, p.BootstrapVerifier)
		}
		p.BootstrapVerifier = verifier
	}
	plan.result.Installed = install
	plan.result.Rotated = rotation
	plan.end = plan.end || granting || install
	return nil
}

func (s *Service) writeBootstrap(ctx context.Context, u identity.User, plan bootstrapPlan) error {
	if plan.patch.Empty() {
		return nil
	}
	if err := s.records.store.FencePolicy(ctx, []string{"admin-primaries"}); err != nil {
		return err
	}
	live, before, err := s.facts(ctx, u)
	if err != nil {
		return err
	}
	prior, err := s.beforeFactsChange(ctx, live, before, mfa.PlatformScope())
	if err != nil {
		return err
	}
	current, err := s.store.WriteCredential(ctx, u.ID, identity.CredentialWrite{
		IfVersion: &u.CredentialVersion, Advance: plan.advance, Standing: plan.advance, Protection: plan.protect, RevokeTokens: plan.end,
	})
	if err != nil {
		return err
	}
	if current.Email != u.Email || current.Status != u.Status {
		return ErrCredentialConflict
	}
	patch := plan.patch
	patch.IfPasswordHash = &u.PasswordHash
	patch.IfProvenance = &u.Provenance
	patch.IfGrantRevocationPending = &u.GrantRevocationPending
	if plan.loss != nil {
		// Judged as the account stood, before any marking.
		out := before.AfterProtectionLoss(*plan.loss, s.now())
		if patch.Provenance = patch.Provenance.Clone(); patch.Provenance.Marked {
			out = out.Marked()
		}
		if err = s.writeProtectionLoss(ctx, u.ID, before, patch.Provenance, out); err != nil {
			return err
		}
	}
	if _, err = s.store.PatchUser(ctx, u.ID, patch); err != nil {
		return bootstrapConflict(err)
	}
	if plan.result.Rotated {
		if err = s.records.store.DeleteByUser(ctx, u.ID); err != nil {
			return err
		}
	}
	if plan.end {
		// The rows go before afterChange reads the account again: a row the
		// manifest no longer lists reads as a link older than the manifest.
		if err = s.endBootstrap(ctx, u.ID); err != nil {
			return err
		}
	}
	return s.afterChange(ctx, prior, mfa.UnprovedRemoval)
}

// ResealBootstrap preserves designation and writer time. A late arming
// callback may only rewrite the hash it actually read, never re-install
// the declaration it remembers.
func (s *Service) ResealBootstrap(ctx context.Context) error {
	if s.bootstrapAdminEmail == "" {
		return nil
	}
	r := s.records
	if r == nil {
		return errors.New("auth: bootstrap requires records")
	}
	return r.acts.runner.Run(ctx, func(tx context.Context) error {
		u, err := s.store.GetUserByEmail(tx, s.bootstrapAdminEmail)
		if errors.Is(err, identity.ErrNotFound) {
			return nil
		}
		if err != nil || u.PasswordHash == "" {
			return err
		}
		hash, err := s.ResealStoredPassword(tx, u.ID, u.PasswordHash)
		if err != nil || hash == "" {
			return err
		}
		patch := identity.UserPatch{PasswordHash: &hash, IfPasswordHash: &u.PasswordHash, IfProvenance: &u.Provenance}
		if p := u.Provenance.Clone(); p.RebindPassword(u.PasswordHash, hash) {
			patch.Provenance = p
		}
		if _, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{}); err != nil {
			return err
		}
		_, err = s.store.PatchUser(tx, u.ID, patch)
		return bootstrapConflict(err)
	})
}
