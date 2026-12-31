package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// A personal token at risk still works today but its frozen proofs
// cannot satisfy the setter at the future deadline. Simulations run on
// private copies, never opening grace for an unrelated landing.
func (s *Service) risk(tx context.Context, u identity.User, st policyState, w mfa.Warning) (bool, error) {
	if !st.now.Before(w.Deadline) || sessionRefusal(u) != nil || u.Email == "" || s.listPAT == nil {
		return false, nil
	}
	rows, err := s.listPAT(tx, u.ID, st.now)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if !row.stands(u) || row.ID == "" {
			continue
		}
		team := row.TeamID
		if team == "" {
			ms, err := s.store.ListMembershipsByUser(tx, u.ID)
			if err != nil {
				return false, err
			}
			team, _ = s.pickActiveTeam(u, ms)
		}
		scope := mfa.AccountScope()
		if team != "" {
			member, err := s.store.GetMembership(tx, u.ID, team)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return false, err
			}
			if member.TeamID == "" && !u.IsSuperAdmin {
				continue
			}
			t, err := s.store.GetTeam(tx, team)
			if errors.Is(err, identity.ErrNotFound) {
				continue
			}
			if err != nil {
				return false, err
			}
			scope = landing(t.OrgID, t.ID)
		}
		clone := st.current.Clone()
		policy, info := st.snapshot.ResolveFor(&clone, st.facts, scope, "", st.now, st.armedAt)
		req := mfa.Request{AccountID: u.ID, Root: row.ID, Use: mfa.Check, Scope: scope, PAT: true, Account: st.facts.Account, Policy: policy, Now: st.now, Carried: s.patProof(row, u.ID, row.ID), RecordsArmed: s.RecordsArmed(), StepUpArmed: st.facts.StepUpArmed}
		if mfa.Evaluate(req).Outcome != mfa.Full {
			continue
		}
		// One intent represents the setter and date. The required level
		// may have changed without moving that date.
		if slices.ContainsFunc(info.Warnings, func(cur mfa.Warning) bool {
			return cur.Scope == w.Scope && cur.Deadline.Equal(w.Deadline) && policy.AtRisk(req, cur, st.facts)
		}) {
			return true, nil
		}
	}
	return false, nil
}

func sameWarningLease(n, lease mfa.Notice) bool {
	return !n.Sent && n.Scope == lease.Scope && n.Deadline.Equal(lease.Deadline) && n.LeaseUntil.Equal(lease.LeaseUntil)
}

// A lease reserves work, never permission to disclose it. Another pod
// may have removed the account, changed its address or cured the risk
// while the lease was committing. Re-read all of those facts together.
func (s *Service) confirmWarning(ctx context.Context, id, recipient string, lease mfa.Notice) (bool, error) {
	ready := false
	err := s.policyRead(ctx, func(tx context.Context) error {
		ready = false
		u, a, err := s.facts(tx, identity.User{ID: id})
		if errors.Is(err, identity.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		st, err := s.loadPolicy(tx, u, a, mfa.AccountScope())
		if err != nil {
			return err
		}
		i := slices.IndexFunc(st.current.Warnings, func(n mfa.Notice) bool { return sameWarningLease(n, lease) })
		if i < 0 || (!lease.LeaseUntil.After(st.now) && lease.Deadline.After(st.now)) {
			return nil
		}
		active, err := s.risk(tx, u, st, lease.Warning)
		if err != nil {
			return err
		}
		if active && recipient == u.Email {
			ready = true
			return nil
		}
		if active {
			// Let a new dispatch establish the changed recipient.
			st.current.Warnings[i].LeaseUntil = time.Time{}
		} else {
			st.current.Warnings = slices.Delete(st.current.Warnings, i, i+1)
		}
		st.current.Reschedule(st.now)
		return s.savePolicyState(tx, st)
	})
	return ready, err
}

// A lease and its receipt are separate transactions. No SMTP operation
// runs under a database transaction or in the admission path.
func (s *Service) deliverWarning(ctx context.Context, id string) error {
	var lease mfa.Notice
	var to string
	err := s.policyRead(ctx, func(tx context.Context) error {
		to = ""
		u, a, err := s.facts(tx, identity.User{ID: id})
		if errors.Is(err, identity.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		st, err := s.loadPolicy(tx, u, a, mfa.AccountScope())
		if err != nil {
			return err
		}
		keep := st.current.Warnings[:0]
		for _, n := range st.current.Warnings {
			if !n.Deadline.After(st.now) {
				continue
			}
			if !n.Sent && to == "" && !n.LeaseUntil.After(st.now) {
				active, err := s.risk(tx, u, st, n.Warning)
				if err != nil {
					return err
				}
				if !active {
					continue
				}
				n.LeaseUntil = st.now.Add(2*noticeSendTimeout + time.Minute)
				lease, to = n, u.Email
			}
			keep = append(keep, n)
		}
		st.current.Warnings = keep
		st.current.Reschedule(st.now)
		return s.savePolicyState(tx, st)
	})
	if err != nil || to == "" {
		return err
	}
	ready, err := s.confirmWarning(ctx, id, to, lease)
	if err != nil || !ready || !s.EmailEnabled() {
		return err
	}
	if !s.MFAAvailable() {
		return ErrMFAUnknown
	}
	send, cancel := context.WithTimeout(ctx, noticeSendTimeout)
	defer cancel()
	if err = s.mailer.Send(send, mail.RenderPolicyWarning(to, id, lease.Scope, lease.Deadline)); err != nil {
		return err
	}
	return s.policyRead(ctx, func(tx context.Context) error {
		t, err := s.records.store.ReadTimeline(tx, id)
		if err != nil {
			return err
		}
		for i, n := range t.Warnings {
			if sameWarningLease(n, lease) {
				now, err := s.sessions.Now(tx)
				if err != nil {
					return err
				}
				t.Warnings[i].Sent = true
				t.Reschedule(now)
				markPolicyWrite(tx)
				return s.records.store.SaveTimeline(tx, t)
			}
		}
		return nil
	})
}

func (s *Service) sendWarnings(ctx context.Context) error {
	if !s.EmailEnabled() || s.listPAT == nil || s.records == nil || !s.MFAAvailable() {
		return nil
	}
	now, err := s.sessions.Now(ctx)
	if err != nil {
		return err
	}
	ids, err := s.records.store.DueWarnings(ctx, now, 64)
	if err != nil {
		return err
	}
	var last error
	for _, id := range ids {
		if err = s.deliverWarning(ctx, id); err != nil {
			last = err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return last
}

func (s *Service) RunMFAWarnings(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.sendWarnings(ctx); err != nil && ctx.Err() == nil && s.logger != nil {
			s.logger.Warn("auth: MFA deadline notices pending, will retry")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) PurgeTeamPolicy(ctx context.Context, teamID string) error {
	if s.records == nil {
		return nil
	}
	if teamID == "" {
		return ErrPolicyInvalid
	}
	keys := []string{mfa.ScopeForTeam("", teamID).PolicyKey()}
	if err := s.records.store.FencePolicy(ctx, keys); err != nil {
		return err
	}
	return s.records.store.PurgePolicies(ctx, keys)
}
