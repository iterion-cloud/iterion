package mfa

import (
	"reflect"
	"testing"
)

// amrRow is one witness row: a required_amr under a family, the amr the
// token asserts, and whether the proof alone meets it (full) or not
// (restricted).
type amrRow struct {
	name     string
	family   Family
	required [][]string
	asserted []string
	full     bool
}

func runAMRRows(t *testing.T, rows []amrRow) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := MeetsRequiredAMR(row.family, row.required, row.asserted); got != row.full {
				t.Fatalf("MeetsRequiredAMR(%s, %v, %v) = %t, want %t", row.family, row.required, row.asserted, got, row.full)
			}
		})
	}
}

// TestIdPAMR holds ADR-191's amr witness rows on the pure tables
// (§6; W10, W106, W138, W153, W156).
func TestIdPAMR(t *testing.T) {
	t.Run("W10", func(t *testing.T) {
		// A flag without a required_amr: the link alone is restricted,
		// whatever the token asserts.
		runAMRRows(t, []amrRow{
			{"NilRequired", FamilyEntra, nil, []string{"fido", "hwk", "mfa"}, false},
			{"EmptyRequired", FamilyGeneric, [][]string{}, []string{"hwk", "pin"}, false},
		})
	})
	t.Run("W106", func(t *testing.T) {
		runAMRRows(t, []amrRow{
			{"FidoAlone", FamilyEntra, [][]string{{"fido"}}, []string{"fido"}, true},
			{"MFAAlone", FamilyEntra, [][]string{{"mfa"}}, []string{"mfa"}, false},
			{"PwdBesideMailbox", FamilyEntra, [][]string{{"pwd", "email"}}, []string{"email", "pwd"}, false},
			{"PwdAndMFA", FamilyEntra, [][]string{{"pwd", "mfa"}}, []string{"mfa", "pwd"}, false},
			{"PwdAlone", FamilyEntra, [][]string{{"pwd"}}, []string{"pwd"}, false},
			{"HwkAlone", FamilyEntra, [][]string{{"hwk"}}, []string{"hwk"}, true},
			{"PwdBesideHwk", FamilyEntra, [][]string{{"pwd", "hwk"}}, []string{"hwk", "pwd"}, true},
		})
	})
	t.Run("W138", func(t *testing.T) {
		runAMRRows(t, []amrRow{
			{"PwdBesideOTP", FamilyEntra, [][]string{{"pwd", "otp"}}, []string{"otp", "pwd"}, false},
			{"NGCMFA", FamilyEntra, [][]string{{"ngcmfa"}}, []string{"ngcmfa"}, false},
			{"TOTPAlone", FamilyEntra, [][]string{{"totp"}}, []string{"totp"}, false},
			{"PwdBesideTOTP", FamilyEntra, [][]string{{"pwd", "totp"}}, []string{"pwd", "totp"}, true},
			// The sets are alternatives: the token asserting fido meets
			// the second.
			{"Alternatives", FamilyEntra, [][]string{{"pwd", "hwk"}, {"fido"}}, []string{"fido"}, true},
		})
	})
	t.Run("W153", func(t *testing.T) {
		runAMRRows(t, []amrRow{
			{"EntraSWK", FamilyEntra, [][]string{{"swk"}}, []string{"swk"}, false},
			{"OktaSWK", FamilyOkta, [][]string{{"swk"}}, []string{"swk"}, false},
			{"GenericHwkBesidePIN", FamilyGeneric, [][]string{{"hwk", "pin"}}, []string{"hwk", "pin"}, true},
			{"GenericHwkAlone", FamilyGeneric, [][]string{{"hwk"}}, []string{"hwk"}, false},
			{"GenericSWKBesidePIN", FamilyGeneric, [][]string{{"swk", "pin"}}, []string{"pin", "swk"}, false},
			{"GenericSCBesideHwk", FamilyGeneric, [][]string{{"sc", "hwk"}}, []string{"hwk", "sc"}, false},
			{"GenericSCAndHwkBesidePIN", FamilyGeneric, [][]string{{"sc", "hwk", "pin"}}, []string{"hwk", "pin", "sc"}, false},
		})
		t.Run("OktaCompanionIsPwd", func(t *testing.T) {
			runAMRRows(t, []amrRow{
				{"PwdBesidePop", FamilyOkta, [][]string{{"pwd", "pop"}}, []string{"pop", "pwd"}, true},
				{"PwdBesidePhr", FamilyOkta, [][]string{{"pwd", "phr"}}, []string{"phr", "pwd"}, true},
				// Another companion does not stand for the needed one.
				{"PINBesidePop", FamilyOkta, [][]string{{"pin", "pop"}}, []string{"pin", "pop"}, false},
			})
		})
		t.Run("OktaLone", func(t *testing.T) {
			runAMRRows(t, []amrRow{
				{"PopAlone", FamilyOkta, [][]string{{"pop"}}, []string{"pop"}, false},
				{"PhrAlone", FamilyOkta, [][]string{{"phr"}}, []string{"phr"}, false},
			})
		})
	})
	t.Run("W156", func(t *testing.T) {
		hello := []string{"hwk", "mfa", "ngcmfa"}
		certificate := []string{"hwk", "mfa", "rsa"}
		runAMRRows(t, []amrRow{
			{"HelloUnderHwk", FamilyEntra, [][]string{{"hwk"}}, hello, true},
			{"HelloUnderNGCMFA", FamilyEntra, [][]string{{"ngcmfa"}}, hello, false},
			{"CertificateUnderHwk", FamilyEntra, [][]string{{"hwk"}}, certificate, true},
			{"CertificateUnderRSA", FamilyEntra, [][]string{{"rsa"}}, certificate, false},
		})
	})
	t.Run("SubsetOfAsserted", func(t *testing.T) {
		runAMRRows(t, []amrRow{
			{"MissingCompanion", FamilyEntra, [][]string{{"pwd", "totp"}}, []string{"totp"}, false},
			{"MissingMethod", FamilyEntra, [][]string{{"pwd", "totp"}}, []string{"pwd"}, false},
		})
	})
	t.Run("UnknownFamily", func(t *testing.T) {
		runAMRRows(t, []amrRow{
			{"Unknown", Family("ping"), [][]string{{"hwk", "pin"}}, []string{"hwk", "pin"}, false},
			{"Empty", Family(""), [][]string{{"fido"}}, []string{"fido"}, false},
		})
	})
}

