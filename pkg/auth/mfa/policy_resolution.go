package mfa

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

var roleKeys = []string{"super_admin", "org:owner", "org:admin", "org:member", "team:owner", "team:admin", "team:member", "team:viewer", "team:config_editor", "team:config_curator"}
var categories = []Category{AccountSecurity, Platform, SignInConfig, Credentials, Members, OrgSettings}

// compiledMethods are the second-factor methods allowed by default. A
// known method outside them is off until a policy names it.
var compiledMethods = []Kind{KindTOTP, KindRecovery}
var policyMethods = []Kind{KindTOTP, KindRecovery, KindEmailOTP}
var secondClasses = []Class{Symmetric, SymmetricLegacy, "pq", "interim"}
var publicClasses = []Class{"pq", "interim", "legacy", "classical_256", "eddsa"}
var publicAlgorithms = []string{"ML-DSA-87", "ML-DSA-65", "ML-DSA-44", "ESP384", "ESP512", "ES384", "ES512", "PS256", "PS384", "PS512", "RS256", "RS384", "RS512", "ES256", "Ed25519", "ES256K", "ESP256", "EdDSA", "Ed448"}
var secondAlgorithms = slices.Concat([]string{SHA512, SHA1, HMACSHA384}, publicAlgorithms)

func ptr[T any](v T) *T { return &v }

func (s Scope) PolicyKey() string {
	switch s.Kind {
	case ScopePlatform:
		return "platform"
	case ScopeOrg:
		return "org:" + s.OrgID
	case ScopeTeam:
		return "team:" + s.TeamID
	}
	return ""
}
func (s Scope) PolicyPath() []Scope {
	out := []Scope{PlatformScope()}
	if s.OrgID != "" {
		out = append(out, ScopeForOrg(s.OrgID))
	}
	if s.Kind == ScopeTeam {
		out = append(out, s)
	}
	return out
}

func defaultRole(key string) RoleRule {
	return RoleRule{Required: ptr(key == "super_admin"), Minimum: AAL2}
}

func Defaults() PolicySpec {
	p := PolicySpec{
		Roles: map[string]RoleRule{}, Categories: map[Category]CategoryRule{}, Mode: "every_login",
		RiskRules: AllRiskRules(),
		Primaries: []Kind{KindPassword, KindLink}, Methods: slices.Clone(compiledMethods),
		Classes: slices.Clone(secondClasses), Algorithms: slices.Clone(secondAlgorithms), TOTPAlgorithms: []string{SHA512, SHA1},
		PasswordlessClasses: []Class{"pq", "interim"}, PasswordlessAlgorithms: slices.Clone(publicAlgorithms), Broken: []Class{},
		GraceSeconds: ptr(int64(7 * 24 * 60 * 60)), FloorSeconds: ptr(int64(5 * 60)), RequirePQTransport: ptr(false)}
	for _, key := range roleKeys {
		p.Roles[key] = defaultRole(key)
	}
	for _, cat := range categories {
		age, _ := cat.MaximumAge()
		p.Categories[cat] = CategoryRule{MaxAgeSeconds: ptr(int64(age / time.Second))}
	}
	return p
}

func validSet[T comparable](set, valid []T) bool {
	seen := map[T]bool{}
	for _, v := range set {
		if seen[v] || !slices.Contains(valid, v) {
			return false
		}
		seen[v] = true
	}
	return true
}

// validEdit is validSet for a list whose level holds held already.
func validEdit[T comparable](set, valid, held []T) bool {
	return validSet(set, slices.Concat(valid, held))
}

func sameValue[T comparable](a, b *T) bool { return a == b || a != nil && b != nil && *a == *b }

func subset[T comparable](a, b []T) bool {
	for _, v := range a {
		if !slices.Contains(b, v) {
			return false
		}
	}
	return true
}
func compatibleRole(scope Scope, k string) bool {
	return scope.Kind == ScopePlatform || (scope.Kind == ScopeOrg && k != "super_admin") || (scope.Kind == ScopeTeam && strings.HasPrefix(k, "team:"))
}
func validSeconds(n *int64) bool { return n == nil || *n >= 0 && *n <= (1<<63-1)/int64(time.Second) }

// within reports whether every value of a is in parent or was already in
// held: a choice the level kept since an ancestor's later tightening.
func within[T comparable](a, parent, held []T) bool {
	for _, v := range a {
		if !slices.Contains(parent, v) && !slices.Contains(held, v) {
			return false
		}
	}
	return true
}

// Validate judges p as a level's first document: ValidateEdit with nothing
// held.
func (p PolicySpec) Validate(scope Scope, parent PolicySpec) error {
	return p.ValidateEdit(scope, parent, PolicySpec{})
}

