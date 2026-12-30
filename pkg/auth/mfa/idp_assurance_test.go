package mfa

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// mfWorld is an evaluation whose link L to the flagged provider p carries
// evidence the provider's flag stands for, with step-ups armed: the
// multi-factor fixture every term of multiFactor is perturbed from.
func mfWorld() (evaluation, Proof) {
	link := Credential{ID: "L", Version: 2, Method: KindLink, Level: AAL1, Provider: idpProvider, ProviderAnchor: idpAnchor(), Anchors: Anchors{idpAnchor()}}
	ev := testEvidence()
	p := link.Proof(evidenceAt)
	p.IdP = &ev
	e := evaluation{Request: Request{
		StepUpArmed: true,
		Now:         evidenceAt.Add(time.Minute),
		Account:     Account{Credentials: []Credential{link}, IdPTrust: map[string]IdPTrust{"L": testTrust()}},
	}, gate: compiled}
	return e, p
}

// TestIdPEvidenceDerivedAtRead holds the injected-fact half of ADR-191 §6's
// derivation: each term of multiFactor perturbed alone (W10, W11, W44,
// W106, W107, W109, W219, W235); the public halves come with linkProof.
func TestIdPEvidenceDerivedAtRead(t *testing.T) {
	e, p := mfWorld()
	if !e.multiFactor(p) || e.level(p) != AAL2 {
		t.Fatalf("the fixture is not multi-factor: level %s", e.level(p))
	}
	if p.Level != AAL1 {
		t.Fatalf("the stored level moved: %s", p.Level)
	}
	for _, tc := range []struct {
		name string
		edit func(*evaluation, *Proof)
	}{
		{"W109/StepUpNotArmed", func(e *evaluation, _ *Proof) { e.StepUpArmed = false }},
		{"NoEvidence", func(_ *evaluation, p *Proof) { p.IdP = nil }},
		{"NotALink", func(_ *evaluation, p *Proof) { p.Method = KindPassword }},
		{"UnprovenProof", func(_ *evaluation, p *Proof) { p.Unproven = true }},
		{"CredentialGone", func(e *evaluation, _ *Proof) { e.Account.Credentials = nil }},
		{"OtherVersion", func(_ *evaluation, p *Proof) { p.FactorVersion = 1 }},
		{"UnprovenCredential", func(e *evaluation, _ *Proof) { e.Account.Credentials[0].Unproven = true }},
		{"UnusableCredential", func(e *evaluation, _ *Proof) { e.Account.Credentials[0].Unusable = true }},
		{"NoTrust", func(e *evaluation, _ *Proof) { e.Account.IdPTrust = nil }},
		{"W10/NoRequiredAMR", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.RequiredAMR = nil }) }},
		{"FlagOff", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.Flagged = false }) }},
		{"W44/EpochMoved", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.Epoch++ }) }},
		{"W107/BindingMoved", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.Binding = "binding-digest-2" }) }},
		{"IssuerMoved", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.Issuer = "https://other.example" }) }},
		{"OtherKey", func(_ *evaluation, p *Proof) { p.IdP.TrustKey = OrgKey(idpOrg, "q") }},
		{"OtherProvider", func(_ *evaluation, p *Proof) { p.IdP.Provider = "q" }},
		{"TrustOfAnotherKey", func(e *evaluation, p *Proof) {
			// The trust and the evidence agree, the credential's key differs.
			setTrust(e, func(lt *IdPTrust) { lt.Key = OrgKey(idpOrg, "q") })
			p.IdP.TrustKey = OrgKey(idpOrg, "q")
		}},
		{"W219/DecisionTwoGoogle", func(e *evaluation, p *Proof) {
			setTrust(e, func(lt *IdPTrust) { lt.Issuer = "https://accounts.google.com" })
			p.IdP.Issuer = "https://accounts.google.com"
		}},
		{"W235/DeploymentGitHub", func(e *evaluation, p *Proof) {
			setTrust(e, func(lt *IdPTrust) { lt.Key = DeploymentKey("github") })
			p.IdP.TrustKey = DeploymentKey("github")
		}},
		{"PlaintextExchange", func(_ *evaluation, p *Proof) { p.IdP.ExchangeHTTPS = false }},
		{"PlaintextBinding", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.TransportOK = false }) }},
		{"NotASigningKey", func(_ *evaluation, p *Proof) { p.IdP.KeyUse = "enc" }},
		{"KeyUseAbsent", func(_ *evaluation, p *Proof) { p.IdP.KeyUse = "" }},
		{"NoKeyClass", func(_ *evaluation, p *Proof) { p.IdP.KeyClasses = []Class{} }},
		{"W11/LegacyNotReopened", func(_ *evaluation, p *Proof) { p.IdP.KeyClasses = []Class{ClassLegacy} }},
		{"W11/OneClassOfTwoRefused", func(_ *evaluation, p *Proof) { p.IdP.KeyClasses = []Class{ClassInterim, ClassLegacy} }},
		{"InterimBroken", func(e *evaluation, _ *Proof) { e.Policy.broken = []Class{ClassInterim} }},
		{"W106/AMRNotMet", func(_ *evaluation, p *Proof) { p.IdP.AMR = []string{"mfa", "pwd"} }},
		{"W153/FamilyRefusesSet", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.Family = FamilyOkta }) }},
		{"W106/DefaultFamilyGeneric", func(e *evaluation, _ *Proof) { setTrust(e, func(lt *IdPTrust) { lt.Family = "" }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, p := mfWorld()
			tc.edit(&e, &p)
			if e.multiFactor(p) || e.level(p) != p.Level {
				t.Fatalf("multi-factor after %s", tc.name)
			}
		})
	}
	t.Run("W106/DefaultFamilyEntra", func(t *testing.T) {
		e, p := mfWorld()
		entra := "https://login.microsoftonline.com/tenant-1/v2.0"
		setTrust(&e, func(lt *IdPTrust) { lt.Family, lt.Issuer = "", entra })
		p.IdP.Issuer = entra
		if !e.multiFactor(p) {
			t.Fatal("an Entra ID issuer's default family refuses fido alone")
		}
	})
	t.Run("W11/ReopenedForTheBinding", func(t *testing.T) {
		e, p := mfWorld()
		p.IdP.KeyClasses = []Class{ClassLegacy}
		e.Policy.reopened = []ProviderReopen{{Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassLegacy}}}
		if !e.multiFactor(p) {
			t.Fatal("a class reopened for the provider's binding is refused")
		}
		for name, r := range map[string]ProviderReopen{
			"OtherEpoch":  {Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch + 1, Classes: []Class{ClassLegacy}},
			"OtherIssuer": {Key: idpKey(), Issuer: "https://other.example", Epoch: idpEpoch, Classes: []Class{ClassLegacy}},
			"OtherKey":    {Key: OrgKey(idpOrg, "q"), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassLegacy}},
			"OtherClass":  {Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassClassical256}},
		} {
			e.Policy.reopened = []ProviderReopen{r}
			if e.multiFactor(p) {
				t.Fatalf("a reopen of %s counts", name)
			}
		}
		e.Policy.reopened = []ProviderReopen{{Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassLegacy}}}
		e.Policy.broken = []Class{ClassLegacy}
		if e.multiFactor(p) {
			t.Fatal("a broken class counts through a reopen")
		}
	})
	t.Run("ProjectedEvidenceCounts", func(t *testing.T) {
		e, p := mfWorld()
		p.IdP.Projected = true
		if !e.multiFactor(p) {
			t.Fatal("projected evidence is judged otherwise than carried evidence")
		}
	})
}

