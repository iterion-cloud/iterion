package auth

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestMultiFactorConsumersPATWarning holds row 10b: the PAT warning
// re-evaluates a personal token's frozen proofs with the step-up arming
// of its policy read. A token frozen on a flagged link's multi-factor
// proof is not at risk of an aal2 deadline; once the flag no longer
// stands it is, and the warning job schedules its notice.
func TestMultiFactorConsumersPATWarning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		live   string
		atRisk bool
	}{{"FlaggedNotAtRisk", observeIssuer, false}, {"FlagNoLongerStandsAtRisk", "https://moved.example", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWarningFixture(t)
			trust := mfa.NewMemoryTrustStore(nil, f.a.records.store.(*mfa.MemoryStore))
			b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
			at := f.now.Add(-time.Hour)
			for _, pod := range []*Service{f.a, f.b} {
				pod.records.backfill.Evidence = &MemoryEvidence{TrustRecords: trust}
				pod.SetStepUpObserver(func() (time.Time, time.Time, bool) { return at, at, true })
				pod.SetDeploymentBindings(map[string]idpbind.Binding{"sso": configBinding(t, tc.live)})
			}
			// A link a session wrote, bound with no anchor: a row without
			// provenance created after its account reads as an auto-link,
			// whose mail anchor counts nowhere.
			row := identity.OIDCLink{UserID: f.owner.ID, Provider: "sso", ProviderUserID: "subject", CreatedAt: time.Unix(1, 0)}
			row.Provenance = row.BindLink(mfa.Credential{Version: 1, Anchors: mfa.Anchors{}}, f.now)
			if err := f.a.store.UpsertOIDCLink(t.Context(), row); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.a.facts(t.Context(), f.owner); err != nil {
				t.Fatal(err)
			}
			obs := &observeFixture{evidence: &MemoryEvidence{TrustRecords: trust}}
			rec := obs.put(t, mfa.DeploymentKey("sso"), mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
				r.Binding, r.Enabled, r.RequiredAMR = b, true, [][]string{{"hwk", "pin"}}
				r.Stamp = mfa.FactorStamp{WrittenAt: at, Steps: mfa.WriterSteps()}
			})
			id := identity.LinkCredentialID("sso", "subject")
			ev := mfa.IdPEvidence{Provider: "sso", TrustKey: mfa.DeploymentKey("sso"), Issuer: b.Issuer, AMR: []string{"hwk", "pin"},
				Alg: "PS384", KeyUse: "sig", JWKSURL: b.JWKS, KeyClasses: []mfa.Class{mfa.ClassInterim}, Binding: b.Digest(),
				Epoch: rec.Epoch, VerifiedAt: f.now.Add(-time.Minute).UTC().Truncate(time.Millisecond), ExchangeHTTPS: true}
			frozen := mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{{FactorID: id, FactorVersion: 1, Method: mfa.KindLink,
				Level: mfa.AAL1, At: f.now.Add(-time.Minute), Anchors: mfa.Anchors{}, Challenge: 1, Opening: true, AssertedTime: true, IdP: &ev}}}
			f.row.Assurance = &frozen
			f.discover(f.a)
			if scheduled := len(f.read().Warnings) > 0; scheduled != tc.atRisk {
				t.Fatalf("a notice scheduled: %t, want %t (the token's frozen link proof is multi-factor while the flag stands)", scheduled, tc.atRisk)
			}
		})
	}
}
