package mfa

import (
	"fmt"
	"slices"
	"strings"
)

// amrRules is one issuer family's closed allow-list (ADR-191 §6): the
// methods a required_amr set may name, those that stand with nothing
// beside them, and the companion a set must name beside its method.
type amrRules struct {
	allow []string
	lone  []string
	needs string
	push  []string
}

// familyRules are ADR-191 §6's per-family tables, never the model's. Entra
// ID's fido and hwk stand alone (user verification documented); Okta's pop
// and phr count only beside pwd; a generic issuer's methods come from the
// IANA registry and never stand alone. push lists the values a family's
// push asserts: no allow-list names them, so a push never stands for the
// second factor, and only FirstEnrolmentSecond reads them.
var familyRules = map[Family]amrRules{
	FamilyEntra:   {allow: []string{"fido", "hotp", "hwk", "totp"}, lone: []string{"fido", "hwk"}, push: []string{"ngcmfa", "rsa"}},
	FamilyOkta:    {allow: []string{"phr", "pop"}, needs: "pwd", push: []string{"swk"}},
	FamilyGeneric: {allow: []string{"hwk", "pop", "sc"}},
}

// amrCompanions are the knowledge factors and biometrics a set may name
// beside its one method; none ever stands alone (ADR-191 §6).
var amrCompanions = []string{"face", "fpt", "iris", "pin", "pwd", "retina", "vbm"}

// amrNeverSecond are the values that are never a second factor whatever
// the family: the bare aggregates, the mailbox and phone methods and the
// password (ADR-191 §6). FirstEnrolmentSecond leaves them out even where a
// table would list one.
var amrNeverSecond = []string{"email", "emailotp", "mca", "mfa", "pwd", "sms", "tel", "wiaormfa"}

// SetAdmitted reports whether one required_amr set is admitted by fam's
// allow-list: exactly one allow-listed method, every other value a
// companion, the family's needed companion among them, and a method with
// no companion only where the family lets it stand alone. An unknown
// family admits nothing.
func SetAdmitted(set []string, fam Family) bool {
	rules, ok := familyRules[fam]
	if !ok {
		return false
	}
	values := slices.Clone(set)
	slices.Sort(values)
	values = slices.Compact(values)
	var method string
	var rest []string
	for _, v := range values {
		switch {
		case slices.Contains(rules.allow, v):
			if method != "" {
				return false
			}
			method = v
		case slices.Contains(amrCompanions, v):
			rest = append(rest, v)
		default:
			return false
		}
	}
	if method == "" {
		return false
	}
	if rules.needs != "" && !slices.Contains(rest, rules.needs) {
		return false
	}
	return len(rest) > 0 || slices.Contains(rules.lone, method)
}

// MeetsRequiredAMR reports whether the asserted amr meets required under
// fam: the sets are alternatives, and an admitted one must be a subset of
// what the token asserted. No required_amr meets nothing.
func MeetsRequiredAMR(fam Family, required [][]string, asserted []string) bool {
	for _, set := range required {
		if SetAdmitted(set, fam) && !slices.ContainsFunc(set, func(v string) bool { return !slices.Contains(asserted, v) }) {
			return true
		}
	}
	return false
}

// entraIssuerPrefix and entraIssuerSuffix frame Entra ID's tenant issuer,
// https://login.microsoftonline.com/<tenant>/v2.0.
const (
	entraIssuerPrefix = "https://login.microsoftonline.com/"
	entraIssuerSuffix = "/v2.0"
)

// DefaultFamily is the family an issuer gives a provider that declares
// none: Entra ID for its tenant issuer (one path segment before /v2.0,
// trailing slashes trimmed), generic otherwise. An Okta provider, whose
// issuer may be a custom domain, declares its family.
func DefaultFamily(issuer string) Family {
	issuer = strings.TrimRight(issuer, "/")
	tenant, ok := strings.CutPrefix(issuer, entraIssuerPrefix)
	if !ok {
		return FamilyGeneric
	}
	tenant, ok = strings.CutSuffix(tenant, entraIssuerSuffix)
	if !ok || tenant == "" || strings.Contains(tenant, "/") {
		return FamilyGeneric
	}
	return FamilyEntra
}

// RequiredAMRWarnings names each set of required that fam's allow-list does
// not admit: such a set is accepted at write and stands for nothing.
func RequiredAMRWarnings(fam Family, required [][]string) []string {
	var out []string
	for i, set := range required {
		if !SetAdmitted(set, fam) {
			out = append(out, fmt.Sprintf("required_amr_set_inert:%d", i))
		}
	}
	return out
}

// FirstEnrolmentSecond reports whether the asserted amr names a method a
// first enrolment takes beside a link proof: one of fam's allow-listed
// methods or of its push values, never a bare aggregate, a mailbox or
// phone method or the password. An unknown family names none.
func FirstEnrolmentSecond(fam Family, asserted []string) bool {
	rules, ok := familyRules[fam]
	if !ok {
		return false
	}
	return slices.ContainsFunc(asserted, func(v string) bool {
		return !slices.Contains(amrNeverSecond, v) && (slices.Contains(rules.allow, v) || slices.Contains(rules.push, v))
	})
}
