package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

type ResetResult struct {
	User      identity.User
	Temporary string `json:"-"`
	Replayed  bool
}

// HTTP services cannot select the operator lane by presenting an empty identity.
func NewOfflineRecovery(store identity.Store, sessions SessionStore, changes EmailChangeStore, records *Records, hash PasswordHashConfig, ring mfa.KeyRing, patWriter PATWriter) (*Service, error) {
	sealer, ok := ring.(secrets.KeyedSealer)
	if !ok || ring == nil || ring.CurrentKeyID() == "" || store == nil || sessions == nil || changes == nil || records == nil {
		return nil, errors.New("auth: offline recovery requires the identity store, session store, email change store, records and key ring")
	}
	passwords, err := NewPasswordHasher(PasswordHasherOptions{Config: hash, Sealer: sealer})
	if err != nil {
		return nil, err
	}
	return &Service{store: store, sessions: sessions, emailChanges: changes, records: records, passwords: passwords, writePAT: patWriter, devices: &deviceEnds{}, now: time.Now, offline: true}, nil
}

// AssumeRecords follows the offline ledger override's fleet check.
func (s *Service) AssumeRecords() error {
	if !s.offline {
		return ErrNotDerivable
	}
	return s.records.publish(s.now(), map[string]bool{})
}
func (s *Service) OfflineReset(ctx context.Context, email string) (ResetResult, error) {
	if !s.offline {
		return ResetResult{}, ErrNotDerivable
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	u, err := s.store.GetUserByEmail(ctx, identity.NormalizeEmail(email))
	if err != nil {
		return ResetResult{}, err
	}
	return s.reset(ctx, Identity{}, u)
}
func (s *Service) ResetAccount(ctx context.Context, actor Identity, target identity.User) (ResetResult, error) {
	if s.offline || actor.UserID == "" || actor.Credential == CredentialPAT && actor.UserID == target.ID {
		return ResetResult{}, ErrNotDerivable
	}
	return s.reset(ctx, actor, target)
}

type adminPlan struct {
	kind      string
	inputs    []string
	operation func(identity.User) mfa.Act
	write     identity.CredentialWrite
	disable   bool
	prepare   func(context.Context, identity.User) (func(context.Context, identity.User) error, error)
}

func (s *Service) adminAuthority(ctx context.Context, actor Identity, target identity.User, act mfa.Act) error {
	if s.offline {
		return nil
	}
	if !actor.IsSuperAdmin {
		return ErrNotDerivable
	}
	u, v, err := s.presentation(ctx, actor, mfa.PlatformScope(), mfa.Check)
	if err != nil {
		return err
	}
	if !u.IsSuperAdmin || v.Restricted() {
		return ErrNotDerivable
	}
	if target.ID == "" {
		return nil
	} // Access-only PAT removal.
	if act == mfa.AdminReset && !target.HasPlatformRole() {
		held, err := s.factorView().Credentials(ctx, target.ID)
		if err != nil {
			return err
		}
		if !s.RecordsArmed() || len(held) == 0 {
			act = ""
		}
	}
	if act != "" && actor.Credential != CredentialAccessToken {
		return ErrStepUp
	}
	kind := "admin-account"
	if act != "" {
		kind = string(act)
	}
	_, _, err = s.authorizeAction(ctx, actor, mfa.Action{Operation: kind, Target: target.ID, Category: mfa.Platform, Scope: mfa.PlatformScope(), Act: act})
	return err
}

func (s *Service) effectiveTarget(u identity.User) identity.User {
	if s.records == nil {
		return u
	}
	epoch := s.records.epoch.Load()
	if u.Provenance != nil && u.Provenance.PlatformRole != nil && !s.trustedStamp(u.Provenance.PlatformRole) {
		u.IsSuperAdmin = false
		return u
	}
	u.IsSuperAdmin = u.Provenance.EffectivePlatformRole(u.IsSuperAdmin, epoch != nil, epoch != nil && epoch.roles[u.ID])
	return u
}

// Do not return the transaction runner's retry signal when the target
// no longer matches admission. Replaying a fresh snapshot cannot restore
// the authority that this request originally exercised.
var errAdminTargetChanged = errors.New("auth: admin target changed after admission")

func adminTargetAdmission(ctx context.Context, actorID string, target identity.User) admission {
	a, ok := ctx.Value(targetKey{}).(admission)
	if actorID == target.ID {
		a, ok = ctx.Value(admissionKey{}).(admission)
	}
	if !ok {
		return admitted(target)
	}
	return a
}

func (s *Service) adminAct(ctx context.Context, actor Identity, target identity.User, p adminPlan) (bool, error) {
	if s.records == nil {
		return false, mfa.ErrRecordsDormant
	}
	if p.write.Advance {
		bounded, release, err := s.claimCredentialChange(ctx, target.ID)
		if err != nil {
			return false, err
		}
		defer release()
		ctx = bounded
	}
	actorID := actor.UserID
	if s.offline {
		actorID = "offline"
	}
	b := actBinding{actor: actorID, target: target.ID, kind: p.kind, inputs: p.inputs}
	initial := adminTargetAdmission(ctx, actorID, target)
	if initial.id != target.ID {
		return false, ErrNotDerivable
	}
	replayed, err := s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		before, err := s.store.GetUser(attempt, target.ID)
		if err != nil {
			return b, nil, err
		}
		if before.Status == identity.UserStatusErased {
			return b, nil, ErrAccountErased
		}
		if s.offline && before.Email != target.Email {
			return b, nil, ErrInvalidCredentials
		}
		// A matching receipt can explain the change itself. Only a new
		// write must still match the target seen at admission.
		changed := initial.status != before.Status || initial.admin != before.IsSuperAdmin || (!p.disable && initial.version != before.CredentialVersion)
		before = s.effectiveTarget(before)
		if err = s.adminAuthority(attempt, actor, before, ""); err != nil {
			return b, nil, err
		}
		return b, func(pre context.Context) (func(context.Context) error, error) {
			if changed {
				return nil, errAdminTargetChanged
			}
			if err := s.adminAuthority(pre, actor, before, p.operation(before)); err != nil {
				return nil, err
			}
			write, err := p.prepare(pre, before)
			if err != nil {
				return nil, err
			}
			return func(tx context.Context) error {
				w := p.write
				if !p.disable {
					w.IfVersion = &before.CredentialVersion
				}
				targetFirst := target.ID != actorID || p.disable
				var live identity.User
				var err error
				if targetFirst {
					live, err = s.store.WriteCredential(tx, target.ID, w)
				} else {
					live, err = s.store.GetUser(tx, target.ID)
				}
				if err != nil {
					return err
				}
				live = s.effectiveTarget(live)
				if live.IsSuperAdmin != before.IsSuperAdmin || live.Status != before.Status || s.offline && live.Email != target.Email {
					// A simultaneous status or role edit can leave the version unchanged.
					// Recheck the receipt before admitting another write.
					return ErrCredentialConflict
				}
				if err = s.adminAuthority(tx, actor, live, p.operation(live)); err != nil {
					return err
				}
				var prior policyState
				if p.operation(live) == mfa.AdminReset || p.operation(live) == mfa.WritePlatformRole {
					if err = s.records.store.FencePolicy(tx, []string{"admin-primaries"}); err != nil {
						return err
					}
					prior, err = s.beforeChange(tx, live, mfa.PlatformScope())
					if err != nil {
						return err
					}
				}
				if err = write(tx, live); err != nil {
					return err
				}
				if err = s.afterChange(tx, prior, mfa.UnprovedRemoval); err != nil {
					return err
				}
				if s.offline {
					return nil
				}
				if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
					return ErrTokenExpired
				}
				if targetFirst {
					w = identity.CredentialWrite{}
				}
				return s.touch(tx, actor, w)
			}, nil
		}, nil
	})
	if errors.Is(err, errAdminTargetChanged) {
		return false, ErrCredentialConflict
	}
	return replayed, err
}

