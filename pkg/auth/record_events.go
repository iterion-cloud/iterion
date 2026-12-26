package auth

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// RecordEvent reports a committed change. Never pass an assertion, a
// credential identifier, an address or a challenge to the observer.
type RecordEvent struct {
	AccountID string
	Action    string
	Method    mfa.Kind
}

// ObserveRecords attaches a best-effort audit sink before the service starts.
func (r *Records) ObserveRecords(report func(RecordEvent)) { r.report = report }

// RecoveryPending computes the account view from the same credentials as
// the gate. There is no separate flag to drift after a link is removed.
func (s *Service) RecoveryPending(ctx context.Context, u identity.User) (bool, error) {
	if !s.RecordsEnabled() || u.Status == identity.UserStatusErased {
		return false, nil
	}
	_, a, err := s.facts(ctx, u)
	if err != nil {
		return false, err
	}
	return a.RecoveryPending(), nil
}

func (s *Service) reportRecord(tx context.Context, e RecordEvent) {
	if report := s.records.report; report != nil {
		credentialtx.AfterCommit(tx, func() { report(e) })
	}
}

func (s *Service) reportRecovery(tx context.Context, u identity.User, before mfa.Account) error {
	if s.records.report == nil {
		return nil
	}
	pending, err := s.RecoveryPending(tx, u)
	if err != nil {
		return err
	}
	if pending != before.RecoveryPending() {
		event := "mfa.recovery_pending_ended"
		if pending {
			event = "mfa.recovery_pending_started"
		}
		s.reportRecord(tx, RecordEvent{AccountID: u.ID, Action: event})
	}
	return nil
}
