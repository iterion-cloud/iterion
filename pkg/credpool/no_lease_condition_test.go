package credpool

import (
	"context"
	"testing"
	"time"
)

// A legacy lease has no identity to match in a non-empty table, but an empty
// table identifies that no lease met a credential verdict at all.
func TestBlankFingerprintLeaseUsesEmptyConditionTableOnly(t *testing.T) {
	t.Parallel()
	for _, condition := range []Condition{ConditionAuthFailed, ConditionUsageWindow} {
		for _, tableKind := range []string{"empty", "other credential", "nil"} {
			t.Run(string(condition)+" "+tableKind, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				h := newHarness(t)
				pledge := h.donor(t, "alice", Limits{MaxUSDPerDay: 5})
				if _, err := h.broker.Acquire(ctx, h.request("run-1")); err != nil {
					t.Fatal(err)
				}
				lease, err := h.leases.GetOpenByRun(ctx, "run-1")
				if err != nil {
					t.Fatal(err)
				}
				lease.Fingerprint = ""
				if err := h.leases.Put(ctx, lease); err != nil {
					t.Fatal(err)
				}
				out := Outcome{
					Condition: condition, CooldownUntil: h.now.Add(time.Hour), CostUSD: 0.4,
					ByFingerprint: []FingerprintSpend{{Fingerprint: "other", CostUSD: 9}},
				}
				switch tableKind {
				case "empty":
					out.Conditions = []FingerprintCondition{}
				case "other credential":
					out.Conditions = []FingerprintCondition{{Fingerprint: "other", Condition: ConditionAuthFailed}}
				}
				if err := h.broker.Report(ctx, "run-1", out); err != nil {
					t.Fatal(err)
				}
				got, err := h.pledges.Get(ctx, pledge.ID)
				if err != nil {
					t.Fatal(err)
				}
				closed, err := h.leases.Get(ctx, lease.ID)
				if err != nil {
					t.Fatal(err)
				}
				wantOutcome := string(condition)
				if tableKind == "empty" {
					wantOutcome = "ok"
				}
				if closed.Outcome != wantOutcome {
					t.Fatalf("lease outcome = %q, want %q", closed.Outcome, wantOutcome)
				}
				wantAuth := 0
				wantCooldown := false
				if tableKind != "empty" {
					if condition == ConditionAuthFailed {
						wantAuth = 1
					} else {
						wantCooldown = true
					}
				}
				if got.ConsecutiveAuthFailures != wantAuth || (got.CooldownUntil != nil) != wantCooldown {
					t.Fatalf("donor auth streak = %d, cooldown = %v; want %d, cooldown %t", got.ConsecutiveAuthFailures, got.CooldownUntil, wantAuth, wantCooldown)
				}
				day, _, err := h.ledger.Usage(ctx, pledge.ID, lease.AcquiredAt)
				if err != nil {
					t.Fatal(err)
				}
				if day.CostUSD != 0.4 || closed.CostUSD != 0.4 {
					t.Fatalf("blank lease charges: ledger=%v, lease=%v; want coarse 0.4", day.CostUSD, closed.CostUSD)
				}
			})
		}
	}
}