func (s *Service) reset(ctx context.Context, actor Identity, target identity.User) (ResetResult, error) {
	if s.records == nil {
		return ResetResult{}, mfa.ErrRecordsDormant
	}
	var result ResetResult
	armed := s.records.Armed()
	plan := adminPlan{kind: "admin-reset", operation: func(identity.User) mfa.Act { return mfa.AdminReset },
		write: identity.CredentialWrite{Advance: true, Protection: armed, DisableTokens: armed}}
	if s.offline {
		plan.kind = "offline-reset"
		plan.inputs = []string{target.Email}
	}
	plan.prepare = func(pre context.Context, u identity.User) (func(context.Context, identity.User) error, error) {
		if !s.offline && s.PasswordManaged(u.Email) {
			return nil, ErrPasswordManaged
		}
		temporary := rand.Text()
		hash, err := s.passwords.Hash(pre, u.ID, temporary)
		if err != nil {
			return nil, err
		}
		return func(tx context.Context, live identity.User) error {
			if s.records.Armed() != armed {
				return ErrCredentialConflict
			}
			current, account, err := s.facts(tx, live)
			if err != nil {
				return err
			}
			p := current.Provenance.Clone()
			p.SetPassword(hash, bootstrapPassword(p.Password.Version+1, armed), s.now())
			if armed {
				p.Marked, p.Sticky, p.FlagKept = true, false, nil
				if err = s.records.store.DeleteByUser(tx, u.ID); err != nil {
					return err
				}
			}
			status := identity.UserStatusPendingPasswordChange
			if current.Status == identity.UserStatusDisabled {
				status = current.Status
			}
			updated, err := s.store.PatchUser(tx, current.ID, identity.UserPatch{Status: &status, PasswordHash: &hash, Provenance: p, IfProvenance: &current.Provenance, Lockout: &identity.UserLockout{}})
			if err != nil {
				return err
			}
			if _, err = s.raiseInTransaction(tx, current.ID, false); err != nil {
				return err
			}
			result = ResetResult{User: updated, Temporary: temporary}
			return s.reportRecovery(tx, updated, account)
		}, nil
	}
	done, err := s.adminAct(ctx, actor, target, plan)
	if err != nil || done {
		return ResetResult{Replayed: done}, err
	}
	return result, nil
}

