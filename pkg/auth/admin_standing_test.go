package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

func TestAdminActorStanding(t *testing.T) {
	for _, test := range []string{"W2209", "W2300", "W2401", "W2202"} {
		for _, op := range []string{"grant", "revoke", "disable", "enable", "address", "erase", "reset"} {
			t.Run(test+"/"+op, func(t *testing.T) {
				a, b, id, u := memoryActPods(t)
				ctx := t.Context()
				active, disabled := identity.UserStatusActive, identity.UserStatusDisabled
				yes, no := true, false
				start := identity.UserPatch{}
				switch op {
				case "revoke":
					start.IsSuperAdmin = &yes
				case "enable":
					start.Status = &disabled
				}
				if op == "revoke" || op == "enable" {
					before, _, err := b.ChangeAccount(ctx, id, u, start)
					checkRecord(t, err)
					u = before
				}
				held := WithTarget(WithIdentity(ctx, id), u)
				move := func() {
					switch test {
					case "W2209":
						a.now = func() time.Time { return id.ExpiresAt }
					case "W2300", "W2202":
						signOutEverywhere(t, b, id)
					case "W2401":
						actor, err := b.store.GetUser(ctx, id.UserID)
						checkRecord(t, err)
						actor.Provenance.SetPlatformRole(false, b.now())
						_, err = b.store.PatchUser(ctx, id.UserID, identity.UserPatch{IsSuperAdmin: &no, Provenance: actor.Provenance})
						checkRecord(t, err)
					}
				}
				if test == "W2202" {
					move()
				} else {
					betweenAdmissionAndWrite(t, a, move)
				}
				email := "moved@example.org"
				var err error
				switch op {
				case "reset":
					_, err = a.ResetAccount(held, id, u)
				case "erase":
					_, err = a.EraseUser(held, u.ID, EraseOptions{})
				default:
					patch := map[string]identity.UserPatch{
						"grant": {IsSuperAdmin: &yes}, "revoke": {IsSuperAdmin: &no},
						"disable": {Status: &disabled}, "enable": {Status: &active},
						"address": {Email: &email},
					}[op]
					_, _, err = a.ChangeAccount(held, id, u, patch)
				}
				if err == nil {
					t.Fatal("write outlived its authority")
				}
				after, e := b.store.GetUser(ctx, u.ID)
				checkRecord(t, e)
				if u.Email != after.Email || u.Status != after.Status || u.IsSuperAdmin != after.IsSuperAdmin || u.PasswordHash != after.PasswordHash || u.CredentialVersion != after.CredentialVersion {
					t.Fatal("refusal changed the target")
				}
			})
		}
	}
}

func TestAdminTargetFence(t *testing.T) {
	for _, test := range []string{"W2700", "W3002"} {
		for _, op := range []string{"reset", "address", "disable"} {
			t.Run(test+"/"+op, func(t *testing.T) {
				a, b, id, u := memoryActPods(t)
				ctx := t.Context()
				if test == "W2700" {
					now := a.now().Add(20 * time.Minute)
					a.now = func() time.Time { return now }
					id.ExpiresAt = now.Add(time.Hour)
				}
				betweenAdmissionAndWrite(t, a, func() {
					if test == "W3002" {
						opened, err := b.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
						checkRecord(t, err)
						checkRecord(t, b.Logout(ctx, opened.RefreshToken))
						return
					}
					yes := true
					_, _, err := b.ChangeAccount(ctx, id, u, identity.UserPatch{IsSuperAdmin: &yes})
					checkRecord(t, err)
				})
				var err error
				email := "new-member@example.org"
				disabled := identity.UserStatusDisabled
				switch op {
				case "reset":
					_, err = a.ResetAccount(ctx, id, u)
				case "address":
					_, _, err = a.ChangeAccount(ctx, id, u, identity.UserPatch{Email: &email})
				case "disable":
					_, _, err = a.ChangeAccount(ctx, id, u, identity.UserPatch{Status: &disabled})
				}
				after, e := b.store.GetUser(ctx, u.ID)
				checkRecord(t, e)
				if test == "W2700" {
					if !errors.Is(err, ErrCredentialConflict) || !after.IsSuperAdmin || after.Status != u.Status || after.Email != u.Email || after.PasswordHash != u.PasswordHash {
						t.Fatalf("grant did not fence the write: %v", err)
					}
					if op == "reset" {
						if _, err = a.ResetAccount(ctx, id, after); !errors.Is(err, ErrStepUp) {
							t.Fatalf("old actor reset an administrator: %v", err)
						}
					}
					return
				}
				if err != nil || op == "reset" && after.Status != identity.UserStatusPendingPasswordChange || op == "address" && after.Email != email || op == "disable" && after.Status != disabled {
					t.Fatalf("unrelated target session vetoed write: %v", err)
				}
			})
		}
	}
}
