package auth

import (
	"context"
	"errors"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"slices"
)

// Setup is inseparable from the first sign-in method. No reader can
// mistake it for a fieldless credential left behind by a legacy writer.
func (s *Service) createWithPrimary(ctx context.Context, u identity.User, link *identity.OIDCLink) (identity.User, error) {
	if !s.RecordsEnabled() {
		created, err := s.store.CreateUser(ctx, u)
		if err == nil && link != nil {
			err = s.store.UpsertOIDCLink(ctx, *link)
		}
		return created, err
	}
	if err := s.refuseDeclaredRegistration(u.Email); err != nil {
		return identity.User{}, err
	}
	var created identity.User
	acts := s.records.acts
	err := credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
		return acts.runner.Run(attempt, func(tx context.Context) error {
			now := s.now().UTC()
			p := &identity.AccountProvenance{}
			p.SetPlatformRole(false, now)
			resolvedPassword(u, p, now, now, true)
			if link != nil {
				l := *link
				if _, err := s.store.GetOIDCLink(tx, l.Provider, l.ProviderUserID); !errors.Is(err, identity.ErrNotFound) {
					if err != nil {
						return err
					}
					return ErrLinkAlreadyOwned
				}
				anchor, rec, err := s.linkAnchor(tx, u, l.Provider)
				if err != nil {
					return err
				}
				c := historicLink(l, l.CreatedAt, anchor)
				l.Provenance = l.BindLink(c, now)
				p.RecordLink(l, now, s.birthCursor(mfa.Account{}, rec))
				if err = s.store.UpsertOIDCLink(tx, l); err != nil {
					return err
				}
			}
			u.Provenance = p
			var err error
			created, err = s.store.CreateUser(tx, u)
			return err
		})
	})
	if err != nil {
		return identity.User{}, err
	}
	return created, nil
}

// linkAnchor is the anchor a link of provider carries, and the trust record
// it is born under (birthTrust): the zero record where none is kept.
func (s *Service) linkAnchor(tx context.Context, u identity.User, provider string) (string, mfa.ProviderTrust, error) {
	b := s.records.backfill
	b.configure()
	e, err := readEvidence(tx, s.store, b.Evidence, u)
	if err != nil {
		return "", mfa.ProviderTrust{}, err
	}
	anchor := e.anchor(provider)
	if b.Evidence == nil {
		return anchor, mfa.ProviderTrust{}, nil
	}
	rec, err := s.birthTrust(tx, b.Evidence.Trust(), providerKey(provider, anchor))
	return anchor, rec, err
}

func (s *Service) autoLink(ctx context.Context, l identity.OIDCLink) error {
	if !s.RecordsEnabled() {
		return s.store.UpsertOIDCLink(ctx, l)
	}
	_, err := s.linkAct(ctx, Identity{}, l, false, nil)
	return err
}

func (s *Service) connect(ctx context.Context, ext oidc.ExternalUser, actor Identity) (LinkWrite, error) {
	if start, ok := ctx.Value(linkStartKey{}).(resumedLink); ok {
		if start.user != actor.UserID || start.root != actor.SessionLineage || start.generation != actor.SessionGeneration || start.provider != ext.Provider {
			return LinkWrite{}, ErrNotDerivable
		}
		actor.ExpiresAt = start.AccessExpires
	} else if s.StepUpArmed() {
		return LinkWrite{}, ErrNotDerivable
	}
	if actor.SessionLineage == "" || actor.UserID == "" {
		return LinkWrite{}, ErrTokenInvalid
	}
	l := identity.OIDCLink{UserID: actor.UserID, Provider: ext.Provider, ProviderUserID: ext.Subject, CreatedAt: s.now().UTC(), Email: identity.NormalizeEmail(ext.Email), SessionLineage: actor.SessionLineage, WriterGeneration: actor.SessionGeneration}
	nonce, err := WithActID(ctx, "")
	if err != nil {
		return LinkWrite{}, err
	}
	w := LinkWrite{flow: ActID(nonce), ext: ext, userID: actor.UserID, lineage: actor.SessionLineage}
	w.Created, err = s.linkAct(ctx, actor, l, false, &w)
	return w, err
}

