package mfa

// Family names the identity provider product a trust record's amr tables
// read (ADR-191 §6). A value this binary does not know is preserved as
// written, never rewritten to a known one.
type Family string

const (
	FamilyEntra   Family = "entra"
	FamilyOkta    Family = "okta"
	FamilyGeneric Family = "generic"
)

// FamilyOf is the family declared, or the one issuer gives when none is.
func FamilyOf(declared Family, issuer string) Family {
	if declared != "" {
		return declared
	}
	return DefaultFamily(issuer)
}

// KnownFamily reports a family an allow-list describes, or none declared,
// which the issuer defaults (DefaultFamily).
func KnownFamily(f Family) bool {
	_, ok := familyRules[f]
	return ok || f == ""
}
