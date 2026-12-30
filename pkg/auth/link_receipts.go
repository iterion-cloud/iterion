package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// ErrLinkProofRequired refuses an act that owes a flagged link's own fresh
// proof beside its step-up (ADR-191 §4). LinkProofsMissing names them.
var ErrLinkProofRequired = errors.New("auth: this act needs a fresh sign-in through each trusted identity provider that protects the account")

// LinkProofBy is what gives a flagged link's proof.
type LinkProofBy string

const (
	// LinkProofAsked: the provider is asked to sign the person in again,
	// beside the session (BeginLinkProof).
	LinkProofAsked LinkProofBy = "ask"
	// LinkProofOpening: the provider asserts no sign-in time, so only the
	// sign-in that opens a session proves the link, for a while.
	LinkProofOpening LinkProofBy = "sign_in"
	// LinkProofNever: nothing gives it now. The deployment offers no
	// sign-in through the provider, or the link itself is yet unproven.
	LinkProofNever LinkProofBy = "none"
)

// LinkProofNeed is one link's proof an act owes. The caller asks for it
// with these very fields, which the server derives and derives again.
type LinkProofNeed struct {
	Purpose  mfa.LinkPurpose `json:"purpose"`
	Target   string          `json:"target"`
	LinkID   string          `json:"link_id"`
	Provider string          `json:"provider"`
	By       LinkProofBy     `json:"by"`
	// AsPlatform is set on a provider act made under the platform's
	// authority, whose proofs age by the platform's policy.
	AsPlatform bool `json:"as_platform,omitempty"`
}

// LinkProofAsk names the act a link's proof is asked for. AsPlatform is
// LinkProofNeed's.
type LinkProofAsk struct {
	For        mfa.LinkProofFor
	AsPlatform bool
}

// OwedLinkProof is a need and whether the session meets it already: by a
// proof it carries ("session"), by one given beside it ("receipt"), or not
// yet ("").
type OwedLinkProof struct {
	LinkProofNeed
	SatisfiedBy string `json:"satisfied_by"`
}

type linkProofMissing struct{ needs []LinkProofNeed }

func (linkProofMissing) Error() string { return ErrLinkProofRequired.Error() }
func (linkProofMissing) Unwrap() error { return ErrLinkProofRequired }

// LinkProofsMissing lists the proofs a refused act still owes.
func LinkProofsMissing(err error) []LinkProofNeed {
	var e linkProofMissing
	if !errors.As(err, &e) {
		return nil
	}
	return slices.Clone(e.needs)
}

// SetLinkOffers tells the service which providers this deployment can ask
// for a sign-in, and for a timed one. Without it every provider is asked.
func (s *Service) SetLinkOffers(offers LinkCapabilities) { s.linkOffers = offers }

// linkProofAge is the maximum age of a link's proof beside the act r
// describes: the act's own, or its category's compiled one where a policy
// asks for no age.
func linkProofAge(r mfa.Request) time.Duration {
	if age := r.StepUpAge(); age > 0 {
		return age
	}
	age, _ := r.Category.MaximumAge()
	return age
}

// linkProofAction is the action a link's proof is asked under. It is made of
// the purpose, the target and the authority alone, so what else the act
// carries never decides whether a proof already given still serves it.
func linkProofAction(ask LinkProofAsk) (mfa.Action, error) {
	f := ask.For
	a := accountAction("prove-link:"+string(f.Purpose), f.Target)
	switch f.Purpose {
	case mfa.ForFirstEnrolment:
		a.Use = mfa.Enroll
	case mfa.ForLinkWrite, mfa.ForUnlink, mfa.ForSignOutEverywhere:
	case mfa.ForProviderAct:
		org, _, deployment, ok := mfa.ProviderKey(f.Target).Parse()
		if !ok || deployment && ask.AsPlatform {
			return mfa.Action{}, ErrNotDerivable
		}
		a.Scope, a.Category = mfa.PlatformScope(), mfa.Platform
		if !deployment {
			a.Scope, a.Category, a.Grant = mfa.ScopeForOrg(org), mfa.SignInConfig, mfa.ManageOrg
		}
		if ask.AsPlatform {
			a.Grant = mfa.RequirePlatform
		}
		return a, nil
	default:
		return mfa.Action{}, ErrNotDerivable
	}
	if ask.AsPlatform {
		return mfa.Action{}, ErrNotDerivable
	}
	return a, nil
}