func (s *Service) ChangeAccount(ctx context.Context, actor Identity, target identity.User, patch identity.UserPatch) (identity.User, bool, error) {
	if s.RecordsEnabled() && patch.Status != nil && *patch.Status == identity.UserStatusDisabled && patch.Name == nil && patch.Email == nil && patch.IsSuperAdmin == nil {
		return s.removeAccountAccess(ctx, actor, target, true)
	}
	var updated identity.User
	p := adminPlan{kind: "edit-account", write: identity.CredentialWrite{Advance: patch.Email != nil}}
	if patch.Name != nil {
		p.inputs = append(p.inputs, "name", *patch.Name)
	}
	if patch.Email != nil {
		p.inputs = append(p.inputs, "email", identity.NormalizeEmail(*patch.Email))
	}
	if patch.IsSuperAdmin != nil {
		p.inputs = append(p.inputs, "role", strconv.FormatBool(*patch.IsSuperAdmin))
	}
	if patch.Status != nil {
		p.inputs = append(p.inputs, "status", string(*patch.Status))
		p.disable = *patch.Status == identity.UserStatusDisabled && patch.Email == nil
	}
	p.operation = func(u identity.User) mfa.Act {
		switch {
		case patch.IsSuperAdmin != nil:
			return mfa.WritePlatformRole
		case u.HasPlatformRole() && patch.Status != nil:
			return mfa.ChangeAdminStatus
		case u.HasPlatformRole() && patch.Email != nil:
			return mfa.ChangeAdminAddress
		}
		return ""
	}
	p.prepare = func(_ context.Context, before identity.User) (func(context.Context, identity.User) error, error) {
		return func(tx context.Context, u identity.User) error {
			q := identity.UserPatch{Name: patch.Name, IsSuperAdmin: patch.IsSuperAdmin, Status: patch.Status}
			if patch.Email != nil {
				moved, err := s.PrepareEmailChangeByAdmin(tx, u, *patch.Email)
				if err != nil {
					return err
				}
				// A code mailed to the address left is dead; a hold on the
				// mailbox and a carried mailbox proof are not (ADR-191 §2,
				// "whichever address the account holds").
				if err = s.endMailedCodes(tx, u.ID); err != nil {
					return err
				}
				q.Email, q.IfEmail = moved.Email, moved.IfEmail
			}
			if patch.IsSuperAdmin != nil {
				row, _, err := s.facts(tx, u)
				if err != nil {
					return err
				}
				q.Provenance = row.Provenance.Clone()
				q.IfProvenance = &row.Provenance
				q.Provenance.SetPlatformRole(*patch.IsSuperAdmin, s.now())
			}
			var err error
			updated, err = s.store.PatchUser(tx, u.ID, q)
			if err != nil {
				return err
			}
			if q.Status != nil && *q.Status == identity.UserStatusDisabled && before.Status != identity.UserStatusDisabled {
				if _, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{RevokeTokens: true}); err != nil {
					return err
				}
				return s.endSessionAccess(tx, u.ID, mfa.ProtectionDisable)
			}
			return nil
		}, nil
	}
	done, err := s.adminAct(ctx, actor, target, p)
	if err != nil || done {
		return identity.User{}, done, err
	}
	return updated, false, nil
}

