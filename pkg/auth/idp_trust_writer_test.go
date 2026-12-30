package auth

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestIdPTrustWriterEpoch: once mfa-idp-trust-armed is claimed, what a binary
// that does not know it wrote is read as that binary left it — a password as
// mail, a factor never held — while a write before the claim, or by a binary
// that knows the step, keeps its provenance (ADR-191 W213, W228, W231, W234).
func TestIdPTrustWriterEpoch(t *testing.T) {
	claim := time.Now().UTC()
	older := []string{mfa.RecordsStep, mfa.EnforcementStep, mfa.StepUpStep}
	for _, c := range []struct {
		name    string
		claimed bool
		at      time.Time
		steps   []string
		trusted bool
	}{
		{"Unclaimed", false, claim.Add(time.Minute), older, true},
		{"BeforeTheClaim", true, claim.Add(-10 * time.Minute), older, true},
		{"AfterTheClaim", true, claim.Add(time.Minute), older, false},
		{"KnowsTheStep", true, claim.Add(time.Minute), mfa.WriterSteps(), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			a, _, _, u := memoryActPods(t)
			armProofs(claim.Add(-time.Hour), a)
			at := time.Time{}
			if c.claimed {
				at = claim
			}
			a.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return at, at, true })
			live, err := a.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			p := live.Provenance.Clone()
			p.PasswordStamp.At, p.PasswordStamp.Steps = c.at, c.steps
			_, err = a.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p})
			checkRecord(t, err)
			live, err = a.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			read, _, err := a.facts(ctx, live)
			checkRecord(t, err)
			if read.Provenance.Password.Anchors.Contains(mfa.Mail) == c.trusted {
				t.Fatalf("the password reads %v", read.Provenance.Password.Anchors)
			}
			e, err := a.writerEpoch()
			checkRecord(t, err)
			if e.known(c.at, c.steps) != c.trusted {
				t.Fatalf("a factor's writer reads known=%t", !c.trusted)
			}
		})
	}
	a, _, _, _ := memoryActPods(t)
	armProofs(claim.Add(-time.Hour), a)
	a.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return claim, claim, false })
	if _, err := a.writerEpoch(); err == nil {
		t.Fatal("a writer is judged against a claim nobody could read")
	}
}