func (s *Service) linkAct(ctx context.Context, actor Identity, l identity.OIDCLink, unlink bool, flow *LinkWrite) (bool, error) {
	id := l.UserID
	auto := actor.UserID == ""
	if id == "" || l.Provider == "" || l.ProviderUserID == "" || auto && unlink || !auto && actor.UserID != id {
		return false, ErrNotDerivable
	}
	ctx, release, err := s.claimCredentialChange(ctx, id)
	if err != nil {
		return false, err
	}
	defer release()
	kind := "sso-link"
	if unlink {
		kind = "sso-unlink"
	} else if auto {
		kind = "sso-auto-link"
	}
	b := actBinding{actor: id, target: id, kind: kind, inputs: []string{l.Provider, l.ProviderUserID, l.SessionLineage}}
	// The request is zero, and owes no link proof, for the two writes no
	// step-up authorizes: an auto-link and a restricted relink.
	check := func(ctx context.Context) (identity.User, mfa.Request, mfa.Verdict, error) {
		var none mfa.Request
		if auto {
			u, err := s.store.GetUser(ctx, id)
			if err != nil {
				return identity.User{}, none, mfa.Verdict{}, err
			}
			if u.Email != l.Email {
				return identity.User{}, none, mfa.Verdict{}, ErrLinkRequiresConsent
			}
			return u, none, mfa.Verdict{}, ssoRefusal(u)
		}
		u, v, err := s.presentation(ctx, actor, mfa.AccountScope(), mfa.Check)
		if err != nil {
			return identity.User{}, none, v, err
		}
		start, started := ctx.Value(linkStartKey{}).(resumedLink)
		if !unlink && !started && s.StepUpArmed() {
			return identity.User{}, none, v, ErrNotDerivable
		}
		if started && u.StandingStamp != start.StandingStamp {
			return identity.User{}, none, v, ErrSessionRevoked
		}
		if v.Restricted() && (unlink || !restrictedRelink(u, v, l)) {
			return identity.User{}, none, v, errAccountRestricted
		}
		if !v.Restricted() {
			action := accountAction(kind, l.Provider)
			if unlink {
				_, a, err := s.facts(ctx, u)
				if err != nil {
					return identity.User{}, none, mfa.Verdict{}, err
				}
				excludeLink(&action, a, l.Provider)
			}
			return s.authorizeRequest(ctx, actor, action)
		}
		return u, none, v, nil
	}
	initial, has := ctx.Value(admissionKey{}).(admission)
	changed := false
	replay, err := s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		u, _, _, err := check(attempt)
		if err != nil {
			return b, nil, err
		}
		version := u.CredentialVersion
		if has && !auto {
			if initial.id != id {
				return b, nil, ErrTokenInvalid
			}
			version = initial.version
			has = false
		}
		return b, func(context.Context) (func(context.Context) error, error) {
			return func(tx context.Context) error {
				changed = false
				live, r, v, err := check(tx)
				if err != nil {
					return err
				}
				live, a, err := s.facts(tx, live)
				if err != nil {
					return err
				}
				if live.CredentialVersion != version {
					return ErrCredentialConflict
				}
				prior, err := s.beforeFactsChange(tx, live, a, mfa.AccountScope())
				if err != nil {
					return err
				}
				p := live.Provenance.Clone()
				if unlink {
					taken := identity.LinkCredentialID(l.Provider, l.ProviderUserID)
					if err = s.consumeLinkProofs(tx, r, mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: l.Provider}, taken); err != nil {
						return err
					}
					if err = s.unlink(tx, id, l.Provider, l.ProviderUserID); err != nil {
						return err
					}
					p.RemoveLink(l.Provider, l.ProviderUserID, v.Authority().Met, s.now())
					out := a.AfterProtectionLoss(mfa.ProtectionLoss{Taken: []string{taken}, Authority: v.Authority(), Cause: mfa.ProtectionUnlink}, s.now())
					if err = s.writeProtectionLoss(tx, id, a, p, out); err != nil {
						return err
					}
				} else {
					changed, err = s.recordLink(tx, live, r, a, p, l, v, auto, flow)
					if err != nil || !changed {
						return err
					}
				}
				if _, err = s.store.PatchUser(tx, id, identity.UserPatch{Provenance: p, IfProvenance: &live.Provenance}); err != nil {
					return err
				}
				if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
					return ErrTokenExpired
				}
				cause := mfa.UnprovedRemoval
				if unlink && v.Authority().Met {
					cause = mfa.ProvedRemoval
				}
				if err = s.afterChange(tx, prior, cause); err != nil {
					return err
				}
				if flow != nil && !unlink && flow.ext.Proof != nil {
					c, current, err := s.primaryFacts(tx, live, identity.LinkCredentialID(l.Provider, l.ProviderUserID))
					if err != nil {
						return err
					}
					proof, err := s.linkProof(c, current.IdPTrust[c.ID], flow.ext, s.now())
					if err != nil {
						return err
					}
					if err = s.recordCallbackEvidence(tx, id, current, proof); err != nil {
						return err
					}
				}
				if err := s.reportRecovery(tx, live, a); err != nil {
					return err
				}
				return s.touch(tx, Identity{UserID: id, Credential: actor.Credential, CredentialID: actor.CredentialID}, identity.CredentialWrite{Advance: true, IfVersion: &version, Protection: true})
			}, nil
		}, nil
	})
	return !replay && err == nil && changed, err
}

