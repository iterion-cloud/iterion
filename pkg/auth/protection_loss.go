package auth

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// writeProtectionLoss puts into p, the provenance an act is about to write,
// the loss state the judge gave it (ADR-191 §2 Rule 3). before is the
// account this transaction read before the act. The act calls it after its
// last write to a provider's trust record: the cursor of an end is then at
// or above every trust change the act saw or made, and below every one it
// did not see.
func (s *Service) writeProtectionLoss(tx context.Context, user string, before mfa.Account, p *identity.AccountProvenance, out mfa.ProtectionOutcome) error {
	p.Sticky = out.Account.Sticky
	if !s.trustInEffect(before) {
		return nil
	}
	p.FlagKept = out.Account.FlagKept.Clone()
	switch {
	case out.Ended:
		seq, err := s.records.store.Sequence(tx)
		if err != nil {
			return err
		}
		p.ProtectionEndedSeq = seq
		s.reportRecord(tx, RecordEvent{AccountID: user, Action: "mfa.protection_ended"})
	case out.Kept:
		s.reportKept(tx, user)
	}
	return nil
}

// reportKept reports, once tx commits, a protection of user that outlives
// what gave it.
func (s *Service) reportKept(tx context.Context, user string) {
	s.reportRecord(tx, RecordEvent{AccountID: user, Action: "mfa.protection_kept"})
}
