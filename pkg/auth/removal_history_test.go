package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

type changedRemovalHistory struct{ actHistory }

func (h changedRemovalHistory) lookup(ctx context.Context, id string, majority bool) (actRecord, bool, error) {
	row, found, err := h.actHistory.lookup(ctx, id, majority)
	if found && row.Removal != nil {
		clone := *row.Removal
		clone.PoolID = "other"
		row.Removal = &clone
	}
	return row, found, err
}

func TestRemovalHistory(t *testing.T) {
	for _, spec := range []struct {
		name string
		pods atomicPods
	}{{"memory", memoryActPods}, {"mongo", mongoActPods}} {
		t.Run(spec.name, func(t *testing.T) {
			a, b, actor, _ := spec.pods(t)
			ctx, err := WithActID(t.Context(), "")
			checkRecord(t, err)
			intent := mfa.Action{Operation: "withdraw-pledge", Target: "pledge", Category: mfa.Credentials, Scope: mfa.AccountScope()}
			starter, err := a.PlanAction(ctx, actor, intent)
			checkRecord(t, err)
			calls := 0
			write := func(Write) error { calls++; return nil }
			original := []string{"pool", "address"}
			done, err := a.WriteStarter(ctx, starter, original, write)
			if done || err != nil || calls != 1 {
				t.Fatal("origin receipt")
			}
			plan := func(ctx context.Context, kind string, scope RemovalScope) (Starter, []string, error) {
				action := intent
				action.Target = scope.PledgeID
				action.Scope = scope.Destination
				curr, err := b.PlanAction(ctx, actor, action)
				return curr, []string{scope.PoolID, "address"}, err
			}
			// A mismatched operation must stop before resolving its destination.
			called := false
			wrong := func(context.Context, string, RemovalScope) (Starter, []string, error) {
				called = true
				return Starter{}, nil, ErrNotDerivable
			}
			if done, err := b.ReplayRemoval(ctx, actor, []string{"platform-pool-delete"}, wrong); done || !errors.Is(err, ErrIdempotencyKeyMismatch) || called {
				t.Fatal("foreign operation reached destination resolution")
			}
			// An unrelated write never retains a routing hint.
			other := starter
			other.Action.Operation = "new-operation"
			if other.binding(original, nil).removal != nil {
				t.Fatal("unexpected removal locator")
			}
			history := b.records.acts.history
			for _, test := range []struct {
				name     string
				source   actHistory
				expected error
			}{
				{"confirmed", history, nil},
				{"local", &testHistory{actHistory: history, localOnly: true}, ErrCredentialNotDurable},
				{"error", &testHistory{actHistory: history, failRead: true}, ErrCredentialNotDurable},
				{"changed", changedRemovalHistory{history}, ErrIdempotencyKeyMismatch},
			} {
				t.Run(test.name, func(t *testing.T) {
					b.records.acts.history = test.source
					defer func() { b.records.acts.history = history }()
					done, err := b.ReplayRemoval(ctx, actor, []string{intent.Operation}, plan)
					if done != (test.expected == nil) || !errors.Is(err, test.expected) {
						t.Fatal("unexpected removal receipt")
					}
				})
			}
			if done, err = b.WriteStarter(ctx, starter, original, write); !done || err != nil || calls != 1 {
				t.Fatal("repeated write")
			}
		})
	}
}
