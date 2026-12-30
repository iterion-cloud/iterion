package auth

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Only the original, locally confirmed removal is counted. An already
// ended target has no new act and must not move any clock or counter.
var (
	errAccessEnded    = errors.New("auth: access already ended")
	errAppliedLocally = errors.New("auth: access removed on the primary without majority acknowledgement")
)

// RemovalApplied distinguishes an ending confirmed on the primary from
// an unknown commit. The latter must not be reported as effective.
func RemovalApplied(err error) bool { return errors.Is(err, errAppliedLocally) }

// SetRemovalCounter wires a bounded-cardinality metric before serving.
func (s *Service) SetRemovalCounter(counter func(kind string)) { s.removalCounter = counter }

type accessRemoval struct {
	actor, account, kind, target string
	inputs                       []string
	ended                        func(context.Context, bool) (bool, error)
	remove                       func(context.Context, time.Time) error
}

func (s *Service) removeAccess(ctx context.Context, r accessRemoval) (bool, error) {
	if ActID(ctx) == "" {
		var err error
		ctx, err = WithActID(ctx, "")
		if err != nil {
			return false, err
		}
	}
	acts := s.records.acts
	b := actBinding{actor: r.actor, target: r.account, kind: r.kind, inputs: append([]string{r.target}, r.inputs...)}
	var issued bool
	var at time.Time
	replayed, err := acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		issued = false
		return b, func(read context.Context) (func(context.Context) error, error) {
			if r.ended != nil {
				ended, err := r.ended(read, false)
				if err != nil {
					return nil, err
				}
				if ended {
					return nil, errAccessEnded
				}
			}
			return func(tx context.Context) error {
				at = s.now().UTC()
				if err := r.remove(tx, at); err != nil {
					return err
				}
				issued = true
				return nil
			}, nil
		}, nil
	})
	if !errors.Is(err, ErrCredentialNotDurable) && !errors.Is(err, errAccessEnded) {
		return replayed, err
	}
	// Never replay the callback to discover what an uncertain commit
	// did. Give the primary a fresh, bounded read after the commit's
	// deadline and validate the binding before reporting success.
	bound := acts.timeout
	if bound <= 0 {
		bound = DefaultActTimeout
	}
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), bound)
	defer cancel()
	// A stalled majority snapshot must leave time for local proof.
	majorityProbe, stop := context.WithTimeout(probe, bound/2)
	defer stop()
	for _, majority := range []bool{true, false} {
		read := probe
		if majority {
			read = majorityProbe
		}
		found := false
		if errors.Is(err, errAccessEnded) {
			if r.ended == nil {
				return true, ErrCredentialNotDurable
			}
			var readErr error
			found, readErr = r.ended(read, majority)
			if readErr != nil {
				continue
			}
		} else {
			record, ok, readErr := acts.history.lookup(read, ActID(ctx), majority)
			if readErr != nil || !ok {
				continue
			}
			if err := acts.validateBinding(record, ActID(ctx), b); err != nil {
				return false, err
			}
			found = true
		}
		if !found {
			continue
		}
		if majority {
			return !issued, nil
		}
		if issued {
			if s.logger != nil {
				s.logger.Error("auth: access removal not durable account=%s kind=%s target=%s at=%s", r.account, r.kind, r.target, at.Format(time.RFC3339Nano))
			}
			if s.removalCounter != nil {
				s.removalCounter(r.kind)
			}
		}
		return !issued, errAppliedLocally
	}
	return false, ErrCredentialNotDurable
}

// A lineage is ended by a lineage record or a later account generation.
// The comparison uses the same primary for both concerns.
func (s *Service) lineageEnded(ctx context.Context, session Session, majority bool) (bool, error) {
	if majority {
		if store, ok := s.sessions.(*MongoSessionStore); ok {
			copy := *store
			copy.revocations = store.revocations.Clone(options.Collection().SetReadConcern(readconcern.Majority()))
			return copy.SessionRevoked(ctx, session)
		}
	}
	return s.sessions.SessionRevoked(ctx, session)
}

