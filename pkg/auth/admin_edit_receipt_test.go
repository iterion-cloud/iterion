package auth

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// A duplicate sent before a reply reaches a second replica while its target
// still has the status or role it held before the first commit.
func TestAdminEditConcurrentReceipt(t *testing.T) {
	for _, step := range []string{"status", "grant", "statusMismatch", "grantMismatch", "statusLocal", "grantLocal"} {
		t.Run(step, func(t *testing.T) {
			a, b, actor, target := memoryActPods(t)
			ctx, err := WithActID(WithTarget(t.Context(), target), "")
			checkRecord(t, err)
			pending := identity.UserStatusPendingPasswordChange
			grant := true
			patch := identity.UserPatch{Status: &pending}
			switch step {
			case "grant", "grantMismatch", "grantLocal":
				patch = identity.UserPatch{IsSuperAdmin: &grant}
			}
			first := patch
			mismatch := step == "statusMismatch" || step == "grantMismatch"
			if mismatch {
				name := "An ordinary edit"
				first.Name = &name
			}
			local := step == "statusLocal" || step == "grantLocal"
			if local {
				a.records.acts.history = &testHistory{actHistory: a.records.acts.history, localOnly: true}
			}
			betweenAdmissionAndWrite(t, a, func() {
				_, replayed, err := b.ChangeAccount(ctx, actor, target, first)
				checkRecord(t, err)
				if replayed {
					t.Fatal("first edit was a replay")
				}
			})
			_, replayed, err := a.ChangeAccount(ctx, actor, target, patch)
			switch {
			case mismatch:
				if replayed || !errors.Is(err, ErrIdempotencyKeyMismatch) {
					t.Fatalf("want mismatch, got replay=%t err=%v", replayed, err)
				}
			case local:
				if replayed || !errors.Is(err, ErrCredentialNotDurable) {
					t.Fatalf("want uncertain receipt, got replay=%t err=%v", replayed, err)
				}
			default:
				if !replayed || err != nil {
					t.Fatalf("want receipt, got replay=%t err=%v", replayed, err)
				}
			}
			got, err := a.store.GetUser(ctx, target.ID)
			checkRecord(t, err)
			if got.StandingStamp != target.StandingStamp+1 || got.CredentialVersion != target.CredentialVersion {
				t.Fatal("edit count or version")
			}
		})
	}
}
