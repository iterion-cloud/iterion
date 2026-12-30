package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// policyAuthority resolves a real grant before considering platform power.
// An org administrator can manage a team in that org. A standalone team
// has no implicit org administrator and no provider anchor.
func (s *Service) policyAuthority(ctx context.Context, id Identity, scope mfa.Scope, proof bool) error {
	if s.records == nil || !scope.Valid() || scope.PolicyKey() == "" {
		return ErrPolicyInvalid
	}
	if s.offline {
		if scope != mfa.PlatformScope() {
			return ErrNotDerivable
		}
		return nil
	}
	if id.UserID == "" || (id.Credential != CredentialAccessToken && id.Credential != CredentialPAT) {
		return ErrNotDerivable
	}
	if scope.TeamID != "" && id.PinRefusesTeam(scope.TeamID) || scope.OrgID != "" && id.PinRefusesOrg(scope.OrgID) {
		return ErrNotDerivable
	}
	granted := false
	if scope.TeamID != "" {
		team, err := s.store.GetTeam(ctx, scope.TeamID)
		if err != nil {
			return err
		}
		if team.OrgID != scope.OrgID {
			return ErrNotDerivable
		}
		g, err := s.store.GetMembership(ctx, id.UserID, scope.TeamID)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return err
		}
		granted = err == nil && g.Role.AtLeast(identity.RoleAdmin)
	}
	if scope.OrgID != "" {
		if _, err := s.store.GetOrg(ctx, scope.OrgID); err != nil {
			return err
		}
		g, err := s.store.GetOrgMembership(ctx, id.UserID, scope.OrgID)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return err
		}
		granted = granted || err == nil && g.Role.AtLeast(identity.OrgRoleAdmin)
	}
	actual := scope
	if !granted {
		if !id.IsSuperAdmin {
			return ErrNotDerivable
		}
		actual = mfa.PlatformScope()
	}
	u, _, err := s.StandingAt(ctx, id, actual, "")
	if err != nil {
		return err
	}
	if !granted && !u.IsSuperAdmin {
		return ErrNotDerivable
	}
	if a, ok := ctx.Value(admissionKey{}).(admission); ok && (u.ID != a.id || a.status != u.Status || a.version != u.CredentialVersion || a.grantsFor(scope.OrgID, scope.TeamID) != u.Grants(scope.OrgID, scope.TeamID)) {
		return ErrNotDerivable
	}
	if !proof {
		return nil
	}
	if id.Credential != CredentialAccessToken {
		cat := mfa.SignInConfig
		if actual == mfa.PlatformScope() {
			cat = mfa.Platform
		}
		return categoryError{cat}
	}
	return s.authorizePolicyWrite(ctx, id, scope, "policy-relaxation", scope.PolicyKey(), true)
}

func scopeKeys(scope mfa.Scope) []string {
	var keys []string
	for _, l := range scope.PolicyPath() {
		keys = append(keys, l.PolicyKey())
	}
	return keys
}
func (s *Service) GetMFAPolicy(ctx context.Context, id Identity, scope mfa.Scope) (mfa.PolicyView, error) {
	var view mfa.PolicyView
	err := s.policyRead(ctx, func(tx context.Context) error {
		if err := s.policyAuthority(tx, id, scope, false); err != nil {
			return err
		}
		var err error
		view, err = s.policyView(tx, scope)
		return err
	})
	if err != nil {
		return mfa.PolicyView{}, err
	}
	return view, nil
}

// A new write returns its transaction's view. The edit itself can
// immediately restrict its author. A replay still requires live access.
func (s *Service) policyView(tx context.Context, scope mfa.Scope) (mfa.PolicyView, error) {
	snap, err := s.records.store.PolicySnapshot(tx, scopeKeys(scope), 0)
	if err != nil {
		return mfa.PolicyView{}, err
	}
	_, armed, err := s.enforcementState()
	if err != nil {
		return mfa.PolicyView{}, err
	}
	now, err := s.sessions.Now(tx)
	if err != nil {
		return mfa.PolicyView{}, err
	}
	view := mfa.Resolve(snap.Path(scope))
	view.Armed = !armed.IsZero()
	view.Holds = snap.ActiveHolds(now)
	if snap.Current[scope.PolicyKey()].Relaxation {
		view.Warnings = append(view.Warnings, "policy_relaxed")
	}
	if len(view.Policy.ProviderClasses) > 0 {
		view.Warnings = append(view.Warnings, "provider_classes_reopened")
	}
	if !view.Effective.AdminFeasible() && scope.Kind == mfa.ScopePlatform {
		view.Warnings = append(view.Warnings, "offline_recovery_required")
	}
	return view, nil
}

