// Package authz evaluates additive object permissions over current tenancy,
// role defaults, ownership and explicit user/role grants. Authentication and
// loading canonical, current facts belong to the caller, not to this evaluator.
package authz

import (
	"fmt"
	"slices"
)

type Action string

const (
	BotRead       Action = "bot.read"
	BotSourceRead Action = "bot.source.read"
	BotCreate     Action = "bot.create"
	BotRun        Action = "bot.run"
	BotUpdate     Action = "bot.update"
	BotDelete     Action = "bot.delete"
	BotShare      Action = "bot.share"
)

// Grant names exactly one user or team role. Roles are exact matches, not
// ranks: granting a viewer does not silently grant an unrelated capability.
type Grant struct {
	UserID  string   `json:"user_id,omitempty" bson:"user_id,omitempty"`
	Role    string   `json:"role,omitempty" bson:"role,omitempty"`
	Actions []Action `json:"actions" bson:"actions"`
}

// Access lives on the resource's canonical row. Creator provenance is separate.
type Access struct {
	OwnerID string  `json:"owner_id" bson:"owner_id"`
	Grants  []Grant `json:"grants" bson:"grants"`
}

func (a Access) Clone() Access {
	a.Grants = slices.Clone(a.Grants)
	for i := range a.Grants {
		a.Grants[i].Actions = slices.Clone(a.Grants[i].Actions)
	}
	return a
}

// Principal contains current, server-resolved facts, never unverified claims.
// Administrator means authority over THIS tenant, not an arbitrary org.
type Principal struct {
	UserID        string
	Role          string
	TenantID      string
	Member        bool
	Administrator bool
}

type Resource struct {
	ID       string
	TenantID string
	Access   Access
}

// Definition is the extension seam: a resource family declares its actions,
// defaults and implications without a resource-kind switch in the evaluator.
type Definition struct {
	Action    Action   `json:"action"`
	Roles     []string `json:"roles"`
	Owner     bool     `json:"owner"`
	Grantable bool     `json:"grantable"`
	Implies   []Action `json:"implies,omitempty"`
}

type Policy struct {
	// LegacyTeamEditor preserves ownerless bot compatibility only while its role defaults are inherited.
	LegacyTeamEditor bool         `json:"-"`
	Definitions      []Definition `json:"definitions"`
}

type Decision struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
}

// BotPolicy is the global default matrix for authored bots. Run admission
// additionally owes the existing launch gate (budgets, suspension, credential
// authority). Source text is deliberately distinct from catalog metadata.
func BotPolicy() Policy {
	return Policy{LegacyTeamEditor: true, Definitions: []Definition{
		{Action: BotRead, Roles: []string{"viewer", "member", "config_editor"}, Owner: true, Grantable: true},
		{Action: BotCreate, Roles: []string{"member", "config_editor"}},
		{Action: BotRun, Roles: []string{"member"}},
		{Action: BotSourceRead, Owner: true, Grantable: true, Implies: []Action{BotRead}},
		{Action: BotUpdate, Owner: true, Grantable: true, Implies: []Action{BotSourceRead, BotRead}},
		{Action: BotDelete, Owner: true, Grantable: true, Implies: []Action{BotRead}},
		{Action: BotShare, Owner: true},
	}}
}

func (p Policy) definition(action Action) (Definition, bool) {
	for _, d := range p.Definitions {
		if d.Action == action {
			return d, true
		}
	}
	return Definition{}, false
}

// Defines reports whether an action belongs to this resource policy. Boundary
// adapters use it before legacy or platform exceptions.
func (p Policy) Defines(action Action) bool {
	_, known := p.definition(action)
	return known
}

func (p Policy) ValidateAccess(a Access) error {
	if a.OwnerID == "" {
		return fmt.Errorf("owner_id is required")
	}
	for _, g := range a.Grants {
		if (g.UserID == "") == (g.Role == "") {
			return fmt.Errorf("a grant names exactly one user_id or role")
		}
		if len(g.Actions) == 0 {
			return fmt.Errorf("a grant needs at least one action")
		}
		for _, action := range g.Actions {
			d, ok := p.definition(action)
			if !ok || !d.Grantable {
				return fmt.Errorf("action %q is not delegable", action)
			}
		}
	}
	return nil
}

// Decide never crosses tenancy and never turns ownership or an ACL into a
// membership. A missing/unknown action denies even an administrator.
func (p Policy) Decide(subject Principal, action Action, object Resource) Decision {
	d, known := p.definition(action)
	if !known {
		return Decision{Reason: "unknown_action"}
	}
	if subject.UserID == "" || subject.TenantID == "" || subject.TenantID != object.TenantID {
		return Decision{Reason: "tenant_boundary"}
	}
	if !subject.Member && !subject.Administrator {
		return Decision{Reason: "not_a_member"}
	}
	if subject.Administrator {
		return Decision{Allowed: true, Reason: "administrator"}
	}
	if p.roleAllows(subject.Role, action) {
		return Decision{Allowed: true, Reason: "role_default"}
	}
	if object.ID == "" {
		return Decision{Reason: "object_required"}
	}
	if d.Owner && object.Access.OwnerID != "" && subject.UserID == object.Access.OwnerID {
		return Decision{Allowed: true, Reason: "owner"}
	}
	for _, g := range object.Access.Grants {
		if (g.UserID == "") == (g.Role == "") {
			continue
		}
		if g.UserID != subject.UserID && (g.Role == "" || g.Role != subject.Role) {
			continue
		}
		for _, granted := range g.Actions {
			gd, ok := p.definition(granted)
			if ok && gd.Grantable && (granted == action || slices.Contains(gd.Implies, action)) {
				return Decision{Allowed: true, Reason: "object_grant"}
			}
		}
	}
	return Decision{Reason: "not_granted"}
}

// A role permission has the same implications as an object grant.
func (p Policy) roleAllows(role string, action Action) bool {
	for _, d := range p.Definitions {
		if slices.Contains(d.Roles, role) && (d.Action == action || slices.Contains(d.Implies, action)) {
			return true
		}
	}
	return false
}