// owedLinkProofs lists the flagged links whose own proof the act f names
// owes on the account r describes.
func (s *Service) owedLinkProofs(ctx context.Context, r mfa.Request, f mfa.LinkProofFor) ([]mfa.Credential, error) {
	if !r.StepUpArmed || !r.Account.LinkProofsOwed() {
		return nil, nil
	}
	sources := r.Account.FlaggedSources()
	if len(sources) == 0 {
		return nil, nil
	}
	owes := func(mfa.Credential) bool { return true }
	switch f.Purpose {
	case mfa.ForFirstEnrolment, mfa.ForLinkWrite:
	case mfa.ForUnlink:
		owes = func(c mfa.Credential) bool { return c.Provider == f.Target }
	case mfa.ForSignOutEverywhere:
		u, err := s.store.GetUser(ctx, r.AccountID)
		if err != nil {
			return nil, err
		}
		links, err := s.store.ListOIDCLinksByUser(ctx, r.AccountID)
		if err != nil {
			return nil, err
		}
		var taken []string
		for _, l := range identity.SessionLinksRemoved(links, "", u.PasswordHash != "") {
			taken = append(taken, identity.LinkCredentialID(l.Provider, l.ProviderUserID))
		}
		owes = func(c mfa.Credential) bool { return slices.Contains(taken, c.ID) }
	case mfa.ForProviderAct:
		sources = r.Account.FlaggedThrough(mfa.ProviderKey(f.Target))
	default:
		return nil, ErrNotDerivable
	}
	var owed []mfa.Credential
	for _, c := range r.Account.Credentials {
		if slices.Contains(sources, c.ID) && owes(c) {
			owed = append(owed, c)
		}
	}
	return owed, nil
}

// carriedSatisfies reports whether q, a proof the session carries, is the
// proof link c owes the act f names: one the provider timed; or, for a first
// enrolment and a link write, the untimed one that opened the session, aged
// by its callback (ADR-191 §4).
func carriedSatisfies(pol mfa.Policy, q mfa.Proof, f mfa.LinkProofFor, c mfa.Credential, rec mfa.IdPTrust, age time.Duration, now time.Time) bool {
	if q.FactorID != c.ID || q.FactorVersion != c.Version || q.Unproven || !q.Within(age, now) {
		return false
	}
	opens := q.Opening && (f.Purpose == mfa.ForFirstEnrolment || f.Purpose == mfa.ForLinkWrite)
	return (q.AssertedTime || opens) && pol.BesideProofMeets(rec, q.IdP)
}

// receiptSatisfies reports whether rc, a proof given beside the session, is
// the proof link c owes the act f names.
func receiptSatisfies(pol mfa.Policy, rc mfa.LinkReceipt, f mfa.LinkProofFor, c mfa.Credential, rec mfa.IdPTrust, age time.Duration, now time.Time) bool {
	return rc.For == f && rc.Proof.FactorID == c.ID && rc.Proof.FactorVersion == c.Version &&
		rc.Proof.Within(age, now) && pol.BesideProofMeets(rec, rc.Proof.IdP)
}

// owedProof is one owed link, what meets it, and the receipt to spend.
type owedProof struct {
	link    mfa.Credential
	by      string
	receipt *mfa.LinkReceipt
}

