package acp

import (
	"fmt"
	"testing"
)

// Q08 (reducer side): a repeated cumulative usage_update replaces the
// snapshot rather than adding a new charge, and a fresh session starts
// without a cost, distinct from an explicit zero.
func TestQ08CumulativeCostReplayAndFreshSession(t *testing.T) {
	state := newSessionState("s")
	turn := func(id string, used int, costs []string) Candidate {
		t.Helper()
		sub := &Submission{beginSeq: state.seq, messageID: id}
		apply(t, state, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
		apply(t, state, fmt.Sprintf(`{"sessionUpdate":"user_message","messageId":%q,"content":[]}`, id))
		for _, cost := range costs {
			apply(t, state, fmt.Sprintf(`{"sessionUpdate":"usage_update","used":%d,"cost":%s}`, used, cost))
		}
		apply(t, state, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
		candidate, ok := state.candidate(sub)
		if !ok {
			t.Fatalf("turn %s did not complete", id)
		}
		return candidate
	}
	first := turn("u0", 100, []string{`{"amount":0.25,"currency":"USD"}`})
	if got := string(first.Usage["cost"]); got != `{"amount":0.25,"currency":"USD"}` {
		t.Fatalf("first cost = %s, want 0.25 USD", got)
	}
	second := turn("u1", 80, []string{
		`{"amount":0.25,"currency":"USD"}`,
		`{"amount":0.75,"currency":"USD"}`,
		`{"amount":0.75,"currency":"USD"}`,
	})
	if got := string(second.Usage["cost"]); got != `{"amount":0.75,"currency":"USD"}` {
		t.Fatalf("replayed cumulative cost = %s, want the 0.75 USD snapshot once", got)
	}
	if got := string(first.Usage["cost"]); got != `{"amount":0.25,"currency":"USD"}` {
		t.Fatalf("later turn changed the earlier candidate snapshot: %s", got)
	}

	fresh := newSessionState("fresh")
	sub := &Submission{beginSeq: fresh.seq, messageID: "f0"}
	apply(t, fresh, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	apply(t, fresh, `{"sessionUpdate":"user_message","messageId":"f0","content":[]}`)
	apply(t, fresh, `{"sessionUpdate":"usage_update","used":10}`)
	apply(t, fresh, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
	withoutCost, ok := fresh.candidate(sub)
	if !ok {
		t.Fatal("fresh session turn did not complete")
	}
	if _, present := withoutCost.Usage["cost"]; present {
		t.Fatalf("fresh session invented a cost: %v", withoutCost.Usage["cost"])
	}

	zero := newSessionState("zero")
	zsub := &Submission{beginSeq: zero.seq, messageID: "z0"}
	apply(t, zero, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	apply(t, zero, `{"sessionUpdate":"user_message","messageId":"z0","content":[]}`)
	apply(t, zero, `{"sessionUpdate":"usage_update","used":10,"cost":{"amount":0,"currency":"USD"}}`)
	apply(t, zero, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`)
	explicitZero, ok := zero.candidate(zsub)
	if !ok {
		t.Fatal("explicit-zero turn did not complete")
	}
	if got := string(explicitZero.Usage["cost"]); got != `{"amount":0,"currency":"USD"}` {
		t.Fatalf("explicit zero cost = %q, want a present zero distinct from absent", got)
	}
}
