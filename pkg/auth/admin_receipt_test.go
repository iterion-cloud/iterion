package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Both pods admit the same target. One commits while the other is still
// preparing its write. Only the winner may return the temporary password.
func TestAdminResetConcurrentRetryReturnsReceipt(t *testing.T) {
	a, b, admin, target := memoryActPods(t)
	ctx, err := WithActID(WithTarget(t.Context(), target), "")
	checkRecord(t, err)
	betweenAdmissionAndWrite(t, a, func() {
		first, err := b.ResetAccount(ctx, admin, target)
		checkRecord(t, err)
		if first.Replayed || first.Temporary == "" {
			t.Fatal("the first reset did not issue a temporary password")
		}
	})
	retry, err := a.ResetAccount(ctx, admin, target)
	checkRecord(t, err)
	if !retry.Replayed || retry.Temporary != "" {
		t.Fatal("the concurrent retry must return only the receipt")
	}
	live, err := b.store.GetUser(ctx, target.ID)
	checkRecord(t, err)
	if live.CredentialVersion != target.CredentialVersion+1 || live.Status != identity.UserStatusPendingPasswordChange {
		t.Fatal("the two requests did not produce exactly one reset")
	}
	later, err := a.ResetAccount(WithTarget(ctx, live), admin, live)
	checkRecord(t, err)
	if !later.Replayed || later.Temporary != "" {
		t.Fatal("the later retry did not return the same receipt")
	}
}

func TestAdminRemovalReportsPrimaryOnlyOnce(t *testing.T) {
	for _, kind := range []string{"disable-account", "end-sessions"} {
		t.Run(kind, func(t *testing.T) {
			a, b, admin, target := memoryActPods(t)
			ctx, err := WithActID(WithIdentity(t.Context(), admin), "")
			checkRecord(t, err)
			acts := a.records.acts
			acts.history = &testHistory{actHistory: acts.history, localOnly: true}
			acts.runner = uncertainRemoval{acts.runner}
			count := 0
			a.SetRemovalCounter(func(got string) {
				if got != kind {
					t.Errorf("counted %q, want %q", got, kind)
				}
				count++
			})
			for range 2 {
				if kind == "disable-account" {
					status := identity.UserStatusDisabled
					_, _, err = a.ChangeAccount(ctx, admin, target, identity.UserPatch{Status: &status})
				} else {
					_, err = a.EndOtherSessions(ctx, admin, target)
				}
				if !RemovalApplied(err) {
					t.Fatalf("the primary confirmed the removal, got %v", err)
				}
			}
			live, err := b.store.GetUser(ctx, target.ID)
			checkRecord(t, err)
			if count != 1 || live.TokenRevocationFloor != target.TokenRevocationFloor+1 {
				t.Fatalf("expected one removal and one signal, counted %d", count)
			}
			if kind == "disable-account" && live.Status != identity.UserStatusDisabled {
				t.Fatal("the primary did not disable the account")
			}
		})
	}
}

type failedErasureRead struct {
	identity.Store
	err error
}

func (s failedErasureRead) DurableErasure(context.Context, string) (identity.User, error) {
	return identity.User{}, s.err
}

func TestErasureReportsCommittedMarkOnReadFailure(t *testing.T) {
	a, b, admin, target := memoryActPods(t)
	ctx, err := WithActID(WithIdentity(t.Context(), admin), "")
	checkRecord(t, err)
	unavailable := errors.New("post-commit read unavailable")
	a.store = failedErasureRead{a.store, unavailable}
	res, err := a.EraseUser(ctx, target.ID, EraseOptions{})
	if !errors.Is(err, unavailable) || !res.Marked {
		t.Fatalf("expected an incomplete erasure after the mark, marked=%t err=%v", res.Marked, err)
	}
	live, err := b.store.DurableErasure(ctx, target.ID)
	checkRecord(t, err)
	if live.Status != identity.UserStatusErased || identity.IsErasedEmail(live.Email) {
		t.Fatal("expected a durable mark before anonymization")
	}
	// A refused request to resume the same erasure has no act to audit.
	res, err = b.EraseUser(t.Context(), target.ID, EraseOptions{})
	if !errors.Is(err, ErrNotDerivable) || res.Marked {
		t.Fatal("a refused retry was reported as an erasure in progress")
	}
}

func TestAccountRevocationClearsPendingEmailChange(t *testing.T) {
	for _, operation := range []string{"erase", "resume erasure", "disable", "reset", "end sessions", "sign out everywhere"} {
		t.Run(operation, func(t *testing.T) {
			a, _, admin, target := memoryActPods(t)
			ctx, err := WithActID(WithIdentity(t.Context(), admin), "")
			checkRecord(t, err)
			a.emailChanges = NewMemoryEmailChangeStore()
			if operation == "sign out everywhere" {
				target, err = a.store.GetUser(ctx, admin.UserID)
				checkRecord(t, err)
			}
			change := EmailChange{
				ID: "change", UserID: target.ID, FromEmail: target.Email, ToEmail: "pending@example.test",
				TokenHash: "fixture", ExpiresAt: a.now().Add(time.Hour),
			}
			checkRecord(t, a.emailChanges.Put(ctx, change))
			switch operation {
			case "erase", "resume erasure":
				if operation == "resume erasure" {
					// The old path could stop after marking, before revocation.
					_, err = a.store.MarkUserErased(ctx, target.ID)
					checkRecord(t, err)
				}
				_, err = a.EraseUser(ctx, target.ID, EraseOptions{})
			case "disable":
				status := identity.UserStatusDisabled
				_, _, err = a.ChangeAccount(ctx, admin, target, identity.UserPatch{Status: &status})
			case "reset":
				_, err = a.ResetAccount(ctx, admin, target)
			case "end sessions":
				_, err = a.EndOtherSessions(ctx, admin, target)
			case "sign out everywhere":
				_, err = a.EndSessionsAndWhatTheyMinted(ctx, admin.UserID, nil)
			}
			checkRecord(t, err)
			_, err = a.emailChanges.GetByTokenHash(ctx, change.TokenHash)
			if !errors.Is(err, ErrEmailChangeNotFound) {
				t.Fatalf("pending address change survived the operation, lookup error = %v", err)
			}
		})
	}
}
