package mfa

import (
	"slices"
	"time"
)

// Schedule records one intent per affected owner, setter and due date.
// A shorter date supersedes pending work for the same floor. A lower
// floor can bind sooner than a stronger one for the same setter. Keep
// sent receipts until they expire so revisiting a date stays silent.
func (t *Timeline) Schedule(warnings []Warning, now time.Time) {
	t.Warnings = slices.DeleteFunc(t.Warnings, func(n Notice) bool { return !now.Before(n.Deadline) })
	for _, w := range warnings {
		if !now.Before(w.Deadline) || slices.ContainsFunc(t.Warnings, func(n Notice) bool {
			return n.Scope == w.Scope && n.Deadline.Equal(w.Deadline)
		}) {
			continue
		}
		i := slices.IndexFunc(t.Warnings, func(n Notice) bool {
			return !n.Sent && n.Scope == w.Scope && n.Minimum == w.Minimum
		})
		if i < 0 {
			t.Warnings = append(t.Warnings, Notice{Warning: w})
		} else {
			t.Warnings[i] = Notice{Warning: w}
		}
	}
	t.Reschedule(now)
}
func (t *Timeline) Reschedule(now time.Time) {
	old := t.NextNotice
	t.NextNotice = time.Time{}
	for _, n := range t.Warnings {
		if n.Sent || !n.Deadline.After(now) {
			continue
		}
		due := n.LeaseUntil
		if due.IsZero() {
			due = now
			if !old.IsZero() && old.Before(now) {
				due = old
			}
		}
		if t.NextNotice.IsZero() || due.Before(t.NextNotice) {
			t.NextNotice = due
		}
	}
}

// AtRisk checks only the warned floor, not unrelated future changes.
func (p Policy) AtRisk(r Request, w Warning, f Facts) bool {
	for _, scope := range f.scopes() {
		if scope.PolicyKey() != w.Scope {
			continue
		}
		req := Requirement{Scope: scope, Minimum: w.Minimum}
		if r.Scope == AccountScope() && (!f.Admin || scope != PlatformScope()) {
			req.origin = scope
			req.Scope = AccountScope()
		}
		r.Policy.Binding = append(slices.Clone(p.Binding), req)
		return Evaluate(r).Outcome != Full
	}
	return false
}

func (p Policy) Restriction(a Account) string {
	usable := false
	for _, c := range a.Credentials {
		if c.Unusable || !c.Method.primary() || !a.Trusts(AccountScope(), c.Anchors) {
			continue
		}
		if p.acceptedAt(c.Proof(p.asOf), PlatformScope(), "", p.asOf) || c.Designated {
			usable = true
		}
	}
	if !usable {
		return "admin_reset"
	}
	for _, r := range p.Binding {
		if !slices.ContainsFunc(a.Credentials, func(c Credential) bool { return c.Method.primary() && !c.Unusable && a.Trusts(r.Scope, c.Anchors) }) {
			return "primary_untrusted"
		}
		if r.Minimum == PhishingResistant {
			return "no_method"
		}
	}
	if !p.TOTPAllowed(SHA512, TransportPQ) && !p.TOTPAllowed(SHA1, TransportPQ) {
		return "no_method"
	}
	// The held predicate of the gate (evaluation.held): the mailbox stands
	// beside the factors, so it never spares an enrolled account the reset.
	if a.Enrolled() && !slices.ContainsFunc(a.Credentials, p.usableHeld) {
		return "admin_reset"
	}
	return "enrol"
}

// usableHeld is the gate's held predicate (evaluation.held) under p: a
// held factor or recovery batch that can answer and that the platform
// accepts.
func (p Policy) usableHeld(c Credential) bool {
	return !c.Method.primary() && !compiled.notHeld(c.Method) && !c.Unusable && p.acceptedAt(c.Proof(p.asOf), PlatformScope(), "", p.asOf)
}

// HoldsUsableSecond reports a usable held second factor other than the
// recovery batch on a. A recovery code meets a requirement only beside such
// a factor (evaluation.heldSecond), so an account without one holds no
// factor that meets a requirement.
func (p Policy) HoldsUsableSecond(a Account) bool {
	return slices.ContainsFunc(a.Credentials, func(c Credential) bool { return c.Method != KindRecovery && p.usableHeld(c) })
}
