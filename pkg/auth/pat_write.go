package auth

import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func (s *Service) RecordsEnabled() bool { return s != nil && s.records != nil }

// PATWrite freezes proof at the pin selected for this row. Only a
// platform administrator can mint a credential without a pin.
func (s *Service) PATWrite(ctx context.Context, actor Identity, team, kind string, inputs []string, fn func(Write) error) (bool, error) {
	if !s.RecordsEnabled() || actor.Credential != CredentialAccessToken {
		return false, ErrNotDerivable
	}
	a := mfa.Action{Operation: kind, Target: actor.UserID, Scope: mfa.PlatformScope(), Category: mfa.Platform}
	if team != "" {
		a.Scope = mfa.ScopeForTeam("", team)
		a.Category = mfa.Credentials
		a.Grant = mfa.PinnedMember
		a.Target = team
	}
	if kind == "enable-pat" && len(inputs) > 0 {
		a.Target = inputs[0]
	}
	if len(inputs) > 1 && inputs[1] != "" {
		a.Target = inputs[1]
	}
	starter, err := s.PlanAction(ctx, actor, a)
	if err != nil {
		return false, err
	}
	check := func(ctx context.Context) (Write, error) {
		var w Write
		err := s.policyRead(ctx, func(tx context.Context) error {
			u, v, err := s.checkStarter(tx, starter)
			w = Write{ctx: tx, actor: u, verdict: v}
			return err
		})
		return w, err
	}
	b := actBinding{actor: actor.UserID, target: actor.UserID, kind: kind, inputs: append([]string{team}, inputs...)}
	return s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		if _, err := check(attempt); err != nil {
			return b, nil, err
		}
		return b, func(context.Context) (func(context.Context) error, error) {
			return func(tx context.Context) error {
				w, err := check(tx)
				if err != nil {
					return err
				}
				if err = fn(w); err != nil {
					return err
				}
				if s.listPAT != nil {
					if err = s.reviewPATDeadline(tx, w.actor, team); err != nil {
						return err
					}
				}
				if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
					return ErrTokenExpired
				}
				return s.touch(tx, actor, identity.CredentialWrite{})
			}, nil
		}, nil
	})
}

// A newly written or re-enabled row may be the first token affected by
// an existing deadline. Resolve its current pin or default after the write.
func (s *Service) reviewPATDeadline(tx context.Context, u identity.User, team string) error {
	if s.records == nil {
		return nil
	}
	u, a, err := s.facts(tx, u)
	if err != nil {
		return err
	}
	lc, err := s.prepareLogin(tx, u, team)
	if err != nil {
		return err
	}
	_, err = s.resolvePolicy(tx, u, &mfa.Request{Account: a, Scope: lc.scope(), PAT: true})
	return err
}
