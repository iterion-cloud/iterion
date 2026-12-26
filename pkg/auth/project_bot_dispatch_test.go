package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func TestProjectBotDispatch(t *testing.T)      { projectBotDispatchContract(t, memoryActPods) }
func TestMongoProjectBotDispatch(t *testing.T) { projectBotDispatchContract(t, mongoActPods) }

func projectBotDispatchContract(t *testing.T, pods atomicPods) {
	for _, scenario := range []string{"beforeSend", "changed", "closed", "uncertain"} {
		t.Run(scenario, func(t *testing.T) {
			a, b, actor, _ := pods(t)
			proofClock(t, a, b)
			ctx, err := WithActID(t.Context(), "")
			checkRecord(t, err)
			plan := func(grant string) Starter {
				start, err := a.PlanAction(ctx, actor, mfa.Action{Operation: ProjectBotAvatar.Operation(), Target: "integration", Scope: mfa.ScopeForTeam("", actor.TeamID), Grant: grant, Category: mfa.Credentials})
				checkRecord(t, err)
				return start
			}
			start := plan(mfa.Manage)
			sends, books := 0, 0
			audit := func(phase DispatchPhase) {
				if phase == DispatchAttempted && scenario == "beforeSend" {
					signOutEverywhere(t, b, actor)
				}
			}
			input := []string{"repository", "bot"}
			var work DispatchWork
			work.Check = func(context.Context) error { return nil }
			work.Book = func(context.Context) error { books++; return nil }
			work.Send = func(context.Context) DispatchPhase {
				sends++
				if sends != 1 {
					t.Fatal("duplicate send")
				}
				phase, again, err := b.DispatchEffect(ctx, start, ProjectBotAvatar, "3", input, work, audit)
				if err != nil || !again || phase != DispatchAttempted {
					t.Fatal("concurrent caller lost attempt")
				}
				return DispatchUncertain
			}
			if scenario == "closed" {
				other := plan(mfa.View)
				if _, _, err := a.DispatchEffect(ctx, other, ProjectBotAvatar, "3", input, work, audit); !errors.Is(err, ErrNotDerivable) || sends != 0 {
					t.Fatal("bot avatar consumed a read grant")
				}
				return
			}
			phase, again, err := a.DispatchEffect(ctx, start, ProjectBotAvatar, "3", input, work, audit)
			if scenario == "beforeSend" {
				if err == nil || sends != 0 || books != 0 {
					t.Fatal("avatar sent after revocation")
				}
				return
			}
			if phase != DispatchUncertain || again || err != nil || sends != 1 || books != 1 {
				t.Fatal("uncertain send not held")
			}
			if scenario == "changed" {
				input[1] = "replacement"
				if _, _, err := b.DispatchEffect(ctx, start, ProjectBotAvatar, "3", input, work, audit); !errors.Is(err, ErrIdempotencyKeyMismatch) {
					t.Fatal("replaced bot accepted")
				}
				return
			}
			phase, again, err = b.DispatchEffect(ctx, start, ProjectBotAvatar, "3", input, work, audit)
			if err != nil || !again || phase != DispatchUncertain || sends != 1 || books != 1 {
				t.Fatal("retried uncertain send")
			}
		})
	}
}