func TestSetAdmitted(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  []string
		fam  Family
		want bool
	}{
		{"Empty", nil, FamilyEntra, false},
		{"DuplicateMethodIsOne", []string{"fido", "fido"}, FamilyEntra, true},
		{"TwoMethods", []string{"fido", "hwk"}, FamilyEntra, false},
		{"CompanionsOnly", []string{"pwd", "pin"}, FamilyEntra, false},
		{"UnknownValue", []string{"hwk", "pin", "geo"}, FamilyGeneric, false},
		{"EveryCompanion", []string{"pop", "pwd", "face", "fpt", "iris", "pin", "retina", "vbm"}, FamilyOkta, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SetAdmitted(tc.set, tc.fam); got != tc.want {
				t.Fatalf("SetAdmitted(%v, %s) = %t, want %t", tc.set, tc.fam, got, tc.want)
			}
		})
	}
}

func TestDefaultFamily(t *testing.T) {
	for _, tc := range []struct {
		issuer string
		want   Family
	}{
		{"https://login.microsoftonline.com/tenant-1/v2.0", FamilyEntra},
		{"https://login.microsoftonline.com/tenant-1/v2.0/", FamilyEntra},
		{"https://login.microsoftonline.com/tenant-1/v2.0//", FamilyEntra},
		{"https://login.microsoftonline.com//v2.0", FamilyGeneric},
		{"https://login.microsoftonline.com/a/b/v2.0", FamilyGeneric},
		{"https://login.microsoftonline.com/tenant-1", FamilyGeneric},
		{"http://login.microsoftonline.com/tenant-1/v2.0", FamilyGeneric},
		{"https://login.microsoftonline.com.evil.example/tenant-1/v2.0", FamilyGeneric},
		{"https://example.okta.com", FamilyGeneric},
		{"", FamilyGeneric},
	} {
		if got := DefaultFamily(tc.issuer); got != tc.want {
			t.Errorf("DefaultFamily(%q) = %s, want %s", tc.issuer, got, tc.want)
		}
	}
}

func TestRequiredAMRWarnings(t *testing.T) {
	got := RequiredAMRWarnings(FamilyEntra, [][]string{{"fido"}, {"totp"}, {"pwd", "totp"}, {"swk"}})
	want := []string{"required_amr_set_inert:1", "required_amr_set_inert:3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RequiredAMRWarnings = %v, want %v", got, want)
	}
	if got := RequiredAMRWarnings(FamilyGeneric, [][]string{{"hwk", "pin"}}); got != nil {
		t.Fatalf("an admitted set warns: %v", got)
	}
}

func TestFirstEnrolmentSecond(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fam      Family
		asserted []string
		want     bool
	}{
		{"EntraAllowListed", FamilyEntra, []string{"pwd", "totp"}, true},
		{"EntraPushRSA", FamilyEntra, []string{"rsa"}, true},
		{"EntraPushNGCMFA", FamilyEntra, []string{"ngcmfa"}, true},
		{"OktaPushSWK", FamilyOkta, []string{"swk"}, true},
		{"OktaPopAlone", FamilyOkta, []string{"pop"}, true},
		{"GenericSC", FamilyGeneric, []string{"sc"}, true},
		{"GenericSWKIsNoPush", FamilyGeneric, []string{"swk"}, false},
		{"EntraSWKIsNoPush", FamilyEntra, []string{"swk"}, false},
		{"BareAndMailbox", FamilyEntra, []string{"email", "emailotp", "mca", "mfa", "otp", "pwd", "sms", "tel", "wiaormfa"}, false},
		{"Nothing", FamilyEntra, nil, false},
		{"UnknownFamily", Family("ping"), []string{"hwk"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FirstEnrolmentSecond(tc.fam, tc.asserted); got != tc.want {
				t.Fatalf("FirstEnrolmentSecond(%s, %v) = %t, want %t", tc.fam, tc.asserted, got, tc.want)
			}
		})
	}
}
