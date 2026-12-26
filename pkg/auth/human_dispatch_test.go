package auth

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func TestHumanDispatch(t *testing.T)      { humanDispatchContract(t, memoryActPods) }
func TestMongoHumanDispatch(t *testing.T) { humanDispatchContract(t, mongoActPods) }

func humanDispatchContract(t *testing.T, pods atomicPods) {
	for _, scenario := range []string{"before", "reserved", "attempted", "replaced", "after", "expiry", "unknown", "race", "complete", "lostAuthorization", "lostAttempt", "lostCompletion", "closed"} {
		t.Run(scenario, func(t *testing.T) {
			a, b, actor, _ := pods(t)
			ctx, err := WithActID(t.Context(), "")
			checkRecord(t, err)
			kind := ResumeRun
			now := proofClock(t, a, b)
			action := mfa.Action{Operation: kind.Operation(), Target: "run", Scope: mfa.ScopeForTeam("", actor.TeamID), Grant: mfa.RequirePlatform, Category: mfa.Platform}
			start, err := a.PlanAction(ctx, actor, action)
			checkRecord(t, err)
			if start.Action.Authority != "platform" || start.Action.Destination.TeamID != actor.TeamID {
				t.Fatal("lost destination")
			}
			revoke := func() { signOutEverywhere(t, b, actor) }
			if scenario == "before" {
				revoke()
			}
			var phases []DispatchPhase
			var sent, booked atomic.Int32
			targetMoved := false
			changed := errors.New("resource version changed")
			audit := func(phase DispatchPhase) {
				phases = append(phases, phase)
				if scenario == "reserved" && phase == DispatchAuthorized || scenario == "attempted" && phase == DispatchAttempted {
					revoke()
				}
				if phase == DispatchAttempted && scenario == "replaced" {
					targetMoved = true
				}
				if phase == DispatchAuthorized && scenario == "expiry" {
					*now = actor.ExpiresAt
				}
			}
			if n := map[string]int{"lostAuthorization": 1, "lostAttempt": 2, "lostCompletion": 3}[scenario]; n > 0 {
				acts := a.records.acts
				acts.runner = &dispatchAcknowledgement{Runner: acts.runner, at: n}
			}
			inputs := []string{"origin"}
			work := DispatchWork{
				Check: func(tx context.Context) error {
					if !credentialtx.InTransaction(tx) {
						t.Fatal("unchecked snapshot")
					}
					if targetMoved {
						return changed
					}
					return nil
				},
				Book: func(tx context.Context) error {
					if !credentialtx.InTransaction(tx) {
						t.Fatal("completion outside transaction")
					}
					booked.Add(1)
					return nil
				},
			}
			work.Send = func(call context.Context) DispatchPhase {
				if credentialtx.InTransaction(call) || sent.Add(1) != 1 {
					t.Fatal("not a single external send")
				}
				switch scenario {
				case "after":
					revoke()
				case "unknown":
					return DispatchUncertain
				case "race":
					phase, replay, err := b.DispatchEffect(ctx, start, kind, "1", inputs, work, audit)
					if err != nil || !replay || phase != DispatchAttempted {
						t.Fatal("concurrent caller won")
					}
				}
				return DispatchComplete
			}
			if scenario == "closed" {
				for _, other := range []Effect{"", "other", ConnectAvatar, ApplyAvatar} {
					if _, _, err := a.DispatchEffect(ctx, start, other, "1", inputs, work, audit); !errors.Is(err, ErrNotDerivable) || sent.Load() != 0 {
						t.Fatal("another effect accepted")
					}
				}
				return
			}
			phase, replay, err := a.DispatchEffect(ctx, start, kind, "1", inputs, work, audit)
			switch scenario {
			case "before", "reserved", "attempted", "replaced", "expiry":
				if err == nil || sent.Load() != 0 || booked.Load() != 0 || scenario != "before" && !slices.Contains(phases, DispatchCancelled) {
					t.Fatalf("unsent effect escaped refusal, sent=%d", sent.Load())
				}
				if scenario == "replaced" && !errors.Is(err, changed) {
					t.Fatal("missing final target check")
				}
				return
			case "after":
				if err == nil || phase != "" || sent.Load() != 1 || booked.Load() != 1 || !slices.Contains(phases, DispatchComplete) {
					t.Fatal("revocation leaked result or abandoned bookkeeping")
				}
				return
			case "lostAuthorization", "lostAttempt", "lostCompletion":
				if !errors.Is(err, ErrCredentialNotDurable) {
					t.Fatal("accepted uncertain acknowledgement")
				}
				phase = map[string]DispatchPhase{"lostAuthorization": DispatchAuthorized, "lostAttempt": DispatchAttempted, "lostCompletion": DispatchComplete}[scenario]
				if (scenario == "lostCompletion") != (sent.Load() == 1) {
					t.Fatal("wrong send boundary")
				}
			default:
				want := DispatchComplete
				if scenario == "unknown" {
					want = DispatchUncertain
				}
				if err != nil || phase != want || replay || sent.Load() != 1 || booked.Load() != 1 || !slices.Equal(phases, []DispatchPhase{DispatchAuthorized, DispatchAttempted, want}) {
					t.Fatal("effect or receipt failed")
				}
			}
			got, again, err := b.DispatchEffect(ctx, start, kind, "1", inputs, work, audit)
			if err != nil || !again || got != phase {
				t.Fatal("second process missed the committed phase")
			}
			// A target revision the effect itself advanced (the applied
			// avatar stamps the connection) is not another intent: the
			// receipt is validated against the version recorded at admission.
			if got, again, err = b.DispatchEffect(ctx, start, kind, "2", inputs, work, audit); err != nil || !again || got != phase {
				t.Fatal("a moved target revision refused its own receipt")
			}
			if _, _, err = b.DispatchEffect(ctx, start, kind, "1", []string{"replacement"}, work, audit); !errors.Is(err, ErrIdempotencyKeyMismatch) {
				t.Fatal("id reused for another intent")
			}
		})
	}
}