// ValidateEdit judges p, a level's next document, against its parent's
// resolved policy and held, the document the level holds now. A level can
// only tighten (ADR-191 §4): below the platform a choice looser than the
// parent is refused, unless the level already held it, a value an
// ancestor's later tightening overtook. Keeping it loosens nothing: below
// the platform the resolution narrows the lists, ORs the transport, keeps
// the shorter durations and the stronger minimums, and a level's own
// requirement binds under its own trust, beside the ancestor's. Judging the
// whole document against the parent instead refused every edit of a level
// that kept such a value, until it raised or dropped it. A value this binary
// does not know is refused too, unless the level already held it as it is: a
// later binary wrote it, and neither an edit of another field nor the offline
// recovery is refused over it.
func (p PolicySpec) ValidateEdit(scope Scope, parent, held PolicySpec) error {
	if !scope.Valid() || scope.PolicyKey() == "" {
		return fmt.Errorf("invalid policy scope")
	}
	platform := scope.Kind == ScopePlatform
	if !platform && (p.GraceSeconds != nil || p.FloorSeconds != nil || p.Mode != "" || p.Primaries != nil || p.Broken != nil || p.ProviderClasses != nil) {
		return fmt.Errorf("platform field at tenant level")
	}
	if err := validateReopens(p.ProviderClasses, held.ProviderClasses); err != nil {
		return err
	}
	if p.Mode != "" && p.Mode != "every_login" && p.Mode != "on_risk" && p.Mode != held.Mode {
		return fmt.Errorf("unsupported challenge mode")
	}
	if !validSeconds(p.GraceSeconds) || !validSeconds(p.FloorSeconds) || !validSeconds(p.RememberSeconds) {
		return fmt.Errorf("invalid duration")
	}
	classes := slices.Concat([]Class{Symmetric, SymmetricLegacy}, publicClasses)
	if !validEdit(p.Primaries, []Kind{KindPassword, KindLink}, held.Primaries) || !validEdit(p.Methods, policyMethods, held.Methods) ||
		!validEdit(p.Classes, classes, held.Classes) || !validEdit(p.Broken, classes, held.Broken) || !validEdit(p.PasswordlessClasses, publicClasses, held.PasswordlessClasses) ||
		!validEdit(p.Algorithms, secondAlgorithms, held.Algorithms) || !validEdit(p.PasswordlessAlgorithms, publicAlgorithms, held.PasswordlessAlgorithms) || !validEdit(p.TOTPAlgorithms, []string{SHA512, SHA1}, held.TOTPAlgorithms) ||
		!validEdit(p.RiskRules, AllRiskRules(), held.RiskRules) {
		return fmt.Errorf("invalid or duplicate policy choice")
	}
	heldClassical := held.RequirePQTransport != nil && !*held.RequirePQTransport
	heldRemember := func(n int64) bool { return held.RememberSeconds != nil && n <= *held.RememberSeconds }
	// A parent risk rule p leaves out loosens only if the level held it.
	dropsRiskRule := slices.ContainsFunc(parent.RiskRules, func(r RiskRule) bool {
		return !slices.Contains(p.RiskRules, r) && (held.RiskRules == nil || slices.Contains(held.RiskRules, r))
	})
	if !platform && (!within(p.Methods, parent.Methods, held.Methods) || !within(p.Classes, parent.Classes, held.Classes) || !within(p.Algorithms, parent.Algorithms, held.Algorithms) ||
		!within(p.TOTPAlgorithms, parent.TOTPAlgorithms, held.TOTPAlgorithms) || !within(p.PasswordlessClasses, parent.PasswordlessClasses, held.PasswordlessClasses) ||
		!within(p.PasswordlessAlgorithms, parent.PasswordlessAlgorithms, held.PasswordlessAlgorithms) ||
		(p.RequirePQTransport != nil && !*p.RequirePQTransport && *parent.RequirePQTransport && !heldClassical) ||
		(p.RememberSeconds != nil && (parent.RememberSeconds == nil || *p.RememberSeconds > *parent.RememberSeconds) && !heldRemember(*p.RememberSeconds)) ||
		(p.RiskRules != nil && dropsRiskRule)) {
		return fmt.Errorf("policy would override parent")
	}
	for k, r := range p.Roles {
		if was, ok := held.Roles[k]; ok && !slices.Contains(roleKeys, k) && r.Minimum == was.Minimum && sameValue(r.Required, was.Required) {
			continue
		}
		if !slices.Contains(roleKeys, k) || !compatibleRole(scope, k) || r.Minimum != "" && r.Minimum.rank() == 0 {
			return fmt.Errorf("invalid policy role")
		}
		prev, h := parent.Roles[k], held.Roles[k]
		unrequired := r.Required != nil && !*r.Required && (h.Required == nil || *h.Required)
		lower := r.Minimum != "" && r.Minimum.rank() < prev.Minimum.rank() && (h.Minimum == "" || r.Minimum.rank() < h.Minimum.rank())
		if !platform && *prev.Required && (unrequired || lower) {
			return fmt.Errorf("requirement would override parent")
		}
	}
	for k, c := range p.Categories {
		prev, ok := parent.Categories[k]
		if was, kept := held.Categories[k]; !ok && kept && c.Minimum == was.Minimum && sameValue(c.MaxAgeSeconds, was.MaxAgeSeconds) {
			continue
		}
		if !ok || !validSeconds(c.MaxAgeSeconds) || c.Minimum != "" && c.Minimum.rank() == 0 {
			return fmt.Errorf("invalid category")
		}
		h := held.Categories[k]
		lower := c.Minimum != "" && c.Minimum.rank() < prev.Minimum.rank() && (h.Minimum == "" || c.Minimum.rank() < h.Minimum.rank())
		longer := c.MaxAgeSeconds != nil && *prev.MaxAgeSeconds > 0 && max(*c.MaxAgeSeconds, *parent.FloorSeconds) > *prev.MaxAgeSeconds &&
			(h.MaxAgeSeconds == nil || *h.MaxAgeSeconds == 0 || *c.MaxAgeSeconds > *h.MaxAgeSeconds)
		if !platform && (lower || c.MaxAgeSeconds != nil && *c.MaxAgeSeconds == 0 || longer) {
			return fmt.Errorf("category would override parent")
		}
	}
	return nil
}

