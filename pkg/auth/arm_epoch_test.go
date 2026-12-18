package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func TestW172VoluntaryEnrollmentWaitsForRecords(t *testing.T) {
	a, b, op, u := memoryActPods(t)
	ctx := t.Context()
	for _, s := range []*Service{a, b} {
		// Rebuild a pod with the same stores and no observed apply record.
		s.records = unobservedRecords(s.records)
	}
	id := signInForAct(t, a, u, challengeFixturePassword)
	if e, err := b.BeginTOTP(ctx, id, mfa.TransportPQ); !errors.Is(err, mfa.ErrRecordsDormant) || e.Ticket != "" {
		t.Fatal("enrollment started on a dormant pod")
	}
	reset, err := b.ResetAccount(ctx, op, u)
	checkRecord(t, err)
	if reset.User.Provenance.Marked || reset.User.TokenFloor != u.TokenFloor {
		t.Fatal("early reset imposed records-only effects")
	}
	rotated, err := a.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
	checkRecord(t, err)
	next, err := a.signer.Verify(rotated.AccessToken)
	checkRecord(t, err)
	checkRecord(t, b.ArmRecords(ctx, b.now(), map[string]bool{op.UserID: true}))
	completeEnrollment(t, b, next)
}

func TestW400PendingPasswordSurvivesReclaim(t *testing.T) {
	s := bootService(t, "", false)
	if !boot(t, s).Temporary {
		t.Fatal("no initial issuance")
	}
	armBoot(t, s)
	reset := operatorReset(t, s, bootUser(t, s))
	// A fresh boot with a failed majority read has no proof of absence.
	pod := bootService(t, "", false)
	pod.store, pod.sessions, pod.passwords = s.store, s.sessions, s.passwords
	pod.records = unobservedRecords(s.records)
	if boot(t, pod).Temporary || bootUser(t, pod).PasswordHash != reset.User.PasswordHash {
		t.Fatal("issued another password on an inconclusive boot")
	}
	checkRecord(t, pod.ArmRecords(t.Context(), pod.now().Add(-time.Hour), map[string]bool{reset.User.ID: true}))
	if !pod.records.Armed() || boot(t, pod).Temporary {
		t.Fatal("failed to restore the prior epoch")
	}
	_, err := pod.ChangePasswordPending(t.Context(), reset.User.Email, reset.Temporary, replacementPassword, "ua", "ip")
	checkRecord(t, err)
}

func unobservedRecords(r *Records) *Records {
	return &Records{store: r.store, factors: r.factors, acts: r.acts, backfill: r.backfill}
}
