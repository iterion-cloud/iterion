package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestLinkEvidenceLoss: the account has a password and one link, meets its
// team's aal2 through that link alone, and signs in long after the grace of
// its first deadline. What the newest answer at the provider takes from it is
// dated by who took it (mfa.EvidenceLoss).
func TestLinkEvidenceLoss(t *testing.T) {
	const day = 24 * time.Hour
	type world struct {
		*warningFixture
		start  time.Time
		answer func(amr []string, key oidc.VerifiedKey) oidc.ExternalUser
	}
	interim := oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, Use: "sig"}
	refused := oidc.VerifiedKey{Alg: "ES256", Curve: "P-256", Use: "sig"}
	strong, weak := []string{"hwk", "pwd"}, []string{"pwd"}

	at := func(w *world, n int) { w.now = w.start.Add(time.Duration(n) * day) }
	outcome := func(w *world, ext oidc.ExternalUser) string {
		w.Helper()
		res, err := w.a.LoginWithExternal(w.Context(), ext, "ua", "ip")
		var challenge *ChallengeError
		switch {
		case errors.As(err, &challenge):
			return "challenged"
		case err != nil:
			w.Fatalf("sign-in: %v", err)
		case res.Restricted:
			return "restricted"
		}
		return "full"
	}
	deadline := func(w *world) mfa.Deadline {
		w.Helper()
		for _, d := range w.read().Levels {
			if d.Key == w.scope.PolicyKey() {
				return d
			}
		}
		w.Fatal("the team's level holds no deadline")
		return mfa.Deadline{}
	}
	// opened is the account at day 1: its first deadline set on day 0, then
	// cleared by a sign-in that proved the second factor at the provider.
	opened := func(t *testing.T) *world {
		t.Helper()
		w := &world{warningFixture: newWarningFixture(t)}
		_, _, base := timelineLink(t, w.warningFixture, mfa.FamilyEntra, []string{"hwk"})
		base.Email = w.owner.Email
		w.start = w.now
		w.answer = func(amr []string, key oidc.VerifiedKey) oidc.ExternalUser {
			ext, proof := base, *base.Proof
			key.JWKSURL = proof.Key.JWKSURL
			proof.AMR, proof.Key = amr, key
			ext.Proof = &proof
			return ext
		}
		w.discover(w.a)
		at(w, 1)
		if got := outcome(w, w.answer(strong, interim)); got != "full" {
			t.Fatalf("the provider's second factor opened %s", got)
		}
		if d := deadline(w); !d.Due.IsZero() {
			t.Fatalf("meeting the requirement left the deadline %v", d.Due)
		}
		return w
	}

	t.Run("PlaintextExchangeNeverOpensInFull", func(t *testing.T) {
		w := opened(t)
		for _, step := range []struct {
			day   int
			https bool
			want  string
		}{{30, false, "restricted"}, {38, false, "restricted"}, {40, true, "full"}, {41, false, "restricted"}} {
			at(w, step.day)
			ext := w.answer(strong, interim)
			ext.Proof.ExchangeHTTPS = step.https
			if got := outcome(w, ext); got != step.want {
				t.Errorf("day %d, https %t: opened %s, want %s", step.day, step.https, got, step.want)
			}
		}
	})
	t.Run("FirstFactorAloneNeverOpensInFull", func(t *testing.T) {
		w := opened(t)
		for _, step := range []struct {
			day  int
			amr  []string
			want string
		}{
			{30, weak, "restricted"},
			{36, weak, "restricted"},
			{38, weak, "restricted"},
			{40, strong, "full"},
			{41, weak, "restricted"},
			{60, strong, "full"},
			{70, weak, "restricted"},
			{78, weak, "restricted"},
		} {
			at(w, step.day)
			if got := outcome(w, w.answer(step.amr, interim)); got != step.want {
				t.Errorf("day %d, amr %v: %s, want %s", step.day, step.amr, got, step.want)
			}
		}
	})

	// The callback of a desktop sign-in commits its observation before any
	// ticket is redeemed: whoever holds the provider's password writes it
	// without opening a session here.
	t.Run("UnredeemedCallbackOpensNothingElse", func(t *testing.T) {
		w := opened(t)
		at(w, 30)
		password := func() mfa.Decision {
			t.Helper()
			u, account, err := w.b.facts(t.Context(), w.owner)
			checkRecord(t, err)
			primary, err := w.b.primary(t.Context(), u, "password")
			checkRecord(t, err)
			d, err := w.b.policyDecision(t.Context(), u, &mfa.Request{AccountID: u.ID, Root: "password-opening", Use: mfa.Open, Scope: w.scope, Account: account, Verified: []mfa.Proof{primary}, Now: w.now, RecordsArmed: w.b.records.Armed()})
			checkRecord(t, err)
			return d
		}
		if d := password(); d.Outcome != mfa.ChallengeRequired {
			t.Fatalf("the password alone, before the callback: %v", d.Outcome)
		}
		_, err := w.a.LoginWithExternalDesktop(t.Context(), w.answer(weak, interim), "ua", "ip")
		checkRecord(t, err)
		if row := w.hint(t); len(row.Evidence.AMR) != 1 || row.Evidence.AMR[0] != "pwd" {
			t.Fatalf("the callback stored %v", row.Evidence.AMR)
		}
		if d := password(); d.Outcome != mfa.Restricted {
			t.Fatalf("the password alone, after a callback no one redeemed: %v", d.Outcome)
		}
		if d := deadline(w); d.Lost != mfa.AAL2 {
			t.Fatalf("the level no longer binds what the link met: lost %q", d.Lost)
		}
	})

	// A provider that starts signing with a refused class takes its amr away
	// from every member at once: no account's sign-in chose it.
	t.Run("ProviderKeyClassGetsTheGrace", func(t *testing.T) {
		w := opened(t)
		at(w, 30)
		if got := outcome(w, w.answer(strong, refused)); got != "full" {
			t.Fatalf("inside the grace of the provider's change: %s", got)
		}
		if d := deadline(w); d.Lost != "" || !d.Due.Equal(w.now.Add(7*day)) {
			t.Fatalf("the provider's change left lost %q, due %v", d.Lost, d.Due)
		}
		at(w, 38)
		if got := outcome(w, w.answer(strong, refused)); got != "restricted" {
			t.Fatalf("past the grace: %s", got)
		}
	})

	// The refused class excuses no first-factor sign-in.
	t.Run("BothAtOnceKeepBinding", func(t *testing.T) {
		w := opened(t)
		at(w, 30)
		if got := outcome(w, w.answer(weak, refused)); got != "restricted" {
			t.Fatalf("a first factor under a refused key: %s", got)
		}
	})
}

// hint is the owner's stored evidence row.
func (f *warningFixture) hint(t *testing.T) mfa.LinkEvidence {
	t.Helper()
	_, a, err := f.a.facts(t.Context(), f.owner)
	checkRecord(t, err)
	row, ok := a.IdPEvidence[identity.LinkCredentialID("sso", "subject")]
	if !ok {
		t.Fatal("no evidence row stored")
	}
	return row
}