// Layer keeps the setting scope separate from the accumulated display value.
type Layer struct {
	Scope    Scope
	Revision int64
	Spec     PolicySpec
}

func overlay[T comparable](from []T, dst *[]T, platform bool, key, field string, sources map[string][]string) {
	if from == nil {
		return
	}
	if platform {
		*dst = slices.Clone(from)
	} else {
		*dst = slices.DeleteFunc(slices.Clone(*dst), func(v T) bool { return !slices.Contains(from, v) })
	}
	sources[field] = append(sources[field], key)
}

func stronger(a, b Level) Level {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// Resolve computes a display value and the filters at the end of one path.
// Binding requirements are evaluated independently at each setter.
func Resolve(path []Layer) PolicyView {
	v := PolicyView{Effective: Defaults(), Sources: map[string][]string{}}
	p := &v.Effective
	if len(path) > 1 {
		v.AncestorRevisions = make(map[string]int64, len(path)-1)
		for _, l := range path[:len(path)-1] {
			v.AncestorRevisions[l.Scope.PolicyKey()] = l.Revision
		}
	}
	for _, l := range path {
		r, key := l.Spec, l.Scope.PolicyKey()
		platform := l.Scope.Kind == ScopePlatform
		v.Scope, v.Revision, v.Policy = key, l.Revision, r
		set := func(name string) { v.Sources[name] = append(v.Sources[name], key) }
		if platform {
			if r.Mode != "" {
				p.Mode = r.Mode
				set("mode")
			}
			if r.RiskRules != nil {
				p.RiskRules = slices.Clone(r.RiskRules)
				set("risk_rules")
			}
			if r.GraceSeconds != nil {
				p.GraceSeconds = r.GraceSeconds
				set("grace_seconds")
			}
			if r.FloorSeconds != nil {
				p.FloorSeconds = r.FloorSeconds
				set("floor_seconds")
			}
			overlay(r.Primaries, &p.Primaries, true, key, "primaries", v.Sources)
			overlay(r.Broken, &p.Broken, true, key, "broken", v.Sources)
		}
		if !platform && r.RiskRules != nil {
			p.RiskRules = unionRiskRules(p.RiskRules, r.RiskRules)
			set("risk_rules")
		}
		overlay(r.Methods, &p.Methods, platform, key, "methods", v.Sources)
		overlay(r.Classes, &p.Classes, platform, key, "classes", v.Sources)
		overlay(r.Algorithms, &p.Algorithms, platform, key, "algorithms", v.Sources)
		overlay(r.TOTPAlgorithms, &p.TOTPAlgorithms, platform, key, "totp_algorithms", v.Sources)
		overlay(r.PasswordlessClasses, &p.PasswordlessClasses, platform, key, "passwordless_classes", v.Sources)
		overlay(r.PasswordlessAlgorithms, &p.PasswordlessAlgorithms, platform, key, "passwordless_algorithms", v.Sources)
		if r.RequirePQTransport != nil {
			p.RequirePQTransport = ptr(*p.RequirePQTransport || *r.RequirePQTransport)
			set("require_pq_transport")
		}
		if r.RememberSeconds != nil && (p.RememberSeconds == nil || *r.RememberSeconds <= *p.RememberSeconds) {
			p.RememberSeconds = r.RememberSeconds
			set("remember_seconds")
		}
		for k, rule := range r.Roles {
			base, known := p.Roles[k]
			if !known {
				// A later binary's policy may name a role this one lacks:
				// the rule is read like any other, over the same default.
				base = defaultRole(k)
			}
			prior := *base.Required
			if rule.Required != nil && (platform || *rule.Required) {
				base.Required = rule.Required
			}
			if rule.Minimum != "" && (platform || !prior || base.Minimum.rank() < rule.Minimum.rank()) {
				base.Minimum = rule.Minimum
			}
			p.Roles[k] = base
			set("roles." + k)
		}
		for _, cat := range categories {
			base := p.Categories[cat]
			if cr, ok := r.Categories[cat]; ok {
				base.Minimum = stronger(base.Minimum, cr.Minimum)
				if cr.MaxAgeSeconds != nil && (platform || *base.MaxAgeSeconds == 0 || *cr.MaxAgeSeconds < *base.MaxAgeSeconds) {
					base.MaxAgeSeconds = cr.MaxAgeSeconds
				}
				set("categories." + string(cat))
			}
			if *base.MaxAgeSeconds > 0 {
				base.MaxAgeSeconds = ptr(max(*base.MaxAgeSeconds, *p.FloorSeconds))
			}
			p.Categories[cat] = base
		}
	}
	return v
}

// RequirementsAt returns just this setter's rules. Unknown roles fail
// towards the strongest applicable requirement on the corresponding axis.
// Below the platform a rule's minimum is the level's own, the resolved one
// only where the level sets none: an ancestor's stronger minimum binds under
// the ancestor's trust and deadline, never in the level's place (ADR-191 §4:
// none is merged into another).
func (l Layer) RequirementsAt(effective PolicySpec, role string) Level {
	rules := l.Spec.Roles
	if l.Scope.Kind == ScopePlatform {
		rules = effective.Roles
	}
	var out Level
	for k, r := range rules {
		if k != role && (slices.Contains(roleKeys, role) || strings.SplitN(k, ":", 2)[0] != strings.SplitN(role, ":", 2)[0]) {
			continue
		}
		if r.Required != nil && *r.Required || r.Required == nil && r.Minimum != "" && *effective.Roles[k].Required {
			minimum := r.Minimum
			if l.Scope.Kind == ScopePlatform || minimum == "" {
				minimum = effective.Roles[k].Minimum
			}
			out = stronger(out, minimum)
		}
	}
	return out
}

func (p PolicySpec) Grace() time.Duration { return time.Duration(*p.GraceSeconds) * time.Second }
func (p PolicySpec) Acceptance() Acceptance {
	accepted := slices.DeleteFunc(slices.Clone(p.Classes), func(c Class) bool { return slices.Contains(p.Broken, c) })
	algs := slices.DeleteFunc(slices.Clone(p.Algorithms), func(a string) bool { return (a == SHA1 || a == SHA512) && !slices.Contains(p.TOTPAlgorithms, a) })
	return Acceptance{Primaries: p.Primaries, Methods: p.Methods, Classes: accepted, Algorithms: algs, RequirePQTransport: *p.RequirePQTransport}
}

// CanMeetAt reports whether a method this binary verifies, accepted by the
// policy, could meet minimum for a requirement its setting level scope sets.
// The account-level import is judged there too (ADR-191 §2 Rule 9). A
// mailbox proof counts at an org or a team only, so it never makes a
// platform requirement feasible (Rule 6). It applies the gate's acceptance
// (Acceptance.accepts), so feasibility and the gate agree on what a proof
// of the method needs.
func (p PolicySpec) CanMeetAt(scope Scope, minimum Level) bool {
	if len(p.Primaries) == 0 {
		return false
	}
	if minimum == "" {
		return true
	}
	for _, profile := range compiled.methods {
		if profile.kind != KindRecovery && profile.countsAt(scope) && profile.level.rank() >= minimum.rank() &&
			p.Acceptance().accepts(Proof{Method: profile.kind, Class: profile.class, Algorithm: profile.algorithm, Transport: TransportPQ}) {
			return true
		}
	}
	return false
}

// AdminFeasible judges the super-admin requirement, which binds for the
// platform.
func (p PolicySpec) AdminFeasible() bool {
	r := p.Roles["super_admin"]
	return !*r.Required || p.CanMeetAt(PlatformScope(), r.Minimum)
}
func (p PolicySpec) Clone() PolicySpec {
	p.Categories = maps.Clone(p.Categories)
	p.Roles = maps.Clone(p.Roles)
	p.ProviderClasses = cloneReopens(p.ProviderClasses)
	return p
}