func setTrust(e *evaluation, edit func(*IdPTrust)) {
	lt := e.Account.IdPTrust["L"]
	edit(&lt)
	e.Account.IdPTrust = map[string]IdPTrust{"L": lt}
}

func TestProviderReopen(t *testing.T) {
	r := ProviderReopen{Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassLegacy, ClassClassical256}}
	t.Run("Binds", func(t *testing.T) {
		if !r.Binds(idpKey(), idpIssuer, idpEpoch) || r.Binds(idpKey(), idpIssuer, idpEpoch+1) ||
			r.Binds(idpKey(), "https://other.example", idpEpoch) || r.Binds(OrgKey(idpOrg, "q"), idpIssuer, idpEpoch) {
			t.Fatal("Binds names another binding")
		}
	})
	t.Run("Narrowed", func(t *testing.T) {
		before := PolicySpec{ProviderClasses: []ProviderReopen{r}}
		for name, tc := range map[string]struct {
			after PolicySpec
			want  bool
		}{
			"Same":         {before, false},
			"Widened":      {PolicySpec{ProviderClasses: []ProviderReopen{r, {Key: OrgKey(idpOrg, "q"), Issuer: idpIssuer, Classes: []Class{ClassLegacy}}}}, false},
			"Withdrawn":    {PolicySpec{}, true},
			"ClassDropped": {PolicySpec{ProviderClasses: []ProviderReopen{{Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassLegacy}}}}, true},
			"EpochMoved":   {PolicySpec{ProviderClasses: []ProviderReopen{{Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch + 1, Classes: r.Classes}}}, true},
		} {
			if got := reopenNarrowed(before, tc.after); got != tc.want {
				t.Errorf("%s: reopenNarrowed = %t, want %t", name, got, tc.want)
			}
		}
		if reopenNarrowed(PolicySpec{}, before) {
			t.Error("adding a reopen narrows")
		}
	})
	t.Run("RefusedAtWrite", func(t *testing.T) {
		spec := PolicySpec{ProviderClasses: []ProviderReopen{r}}
		for _, scope := range []Scope{PlatformScope(), ScopeForOrg(idpOrg)} {
			if err := spec.Validate(scope, PolicySpec{}); err == nil || err.Error() != "provider_classes_unsupported" {
				t.Errorf("Validate at %v = %v, want provider_classes_unsupported", scope, err)
			}
			if err := spec.ValidateEdit(scope, PolicySpec{}, PolicySpec{}); err == nil || err.Error() != "provider_classes_unsupported" {
				t.Errorf("ValidateEdit at %v = %v", scope, err)
			}
		}
		if err := (PolicySpec{ProviderClasses: []ProviderReopen{}}).Validate(PlatformScope(), PolicySpec{}); err == nil {
			t.Error("an explicit empty list passes")
		}
		var sentinel interface{ Unwrap() error }
		if err := spec.Validate(PlatformScope(), PolicySpec{}); errors.As(err, &sentinel) {
			t.Error("the refusal wraps a sentinel")
		}
	})
	t.Run("DeepCopies", func(t *testing.T) {
		spec := PolicySpec{ProviderClasses: []ProviderReopen{r}}
		for name, c := range map[string]PolicySpec{"Clone": spec.Clone(), "deepCopy": spec.deepCopy()} {
			c.ProviderClasses[0].Classes[0] = ClassPQ
			c.ProviderClasses[0].Epoch = 99
			if spec.ProviderClasses[0].Classes[0] != ClassLegacy || spec.ProviderClasses[0].Epoch != idpEpoch {
				t.Fatalf("%s shares the reopens", name)
			}
		}
	})
	t.Run("PolicyReadsThePlatformLayer", func(t *testing.T) {
		y := ScopeForOrg(idpOrg)
		snap := Snapshot{Current: map[string]Revision{
			"platform":    {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{ProviderClasses: []ProviderReopen{r}}},
			y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{ProviderClasses: []ProviderReopen{{Key: OrgKey(idpOrg, "q")}}}},
		}}
		p := snap.at(Facts{Memberships: []Membership{{y, "org:member"}}}, Timeline{}, evidenceAt)
		if len(p.reopened) != 1 || p.reopened[0].Key != idpKey() {
			t.Fatalf("the policy reopens %+v, want the platform's only", p.reopened)
		}
	})
}