// weighLinkProofs judges the proofs of the owed links against what the
// session of r holds, each under the record this read of the account gave.
func (s *Service) weighLinkProofs(ctx context.Context, r mfa.Request, f mfa.LinkProofFor, owed []mfa.Credential) ([]owedProof, error) {
	if len(owed) == 0 {
		return nil, nil
	}
	receipts, err := s.records.factors.LinkReceipts(ctx, r.AccountID, r.Root, r.Generation)
	if err != nil {
		return nil, err
	}
	age := linkProofAge(r)
	out := make([]owedProof, len(owed))
	for i, c := range owed {
		out[i].link = c
		rec := r.Account.IdPTrust[c.ID]
		if c.Unproven || c.Unusable {
			continue
		}
		if slices.ContainsFunc(r.Carried.Proofs, func(q mfa.Proof) bool { return carriedSatisfies(r.Policy, q, f, c, rec, age, r.Now) }) {
			out[i].by = "session"
			continue
		}
		for _, rc := range receipts {
			if receiptSatisfies(r.Policy, rc, f, c, rec, age, r.Now) {
				out[i].by, out[i].receipt = "receipt", &rc
				break
			}
		}
	}
	return out, nil
}

// linkProofNeeds names the owed links of f and what gives each its proof.
func (s *Service) linkProofNeeds(ctx context.Context, r mfa.Request, f mfa.LinkProofFor, owed []owedProof) ([]OwedLinkProof, error) {
	out := make([]OwedLinkProof, len(owed))
	for i, o := range owed {
		by, err := s.linkProofBy(ctx, o.link, linkProofAge(r))
		if err != nil {
			return nil, err
		}
		out[i] = OwedLinkProof{LinkProofNeed{Purpose: f.Purpose, Target: f.Target, LinkID: o.link.ID, Provider: o.link.Provider, By: by,
			AsPlatform: r.Action.Grant == mfa.RequirePlatform}, o.by}
	}
	return out, nil
}

func (s *Service) linkProofBy(ctx context.Context, c mfa.Credential, age time.Duration) (LinkProofBy, error) {
	if c.Unproven || c.Unusable {
		return LinkProofNever, nil
	}
	if s.linkOffers == nil {
		return LinkProofAsked, nil
	}
	if ok, err := s.linkOffers(ctx, c.Provider, age); err != nil || ok {
		return LinkProofAsked, err
	}
	ok, err := s.linkOffers(ctx, c.Provider, 0)
	if err != nil || !ok {
		return LinkProofNever, err
	}
	return LinkProofOpening, nil
}

// requireLinkProofs refuses the act f names while a flagged link owes it its
// own proof, and answers the receipts that stand for one (consumeLinkProofs).
// only narrows the owed links to one credential, "" for all of them.
//
// A first enrolment, or a link written before it, whose links cannot all
// give theirs takes the administrator's reset: a provider this deployment no
// longer offers gives none, and one session opens through a single link, so
// two providers that assert no sign-in time never both do.
func (s *Service) requireLinkProofs(ctx context.Context, r mfa.Request, f mfa.LinkProofFor, only string) ([]mfa.LinkReceipt, error) {
	owed, err := s.owedLinkProofs(ctx, r, f)
	if err != nil {
		return nil, err
	}
	if only != "" {
		owed = slices.DeleteFunc(owed, func(c mfa.Credential) bool { return c.ID != only })
	}
	weighed, err := s.weighLinkProofs(ctx, r, f, owed)
	if err != nil {
		return nil, err
	}
	var spend []mfa.LinkReceipt
	missing := false
	for _, o := range weighed {
		missing = missing || o.by == ""
		if o.receipt != nil {
			spend = append(spend, *o.receipt)
		}
	}
	if !missing {
		return spend, nil
	}
	needs, err := s.linkProofNeeds(ctx, r, f, weighed)
	if err != nil {
		return nil, err
	}
	var refused linkProofMissing
	opening, never := 0, false
	for _, n := range needs {
		if n.By == LinkProofOpening {
			opening++
		}
		if n.SatisfiedBy == "" {
			never = never || n.By == LinkProofNever
			refused.needs = append(refused.needs, n.LinkProofNeed)
		}
	}
	if (f.Purpose == mfa.ForFirstEnrolment || f.Purpose == mfa.ForLinkWrite) && (never || opening > 1) {
		return nil, ErrResetPathRequired
	}
	return nil, refused
}

