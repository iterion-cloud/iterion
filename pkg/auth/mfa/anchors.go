package mfa

import (
	"slices"
	"strings"
)

// Anchors records the parties whose control sufficed to write a credential.
// Writers persist a sorted, explicit empty set for an untainted record.
type Anchors []string

const Mail = "mail"

func ProviderAnchor(orgID, provider string) string {
	if orgID == "" || provider == "" || strings.Contains(orgID, "/") || strings.Contains(provider, "/") {
		return "unknown:" + orgID + "/" + provider
	}
	return "org:" + orgID + "/" + provider
}

// Union returns a canonical set with private backing storage.
func Union(sets ...Anchors) Anchors {
	result := Anchors{}
	for _, set := range sets {
		result = append(result, set...)
	}
	slices.Sort(result)
	return slices.Compact(result)
}

func (a Anchors) Contains(s string) bool { return slices.Contains(a, s) }

func (a Anchors) SubsetOf(b Anchors) bool {
	for _, k := range a {
		if !b.Contains(k) {
			return false
		}
	}
	return true
}

func (a Anchors) Equal(b Anchors) bool { return a.SubsetOf(b) && b.SubsetOf(a) }

func (a Anchors) intersect(b Anchors) Anchors {
	both := Anchors{}
	for _, x := range a {
		if b.Contains(x) {
			both = append(both, x)
		}
	}
	return Union(both)
}

// AccountTrust intersects the trust caps of *all* primaries. A removed
// primary is still part of the intersection after an unauthorised removal.
// A deleted provider and the mailbox never acquire account trust.
func (a Account) AccountTrust() Anchors {
	var trust Anchors
	add := func(set Anchors) {
		if set == nil {
			return
		}
		if trust == nil {
			trust = Union(set)
		} else {
			trust = trust.intersect(set)
		}
	}
	visited(len(a.Credentials))
	for _, c := range a.Credentials {
		if c.Method.primary() {
			add(c.CountedFor())
		}
	}
	for _, removed := range a.Retained {
		add(removed)
	}
	if a.UnknownPrimary {
		return Anchors{}
	}
	return slices.DeleteFunc(trust.intersect(a.Providers), func(s string) bool { return !orgAnchor(s) })
}

func orgAnchor(s string) bool {
	org, provider, ok := strings.Cut(strings.TrimPrefix(s, "org:"), "/")
	return strings.HasPrefix(s, "org:") && ok && org != "" && provider != "" && !strings.Contains(provider, "/")
}

// Trusts does not confer membership. Providers lists current provider
// anchors for the account and its destinations, resolved on the primary.
func (a Account) Trusts(s Scope, anchors Anchors) bool { return a.trusts(s, anchors, a.AccountTrust) }

// trusts is Trusts reading the account trust through accountTrust, called
// only at the account level and for a non-empty set.
func (a Account) trusts(s Scope, anchors Anchors, accountTrust func() Anchors) bool {
	if !s.Valid() {
		return false
	}
	if len(anchors) == 0 {
		return true
	}
	switch s.Kind {
	case ScopeOrg, ScopeTeam:
		for _, name := range anchors {
			if !orgAnchor(name) || !strings.HasPrefix(name, "org:"+s.OrgID+"/") || !a.Providers.Contains(name) {
				return false
			}
		}
		return true
	case ScopeAccount:
		return anchors.SubsetOf(accountTrust())
	}
	return false
}
