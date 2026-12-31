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

// policyRisk names what a policy's deadline will end for an account.
type policyRisk struct{ tokens, devices bool }

func (r policyRisk) any() bool { return r.tokens || r.devices }

// announces reports whether this process reads a kind of credential a
// deadline can end.
func (s *Service) announces() bool { return s.listPAT != nil || s.listDevices != nil }

// A credential at risk still works today, would live past the deadline, and
// its frozen proofs cannot satisfy the setter then. Beside an error, risk
// answers for the kind it could read: a row that does not decode holds back no
// notice of the other kind. An operation MongoDB refuses ends the transaction,
// and the worker starts again.
func (s *Service) risk(tx context.Context, u identity.User, st policyState, w mfa.Warning) (policyRisk, error) {
	var at policyRisk
	if !st.now.Before(w.Deadline) || sessionRefusal(u) != nil || u.Email == "" {
		return at, nil
	}
	var tokens, devices error
	at.tokens, tokens = s.tokenAtRisk(tx, u, st, w)
	at.devices, devices = s.deviceAtRisk(tx, u, st, w)
	return at, errors.Join(tokens, devices)
}

// outlives reports whether a credential's own lifetime reaches a deadline. One
// that ends before has a date of its own, which the policy does not change.
func outlives(expires *time.Time, deadline time.Time) bool {
	return expires == nil || !expires.Before(deadline)
}

func (s *Service) tokenAtRisk(tx context.Context, u identity.User, st policyState, w mfa.Warning) (bool, error) {
	if s.listPAT == nil {
		return false, nil
	}
	rows, err := s.listPAT(tx, u.ID, st.now)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if !row.stands(u) || row.ID == "" || !outlives(row.Expires, w.Deadline) {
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
		if s.endsAt(u, st, w, row.ID, scope, s.patProof(row, u.ID, row.ID)) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) deviceAtRisk(tx context.Context, u identity.User, st policyState, w mfa.Warning) (bool, error) {
	if s.listDevices == nil {
		return false, nil
	}
	rows, err := s.listDevices(tx, u.ID, st.now)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if !row.Usable || row.UserID != u.ID || row.ID == "" || row.OrgID == "" || !outlives(row.Expires, w.Deadline) {
			continue
		}
		org, ended, err := s.deviceHeld(tx, u, row)
		if err != nil {
			return false, err
		}
		if ended != "" || !org.AgoraOpen() {
			continue
		}
		if s.endsAt(u, st, w, row.ID, mfa.ScopeForOrg(row.OrgID), s.carriedProof(row.ProofKind, row.Assurance, row.Stamp, u.ID, row.ID)) {
			return true, nil
		}
	}
	return false, nil
}

// endsAt reports whether a credential whose proofs are frozen works at scope
// now and stops at w's deadline. The simulation runs on private copies,
// never opening grace for an unrelated landing.
func (s *Service) endsAt(u identity.User, st policyState, w mfa.Warning, root string, scope mfa.Scope, carried mfa.Assurance) bool {
	clone := st.current.Clone()
	policy, info := st.snapshot.ResolveFor(&clone, st.facts, scope, "", st.now, st.armedAt)
	req := mfa.Request{AccountID: u.ID, Root: root, Use: mfa.Check, Scope: scope, PAT: true, Account: st.facts.Account, Policy: policy, Now: st.now, Carried: carried, RecordsArmed: s.RecordsArmed(), StepUpArmed: st.facts.StepUpArmed}
	if mfa.Evaluate(req).Outcome != mfa.Full {
		return false
	}
	// One intent represents the setter and date. The required level
	// may have changed without moving that date.
	return slices.ContainsFunc(info.Warnings, func(cur mfa.Warning) bool {
		return cur.Scope == w.Scope && cur.Deadline.Equal(w.Deadline) && policy.AtRisk(req, cur, st.facts)
	})
}

func sameWarningLease(n, lease mfa.Notice) bool {
	return !n.Sent && n.Scope == lease.Scope && n.Deadline.Equal(lease.Deadline) && n.LeaseUntil.Equal(lease.LeaseUntil)
}

// A lease reserves work, never permission to disclose it. Another pod
// may have removed the account, changed its address or cured the risk
// while the lease was committing. Re-read all of those facts together.
func (s *Service) confirmWarning(ctx context.Context, id, recipient string, lease mfa.Notice) (policyRisk, error) {
	var ready policyRisk
	var unread error
	err := s.policyRead(ctx, func(tx context.Context) error {
		ready, unread = policyRisk{}, nil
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
		if err != nil && !active.any() {
			return err
		}
		if active.any() && recipient == u.Email {
			ready, unread = active, err
			return nil
		}
		if active.any() {
			// Let a new dispatch establish the changed recipient.
			st.current.Warnings[i].LeaseUntil = time.Time{}
		} else {
			st.current.Warnings = slices.Delete(st.current.Warnings, i, i+1)
		}
		st.current.Reschedule(st.now)
		return s.savePolicyState(tx, st)
	})
	if err == nil && unread != nil && s.logger != nil {
		s.logger.Warn("auth: the deadline notice of account %s names only the credentials that could be read: %v", id, unread)
	}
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
				if err != nil && !active.any() {
					return err
				}
				if !active.any() {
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
	if err != nil || !ready.any() || !s.EmailEnabled() {
		return err
	}
	if !s.MFAAvailable() {
		return ErrMFAUnknown
	}
	send, cancel := context.WithTimeout(ctx, noticeSendTimeout)
	defer cancel()
	if err = s.mailer.Send(send, mail.RenderPolicyWarning(to, mail.PolicyWarningData{User: id, Scope: lease.Scope, Due: lease.Deadline, Tokens: ready.tokens, Devices: ready.devices})); err != nil {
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
	if !s.EmailEnabled() || !s.announces() || s.records == nil || !s.MFAAvailable() {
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