// consumeLinkProofs is requireLinkProofs in the act's transaction: it spends
// the receipts the act rests on.
func (s *Service) consumeLinkProofs(tx context.Context, r mfa.Request, f mfa.LinkProofFor, only string) error {
	receipts, err := s.requireLinkProofs(tx, r, f, only)
	if err != nil {
		return err
	}
	for _, rc := range receipts {
		if err := s.records.factors.SpendLinkReceipt(tx, rc); err != nil {
			return err
		}
	}
	return nil
}

// linkProofRequest is the session's standing for a link's proof: a session
// that may only enrol proves the links of its first enrolment alone.
func (s *Service) linkProofRequest(ctx context.Context, id Identity, ask LinkProofAsk) (mfa.Request, error) {
	f := ask.For
	if s.records == nil || id.Credential != CredentialAccessToken || id.SessionLineage == "" || id.ExpiresAt.IsZero() {
		return mfa.Request{}, ErrNotDerivable
	}
	if (f.Purpose == mfa.ForFirstEnrolment || f.Purpose == mfa.ForSignOutEverywhere) && f.Target != id.UserID {
		return mfa.Request{}, ErrNotDerivable
	}
	action, err := linkProofAction(ask)
	if err != nil {
		return mfa.Request{}, err
	}
	var operation mfa.Operation
	if f.Purpose == mfa.ForFirstEnrolment {
		operation = mfa.EnrollFactor
	}
	if _, _, err := s.StandingFor(ctx, id, operation); err != nil {
		return mfa.Request{}, err
	}
	_, r, _, _, err := s.actionRequest(ctx, id, action)
	return r, err
}

// LinkProofs lists the flagged links whose own proof the act f names owes,
// and which of them the session meets already. It is advice: the act judges
// them again.
func (s *Service) LinkProofs(ctx context.Context, id Identity, ask LinkProofAsk) ([]OwedLinkProof, error) {
	f := ask.For
	var out []OwedLinkProof
	err := s.policyRead(ctx, func(tx context.Context) error {
		r, err := s.linkProofRequest(tx, id, ask)
		if err != nil {
			return err
		}
		owed, err := s.owedLinkProofs(tx, r, f)
		if err != nil {
			return err
		}
		weighed, err := s.weighLinkProofs(tx, r, f, owed)
		if err != nil {
			return err
		}
		out, err = s.linkProofNeeds(tx, r, f, weighed)
		return err
	})
	return out, err
}

// BeginLinkProof starts the ceremony that proves the owed link linkID for
// the act f names, and answers what its OIDC state retains. A link the act
// does not owe is refused before any flow is written.
func (s *Service) BeginLinkProof(ctx context.Context, id Identity, ask LinkProofAsk, linkID string) (oidc.LinkAnswer, error) {
	if s.records == nil {
		return oidc.LinkAnswer{}, ErrNotDerivable
	}
	f := ask.For
	var out oidc.LinkAnswer
	err := credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			r, err := s.linkProofRequest(tx, id, ask)
			if err != nil {
				return err
			}
			owed, err := s.owedLinkProofs(tx, r, f)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(owed, func(c mfa.Credential) bool { return c.ID == linkID })
			if i < 0 || len(r.Carried.Proofs) == 0 {
				return ErrNotDerivable
			}
			c, age := owed[i], linkProofAge(r)
			needs, err := s.linkProofNeeds(tx, r, f, []owedProof{{link: c}})
			if err != nil {
				return err
			}
			if needs[0].By != LinkProofAsked {
				return linkProofMissing{[]LinkProofNeed{needs[0].LinkProofNeed}}
			}
			b := mfa.Binding{UserID: id.UserID, Root: id.SessionLineage, Generation: id.SessionGeneration,
				Use: mfa.ProveLink, Scope: r.Scope, Category: r.Category, Act: r.Act, Primary: r.Carried.Proofs[0],
				Step: &mfa.StepBinding{Action: r.Action.Clone(), MaximumAge: age, AccessExpires: id.ExpiresAt,
					TeamID: id.TeamID, OrgID: id.OrgID, Admin: id.IsSuperAdmin, For: &f}}
			digest, err := s.records.factors.BeginLinkProof(tx, b, c)
			if err != nil {
				return err
			}
			out = oidc.LinkAnswer{Challenge: digest, Factor: c.ID, Provider: c.Provider,
				StartedAt: s.now().UTC().Truncate(time.Millisecond), MaximumAge: age, Receipt: true}
			return s.touch(tx, id, identity.CredentialWrite{})
		})
	})
	if err != nil {
		return oidc.LinkAnswer{}, err
	}
	return out, nil
}

