package auth

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// putRecord is a record of org-1's provider at issuer whose JWKS was
// observed, with the flag and its settings.
func putRecord(t *testing.T, issuer string, on bool, family mfa.Family, amr ...[]string) (mfa.ProviderTrust, mfa.Live) {
	t.Helper()
	b := configBinding(t, issuer)
	b.JWKS, b.JWKSObserved = idpbind.Canonical(issuer+"/jwks"), true
	r := mfa.ProviderTrust{Key: mfa.OrgKey("org-1", "oidc-1"), Enabled: on, Family: family, RequiredAMR: amr, Binding: b, Epoch: 1, Revision: 7}
	return r, mfa.Live{Binding: b, Full: true, Row: mfa.RowPresent, Authoritative: true}
}

func TestClassifyTrustPut(t *testing.T) {
	const issuer = "https://idp.example"
	pin, alone := []string{"fido", "pin"}, []string{"fido"}
	repeat := func(r mfa.ProviderTrust) TrustBody {
		return TrustBody{Flag: r.Enabled, RequiredAMR: r.RequiredAMR, Family: r.Family, IfRevision: r.Revision}
	}
	for name, tc := range map[string]struct {
		on     bool
		family mfa.Family
		amr    [][]string
		// row edits the record or the live configuration after both agree.
		row  func(*mfa.ProviderTrust, *mfa.Live)
		body func(*TrustBody)
		want trustEffect
	}{
		"Repeated":         {on: true, family: mfa.FamilyEntra, amr: [][]string{pin}},
		"RepeatedOff":      {family: mfa.FamilyEntra, amr: [][]string{pin}},
		"OrderOnly":        {on: true, amr: [][]string{pin, alone}, body: func(b *TrustBody) { b.RequiredAMR = [][]string{alone, {"pin", "fido", "pin"}} }},
		"NilIsEmpty":       {on: true, body: func(b *TrustBody) { b.RequiredAMR = [][]string{} }},
		"FlagOn":           {amr: [][]string{pin}, body: func(b *TrustBody) { b.Flag = true }, want: trustEffect{Widens: true, Binds: true}},
		"FlagOff":          {on: true, amr: [][]string{pin}, body: func(b *TrustBody) { b.Flag = false }, want: trustEffect{Takes: true}},
		"FlagOffAndAMR":    {on: true, amr: [][]string{pin}, body: func(b *TrustBody) { b.Flag, b.RequiredAMR = false, nil }, want: trustEffect{Takes: true, Widens: true}},
		"CompanionRemoved": {on: true, amr: [][]string{pin}, body: func(b *TrustBody) { b.RequiredAMR = [][]string{alone} }, want: trustEffect{Widens: true, Binds: true}},
		"SetRemoved":       {on: true, amr: [][]string{pin, alone}, body: func(b *TrustBody) { b.RequiredAMR = [][]string{pin} }, want: trustEffect{Widens: true, Binds: true}},
		"Emptied":          {on: true, amr: [][]string{pin}, body: func(b *TrustBody) { b.RequiredAMR = nil }, want: trustEffect{Widens: true, Binds: true}},
		"OffRecordAMR":     {amr: [][]string{pin}, body: func(b *TrustBody) { b.RequiredAMR = [][]string{alone} }, want: trustEffect{Widens: true}},
		"OffRecordFamily":  {body: func(b *TrustBody) { b.Family = mfa.FamilyEntra }, want: trustEffect{Widens: true}},
		"FamilyCleared":    {on: true, family: mfa.FamilyOkta, body: func(b *TrustBody) { b.Family = "" }, want: trustEffect{Widens: true, Binds: true}},
		// The declared value is compared, not the default the issuer gives.
		"FamilySetToDefault": {on: true, body: func(b *TrustBody) { b.Family = mfa.FamilyGeneric }, want: trustEffect{Widens: true, Binds: true}},
		"Stale":              {on: true, body: func(b *TrustBody) { b.Flag, b.IfRevision = false, 6 }, want: trustEffect{Stale: true}},
		// The live binding moved and no void is written yet: the record still
		// says on, and reads off.
		"MovedRestated": {on: true, amr: [][]string{pin}, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" }, want: trustEffect{Widens: true, Binds: true}},
		"MovedFlagOff": {on: true, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" },
			body: func(b *TrustBody) { b.Flag = false }, want: trustEffect{Takes: true}},
		"MovedFlagOffAMRRestated": {on: true, amr: [][]string{pin}, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" },
			body: func(b *TrustBody) { b.Flag = false }, want: trustEffect{Takes: true}},
		"MovedFlagOffAMRCleared": {on: true, amr: [][]string{pin}, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" },
			body: func(b *TrustBody) { b.Flag, b.RequiredAMR = false, nil }, want: trustEffect{Takes: true}},
		"MovedFlagOffAMRChanged": {on: true, amr: [][]string{pin}, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" },
			body: func(b *TrustBody) { b.Flag, b.RequiredAMR = false, [][]string{alone} }, want: trustEffect{Takes: true, Widens: true}},
		"MovedFlagOffFamilyChanged": {on: true, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" },
			body: func(b *TrustBody) { b.Flag, b.Family = false, mfa.FamilyOkta }, want: trustEffect{Takes: true, Widens: true}},
		// Nothing binds the live configuration: a flag goes off over the
		// record as it stands, and never on again.
		"UnbindableFlagOff": {on: true, family: mfa.FamilyEntra, amr: [][]string{pin}, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { *l = mfa.Live{Row: mfa.RowPresent} },
			body: func(b *TrustBody) { b.Flag = false }, want: trustEffect{Takes: true}},
		"UnbindableRestated":  {on: true, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { *l = mfa.Live{Row: mfa.RowPresent} }, want: trustEffect{Widens: true, Binds: true}},
		"MovedOffAMRRestated": {amr: [][]string{pin}, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.ClientID = "rotated" }, want: trustEffect{Widens: true}},
		"JWKSMovedRestated": {on: true, row: func(_ *mfa.ProviderTrust, l *mfa.Live) { l.Binding.JWKS = idpbind.Canonical(issuer + "/other") },
			want: trustEffect{Widens: true, Binds: true}},
		// Google's issuer is refused: a flag set there anyway protects no one.
		"SetAnywayFlagOff":  {on: true, row: refusedBinding, body: func(b *TrustBody) { b.Flag = false }},
		"SetAnywayRestated": {on: true, row: refusedBinding, want: trustEffect{Widens: true, Binds: true}},
	} {
		t.Run(name, func(t *testing.T) {
			r, live := putRecord(t, issuer, tc.on, tc.family, tc.amr...)
			if tc.row != nil {
				tc.row(&r, &live)
			}
			body := repeat(r)
			if tc.body != nil {
				tc.body(&body)
			}
			if got := classifyTrustPut(r, live, body); got != tc.want {
				t.Fatalf("%+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestTrustBodyOver: only a flag-off passes over a configuration nothing
// binds, on the record as it stands.
func TestTrustBodyOver(t *testing.T) {
	prev, live := putRecord(t, "https://idp.example", true, "", []string{"fido", "pin"})
	moved := live
	moved.Binding.ClientID = "rotated"
	unbindable := mfa.Live{Row: mfa.RowPresent}
	for name, tc := range map[string]struct {
		live mfa.Live
		flag bool
		want mfa.OutcomeKind
	}{
		"Same":           {live, false, mfa.OutcomeUnchanged},
		"MovedOff":       {moved, false, mfa.OutcomeVoid},
		"UnbindableOff":  {unbindable, false, mfa.OutcomeUnchanged},
		"UnbindableOn":   {unbindable, true, mfa.OutcomeVoid},
		"UnbindableMove": {mfa.Live{Binding: moved.Binding, Row: mfa.RowPresent}, false, mfa.OutcomeUnchanged},
	} {
		t.Run(name, func(t *testing.T) {
			next, out := TrustBody{Flag: tc.flag}.over(prev, tc.live, time.Now())
			if out.Kind != tc.want || next.Stood() != (tc.want == mfa.OutcomeUnchanged) || (len(next.RequiredAMR) == 1) != next.Stood() {
				t.Fatalf("answered %+v over %+v", out, next)
			}
		})
	}
}

func refusedBinding(r *mfa.ProviderTrust, l *mfa.Live) {
	r.Binding.Issuer = "https://accounts.google.com"
	l.Binding = r.Binding
}

func TestTrustBodyApplyTo(t *testing.T) {
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	before := at.Add(-time.Hour)
	off, _ := putRecord(t, "https://idp.example", false, "")
	on, _ := putRecord(t, "https://idp.example", true, "")
	on.LastEnabled = before
	refused := on
	refused.Binding.Issuer = "https://accounts.google.com"
	for name, tc := range map[string]struct {
		r                 mfa.ProviderTrust
		flag              bool
		enabled, disabled time.Time
	}{
		"On":            {off, true, at, time.Time{}},
		"StaysOn":       {on, true, before, time.Time{}},
		"Off":           {on, false, before, at},
		"StaysOff":      {off, false, time.Time{}, time.Time{}},
		"NeverStoodOff": {refused, false, before, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			got := TrustBody{Flag: tc.flag, RequiredAMR: [][]string{{"fido"}}, Family: mfa.FamilyEntra}.ApplyTo(tc.r, at)
			if got.Enabled != tc.flag || got.Family != mfa.FamilyEntra || !mfa.SameRequiredAMR(got.RequiredAMR, [][]string{{"fido"}}) {
				t.Fatalf("applied %+v", got)
			}
			if !got.LastEnabled.Equal(tc.enabled) || !got.LastDisabled.Equal(tc.disabled) {
				t.Fatalf("dated on %v and off %v, want %v and %v", got.LastEnabled, got.LastDisabled, tc.enabled, tc.disabled)
			}
		})
	}
}