func (s *Service) endLineage(ctx context.Context, session Session, reuse bool) error {
	id, lineage := session.UserID, session.lineage()
	kind := "logout"
	legacy := reuse && session.LineageID == ""
	if reuse {
		kind = "reuse"
		// A refresh-reuse detection raises the clone warning signal for the
		// account until a full proven sign-in clears it or the window ends.
		s.RaiseCloneWarning(ctx, id, s.now())
	}
	if legacy {
		kind = "legacy_reuse"
	}
	already := func(ctx context.Context, majority bool) (bool, error) {
		ended, err := s.lineageEnded(ctx, session, majority)
		if err != nil || !ended || !reuse {
			return ended, err
		}
		// A retired lineage can still have a removable settings link.
		// Count only a link the store would actually remove.
		u, err := s.store.GetUser(ctx, id)
		if errors.Is(err, identity.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		links, err := s.store.ListOIDCLinksByUser(ctx, id)
		if err != nil {
			return false, err
		}
		removable := 0
		for _, l := range links {
			if l.SessionLineage != "" && (legacy || l.SessionLineage == lineage) {
				removable++
			}
		}
		if u.PasswordHash == "" && removable > 0 && removable == len(links) {
			removable--
		}
		return removable == 0, nil
	}
	_, err := s.removeAccess(ctx, accessRemoval{actor: id, account: id, kind: kind, target: lineage, ended: already, remove: func(tx context.Context, at time.Time) error {
		// First operation of the transaction, before opening a read
		// snapshot. An already-ended result aborts this tentative write.
		u, err := s.store.WriteCredential(tx, id, identity.CredentialWrite{Standing: true})
		if err != nil {
			return err
		}
		if done, err := already(tx, false); err != nil {
			return err
		} else if done {
			return errAccessEnded
		}
		if legacy {
			if _, err := s.raiseInTransaction(tx, id, true); err != nil {
				return err
			}
			if _, err := s.store.DeletePendingSessionInvitations(tx, id); err != nil {
				return err
			}
			_, err := s.removeSessionLinks(tx, u, "", at, mfa.ProtectionReuse, nil)
			return err
		}
		if err := s.sessions.RecordLineageRevocation(tx, id, lineage, at); err != nil {
			return err
		}
		if _, err := s.sessions.RevokeLineageSessions(tx, id, lineage, at); err != nil {
			return err
		}
		if reuse {
			_, err = s.removeSessionLinks(tx, u, lineage, at, mfa.ProtectionReuse, nil)
		}
		return err
	}})
	return err
}

// Resolve the difference inside the transaction. A passwordless account
// keeps its oldest required sign-in link and no removal is recorded for it.
// action is the account's own act, whose proofs authorize the removal; nil
// leaves it unproved.
func (s *Service) removeSessionLinks(tx context.Context, u identity.User, lineage string, at time.Time, why mfa.ProtectionCause, action *mfa.Request) (int64, error) {
	// Resolve every older credential while its last provider link is
	// still visible. The actor check may already have staged annotations
	// in this transaction, so keep its fresh account image for the CAS.
	u, account, err := s.facts(tx, u)
	if err != nil {
		return 0, err
	}
	before, err := s.store.ListOIDCLinksByUser(tx, u.ID)
	if err != nil {
		return 0, err
	}
	var prior policyState
	if len(before) > 0 {
		prior, err = s.beforeFactsChange(tx, u, account, mfa.AccountScope())
		if err != nil {
			return 0, err
		}
	}
	n, err := s.store.DeleteSessionOIDCLinks(tx, u.ID, lineage)
	if err != nil || n == 0 {
		return n, err
	}
	remaining, err := s.store.ListOIDCLinksByUser(tx, u.ID)
	if err != nil {
		return 0, err
	}
	kept := map[[2]string]bool{}
	for _, l := range remaining {
		kept[[2]string{l.Provider, l.ProviderUserID}] = true
	}
	var removed []identity.OIDCLink
	loss := mfa.ProtectionLoss{Cause: why}
	for _, l := range before {
		if kept[[2]string{l.Provider, l.ProviderUserID}] {
			continue
		}
		removed = append(removed, l)
		loss.Taken = append(loss.Taken, identity.LinkCredentialID(l.Provider, l.ProviderUserID))
		if action != nil {
			excludeLink(&action.Action, account, l.Provider)
		}
	}
	cause := mfa.UnprovedRemoval
	if action != nil {
		action.ExcludeProviders, action.ExcludeAnchors = action.Action.ExcludeProviders, action.Action.ExcludeAnchors
		v, err := evaluateAction(*action)
		if err != nil {
			return 0, err
		}
		if loss.Authority = v.Authority(); loss.Authority.Met {
			cause = mfa.ProvedRemoval
		}
	}
	p := u.Provenance.Clone()
	if p == nil {
		p = &identity.AccountProvenance{}
	}
	for _, l := range removed {
		p.RemoveLink(l.Provider, l.ProviderUserID, loss.Authority.Met, at)
	}
	if err = s.writeProtectionLoss(tx, u.ID, account, p, account.AfterProtectionLoss(loss, at)); err != nil {
		return n, err
	}
	_, err = s.store.PatchUser(tx, u.ID, identity.UserPatch{Provenance: p, IfProvenance: &u.Provenance})
	if err == nil {
		// A removed link may have protected the account, whose protection
		// version moves with it.
		_, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{Protection: true})
	}
	if err == nil {
		err = s.afterChange(tx, prior, cause)
	}
	if err == nil {
		err = s.reportRecovery(tx, u, account)
	}
	return n, err
}