// Replays pass the immutable request binding and live authorization. Only
// a new mutation depends on the expected policy revision or the change
// classifier. In particular a successful retry cannot conflict with itself.
func (s *Service) policyAct(ctx context.Context, id Identity, scope mfa.Scope, target, kind string, intent any, write func(context.Context, time.Time) error) (bool, error) {
	if s.records == nil {
		return false, ErrNotDerivable
	}
	body, err := json.Marshal(intent)
	if err != nil {
		return false, ErrPolicyInvalid
	}
	actor := id.UserID
	if s.offline {
		actor = "offline"
	}
	b := actBinding{actor: actor, target: target, kind: kind, inputs: []string{scope.PolicyKey(), string(body)}}
	return s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		if err := s.authorizePolicyWrite(attempt, id, scope, kind, target, false); err != nil {
			return b, nil, err
		}
		return b, func(context.Context) (func(context.Context) error, error) {
			return func(tx context.Context) error {
				if err := s.records.store.FencePolicy(tx, append(scopeKeys(scope), "policy-edit")); err != nil {
					return err
				}
				if err := s.authorizePolicyWrite(tx, id, scope, kind, target, false); err != nil {
					return err
				}
				now, err := s.sessions.Now(tx)
				if err != nil {
					return err
				}
				if err = write(tx, now); err != nil {
					return err
				}
				if s.offline {
					return nil
				}
				if !id.ExpiresAt.IsZero() && !s.now().Before(id.ExpiresAt) {
					return ErrTokenExpired
				}
				return s.touch(tx, id, identity.CredentialWrite{})
			}, nil
		}, nil
	})
}