func (s *Service) recordLink(ctx context.Context, u identity.User, r mfa.Request, a mfa.Account, p *identity.AccountProvenance, l identity.OIDCLink, v mfa.Verdict, auto bool, flow *LinkWrite) (bool, error) {
	if flow != nil {
		flow.prior, flow.priorEntry = nil, nil
	}
	existing, err := s.store.GetOIDCLink(ctx, l.Provider, l.ProviderUserID)
	if err == nil {
		if existing.UserID != l.UserID {
			return false, ErrLinkAlreadyOwned
		}
		void, err := s.linkVoid(ctx, existing)
		if err != nil || !void {
			return false, err
		}
		if auto {
			return false, ErrLinkRequiresConsent
		}
		l.CreatedAt = existing.CreatedAt
		if flow != nil {
			flow.prior, flow.priorEntry = &existing, p.LinkEntry(l.Provider, l.ProviderUserID)
		}
	} else if !errors.Is(err, identity.ErrNotFound) {
		return false, err
	} else if restrictedRelink(u, v, l) {
		if err := s.exemptRoom(a, 0); err != nil {
			return false, err
		}
	} else if err := s.credentialRoom(a); err != nil {
		return false, err
	}
	if !a.Enrolled() {
		switch {
		case a.Marked && s.records.Armed() && (auto || !v.Restricted()),
			auto && (a.ResetPath() || len(a.FlaggedSources()) > 0):
			return false, ErrLinkRequiresConsent
		case a.ResetPath() && !restrictedRelink(u, v, l):
			// A link written now would prove the enrolment the reset path
			// holds back. The relink restores an identity a removal took.
			return false, ErrResetPathRequired
		}
	}
	if err := s.consumeLinkProofs(ctx, r, mfa.LinkProofFor{Purpose: mfa.ForLinkWrite, Target: l.Provider}, ""); err != nil {
		return false, err
	}
	anchor, rec, err := s.linkAnchor(ctx, u, l.Provider)
	if err != nil {
		return false, err
	}
	c := mfa.AutoLink(identity.LinkCredentialID(l.Provider, l.ProviderUserID), l.Provider, anchor, u.CredentialVersion+1)
	if !auto {
		authority := v.Authority()
		c = a.SessionPrimary(c, authority.Proofs, authority.Met)
	}
	l.Provenance = l.BindLink(c, s.now())
	if flow != nil {
		l.Provenance.Flow = flow.flow
	}
	p.RecordLink(l, s.now(), s.birthCursor(a, rec))
	if err = s.store.UpsertOIDCLink(ctx, l); err != nil {
		return false, err
	}
	return true, nil
}

