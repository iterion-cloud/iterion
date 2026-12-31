package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

type dispatchAcknowledgement struct {
	credentialtx.Runner
	at    int
	calls int
}

func (r *dispatchAcknowledgement) Run(ctx context.Context, write func(context.Context) error) error {
	r.calls++
	err := r.Runner.Run(ctx, write)
	if err == nil && r.calls == r.at {
		return ErrCredentialNotDurable
	}
	return err
}

func TestDispatchCommitBoundary(t *testing.T) {
	for _, at := range []int{1, 2, 3} {
		t.Run([]string{"", "authorization", "attempt", "completion"}[at], func(t *testing.T) {
			a, b, actor, _ := adminActServices(t)
			acts := a.records.acts
			acts.runner = &dispatchAcknowledgement{Runner: acts.runner, at: at}
			ctx, err := WithActID(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			op := WebhookDispatch("delivery", 2)
			calls := 0
			work := DispatchWork{
				Check: func(tx context.Context) error {
					if !credentialtx.InTransaction(tx) {
						t.Fatal("check outside transaction")
					}
					return nil
				},
				Send: func(call context.Context) DispatchPhase {
					if credentialtx.InTransaction(call) {
						t.Fatal("dispatch inside transaction")
					}
					calls++
					return DispatchComplete
				},
			}
			audit := func(DispatchPhase) {}
			if _, _, err = a.DispatchPlatform(ctx, actor, op, work, audit); !errors.Is(err, ErrCredentialNotDurable) {
				t.Fatalf("expected lost acknowledgement, got %v", err)
			}
			phase, replay, err := b.DispatchPlatform(ctx, actor, op, work, audit)
			want := []DispatchPhase{"", DispatchAuthorized, DispatchAttempted, DispatchComplete}[at]
			if err != nil || !replay || phase != want || at < 3 && calls != 0 || at == 3 && calls != 1 {
				t.Fatalf("ack %d: phase %s replay %t, calls %d, err %v", at, phase, replay, calls, err)
			}
		})
	}
}

func TestDispatchStandingAndExclusion(t *testing.T) {
	for _, scenario := range []string{"before", "reserved", "attempted", "after", "swap", "race", "unknown", "cleanup", "complete"} {
		t.Run(scenario, func(t *testing.T) {
			a, b, actor, _ := adminActServices(t)
			ctx, err := WithActID(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			other, err := WithActID(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			demote := func() {
				u, err := b.store.GetUser(ctx, actor.UserID)
				if err != nil {
					t.Fatal(err)
				}
				u.Provenance.SetPlatformRole(false, time.Now())
				value := false
				if _, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &value, Provenance: u.Provenance}); err != nil {
					t.Fatal(err)
				}
			}
			op := DLQDispatch("p", 1, true, time.Now())
			var phases []DispatchPhase
			audit := func(phase DispatchPhase) {
				phases = append(phases, phase)
				if scenario == "reserved" && phase == DispatchAuthorized || scenario == "attempted" && phase == DispatchAttempted {
					demote()
				}
			}
			if scenario == "before" {
				demote()
			}
			swapped := errors.New("target changed")
			checks, calls, books := 0, 0, 0
			work := DispatchWork{Check: func(context.Context) error {
				checks++
				if checks == 2 && scenario == "swap" {
					return swapped
				}
				return nil
			}, Book: func(ctx context.Context) error {
				if !credentialtx.InTransaction(ctx) {
					t.Fatal("book outside transaction")
				}
				books++
				return nil
			}}
			work.Send = func(context.Context) DispatchPhase {
				calls++
				if calls > 1 {
					t.Fatal("effect repeated")
				}
				switch scenario {
				case "race":
					for _, retry := range []context.Context{ctx, other} {
						p, replay, err := b.DispatchPlatform(retry, actor, op, work, audit)
						if retry == ctx && (err != nil || p != DispatchAttempted || !replay) || retry == other && !errors.Is(err, ErrDispatchHeld) {
							t.Fatalf("concurrent dispatch %s replay %t err %v", p, replay, err)
						}
					}
				case "after":
					demote()
				case "unknown":
					return DispatchUncertain
				case "cleanup":
					return DispatchCleanup
				}
				return DispatchComplete
			}
			phase, _, err := a.DispatchPlatform(ctx, actor, op, work, audit)
			switch scenario {
			case "before", "reserved", "attempted", "swap":
				if calls != 0 || err == nil || scenario == "swap" && !errors.Is(err, swapped) || scenario != "before" && !slices.Contains(phases, DispatchCancelled) {
					t.Fatalf("refusal: %v, %d sends, audit %v", err, calls, phases)
				}
				return
			case "after":
				if err == nil || phase != "" || books != 1 || calls != 1 || !slices.Contains(phases, DispatchComplete) {
					t.Fatalf("revoked caller: phase %s, err %v, books %d sends %d", phase, err, books, calls)
				}
				return
			}

			if err != nil || calls != 1 || !slices.Equal(phases, []DispatchPhase{DispatchAuthorized, DispatchAttempted, phase}) {
				t.Fatalf("dispatch %v %v", phases, err)
			}
			p, replay, err := b.DispatchPlatform(ctx, actor, op, work, audit)
			if err != nil || !replay || p != phase || calls != 1 {
				t.Fatalf("replay phase %s, err %v, sends %d", p, err, calls)
			}
			if _, err = b.DispatchStatus(ctx, actor, DLQDispatch("p", 2, true, time.Now())); !errors.Is(err, ErrIdempotencyKeyMismatch) {
				t.Fatal("request id reused across targets")
			}
			if scenario == "unknown" || scenario == "cleanup" {
				if _, _, err = b.DispatchPlatform(other, actor, op, work, audit); !errors.Is(err, ErrDispatchHeld) {
					t.Fatal("uncertain target released")
				}
			}
		})
	}
}
