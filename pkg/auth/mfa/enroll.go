package mfa

import (
	"context"
	"crypto/rand"
	"slices"
	"time"
)

// BeginEnroll records only an authenticated, sealed pending seed. The URI
// goes to the same authenticated user on the first successful response.
func (s *Service) BeginEnroll(ctx context.Context, b Binding, transport Transport, v Verdict) (Enrollment, error) {
	if !s.opts.RecordsArmed() {
		return Enrollment{}, ErrRecordsDormant
	}
	if err := inAct(ctx); err != nil {
		return Enrollment{}, err
	}
	if b.Use != Enroll || !b.authorized(v) || !v.Authority().Met {
		return Enrollment{}, ErrExpiredChallenge
	}
	now := s.now()
	e, err := s.methods[KindTOTP].Enroll(EnrollRequest{UserID: b.UserID, At: now, Transport: delivery(transport)})
	if err != nil {
		return Enrollment{}, err
	}
	e.ID = e.factor.ID
	e.Ticket = rand.Text()
	e.ExpiresAt = now.Add(s.opts.EnrollmentTTL).Truncate(time.Millisecond)
	f := flow{ID: ticketDigest(e.Ticket), Binding: b.clone(), Pending: &e.factor, ExpiresAt: e.ExpiresAt, MaxAttempts: s.opts.MaxAttempts}
	if err := s.store.putFlow(ctx, f, now); err != nil {
		return Enrollment{}, err
	}
	e.factor = Factor{}
	return e, nil
}

func delivery(t Transport) Transport {
	if t == TransportPQ || t == TransportClassical {
		return t
	}
	return TransportUnknown
}

// PreparedEnrollment contains the sealed factor and only on first enrolment
// the newly issued recovery batch. The caller never displays Codes before
// its transaction is durably acknowledged and never replays their display.
type PreparedEnrollment struct {
	service *Service
	f       flow
	factor  Factor
	issue   Enrollment
	first   bool
}

func (p *PreparedEnrollment) Binding() Binding { return p.f.Binding.clone() }
func (p *PreparedEnrollment) Proof() Proof     { return p.factor.credential().Proof(p.factor.CreatedAt) }
func (p *PreparedEnrollment) Codes() []string  { return slices.Clone(p.issue.Codes) }
func (p *PreparedEnrollment) Downgraded() bool { return p.factor.Class == SymmetricLegacy }
func (p *PreparedEnrollment) ID() string       { return p.factor.ID }

// PrepareEnroll checks both algorithms and computes all sealed material
// before entering the credential transaction. The seed transport belongs to
// the original request, the codes' transport to this confirmation.
func (s *Service) PrepareEnroll(ctx context.Context, ticket, code string, anchors Anchors, transport Transport, first bool) (*PreparedEnrollment, error) {
	if !s.opts.RecordsArmed() {
		return nil, ErrRecordsDormant
	}
	f, err := s.attempt(ctx, ticket, true)
	if err != nil {
		return nil, err
	}
	if f.Binding.Use != Enroll || f.Pending.UserID != f.Binding.UserID {
		return nil, ErrExpiredChallenge
	}
	now := s.now()
	candidate, err := s.methods[KindTOTP].Verify(VerifyRequest{Factor: *f.Pending, Confirm: true, Code: code, At: now})
	if err != nil {
		return nil, err
	}
	factor := candidate.confirmed
	factor.CreatedAt = now
	factor.Anchors = Union(anchors)
	factor.stamp(now)
	p := &PreparedEnrollment{service: s, f: f, factor: factor, first: first}
	if first {
		p.issue, err = s.methods[KindRecovery].Enroll(EnrollRequest{UserID: factor.UserID, At: now, Transport: delivery(transport), Anchors: factor.Anchors})
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *PreparedEnrollment) Commit(ctx context.Context, current Binding, v Verdict) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	s := p.service
	if !s.opts.RecordsArmed() {
		return ErrRecordsDormant
	}
	if !p.f.Binding.equal(current) || !current.authorized(v) || !v.authority.Met ||
		!p.factor.Anchors.Equal(ProofAnchors(v.authority.Proofs)) {
		return ErrExpiredChallenge
	}
	enrolled, err := s.enrolled(ctx, current.UserID)
	if err != nil {
		return err
	}
	if p.first == enrolled {
		return ErrFactorChanged
	}
	if err := s.store.consumeFlow(ctx, p.f, s.now(), false); err != nil {
		return err
	}
	if err := s.store.putFactor(ctx, nil, p.factor); err != nil {
		return err
	}
	if p.first {
		return s.store.putRecovery(ctx, "", p.issue.batch)
	}
	return nil
}

func (s *Service) enrolled(ctx context.Context, userID string) (bool, error) {
	factors, err := s.store.Factors(ctx, userID)
	if err != nil {
		return false, err
	}
	if len(factors) > 0 {
		return true, nil
	}
	b, err := s.store.Recovery(ctx, userID)
	return len(b.Digests) > 0, err
}

type PreparedRecovery struct {
	service *Service
	binding Binding
	issue   Enrollment
}

func (p *PreparedRecovery) Codes() []string { return slices.Clone(p.issue.Codes) }
func (p *PreparedRecovery) ID() string      { return p.issue.batch.ID }

// PrepareRecovery replaces a complete batch. It cannot issue the first
// codes on an unenrolled account. Only PrepareEnroll can do that.
func (s *Service) PrepareRecovery(b Binding, anchors Anchors, transport Transport) (*PreparedRecovery, error) {
	if !s.opts.RecordsArmed() {
		return nil, ErrRecordsDormant
	}
	if !b.valid() || b.Use != StepUp || b.Act != IssueRecoveryCodes || b.Category != AccountSecurity || b.Scope != AccountScope() {
		return nil, ErrExpiredChallenge
	}
	issue, err := s.methods[KindRecovery].Enroll(EnrollRequest{UserID: b.UserID, At: s.now(), Transport: delivery(transport), Anchors: anchors})
	if err != nil {
		return nil, err
	}
	return &PreparedRecovery{service: s, binding: b.clone(), issue: issue}, nil
}

func (p *PreparedRecovery) Commit(ctx context.Context, expectedBatchID string, current Binding, v Verdict) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	if !p.service.opts.RecordsArmed() {
		return ErrRecordsDormant
	}
	if !p.binding.equal(current) || !current.authorized(v) || !v.authority.Met ||
		!p.issue.batch.Anchors.Equal(ProofAnchors(v.authority.Proofs)) {
		return ErrExpiredChallenge
	}
	enrolled, err := p.service.enrolled(ctx, current.UserID)
	if err != nil {
		return err
	}
	if !enrolled {
		return ErrFactorChanged
	}
	return p.service.store.putRecovery(ctx, expectedBatchID, p.issue.batch)
}