// birthCursor orders a link of account a born under rec against the
// provider's trust changes: those at or below it came before the link.
// It is zero, before every change, while trust is not in effect.
func (s *Service) birthCursor(a mfa.Account, rec mfa.ProviderTrust) int64 {
	if !s.trustInEffect(a, rec) {
		return 0
	}
	return rec.ChangeSeq
}

// A failed callback owns exactly one write. A subsequent link from the
// very same session, or one transferred to a new lineage, is not its own.
func (s *Service) undoRecordedLink(ctx context.Context, w LinkWrite) error {
	if w.flow == "" || w.lineage == "" {
		return nil
	}
	return credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			u, err := s.store.GetUser(tx, w.userID)
			if errors.Is(err, identity.ErrNotFound) || err == nil && u.Status == identity.UserStatusErased {
				return nil
			}
			if err != nil {
				return err
			}
			l, err := s.store.GetOIDCLink(tx, w.ext.Provider, w.ext.Subject)
			if errors.Is(err, identity.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if l.UserID != w.userID || l.SessionLineage != w.lineage || l.Provenance == nil || l.Provenance.Flow != w.flow {
				return nil
			}
			// A legacy personal grant may still depend on this link.
			// Freeze its proof before taking back the callback's row.
			u, before, err := s.facts(tx, u)
			if err != nil {
				return err
			}
			prior, err := s.beforeFactsChange(tx, u, before, mfa.AccountScope())
			if err != nil {
				return err
			}
			p := u.Provenance.Clone()
			if p == nil {
				return ErrCredentialConflict
			}
			loss := mfa.ProtectionLoss{Cause: mfa.ProtectionUndo}
			if !returnsProtection(w.prior, l) {
				loss.Taken = []string{identity.LinkCredentialID(l.Provider, l.ProviderUserID)}
			}
			p.RemoveLink(l.Provider, l.ProviderUserID, false, s.now())
			if w.prior != nil {
				restored, e := s.store.RestoreOIDCLink(tx, *w.prior, w.lineage)
				if e != nil {
					return e
				}
				if !restored {
					return ErrCredentialConflict
				}
				if w.priorEntry != nil {
					p.RestoreLink(*w.priorEntry)
				}
			} else if err = s.store.DeleteOIDCLink(tx, l.Provider, l.ProviderUserID); err != nil {
				return err
			}
			if err = s.writeProtectionLoss(tx, u.ID, before, p, before.AfterProtectionLoss(loss, s.now())); err != nil {
				return err
			}
			if _, err = s.store.PatchUser(tx, u.ID, identity.UserPatch{Provenance: p, IfProvenance: &u.Provenance}); err != nil {
				return err
			}
			if err = s.afterChange(tx, prior, mfa.UnprovedRemoval); err != nil {
				return err
			}
			if err := s.reportRecovery(tx, u, before); err != nil {
				return err
			}
			_, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{Advance: true, IfVersion: &u.CredentialVersion, Protection: true})
			return err
		})
	})
}

// returnsProtection reports whether prior, the row put back, protects the
// account wherever written, the row it replaces, did: the same provider's flag
// answers for both, and a link that carries mail protects nothing. The rows
// are judged, not their manifest entries: an older binary rewrites a row and
// leaves its entry.
func returnsProtection(prior *identity.OIDCLink, written identity.OIDCLink) bool {
	if prior == nil || prior.Provenance == nil || written.Provenance == nil {
		return false
	}
	back, gone := prior.Provenance.Credential, written.Provenance.Credential
	return !back.Anchors.Contains(mfa.Mail) && back.ProviderAnchor == gone.ProviderAnchor
}