func (s *Service) PutMFAPolicy(ctx context.Context, id Identity, scope mfa.Scope, change mfa.PolicyChange) (mfa.PolicyView, error) {
	if s.offline || change.Policy == nil || change.Revision < 0 {
		return mfa.PolicyView{}, ErrPolicyInvalid
	}
	return s.changePolicy(ctx, id, scope, change, nil)
}
func (s *Service) changePolicy(ctx context.Context, id Identity, scope mfa.Scope, change mfa.PolicyChange, offline *mfa.OfflineChange) (mfa.PolicyView, error) {
	key := scope.PolicyKey()
	var intent any = change
	if offline != nil {
		intent = *offline
	}
	var committed mfa.PolicyView
	replay, err := s.policyAct(ctx, id, scope, key, "write-mfa-policy", intent, func(tx context.Context, now time.Time) error {
		snap, err := s.records.store.PolicySnapshot(tx, nil, -1)
		if err != nil {
			return err
		}
		before := snap.Current[key]
		actor := id.UserID
		if offline != nil {
			actor = "offline"
			change, err = offline.Change(before)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrPolicyInvalid, err)
			}
		}
		if before.Revision != change.Revision {
			return ErrPolicyConflict
		}
		path := snap.Path(scope)
		parent := mfa.Resolve(path[:len(path)-1]).Effective
		if err = change.Policy.ValidateEdit(scope, parent, before.Policy); err != nil {
			return fmt.Errorf("%w: %w", ErrPolicyInvalid, err)
		}
		// The path's history: a method an ancestor refused under a running
		// hold still counts below it, so refusing it there is a rise.
		history, err := s.records.store.PolicySnapshot(tx, scopeKeys(scope), 0)
		if err != nil {
			return err
		}
		next := mfa.Snapshot{Current: maps.Clone(snap.Current), Changes: history.Changes}
		r := mfa.Revision{Key: key, Scope: scope, Revision: before.Revision + 1, Before: before.Policy, Policy: *change.Policy, At: now, Act: ActID(tx), Actor: actor}
		next.Current[key] = r
		prior, proposed := snap.Effective(scope), next.Effective(scope)
		r.Fields, r.Relaxation = mfa.CompareAt(snap, next, scope, now)
		if len(r.Fields) > 0 {
			r.HoldUntil = now.Add(snap.Effective(mfa.PlatformScope()).Grace())
		}
		if scope.Kind == mfa.ScopePlatform {
			// Breaking a class is a distinct, immediately effective operation.
			// It must not be used to smuggle an unrelated impossible requirement.
			broken := !slices.Equal(prior.Broken, proposed.Broken)
			if broken && !proposed.AdminFeasible() {
				check := r.Policy
				check.Broken = before.Policy.Broken
				if !reflect.DeepEqual(check, before.Policy) {
					return ErrPolicyNotMet
				}
			} else if !proposed.AdminFeasible() {
				return ErrPolicyNotMet
			}
			if err = s.emailOTPAllowance(prior, proposed); err != nil {
				return err
			}
			if !slices.Equal(prior.Primaries, proposed.Primaries) && !mfa.AllowsAll(proposed.Primaries, prior.Primaries) {
				if err = s.adminPrimaries(tx, proposed); err != nil {
					return err
				}
			}
		}
		for _, child := range snap.Current {
			if child.Key == key || !slices.Contains(scopeKeys(child.Scope), key) {
				continue
			}
			_, needsProof := mfa.CompareAt(snap, next, child.Scope, now)
			r.Relaxation = r.Relaxation || needsProof
		}
		widened := mfa.ReopenWidens(before.Policy.ProviderClasses, change.Policy.ProviderClasses)
		if err = s.admitReopens(tx, widened); err != nil {
			return err
		}
		switch {
		case len(widened) > 0:
			// It asks all a relaxation does, and more of the proofs.
			r.Relaxation = true
			err = s.authorizePolicyWrite(tx, id, scope, "policy-relaxation", key, true, widened...)
		case r.Relaxation:
			err = s.policyAuthority(tx, id, scope, true)
		}
		if err != nil {
			return err
		}
		if err = s.records.store.CommitPolicy(tx, r); err != nil {
			return err
		}
		committed, err = s.policyView(tx, scope)
		return err
	})
	if err != nil {
		return mfa.PolicyView{}, err
	}
	if !replay {
		// A concurrent revocation suppresses the protected representation,
		// never the audit of the committed revision. Self-restriction gets
		// a minimal acknowledgement, with no inherited policy data.
		err = s.policyRead(ctx, func(tx context.Context) error { return s.policyAuthority(tx, id, scope, false) })
		if errors.Is(err, ErrRestricted) || errors.Is(err, ErrPATPolicy) {
			return mfa.PolicyView{Scope: key, Revision: committed.Revision, CommittedRevision: committed.Revision, ReceiptOnly: true}, nil
		}
		if err != nil {
			return mfa.PolicyView{CommittedRevision: committed.Revision}, err
		}
		committed.CommittedRevision = committed.Revision
		return committed, nil
	}
	v, err := s.GetMFAPolicy(ctx, id, scope)
	v.Replayed = replay
	return v, err
}