// TestPlaintextVouchedFor: under the operator's word on the provider's
// plaintext path its proofs count, and what one of them lacks is lost as
// over https (ADR-191 §6).
func TestPlaintextVouchedFor(t *testing.T) {
	e, p := mfWorld()
	p.IdP.ExchangeHTTPS = false
	setTrust(&e, func(lt *IdPTrust) { lt.PlaintextAllowed = true })
	if !e.multiFactor(p) {
		t.Fatal("a plaintext exchange the operator vouches for does not count")
	}
	lt := e.Account.IdPTrust["L"]
	if got := EvidenceLoss(lt, *p.IdP); got != EligibilityLoss {
		t.Fatalf("a vouched exchange is lost as %v", got)
	}
	lt.PlaintextAllowed = false
	if got := EvidenceLoss(lt, *p.IdP); got != UnprovedRemoval {
		t.Fatalf("a plaintext exchange is lost as %v", got)
	}
}

func TestBindingHTTPS(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*idpbind.Binding)
		want bool
	}{
		"HTTPS":            {func(*idpbind.Binding) {}, true},
		"HTTPIssuer":       {func(b *idpbind.Binding) { b.Issuer = "http://idp.example" }, false},
		"SchemelessIssuer": {func(b *idpbind.Binding) { b.Issuer = "idp.example" }, false},
		"HTTPDiscovery":    {func(b *idpbind.Binding) { b.Discovery = "http://idp.example/discovery" }, false},
		"HTTPJWKS":         {func(b *idpbind.Binding) { b.JWKS = "http://idp.example/jwks" }, false},
		"NoJWKS":           {func(b *idpbind.Binding) { b.JWKS = "" }, false},
		"JWKSNotObserved":  {func(b *idpbind.Binding) { b.JWKSObserved = false }, false},
		"Unbound":          {func(b *idpbind.Binding) { *b = idpbind.Binding{} }, false},
	} {
		b := replayBinding()
		tc.edit(&b)
		if got := BindingHTTPS(b); got != tc.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}