// restrictedRelink reports the one link a restricted session may write:
// an identity a removal took, linked again on that identity's fresh proof
// (ADR-191). It restores what the removal took, so the credential cap lets
// it pass while the account holds at most its cap (exemptRoom): the removed
// identities only accumulate, and a relink leaves the account one past the
// cap at most.
func restrictedRelink(u identity.User, v mfa.Verdict, l identity.OIDCLink) bool {
	if !v.Restricted() || u.Provenance == nil {
		return false
	}
	proof := mfa.RemovedIdentity{Provider: l.Provider, Subject: l.ProviderUserID}
	return slices.ContainsFunc(u.Provenance.Removed, func(e identity.LinkEntry) bool {
		return v.AllowsRelink(mfa.RemovedIdentity{Provider: e.Provider, Subject: e.Subject}, proof, true)
	})
}

// A restricted caller can only initiate a proof of a previously removed
// identity. The callback compares the verified subject inside linkAct.
func (s *Service) MayProveRemovedLink(ctx context.Context, id Identity, provider string) bool {
	if id.Credential != CredentialAccessToken || provider == "" || !s.RecordsEnabled() {
		return false
	}
	u, v, err := s.StandingFor(ctx, id, mfa.ProveHeldFactor)
	return err == nil && v.Restricted() && u.Provenance != nil &&
		slices.ContainsFunc(u.Provenance.Removed, func(e identity.LinkEntry) bool { return e.Provider == provider && e.Subject != "" })
}

type linkStartKey struct{}

// The provider must answer for the exact account and lineage admitted
// before the browser handoff. No bearer value is persisted here.
type resumedLink struct {
	oidc.LinkStart
	user, root, provider string
	generation           int64
}

// StartLink checks the affected account before handing off to the provider.
// The restricted exception only permits proof of a previously removed link.
func (s *Service) StartLink(ctx context.Context, id Identity, provider string) (oidc.LinkStart, error) {
	if id.Credential != CredentialAccessToken || provider == "" || id.ExpiresAt.IsZero() {
		return oidc.LinkStart{}, ErrNotDerivable
	}
	var start oidc.LinkStart
	err := s.policyRead(ctx, func(tx context.Context) error {
		u, v, err := s.presentation(tx, id, mfa.AccountScope(), mfa.Check)
		if err != nil {
			return err
		}
		if v.Restricted() {
			if !s.MayProveRemovedLink(tx, id, provider) {
				return errAccountRestricted
			}
		} else {
			_, r, _, err := s.authorizeRequest(tx, id, accountAction("sso-link", provider))
			if err != nil {
				return err
			}
			// Advice, before the browser leaves for the provider: the
			// callback's write judges again.
			if _, err = s.requireLinkProofs(tx, r, mfa.LinkProofFor{Purpose: mfa.ForLinkWrite, Target: provider}, ""); err != nil {
				return err
			}
		}
		start = oidc.LinkStart{Version: 1, StandingStamp: u.StandingStamp, AccessExpires: id.ExpiresAt}
		return nil
	})
	return start, err
}

// ResumeLink authenticates pending state before provider exchange. The
// write checks this same session and stamp under the transaction.
func (s *Service) ResumeLink(ctx context.Context, p oidc.PendingAuth) (context.Context, error) {
	start := p.LinkStart
	if start == (oidc.LinkStart{}) && !s.StepUpArmed() {
		return ctx, nil
	}
	if start.Version != 1 || start.AccessExpires.IsZero() {
		return ctx, ErrNotDerivable
	}
	actor := Identity{UserID: p.LinkUserID, Credential: CredentialAccessToken, ExpiresAt: start.AccessExpires, SessionLineage: p.LinkSessionLineage, SessionGeneration: p.LinkSessionGeneration}
	live, err := s.StartLink(ctx, actor, p.Provider)
	if err != nil {
		return ctx, err
	}
	if live.StandingStamp != start.StandingStamp {
		return ctx, ErrSessionRevoked
	}
	return context.WithValue(ctx, linkStartKey{}, resumedLink{LinkStart: start, user: actor.UserID, root: actor.SessionLineage, generation: actor.SessionGeneration, provider: p.Provider}), nil
}
