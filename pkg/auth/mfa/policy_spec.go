package mfa

import (
	"time"
)

// Known by the writer, independently of the local activation state.
const (
	RecordsStep     = "mfa-records-armed"
	EnforcementStep = "mfa-enforcement-armed"
	StepUpStep      = "mfa-step-up-armed"
	// IdPTrustStep arms turning a provider's flag on and the platform's
	// allowance of the email OTP. Slice 6's writer stamps add it once the
	// step is registered.
	IdPTrustStep = "mfa-idp-trust-armed"
)

func WriterSteps() []string { return []string{RecordsStep, EnforcementStep, StepUpStep} }

// PolicySpec is the editable level. Null inherits. An explicitly empty
// list allows nothing, so list fields must survive JSON and BSON round trips.
type PolicySpec struct {
	Roles                  map[string]RoleRule       `json:"roles,omitempty" bson:"roles,omitempty"`
	Mode                   string                    `json:"mode,omitempty" bson:"mode,omitempty"`
	RiskRules              []RiskRule                `json:"risk_rules" bson:"risk_rules"`
	Primaries              []Kind                    `json:"primaries" bson:"primaries"`
	Methods                []Kind                    `json:"methods" bson:"methods"`
	Classes                []Class                   `json:"classes" bson:"classes"`
	Algorithms             []string                  `json:"algorithms" bson:"algorithms"`
	TOTPAlgorithms         []string                  `json:"totp_algorithms" bson:"totp_algorithms"`
	PasswordlessClasses    []Class                   `json:"passwordless_classes" bson:"passwordless_classes"`
	PasswordlessAlgorithms []string                  `json:"passwordless_algorithms" bson:"passwordless_algorithms"`
	Broken                 []Class                   `json:"broken" bson:"broken"`
	GraceSeconds           *int64                    `json:"grace_seconds,omitempty" bson:"grace_seconds,omitempty"`
	RememberSeconds        *int64                    `json:"remember_seconds,omitempty" bson:"remember_seconds,omitempty"`
	FloorSeconds           *int64                    `json:"floor_seconds,omitempty" bson:"floor_seconds,omitempty"`
	RequirePQTransport     *bool                     `json:"require_pq_transport,omitempty" bson:"require_pq_transport,omitempty"`
	Categories             map[Category]CategoryRule `json:"categories,omitempty" bson:"categories,omitempty"`
	// ProviderClasses reopens refused signature classes per provider, at
	// the platform level only (ProviderReopen); an edit naming one is
	// refused until the reopen write path ships.
	ProviderClasses []ProviderReopen `json:"provider_classes,omitempty" bson:"provider_classes,omitempty"`
}
type RoleRule struct {
	Required *bool `json:"required,omitempty" bson:"required,omitempty"`
	Minimum  Level `json:"minimum,omitempty" bson:"minimum,omitempty"`
}
type CategoryRule struct {
	Minimum       Level  `json:"minimum,omitempty" bson:"minimum,omitempty"`
	MaxAgeSeconds *int64 `json:"max_age_seconds,omitempty" bson:"max_age_seconds,omitempty"`
}
type PolicyChange struct {
	Revision int64       `json:"revision"`
	Policy   *PolicySpec `json:"policy"`
}
type PolicyView struct {
	AncestorRevisions map[string]int64 `json:"ancestor_revisions,omitempty"`
	// For the audit sink only. A committed act can outlive permission
	// to return its protected representation.
	CommittedRevision int64               `json:"-" bson:"-"`
	ReceiptOnly       bool                `json:"-" bson:"-"`
	Replayed          bool                `json:"-" bson:"-"`
	Scope             string              `json:"scope"`
	Revision          int64               `json:"revision"`
	Policy            PolicySpec          `json:"policy"`
	Effective         PolicySpec          `json:"effective"`
	Sources           map[string][]string `json:"sources"`
	Armed             bool                `json:"armed"`
	Warnings          []string            `json:"warnings,omitempty"`
	Holds             []Hold              `json:"holds,omitempty"`
}
type Hold struct {
	Scope  string    `json:"scope" bson:"scope"`
	Until  time.Time `json:"until" bson:"until"`
	Fields []string  `json:"fields" bson:"fields"`
}
type ExemptionChange struct {
	Revision  int64     `json:"revision"`
	ExpiresAt time.Time `json:"expires_at"`
	Reason    string    `json:"reason"`
	Revoke    bool      `json:"-"`
}
type ExemptionView struct {
	CommittedRevision int64     `json:"-" bson:"-"`
	Replayed          bool      `json:"-" bson:"-"`
	Revision          int64     `json:"revision" bson:"revision"`
	ExpiresAt         time.Time `json:"expires_at,omitzero" bson:"expires_at,omitempty"`
	Reason            string    `json:"reason,omitempty" bson:"reason,omitempty"`
	Active            bool      `json:"active" bson:"-"`
}
type Warning struct {
	Scope    string    `json:"scope" bson:"scope"`
	Minimum  Level     `json:"minimum" bson:"minimum"`
	Deadline time.Time `json:"deadline" bson:"deadline"`
}
type Guidance struct {
	UserID             string    `json:"user_id"`
	Lineage            string    `json:"lineage"`
	Armed              bool      `json:"armed"`
	Mode               string    `json:"mode,omitempty"`
	Warnings           []Warning `json:"warnings,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	TOTPRequiresPQ     []string  `json:"totp_requires_pq,omitempty"`
	AllowedTOTP        []string  `json:"allowed_totp"`
	RequirePQTransport bool      `json:"require_pq_transport"`
}