// LinkProofStart names a ceremony in progress: whose, and for which act.
type LinkProofStart struct {
	UserID string
	For    mfa.LinkProofFor
}

// CheckLinkProof refuses a lost starter before the provider exchange.
// browser is the session of the browser that comes back, which must be the
// one that asked: the receipt is kept in that session, so a proof brought
// back by anybody else would serve whoever asked for it.
func (s *Service) CheckLinkProof(ctx context.Context, pending oidc.LinkAnswer, browser Identity) (LinkProofStart, error) {
	if s.records == nil || pending.StartedAt.IsZero() || pending.StartedAt.After(s.now()) {
		return LinkProofStart{}, mfa.ErrExpiredChallenge
	}
	b, choice, err := s.records.factors.LinkProofBinding(ctx, pending.Challenge, pending.Factor)
	if err != nil {
		return LinkProofStart{}, err
	}
	_, r, err := s.stepSnapshot(ctx, browser, b)
	if err != nil {
		return LinkProofStart{}, err
	}
	if _, err = provenLink(r.Account, choice.ID, choice.Version, pending, b); err != nil {
		return LinkProofStart{}, err
	}
	return LinkProofStart{UserID: b.UserID, For: *b.Step.For}, nil
}

// provenLink is the live link a ceremony proves.
func provenLink(a mfa.Account, id string, version int64, pending oidc.LinkAnswer, b mfa.Binding) (mfa.Credential, error) {
	c, err := findCredential(a, id)
	if err != nil || c.Version != version || c.Unusable || c.Unproven ||
		c.Provider != pending.Provider || b.Step.MaximumAge != pending.MaximumAge {
		return mfa.Credential{}, mfa.ErrExpiredChallenge
	}
	return c, nil
}

// FinishLinkProof keeps the identity the connector returned as the receipt
// its ceremony asked for. The attempt is reserved once, before the proof is
// minted; the transaction judges everything again and never reserves, so a
// proof refused there leaves the ceremony spent.
func (s *Service) FinishLinkProof(ctx context.Context, pending oidc.LinkAnswer, ext oidc.ExternalUser) error {
	if s.records == nil {
		return mfa.ErrExpiredChallenge
	}
	prepared, err := s.records.factors.PrepareLinkProof(ctx, pending.Challenge, pending.Factor, pending.StartedAt, func(b mfa.Binding, choice mfa.Choice) (mfa.Proof, error) {
		_, a, err := s.facts(ctx, identity.User{ID: b.UserID})
		if err != nil {
			return mfa.Proof{}, err
		}
		c, err := provenLink(a, choice.ID, choice.Version, pending, b)
		if err != nil {
			return mfa.Proof{}, err
		}
		return s.linkProof(c, a.IdPTrust[c.ID], ext, s.now())
	})
	if err != nil {
		return err
	}
	b, q := prepared.Binding(), prepared.Proof()
	return credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			actor := stepStarter(b)
			_, r, err := s.stepSnapshot(tx, actor, b)
			if err != nil {
				return err
			}
			c, err := provenLink(r.Account, q.FactorID, q.FactorVersion, pending, b)
			if err != nil {
				return err
			}
			if !r.Policy.BesideProofMeets(r.Account.IdPTrust[c.ID], q.IdP) {
				return mfa.ErrBadCode
			}
			if err := prepared.Receipt(tx, b); err != nil {
				return err
			}
			return s.touch(tx, actor, identity.CredentialWrite{})
		})
	})
}
