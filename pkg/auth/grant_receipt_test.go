package auth

import (
	"context"
	"errors"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"testing"
)

func TestGrantConcurrentReceipt(t *testing.T) {
	for _, step := range []string{"grant", "demote", "remove", "grantMismatch", "removeMismatch"} {
		t.Run(step, func(t *testing.T) {
			a, b, actor, target := memoryActPods(t)
			subject, err := b.store.GetUser(t.Context(), actor.UserID)
			checkRecord(t, err)
			membership := identity.Membership{UserID: target.ID, TeamID: subject.DefaultTeamID, Role: identity.RoleMember, JoinedAt: b.now()}
			checkRecord(t, b.store.UpsertOrgMembership(t.Context(), identity.OrgMembership{UserID: target.ID, OrgID: subject.DefaultOrgID, Role: identity.OrgRoleMember, JoinedAt: b.now()}))
			checkRecord(t, b.store.UpsertMembership(t.Context(), membership))
			target, err = b.store.GetUser(t.Context(), target.ID)
			checkRecord(t, err)
			ctx, err := WithActID(WithTarget(WithAdmission(t.Context(), subject), target), "")
			checkRecord(t, err)
			change := GrantChange{MemberID: target.ID, OrgID: subject.DefaultOrgID, TeamID: membership.TeamID, Kind: "write_team_member", Role: string(identity.RoleAdmin)}
			if step == "demote" {
				change.Role = string(identity.RoleViewer)
				change.Demote = true
			}
			if step == "remove" || step == "removeMismatch" {
				change.Remove = true
				change.Kind = "remove_team_member"
				change.Role = ""
			}
			if change.Remove {
				change.OrgID = ""
			} else {
				change.BindingFields = []string{"PATCH", change.Role}
			}
			first := change
			mismatch := step == "grantMismatch" || step == "removeMismatch"
			if step == "grantMismatch" {
				first.BindingFields = []string{"PUT", change.Role}
			}
			if step == "removeMismatch" {
				first = GrantChange{MemberID: target.ID, OrgID: subject.DefaultOrgID, TeamID: membership.TeamID, Kind: "write_team_member", Role: string(identity.RoleAdmin), BindingFields: []string{"PATCH", string(identity.RoleAdmin)}}
			}
			write := func(tx context.Context) error {
				if first.Remove {
					return b.store.DeleteMembership(tx, target.ID, membership.TeamID)
				}
				next := membership
				next.Role = identity.Role(first.Role)
				return b.store.UpsertMembership(tx, next)
			}
			betweenAdmissionAndWrite(t, a, func() {
				replayed, err := b.GrantMutation(ctx, actor, first, write)
				checkRecord(t, err)
				if replayed {
					t.Fatal("first write replay")
				}
			})
			replayed, err := a.GrantMutation(ctx, actor, change, write)
			if mismatch {
				if replayed || !errors.Is(err, ErrIdempotencyKeyMismatch) {
					t.Fatalf("expected mismatch, replay=%v err=%v", replayed, err)
				}
			} else if err != nil || !replayed {
				t.Fatalf("expected receipt, replay=%v err=%v", replayed, err)
			}
			after, err := b.store.GetUser(ctx, target.ID)
			checkRecord(t, err)
			if after.Grants(change.OrgID, change.TeamID).Team != target.Grants(change.OrgID, change.TeamID).Team+1 {
				t.Fatal("expected one change")
			}
		})
	}
}
