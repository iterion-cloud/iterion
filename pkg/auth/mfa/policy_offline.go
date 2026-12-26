package mfa

import (
	"errors"
	"slices"
)

type OfflineChange struct {
	Role           string
	Required       *bool
	Minimum        Level
	WidenPrimaries []Kind
	Reopen         Class
	Assumed        bool
}

func (c OfflineChange) Change(before Revision) (PolicyChange, error) {
	invalid := errors.New("mfa: expected a single permitted offline action")
	prior := Resolve([]Layer{{Scope: PlatformScope(), Spec: before.Policy}}).Effective
	p := before.Policy.Clone()
	switch {
	case c.Role != "" && c.Required != nil && c.WidenPrimaries == nil && c.Reopen == "":
		was, ok := prior.Roles[c.Role]
		if !ok || c.Minimum != "" && (!*c.Required || c.Minimum.rank() == 0) {
			return PolicyChange{}, invalid
		}
		if c.Minimum == "" {
			c.Minimum = was.Minimum
		}
		if c.Assumed && (!*was.Required || *c.Required && c.Minimum.rank() >= was.Minimum.rank()) {
			return PolicyChange{}, invalid
		}
		if p.Roles == nil {
			p.Roles = map[string]RoleRule{}
		}
		p.Roles[c.Role] = RoleRule{Required: copyPtr(c.Required), Minimum: c.Minimum}
	case c.Role == "" && c.Required == nil && c.Minimum == "" && len(c.WidenPrimaries) > 0 && c.Reopen == "" && !c.Assumed:
		p.Primaries = slices.Clone(prior.Primaries)
		for _, kind := range c.WidenPrimaries {
			if !slices.Contains(p.Primaries, kind) {
				p.Primaries = append(p.Primaries, kind)
			}
		}
		if len(p.Primaries) == len(prior.Primaries) {
			return PolicyChange{}, invalid
		}
	case c.Role == "" && c.Required == nil && c.Minimum == "" && c.WidenPrimaries == nil && c.Reopen != "" && !c.Assumed:
		if !slices.Contains(prior.Broken, c.Reopen) {
			return PolicyChange{}, invalid
		}
		p.Broken = slices.DeleteFunc(slices.Clone(prior.Broken), func(k Class) bool { return k == c.Reopen })
	default:
		return PolicyChange{}, invalid
	}
	return PolicyChange{Revision: before.Revision, Policy: &p}, nil
}

func AllowsAll(set, required []Kind) bool { return subset(required, set) }
