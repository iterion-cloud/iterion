package auth

import (
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"strings"
	"testing"
)

func TestDeclaredAccountLastCodeView(t *testing.T) {
	ctx := t.Context()
	s, u := passwordFixture(t, true)
	notices := &captureMailer{}
	s.mailer = notices
	id := signInForAct(t, s, u, initialPassword)
	enrollment, err := s.BeginTOTP(ctx, id, mfa.TransportPQ)
	checkRecord(t, err)
	result, err := s.FinishTOTP(ctx, id, enrollment.ID, enrollment.Ticket, confirmBootEnrollment(t, enrollment.URI, s.now()), mfa.TransportPQ, "ua", "ip")
	checkRecord(t, err)
	msg, ok := notices.last()
	if !ok || len(notices.sent) != 1 || msg.To != u.Email || strings.Contains(msg.TextBody+msg.HTMLBody, result.Codes[0]) || strings.Contains(msg.TextBody+msg.HTMLBody, enrollment.URI) {
		t.Fatal("missing or unsafe enrollment notice")
	}
	id, err = s.signer.Verify(result.Session.AccessToken)
	checkRecord(t, err)
	ext := oidc.ExternalUser{Provider: "google", Subject: "synthetic", Email: u.Email}
	linkFixture(t, s, id, ext)
	removal, err := WithActID(ctx, "")
	checkRecord(t, err)
	_, err = s.RemoveFactor(removal, id, enrollment.ID, "ua", "ip")
	checkRecord(t, err)
	if len(notices.sent) != 2 {
		t.Fatal("missing removal notice")
	}
	_, _ = s.RemoveFactor(removal, id, enrollment.ID, "ua", "ip")
	if len(notices.sent) != 2 {
		t.Fatal("duplicate removal notice")
	}
	for i, code := range result.Codes {
		login, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
		prompt := mustChallengeOnly(t, login, err, mfa.KindRecovery)
		login, err = s.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
		checkRecord(t, err)
		actor, err := s.signer.Verify(login.AccessToken)
		checkRecord(t, err)
		row, v, err := s.presentation(ctx, actor, mfa.AccountScope(), mfa.Check)
		checkRecord(t, err)
		last := i == len(result.Codes)-1
		if last != row.Provenance.Marked || v.Restricted() != last {
			t.Fatalf("fixture mismatch at answer %d", i+1)
		}
		if login.Restricted != v.Restricted() {
			t.Errorf("answer %d, marked=%v login.restricted=%v standing.restricted=%v", i+1, row.Provenance.Marked, login.Restricted, v.Restricted())
		}
		if last {
			refreshed, err := s.Refresh(ctx, login.RefreshToken, "ua", "ip")
			checkRecord(t, err)
			if login.Restricted != refreshed.Restricted {
				t.Errorf("answer %d, login.restricted=%v refresh.restricted=%v", i+1, login.Restricted, refreshed.Restricted)
			}
		}
	}
}

// A full sign-in through the batch's last recovery code proves a held
// factor: it clears the clone warning as any held factor's sign-in does.
func TestLastRecoveryCodeFullSignInClearsTheCloneWarning(t *testing.T) {
	ctx := t.Context()
	s, u := passwordFixture(t, true)
	id := signInForAct(t, s, u, initialPassword)
	enrollment, err := s.BeginTOTP(ctx, id, mfa.TransportPQ)
	checkRecord(t, err)
	result, err := s.FinishTOTP(ctx, id, enrollment.ID, enrollment.Ticket, confirmBootEnrollment(t, enrollment.URI, s.now()), mfa.TransportPQ, "ua", "ip")
	checkRecord(t, err)
	for i, code := range result.Codes {
		last := i == len(result.Codes)-1
		if last {
			s.RaiseCloneWarning(ctx, u.ID, s.now())
		}
		login, err := s.Login(ctx, u.Email, initialPassword, "ua", "ip")
		prompt := mustChallengeOnly(t, login, err, mfa.KindRecovery)
		login, err = s.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
		checkRecord(t, err)
		if login.Restricted {
			t.Fatalf("answer %d opened a restricted session beside the enrolled TOTP", i+1)
		}
		if !last {
			continue
		}
		sig, err := s.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: s.now()})
		checkRecord(t, err)
		if sig&mfa.SignalCloneWarning != 0 {
			t.Fatal("a full sign-in through the last recovery code left the clone warning")
		}
	}
}