func (s *Service) endAccountAccess(ctx context.Context, id string, pats PATRevoker) (MintedEnd, error) {
	actor, ok := FromContext(ctx)
	if !ok || actor.UserID == "" {
		return MintedEnd{}, ErrTokenInvalid
	}
	var end MintedEnd
	replay, err := s.removeAccess(ctx, accessRemoval{actor: actor.UserID, account: id, kind: "sign_out_everywhere", target: id, remove: func(tx context.Context, at time.Time) error {
		end = MintedEnd{}
		u, err := s.store.WriteCredential(tx, id, identity.CredentialWrite{Standing: true})
		if err != nil {
			return err
		}
		acting, v, err := s.StandingFor(tx, actor, mfa.RevokeAccess)
		if err != nil {
			return err
		}
		if actor.UserID != id && (!acting.IsSuperAdmin || !actor.IsSuperAdmin || v.Restricted()) {
			return ErrNotDerivable
		}
		// Keep the pre-removal inventory. The store decides which link must
		// survive. Only the exact difference asks for proof, in this transaction.
		var request *mfa.Request
		if actor.Credential == CredentialPAT && s.StepUpArmed() {
			return ErrPATPolicy
		}
		if actor.UserID == id && s.StepUpArmed() {
			_, r, _, _, err := s.actionRequest(tx, actor, accountAction("sign-out-everywhere", id))
			if err != nil {
				return err
			}
			request = &r
			// Before the raise, which ends every receipt of the account. A
			// restricted session removes no link: its refusal comes below.
			if !v.Restricted() {
				if err := s.consumeLinkProofs(tx, r, mfa.LinkProofFor{Purpose: mfa.ForSignOutEverywhere, Target: id}, ""); err != nil {
					return err
				}
			}
		} else if actor.UserID != id {
			if _, _, err = s.platformAction(tx, actor, "end-account-access", id); err != nil {
				return err
			}
		}
		if _, err = s.store.WriteCredential(tx, id, identity.CredentialWrite{RevokeTokens: true}); err != nil {
			return err
		}
		if _, err = s.raiseInTransaction(tx, id, true); err != nil {
			return err
		}
		if end.SSOLinks, err = s.removeSessionLinks(tx, u, "", at, mfa.ProtectionSignOut, request); err != nil {
			return err
		}
		if v.Restricted() && end.SSOLinks != 0 {
			return errAccountRestricted
		}
		if end.Invitations, err = s.store.DeletePendingSessionInvitations(tx, id); err != nil {
			return err
		}
		if end.Devices, err = s.devices.account(tx, id, at); err != nil {
			return err
		}
		if pats != nil {
			if end.PATs, err = pats.RevokeAllByUser(tx, id, at); err != nil {
				return err
			}
		}
		if id != actor.UserID {
			return s.touch(tx, actor, identity.CredentialWrite{})
		}
		return nil
	}})
	if replay {
		end = MintedEnd{}
	}
	if err != nil && !RemovalApplied(err) {
		return MintedEnd{}, err
	}
	end.Raised = true
	return end, err
}

// PATRemover is the conditional, row-first write and its independent
// durability read. Disabling and permanent revocation are distinct.
type PATRemover interface {
	Revoke(context.Context, string, time.Time) error
	Disable(context.Context, string, time.Time) error
	EndAccess(ctx context.Context, id, owner string, disable bool, at time.Time) (bool, error)
	AccessEnded(ctx context.Context, id, owner string, disable, majority bool) (bool, error)
}

func (s *Service) RemovePAT(ctx context.Context, store PATRemover, actor Identity, owner, id string, disable bool) (bool, error) {
	if actor.UserID != owner && !actor.IsSuperAdmin {
		return false, ErrNotDerivable
	}
	if s.records == nil || actor.Credential == CredentialDevMode {
		if disable {
			return false, store.Disable(ctx, id, s.now().UTC())
		}
		return false, store.Revoke(ctx, id, s.now().UTC())
	}
	kind := "revoke_pat"
	if disable {
		kind = "disable_pat"
	}
	return s.removeAccess(ctx, accessRemoval{actor: actor.UserID, account: owner, kind: kind, target: id,
		ended: func(ctx context.Context, majority bool) (bool, error) {
			return store.AccessEnded(ctx, id, owner, disable, majority)
		},
		remove: func(tx context.Context, at time.Time) error {
			changed, err := store.EndAccess(tx, id, owner, disable, at)
			if err != nil {
				return err
			}
			if !changed {
				return errAccessEnded
			}
			// Self-revocation ends the actor itself. The row just written
			// was the live one; it cannot pass a post-revocation check.
			if actor.Credential == CredentialPAT && actor.CredentialID == id && actor.UserID == owner {
				return nil
			}
			if actor.UserID != owner {
				if err := s.adminAuthority(tx, actor, identity.User{}, ""); err != nil {
					return err
				}
			} else if _, _, err := s.StandingFor(tx, actor, mfa.RevokeAccess); err != nil {
				return err
			}
			return s.touch(tx, actor, identity.CredentialWrite{})
		},
	})
}
