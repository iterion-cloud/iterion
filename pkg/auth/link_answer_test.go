package auth

import (
	"errors"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"testing"
)

func TestMailResetWithIndependentLink(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	ctx := t.Context()
	id := signInForAct(t, a, u, challengeFixturePassword)
	ext := oidc.ExternalUser{Provider: "google", Subject: "synthetic", Email: u.Email}
	linkFixture(t, b, id, ext)
	row, err := a.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	p := row.Provenance.Clone()
	p.Sticky = true // account state immediately after its last recovery code was consumed
	_, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p})
	checkRecord(t, err)
	var events []RecordEvent
	b.records.ObserveRecords(func(e RecordEvent) { events = append(events, e) })
	askReset(t, a, u)
	_, err = b.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
	var c *ChallengeError
	if !errors.As(err, &c) {
		after, e := a.store.GetUser(ctx, u.ID)
		checkRecord(t, e)
		t.Fatalf("Rule 11 expected a challenge to prove the other primary when accepting mail reset, got ErrFactorChanged=%t, password unchanged=%t", errors.Is(err, mfa.ErrFactorChanged), after.PasswordHash == row.PasswordHash)
	}

	pendingNow, err := b.RecoveryPending(ctx, u)
	checkRecord(t, err)
	if !pendingNow || len(events) != 1 || events[0] != (RecordEvent{AccountID: u.ID, Action: "mfa.recovery_pending_started"}) {
		t.Fatal("mailed password did not start a single pending recovery")
	}
	if len(c.Prompt.Factors) != 1 || c.Prompt.Factors[0].Kind != mfa.KindLink {
		t.Fatal("expected one independent primary")
	}
	pending, err := a.BeginLinkAnswer(ctx, c.Prompt.Ticket, c.Prompt.Factors[0].ID)
	checkRecord(t, err)
	if pending.Provider != ext.Provider || pending.Challenge == c.Prompt.Ticket {
		t.Fatal("misbound OIDC state")
	}
	other := ext
	other.Subject = "not-linked"
	if out, err := b.FinishLinkAnswer(ctx, pending, other, "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) || out.AccessToken != "" {
		t.Fatal("expected the linked subject")
	}
	out, err := b.FinishLinkAnswer(ctx, pending, ext, "ua", "ip")
	checkRecord(t, err)
	if out.AccessToken == "" || out.Restricted {
		t.Fatal("no session after second primary")
	}
	_, a2, err := a.facts(ctx, u)
	checkRecord(t, err)
	if len(events) != 3 || events[1] != (RecordEvent{AccountID: u.ID, Action: "mfa.reanchored", Method: mfa.KindPassword}) || events[2] != (RecordEvent{AccountID: u.ID, Action: "mfa.recovery_pending_ended"}) {
		t.Fatalf("expected one password re-anchoring and one recovery ending, got %d events", len(events))
	}
	if a2.RecoveryPending() || !a2.Sticky {
		t.Fatal("Rule 5 must re-anchor the mailed password without ending sticky protection")
	}
	if out, err := a.FinishLinkAnswer(ctx, pending, ext, "ua", "ip"); err == nil || out.AccessToken != "" {
		t.Fatal("same challenge succeeded twice")
	}
}
