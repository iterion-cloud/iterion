package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// ErrLeavesUnprotected refuses an org admin's act that would end the last
// source of protection of another account (ADR-191 §3): a super-admin makes
// it, or that account enrols a factor first.
var ErrLeavesUnprotected = errors.New("auth: this would leave an account of the organization without protection: a super-admin does it, or that account enrols a second factor first")

// errTakingUnjudged refuses to take away a flag that stands in an act that
// did not judge the accounts it protects: a defect of this binary.
var errTakingUnjudged = errors.New("auth: the act takes away a provider's flag whose accounts it did not judge")

// linkedAccount is an account linked to a provider as an act judged it.
type linkedAccount struct {
	id      string
	version int64    // its ProtectionVersion
	through []string // its links the provider's flag protects it by
	bare    bool     // nothing but that flag protects it
}

// providerTaking is an act that may take a provider's flag away, a source of
// protection of every account linked through it: turning the flag off,
// re-pointing the provider or deleting it (ADR-191 §3). It holds what the
// act read before its transaction, which compares it with what it reads and
// refuses whatever moved.
//
// The population is read after the record: an account that links later moves
// the record's LinkSeq, which the act's fence compares. One whose sources
// change moves its ProtectionVersion, or is judged otherwise in the
// transaction.
type providerTaking struct {
	record   mfa.ProviderTrust
	key      mfa.ProviderKey
	accounts []linkedAccount
}

// judgeTaking reads the accounts linked to key's provider under rec, the
// trust record the act read. A flag that does not stand protects nobody.
func (s *Service) judgeTaking(ctx context.Context, key mfa.ProviderKey, rec mfa.ProviderTrust) (*providerTaking, error) {
	t := &providerTaking{record: rec, key: key}
	if !rec.Stood() {
		return t, nil
	}
	_, slug, _, ok := key.Parse()
	if !ok {
		return nil, ErrNotDerivable
	}
	ids, err := s.store.ListLinkedAccounts(ctx, slug)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		u, a, err := s.facts(ctx, identity.User{ID: id})
		if errors.Is(err, identity.ErrNotFound) {
			continue // erased, its links not yet gone
		}
		if err != nil {
			return nil, fmt.Errorf("auth: judge an account linked to %s: %w", key, err)
		}
		t.accounts = append(t.accounts, judgeLinked(key, u, a))
	}
	return t, nil
}

func judgeLinked(key mfa.ProviderKey, u identity.User, a mfa.Account) linkedAccount {
	through := a.FlaggedThrough(key)
	return linkedAccount{id: u.ID, version: u.ProtectionVersion, through: through, bare: len(through) > 0 && a.BareWithout(through)}
}

// takesOthers reports an act that takes a source of protection from another
// account than actor's.
func (t *providerTaking) takesOthers(actor string) bool {
	return t != nil && t.any(actor, func(a linkedAccount) bool { return len(a.through) > 0 })
}

// fence is that of an act whose one read of the trust record is t's.
func (t *providerTaking) fence() *actTrustFence {
	f := &actTrustFence{Key: t.key, Revision: t.record.Revision}
	if t.record.Stood() {
		f.LinkSeq = &t.record.LinkSeq
	}
	return f
}

func (t *providerTaking) any(actor string, is func(linkedAccount) bool) bool {
	for _, a := range t.accounts {
		if a.id != actor && is(a) {
			return true
		}
	}
	return false
}

// takingVerdict is what authorizes an act that takes a provider's flag: the
// request it was judged on, the proofs that met it, and the anchors of the
// actor's grant.
type takingVerdict struct {
	request   mfa.Request
	authority mfa.Authority
	grant     mfa.Anchors
}

// loss is what v takes from an account by links.
func (v takingVerdict) loss(links []string) mfa.ProtectionLoss {
	return mfa.ProtectionLoss{Taken: links, Authority: v.authority, Grant: v.grant, Cause: mfa.ProtectionProviderAct}
}

// admitTaking judges t on the proofs of its act (ADR-191 §3). An untainted
// act ends the protections it takes, so one that would leave another account
// with none asks the platform's authority; a tainted one keeps them all. The
// actor's own flagged links each owe their own proof. It writes nothing: the
// transaction judges again (takeSources).
func (s *Service) admitTaking(ctx context.Context, t *providerTaking, v takingVerdict) error {
	if err := t.refuses(v); err != nil {
		return err
	}
	_, err := s.requireLinkProofs(ctx, v.request, t.linkProof(), "")
	return err
}

func (t *providerTaking) refuses(v takingVerdict) error {
	if v.request.Action.Authority == "platform" || !v.loss(nil).Ends() {
		return nil
	}
	if t.any(v.request.AccountID, func(a linkedAccount) bool { return a.bare }) {
		return superAdminRefusal{v.request.Action.Category, ErrLeavesUnprotected}
	}
	return nil
}

func (t *providerTaking) linkProof() mfa.LinkProofFor {
	return mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(t.key)}
}

type sourcesTakenKey struct{}

