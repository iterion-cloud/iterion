package auth

import (
	"context"
	"errors"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// SetEvidenceWatermarkFailure installs the server's counter before serving.
func (s *Service) SetEvidenceWatermarkFailure(report func()) {
	s.watermarkFailure = report
}

func (s *Service) trustInEffect(t mfa.IdPTrust) bool {
	return t.OnHistory || s.IdPTrustArmed()
}

// evidenceStep records an observation only for the link credential version it
// was made on and the trust generation it was verified under. The row names
// the external identity (identity.LinkCredentialID): a link removed and bound
// again to that identity at the same version finds what the identity last
// asserted, which is still true of it and proves nothing by itself.
func (s *Service) evidenceStep(a mfa.Account, proof mfa.Proof) (mfa.EvidenceStep, *mfa.LinkEvidence) {
	ev := proof.IdP
	if ev == nil || ev.Projected || proof.Method != mfa.KindLink {
		return mfa.EvidenceSkip, nil
	}
	c, err := findCredential(a, proof.FactorID)
	if err != nil || c.Unusable || c.Method != mfa.KindLink || c.Version != proof.FactorVersion || c.Provider != ev.Provider || mfa.LinkKey(c.Provider, c.ProviderAnchor) != ev.TrustKey {
		return mfa.EvidenceSkip, nil
	}
	trust := a.IdPTrust[c.ID]
	if !s.trustInEffect(trust) || !mfa.EvidenceDescribes(trust, *ev) {
		return mfa.EvidenceSkip, nil
	}
	var prior *mfa.LinkEvidence
	if row, ok := a.IdPEvidence[c.ID]; ok {
		prior = &row
	}
	return mfa.StepFor(prior, trust, c.Version, *ev), prior
}

func (s *Service) writeLinkEvidence(tx context.Context, user string, proof mfa.Proof) (mfa.EvidenceStep, error) {
	if !credentialtx.InTransaction(tx) {
		return mfa.EvidenceSkip, mfa.ErrTransactionRequired
	}
	u, a, err := s.facts(tx, identity.User{ID: user})
	if err != nil {
		return mfa.EvidenceSkip, err
	}
	step, prior := s.evidenceStep(a, proof)
	if step == mfa.EvidenceSkip {
		return step, nil
	}
	store, ok := s.records.store.(mfa.EvidenceStore)
	if !ok {
		return step, errHintsMissing
	}
	ev := proof.IdP
	if step == mfa.EvidenceObserve {
		return step, store.RecordLinkEvidence(tx, user, proof.FactorID, prior, mfa.Observed(*prior, ev.VerifiedAt))
	}
	before, err := s.beforeFactsChange(tx, u, a, mfa.AccountScope())
	if err != nil {
		return step, err
	}
	row := mfa.LinkEvidence{Version: proof.FactorVersion, Evidence: *ev.Clone(), FirstSeen: ev.VerifiedAt}
	if err = store.RecordLinkEvidence(tx, user, proof.FactorID, prior, row); err != nil {
		return step, err
	}
	if _, err = s.store.WriteCredential(tx, user, identity.CredentialWrite{}); err != nil {
		return step, err
	}
	return step, s.afterChange(tx, before, mfa.EvidenceLoss(a.IdPTrust[proof.FactorID], *ev))
}

// A continuation can finish on a different factor. Record the link answers
// it carries, not the opening primary already observed at its callback.
func (s *Service) recordLinkAnswers(tx context.Context, user string, carried []mfa.Proof) error {
	for _, proof := range carried {
		if proof.IdP != nil {
			if _, err := s.writeLinkEvidence(tx, user, proof); err != nil {
				return err
			}
		}
	}
	return nil
}

// A lost watermark CAS re-reads both the link and its row in the transaction.
// Only an uncertain watermark (never a content change) can be left behind, and
// only when no majority acknowledges that transaction: a failed direct advance
// fails the sign-in, whose session row meets the same primary.
func (s *Service) recordCallbackEvidence(ctx context.Context, user string, a mfa.Account, proof mfa.Proof) error {
	if proof.IdP == nil || !s.RecordsEnabled() {
		return nil
	}
	if credentialtx.InTransaction(ctx) {
		_, err := s.writeLinkEvidence(ctx, user, proof)
		return err
	}
	step, prior := s.evidenceStep(a, proof)
	if step == mfa.EvidenceSkip {
		return nil
	}
	if step == mfa.EvidenceObserve {
		store, ok := s.records.store.(mfa.EvidenceStore)
		if !ok {
			return errHintsMissing
		}
		moved, err := store.ObserveLinkEvidence(ctx, user, proof.FactorID, *prior, mfa.Observed(*prior, proof.IdP.VerifiedAt))
		if err != nil || moved {
			return err
		}
	}
	acts := s.records.acts
	err := credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
		// Only the successful body of this attempt knows what is committing.
		var observed bool
		err := acts.runner.Run(attempt, func(tx context.Context) error {
			actual, err := s.writeLinkEvidence(tx, user, proof)
			if err == nil && actual == mfa.EvidenceSkip {
				return errObservationDecidesNothing
			}
			observed = err == nil && actual == mfa.EvidenceObserve
			return err
		})
		if observed {
			return s.watermarkResult(user, proof.FactorID, err)
		}
		return err
	})
	if errors.Is(err, errObservationDecidesNothing) {
		return nil
	}
	return err
}

func (s *Service) watermarkResult(user, credential string, err error) error {
	if !errors.Is(err, credentialtx.ErrNotDurable) {
		return err
	}
	if s.logger != nil {
		s.logger.Warn("idp_evidence_watermark_not_durable user=%s credential=%s", user, credential)
	}
	if s.watermarkFailure != nil {
		s.watermarkFailure()
	}
	return nil
}