func (s *Service) adminPrimaries(tx context.Context, p mfa.PolicySpec) error {
	if err := s.records.store.FencePolicy(tx, []string{"admin-primaries"}); err != nil {
		return err
	}
	users, err := s.store.ListUsers(tx, identity.UserFilter{})
	if err != nil {
		return err
	}
	for _, candidate := range users {
		if !candidate.IsSuperAdmin || candidate.Status == identity.UserStatusErased {
			continue
		}
		u, facts, err := s.facts(tx, candidate)
		if err != nil {
			return err
		}
		if !u.IsSuperAdmin {
			continue
		}
		ok := slices.ContainsFunc(facts.Credentials, func(c mfa.Credential) bool {
			return !c.Unusable && slices.Contains(p.Primaries, c.Method) && facts.Trusts(mfa.PlatformScope(), c.Anchors)
		})
		if !ok {
			return ErrPolicyNotMet
		}
		if _, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) OfflineMFAPolicy(ctx context.Context, change mfa.OfflineChange) (mfa.PolicyView, error) {
	if !s.offline {
		return mfa.PolicyView{}, ErrNotDerivable
	}
	return s.changePolicy(ctx, Identity{}, mfa.PlatformScope(), mfa.PolicyChange{}, &change)
}
func (s *Service) GetMFAExemption(ctx context.Context, id Identity, target string) (mfa.ExemptionView, error) {
	if s.offline || target == "" {
		return mfa.ExemptionView{}, ErrNotDerivable
	}
	var view mfa.ExemptionView
	err := s.policyRead(ctx, func(tx context.Context) error {
		if err := s.policyAuthority(tx, id, mfa.PlatformScope(), false); err != nil {
			return err
		}
		u, err := s.store.GetUser(tx, target)
		if err != nil {
			return err
		}
		if u.Status == identity.UserStatusErased {
			return identity.ErrNotFound
		}
		t, err := s.records.store.ReadTimeline(tx, target)
		if err != nil {
			return err
		}
		now, err := s.sessions.Now(tx)
		if err != nil {
			return err
		}
		view = t.Exemption
		view.Active = now.Before(view.ExpiresAt)
		return nil
	})
	return view, err
}
func (s *Service) PutMFAExemption(ctx context.Context, id Identity, target string, c mfa.ExemptionChange) (mfa.ExemptionView, error) {
	if s.offline || target == id.UserID || target == "" {
		return mfa.ExemptionView{}, ErrNotDerivable
	}
	if c.Revision < 0 || !c.Revoke && (strings.TrimSpace(c.Reason) == "" || c.ExpiresAt.IsZero()) {
		return mfa.ExemptionView{}, ErrPolicyInvalid
	}
	kind := "grant-mfa-exemption"
	if c.Revoke {
		kind = "remove-mfa-exemption"
	}
	replay, err := s.policyAct(ctx, id, mfa.PlatformScope(), target, kind, c, func(tx context.Context, now time.Time) error {
		if err := s.policyAuthority(tx, id, mfa.PlatformScope(), true); err != nil {
			return err
		}
		c.ExpiresAt = c.ExpiresAt.UTC().Truncate(time.Millisecond)
		if !c.Revoke && !c.ExpiresAt.After(now) {
			return ErrPolicyInvalid
		}
		u, err := s.store.WriteCredential(tx, target, identity.CredentialWrite{})
		if err != nil {
			return err
		}
		if u.Status == identity.UserStatusErased {
			return identity.ErrNotFound
		}
		t, err := s.records.store.ReadTimeline(tx, target)
		if err != nil {
			return err
		}
		if t.Exemption.Revision != c.Revision {
			return ErrPolicyConflict
		}
		t.Exemption = mfa.ExemptionView{Revision: c.Revision + 1}
		if !c.Revoke {
			t.Exemption.ExpiresAt = c.ExpiresAt
			t.Exemption.Reason = strings.TrimSpace(c.Reason)
		}
		t.ExemptedBy = id.UserID
		t.ExemptionAct = ActID(tx)
		return s.records.store.SaveTimeline(tx, t)
	})
	if err != nil {
		return mfa.ExemptionView{}, err
	}
	v, err := s.GetMFAExemption(ctx, id, target)
	if err != nil {
		v = mfa.ExemptionView{}
	}
	if !replay {
		// The audit names this write even when a later act superseded it
		// or standing was revoked before the protected read.
		v.CommittedRevision = c.Revision + 1
	}
	v.Replayed = replay
	return v, err
}

// authorizePolicyWrite is the step-up of a policy write. One that reopens
// classes for the providers widened counts untainted proofs only, none made
// through one of them (ADR-191 §3).
func (s *Service) authorizePolicyWrite(ctx context.Context, id Identity, scope mfa.Scope, kind, target string, mandatory bool, widened ...mfa.ProviderReopen) error {
	if !mandatory || s.offline {
		// Retain the policy endpoint's admitted credential version and exact
		// parent check even for ordinary edits. A receipt can predate a new
		// policy revision, never the loss of the authority used for the edit.
		if err := s.policyAuthority(ctx, id, scope, false); err != nil || s.offline {
			return err
		}
	}
	action := mfa.Action{Operation: kind, Target: target, Scope: scope, Category: mfa.SignInConfig, Grant: mfa.Manage, Always: mandatory}
	if scope == mfa.PlatformScope() {
		action.Category = mfa.Platform
		action.Grant = ""
	}
	action.Untainted = len(widened) > 0
	for _, r := range widened {
		if !action.ExcludeProvider(r.Key) {
			return ErrNotDerivable
		}
	}
	_, _, err := s.authorizeAction(ctx, id, action)
	return err
}