func (s *Service) endSessionAccess(ctx context.Context, id string, why mfa.ProtectionCause) error {
	if _, err := s.raiseInTransaction(ctx, id, true); err != nil {
		return err
	}
	if _, err := s.removeSessionLinks(ctx, identity.User{ID: id}, "", s.now().UTC(), why, nil); err != nil {
		return err
	}
	if _, err := s.store.DeletePendingSessionInvitations(ctx, id); err != nil {
		return err
	}
	if _, err := s.devices.account(ctx, id, s.now().UTC()); err != nil {
		return err
	}
	if s.writePAT != nil {
		_, err := s.writePAT.RevokeAllByUser(ctx, id, s.now().UTC())
		return err
	}
	return nil
}
func (s *Service) EndOtherSessions(ctx context.Context, actor Identity, target identity.User) (bool, error) {
	if actor.UserID == target.ID {
		return false, ErrNotDerivable
	}
	_, done, err := s.removeAccountAccess(ctx, actor, target, false)
	return done, err
}

func (s *Service) removeAccountAccess(ctx context.Context, actor Identity, target identity.User, disable bool) (identity.User, bool, error) {
	if !s.RecordsEnabled() || !actor.IsSuperAdmin || s.offline {
		return identity.User{}, false, ErrNotDerivable
	}
	op := func(u identity.User) mfa.Act {
		if !disable {
			return mfa.EndOtherSessions
		}
		if u.HasPlatformRole() {
			return mfa.ChangeAdminStatus
		}
		return ""
	}
	initial := adminTargetAdmission(ctx, actor.UserID, target)
	if initial.id != target.ID {
		return identity.User{}, false, ErrNotDerivable
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	before := s.effectiveTarget(target)
	if err := s.adminAuthority(ctx, actor, before, op(before)); err != nil {
		return identity.User{}, false, err
	}
	r := accessRemoval{actor: actor.UserID, account: target.ID, target: target.ID, kind: "end-sessions"}
	if disable {
		r.kind = "disable-account"
		r.ended = func(ctx context.Context, majority bool) (bool, error) {
			return s.store.AccountDisabled(ctx, target.ID, majority)
		}
	}
	var updated identity.User
	r.remove = func(tx context.Context, _ time.Time) error {
		live, err := s.store.WriteCredential(tx, target.ID, identity.CredentialWrite{Standing: !disable, RevokeTokens: true})
		if err != nil {
			return err
		}
		if disable && live.Status == identity.UserStatusDisabled {
			return errAccessEnded
		}
		if initial.admin != live.IsSuperAdmin || initial.status != live.Status {
			return errAdminTargetChanged
		}
		live = s.effectiveTarget(live)
		if live.IsSuperAdmin != before.IsSuperAdmin {
			return errAdminTargetChanged
		}
		if err = s.adminAuthority(tx, actor, live, op(live)); err != nil {
			return err
		}
		updated = live
		if disable {
			status := identity.UserStatusDisabled
			updated, err = s.store.PatchUser(tx, live.ID, identity.UserPatch{Status: &status})
			if err != nil {
				return err
			}
		}
		why := mfa.ProtectionSignOut
		if disable {
			why = mfa.ProtectionDisable
		}
		if err = s.endSessionAccess(tx, live.ID, why); err != nil {
			return err
		}
		if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
			return ErrTokenExpired
		}
		if actor.UserID == live.ID {
			return nil
		}
		return s.touch(tx, actor, identity.CredentialWrite{})
	}
	replayed, err := s.removeAccess(ctx, r)
	if errors.Is(err, errAdminTargetChanged) {
		return identity.User{}, false, ErrCredentialConflict
	}
	if err != nil {
		return identity.User{}, false, err
	}
	return updated, replayed, nil
}