// sourcesTaken reports a transaction that judged the accounts key's flag
// protects: it may take the flag away.
func sourcesTaken(tx context.Context, key mfa.ProviderKey) bool {
	k, ok := tx.Value(sourcesTakenKey{}).(mfa.ProviderKey)
	return ok && k == key
}

// accountLoss is what an act takes from an account it read: the account
// before the act, and what the act leaves of its protection.
type accountLoss struct {
	user    identity.User
	account mfa.Account
	out     mfa.ProtectionOutcome
}

// takeSources judges t again in the act's transaction, after its fence and
// under v, the verdict it reached there. It moves the protection version of
// every linked account, so that two acts that each leave an account to the
// other's source never both commit, and refuses the act whose accounts are
// not as it read them. The act then writes the provider in the context it
// answers, and last the losses (settleLosses).
func (s *Service) takeSources(tx context.Context, t *providerTaking, v takingVerdict) (context.Context, []accountLoss, error) {
	if err := t.refuses(v); err != nil {
		return nil, nil, err
	}
	if err := s.consumeLinkProofs(tx, v.request, t.linkProof(), ""); err != nil {
		return nil, nil, err
	}
	// The act's own discovery can be the first to see that the configuration
	// moved: the void its fence then committed took these links itself, and
	// keeps what they protected. The act takes nothing more from them.
	at, _ := admittedTrustFrom(tx)
	voided := at.voided()
	now := s.now()
	var losses []accountLoss
	for _, before := range t.accounts {
		_, err := s.store.WriteCredential(tx, before.id, identity.CredentialWrite{Protection: true, IfProtection: &before.version})
		if errors.Is(err, identity.ErrProtectionMoved) || errors.Is(err, identity.ErrUserStatusChanged) {
			return nil, nil, ErrProviderChanged
		}
		if err != nil {
			return nil, nil, err
		}
		u, a, err := s.facts(tx, identity.User{ID: before.id})
		if err != nil {
			return nil, nil, err
		}
		live := judgeLinked(t.key, u, a)
		if !voided && (!slices.Equal(live.through, before.through) || live.bare != before.bare) {
			return nil, nil, ErrProviderChanged
		}
		if len(live.through) > 0 {
			losses = append(losses, accountLoss{u, a, a.AfterProtectionLoss(v.loss(live.through), now)})
		}
	}
	return context.WithValue(tx, sourcesTakenKey{}, t.key), losses, nil
}

// settleLosses writes what each account an act took a source from keeps,
// once the act wrote the provider's trust record (writeProtectionLoss).
func (s *Service) settleLosses(tx context.Context, losses []accountLoss) error {
	for _, l := range losses {
		p := l.user.Provenance.Clone()
		if err := s.writeProtectionLoss(tx, l.user.ID, l.account, p, l.out); err != nil {
			return err
		}
		if _, err := s.store.PatchUser(tx, l.user.ID, identity.UserPatch{Provenance: p, IfProvenance: &l.user.Provenance}); err != nil {
			return err
		}
	}
	return nil
}

// takeFlag writes, under cause, what becomes of key's record once an act that
// judged the accounts its flag protects (takeSources) takes the flag away:
// to answers it from the record the act's fence admitted. A flag that does
// not stand is left as it is, fenced against an act that turns it on, and
// the result is then zero.
func (s *Service) takeFlag(tx context.Context, key mfa.ProviderKey, cause mfa.TrustCause, to func(rec mfa.ProviderTrust, now time.Time) mfa.ProviderTrust) (TrustPutResult, error) {
	at, ok := admittedTrustFrom(tx)
	if !ok || at.Pre.Exists() && at.Pre.Key != key {
		return TrustPutResult{}, errTakingUnjudged
	}
	if at.Cur.Stood() && !sourcesTaken(tx, key) {
		return TrustPutResult{}, errTakingUnjudged
	}
	trust, err := s.trustRecords()
	if err != nil {
		return TrustPutResult{}, err
	}
	now, err := s.sessions.Now(tx)
	if err != nil {
		return TrustPutResult{}, err
	}
	if !at.Cur.Stood() {
		return TrustPutResult{}, fenceFlagOn(tx, trust, key, now)
	}
	after, err := trust.Put(tx, to(at.Cur, now), at.Cur.Revision, at.Cur.LinkSeq, cause, now)
	if err != nil {
		return TrustPutResult{}, fmt.Errorf("auth: take the flag of %s away: %w", key, err)
	}
	return TrustPutResult{Before: at.Pre, After: after}, nil
}

// RepointsProvider reports an edit that moves what an OIDC provider's trust
// is bound to: its issuer or its client id (ADR-191 §6).
func RepointsProvider(before, after orgsso.OrgSSOProvider) bool {
	if after.Kind != orgsso.KindOIDC {
		return false
	}
	from, err := oidc.ConfigBinding(before.IssuerURL, before.ClientID)
	if err != nil {
		return before.IssuerURL != after.IssuerURL || before.ClientID != after.ClientID
	}
	to, err := oidc.ConfigBinding(after.IssuerURL, after.ClientID)
	return err != nil || from.Config().Digest() != to.Config().Digest()
}
