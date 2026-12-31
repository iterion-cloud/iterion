package mfa

import "time"

type ScopeKind string

const (
	ScopeAccount  ScopeKind = "account"
	ScopePlatform ScopeKind = "platform"
	ScopeOrg      ScopeKind = "org"
	ScopeTeam     ScopeKind = "team"
)

// Scope is the resolved destination. A resolved standalone team has no
// organization. A failed lookup grants no scope. Never infer the platform from a URL or a role claim.
type Scope struct {
	Kind   ScopeKind `bson:"kind" json:"kind"`
	OrgID  string    `bson:"org_id,omitempty" json:"org_id,omitempty"`
	TeamID string    `bson:"team_id,omitempty" json:"team_id,omitempty"`
}

func AccountScope() Scope            { return Scope{Kind: ScopeAccount} }
func PlatformScope() Scope           { return Scope{Kind: ScopePlatform} }
func ScopeForOrg(orgID string) Scope { return Scope{Kind: ScopeOrg, OrgID: orgID} }
func ScopeForTeam(orgID, teamID string) Scope {
	return Scope{Kind: ScopeTeam, OrgID: orgID, TeamID: teamID}
}

func (s Scope) Valid() bool {
	switch s.Kind {
	case ScopeAccount, ScopePlatform:
		return s.OrgID == "" && s.TeamID == ""
	case ScopeOrg:
		return s.OrgID != "" && s.TeamID == ""
	case ScopeTeam:
		return s.TeamID != ""
	}
	return false
}

// A requirement only counts proofs trusted by its own setting level.
func (s Scope) includes(level Scope) bool {
	return level == PlatformScope() || level == s || (s.Kind == ScopeTeam && level == ScopeForOrg(s.OrgID))
}

type Use string

// Replace carries the authorizing proofs into a new root in the act transaction.
const Replace Use = "replace"

const (
	Open    Use = "open"
	Renew   Use = "renew"
	Rescope Use = "rescope"
	Check   Use = "use"
	StepUp  Use = "step_up"
	Enroll  Use = "enroll"
)

// ProveLink is a flagged link's own proof beside an act's step-up. It mints
// no verdict: its answer becomes a LinkReceipt.
const ProveLink Use = "prove_link"

type Category string

const (
	AccountSecurity Category = "account_security"
	Platform        Category = "platform"
	Members         Category = "members"
	Credentials     Category = "credentials"
	SignInConfig    Category = "sign_in_config"
	OrgSettings     Category = "org_settings"
)

// MaximumAge returns the compiled maximum age, zero for an age-free
// category. Unknown categories do not grant an age-free step-up.
func (c Category) MaximumAge() (time.Duration, bool) {
	switch c {
	case AccountSecurity, SignInConfig:
		return 15 * time.Minute, true
	case Platform:
		return 10 * time.Minute, true
	case Credentials:
		return time.Hour, true
	case Members, OrgSettings:
		return 0, true
	}
	return 0, false
}
