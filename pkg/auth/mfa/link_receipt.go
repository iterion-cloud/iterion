package mfa

import (
	"context"
	"slices"
	"strings"
	"time"
)

// LinkPurpose names the act a flagged link's own proof is given for.
type LinkPurpose string

const (
	ForFirstEnrolment    LinkPurpose = "first_enrolment"
	ForLinkWrite         LinkPurpose = "link_write"
	ForUnlink            LinkPurpose = "unlink"
	ForSignOutEverywhere LinkPurpose = "sign_out_everywhere"
	ForProviderAct       LinkPurpose = "provider_act"
)

// LinkProofFor is what a link's proof serves: one purpose on one target the
// server resolves. It never names the act's Action, which an unrelated
// change of the account or the provider moves between the proof and the act.
type LinkProofFor struct {
	Purpose LinkPurpose `bson:"purpose" json:"purpose"`
	Target  string      `bson:"target" json:"target"`
}

func (f LinkProofFor) valid() bool {
	switch f.Purpose {
	case ForFirstEnrolment, ForLinkWrite, ForUnlink, ForSignOutEverywhere, ForProviderAct:
		return f.Target != ""
	}
	return false
}

// LinkReceipt is a flagged link's verified proof, kept beside the session
// that gave it until one act spends it (ADR-191 §4). It is never among the
// session's proofs: it authorizes, taints and anchors nothing.
type LinkReceipt struct {
	For   LinkProofFor
	Proof Proof
	flow  flow
}

// provesLink reports a binding whose one answer is a flagged link's own
// proof. Its flow opens no session and steps none up.
func (b Binding) provesLink() bool { return b.Step != nil && b.Use == ProveLink }

func (b Binding) opening() bool { return b.Use == Open }

// BeginLinkProof issues the flow bound to b that asks the link c alone, and
// answers the reference the server-side OIDC state retains. No ticket is
// shown to anyone.
func (s *Service) BeginLinkProof(ctx context.Context, b Binding, c Credential) (string, error) {
	if !b.provesLink() {
		return "", ErrExpiredChallenge
	}
	prompt, err := s.issue(ctx, b, []Credential{c}, nil, time.Time{})
	if err != nil {
		return "", err
	}
	return ticketDigest(prompt.Ticket), nil
}

// LinkProofBinding reads the flow a link proof's OIDC state names, without
// reserving an attempt.
func (s *Service) LinkProofBinding(ctx context.Context, id, factorID string) (Binding, Choice, error) {
	f, choice, err := s.linkChoice(ctx, id, factorID, false, Binding.provesLink)
	if err != nil {
		return Binding{}, Choice{}, err
	}
	return f.Binding.clone(), choice, nil
}

// PrepareLinkProof reserves the ceremony's one attempt and checks the proof
// verify mints. started is the provider request's clock.
func (s *Service) PrepareLinkProof(ctx context.Context, id, factorID string, started time.Time, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	if started.IsZero() || started.After(s.now()) {
		return nil, ErrExpiredChallenge
	}
	return s.prepareLink(ctx, id, factorID, started, Binding.provesLink, verify)
}

// Receipt stores the verified proof in its flow, in the caller's
// transaction, until the proof ages out of the maximum age or the session's
// access token ends. The caller judged the proof's evidence there.
func (p *PreparedVerification) Receipt(ctx context.Context, current Binding) error {
	if !current.provesLink() || !p.f.Binding.equal(current) {
		return ErrExpiredChallenge
	}
	proof, now := storedProof(p.candidate.Proof), p.service.now()
	expires := proof.At.Add(current.Step.MaximumAge)
	if end := current.Step.AccessExpires.UTC().Truncate(time.Millisecond); end.Before(expires) {
		expires = end
	}
	if !now.Before(expires) {
		return ErrExpiredChallenge
	}
	return p.service.store.verifyFlow(ctx, p.f, proof, expires, now)
}

// LinkReceipts lists the live receipts of one session root, the newest
// proof first.
func (s *Service) LinkReceipts(ctx context.Context, userID, root string, generation int64) ([]LinkReceipt, error) {
	flows, err := s.store.listReceipts(ctx, userID, root, generation, s.now())
	if err != nil {
		return nil, err
	}
	out := make([]LinkReceipt, 0, len(flows))
	for _, f := range flows {
		if f.Binding.Step == nil || f.Binding.Step.For == nil {
			continue // it names no act to serve
		}
		out = append(out, LinkReceipt{For: *f.Binding.Step.For, Proof: f.Receipt.Clone(), flow: f})
	}
	slices.SortFunc(out, func(a, b LinkReceipt) int {
		if c := b.Proof.At.Compare(a.Proof.At); c != 0 {
			return c
		}
		return strings.Compare(a.flow.ID, b.flow.ID)
	})
	return out, nil
}

// SpendLinkReceipt consumes rc in the transaction of the act it serves: of
// two acts, one alone spends it.
func (s *Service) SpendLinkReceipt(ctx context.Context, rc LinkReceipt) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	return s.store.consumeFlow(ctx, rc.flow, s.now(), false)
}

// MoveLinkReceipts gives the receipts of the root from to the root a
// step-up opens in its place, at the same generation.
func (s *Service) MoveLinkReceipts(ctx context.Context, userID, from, to string, generation int64) error {
	return s.store.moveReceipts(ctx, userID, from, to, generation)
}

// BesideProofMeets reports whether ev, a flagged link's own evidence, gives
// the proof ADR-191 §4 owes beside an act's step-up. It must describe the
// provider's trust as the act judges it: identity comes first, so evidence
// of another binding or epoch never falls back to the plain proof. Then an
// amr usable by its signature class must name a second factor, a push
// included; one that is not usable leaves the link's fresh primary proof,
// which the caller timed.
func (p Policy) BesideProofMeets(t IdPTrust, ev *IdPEvidence) bool {
	if ev == nil || !EvidenceDescribes(t, *ev) {
		return false
	}
	return !p.amrUsableByClass(t, *ev) || FirstEnrolmentSecond(effectiveFamily(t), ev.AMR)
}
