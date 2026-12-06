package authz

import (
	"context"
	"fmt"
	"slices"
	"time"
)

const (
	KeyRead   Action = "key.read"
	KeyCreate Action = "key.create"
	KeyUse    Action = "key.use"
	KeyUpdate Action = "key.update"
	KeyDelete Action = "key.delete"
	KeyShare  Action = "key.share"
)

func KeyPolicy() Policy {
	return Policy{Definitions: []Definition{
		{Action: KeyRead, Roles: []string{"viewer", "member", "config_editor"}, Owner: true, Grantable: true},
		{Action: KeyCreate, Roles: []string{"member", "config_editor"}},
		{Action: KeyUse, Roles: []string{"member"}, Owner: true, Grantable: true, Implies: []Action{KeyRead}},
		{Action: KeyUpdate, Owner: true, Grantable: true, Implies: []Action{KeyRead}},
		{Action: KeyDelete, Owner: true, Grantable: true, Implies: []Action{KeyRead}},
		{Action: KeyShare, Owner: true},
	}}
}

// Settings replaces the defaults of a named role across managed resource
// families. An absent role inherits built-ins; an empty list removes its role
// defaults, never its ownership or explicit grants. Administrative recovery
// and sharing authority are not editable role defaults.
type Settings struct {
	Overrides map[string][]Action `json:"overrides" bson:"overrides"`
	UpdatedAt time.Time           `json:"updated_at" bson:"updated_at"`
	UpdatedBy string              `json:"updated_by" bson:"updated_by"`
}

func ConfigurableRoles() []string {
	return []string{"viewer", "member", "config_editor", "config_curator"}
}
func Configurable(action Action) bool {
	return (BotPolicy().Defines(action) || KeyPolicy().Defines(action)) && action != BotShare && action != KeyShare && action != BotRun
}

func (s Settings) Clone() Settings {
	if s.Overrides == nil {
		return s
	}
	out := make(map[string][]Action, len(s.Overrides))
	for role, actions := range s.Overrides {
		out[role] = slices.Clone(actions)
	}
	s.Overrides = out
	return s
}
func (s Settings) Validate() error {
	for role, actions := range s.Overrides {
		if actions == nil {
			return fmt.Errorf("role %q requires an action array; omit the role to inherit", role)
		}
		if !slices.Contains(ConfigurableRoles(), role) {
			return fmt.Errorf("unknown or protected role %q", role)
		}
		seen := map[Action]bool{}
		for _, a := range actions {
			if !Configurable(a) {
				return fmt.Errorf("action %q is not a configurable default", a)
			}
			if seen[a] {
				return fmt.Errorf("duplicate action %q", a)
			}
			seen[a] = true
		}
	}
	return nil
}
func (s Settings) Apply(base Policy) (Policy, error) {
	if err := s.Validate(); err != nil {
		return Policy{}, err
	}
	out := Policy{Definitions: slices.Clone(base.Definitions), LegacyTeamEditor: base.LegacyTeamEditor}
	if _, changed := s.Overrides["config_editor"]; changed {
		out.LegacyTeamEditor = false
	}
	for i := range out.Definitions {
		d := &out.Definitions[i]
		d.Roles = slices.Clone(d.Roles)
		d.Implies = slices.Clone(d.Implies)
		if !Configurable(d.Action) {
			continue
		}
		for role, actions := range s.Overrides {
			d.Roles = slices.DeleteFunc(d.Roles, func(v string) bool { return v == role })
			if slices.Contains(actions, d.Action) {
				d.Roles = append(d.Roles, role)
			}
		}
	}
	return out, nil
}

type SettingsReader interface {
	Get(context.Context) (*Settings, error)
}

// Resolve reads current authority, without a stale-success cache. A failed or
// malformed read denies; missing settings inherit the documented defaults.
func Resolve(ctx context.Context, reader SettingsReader, base Policy) (Policy, error) {
	if reader == nil {
		return base, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rec, err := reader.Get(ctx)
	if err != nil {
		return Policy{}, fmt.Errorf("authorization settings unavailable: %w", err)
	}
	if rec == nil {
		return base, nil
	}
	return rec.Apply(base)
}
