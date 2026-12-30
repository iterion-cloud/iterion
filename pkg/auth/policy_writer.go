package auth

import (
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// Writer provenance compares to the first claim, not to the start of
// enforcement or to the current observer's first successful poll.
type writerEpoch map[string]time.Time

func (s *Service) writerEpoch() (writerEpoch, error) {
	arms, err := s.observedArms()
	if err != nil {
		return nil, err
	}
	return writerEpoch{
		mfa.EnforcementStep: arms.enforcementClaim,
		mfa.StepUpStep:      arms.stepUpClaim,
		mfa.IdPTrustStep:    arms.idpTrustClaim,
	}, nil
}

func (e writerEpoch) known(at time.Time, steps []string) bool {
	return mfa.WriterKnown(at, steps, e, migrate.ClockSkew)
}
func (e writerEpoch) trusted(stamp *identity.ProvenanceStamp) bool {
	return stamp != nil && e.known(stamp.At, stamp.Steps)
}
func (s *Service) trustedStamp(stamp *identity.ProvenanceStamp) bool {
	e, err := s.writerEpoch()
	return err == nil && e.trusted(stamp)
}
func (e writerEpoch) link(l identity.OIDCLink) identity.OIDCLink {
	if l.Provenance != nil && !e.trusted(l.Provenance.Stamp) {
		l.Provenance = l.Provenance.Clone()
		l.Provenance.Stamp = nil
	}
	return l
}
func (e writerEpoch) grant(g *identity.GrantProvenance) *identity.GrantProvenance {
	if g != nil && !e.trusted(g.Stamp) {
		g = g.Clone()
		g.Stamp = nil
	}
	return g
}
func (e writerEpoch) password(p *identity.AccountProvenance) {
	if p.PasswordStamp != nil && !e.trusted(p.PasswordStamp) {
		p.PasswordStamp.Steps = nil
	}
}

func (s *Service) factorView() *mfa.Service {
	e, err := s.writerEpoch()
	return s.records.factors.WithWriterCheck(func(at time.Time, steps []string) bool { return err == nil && e.known(at, steps) })
}
