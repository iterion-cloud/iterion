package bots

import (
	"os/exec"
	"strings"
	"testing"
)

// The commits of the one scenario a head pin exists for: the run reads, gates
// and vouches `pinAuditedHead`, and `pinPushedHead` lands on the branch after
// the run's last read and before the gesture it then sends arrives.
const (
	pinAuditedHead = "1f0a9c3b5d7e2048c6b1a4f8e9d0c3b5a7698012"
	pinPushedHead  = "b7c2d4e6f8091a3b5c7d9e0f1a2b3c4d5e6f7081"
)

// pinScenarioPR is the pull request at the audited head, in a merge state,
// with nothing standing on it yet.
func pinScenarioPR(status string) map[string]any {
	return map[string]any{
		"id": amNodeID, "headRefOid": pinAuditedHead, "baseRefName": "main",
		"autoMergeRequest": nil, "mergeQueueEntry": nil,
		"mergeable": "MERGEABLE", "mergeStateStatus": status,
	}
}

// pinRun drives arm_automerge on forge f with this run's shas at the audited
// head; the gate verdict this grant posted is green on the audited head.
func pinRun(t *testing.T, script string, f *amForge, arm amArm) map[string]any {
	t.Helper()
	return f.run(t, script, map[string]string{
		// The new-launch default: another actor's arming is respected.
		"{{vars.respect_human_arming}}": "True",
		"{{input.gate_sha}}":            quoted(pinAuditedHead),
		"{{input.audited_sha}}":         quoted(pinAuditedHead),
	}, arm)
}

// pinnedGestures asserts every merge gesture the node asked carries the full
// head it vouched (the audited one), and returns the endpoints asked.
func pinnedGestures(t *testing.T, f *amForge) []string {
	t.Helper()
	var asked []string
	for _, c := range f.g.Calls() {
		if !strings.HasPrefix(c.Endpoint, "merge-") {
			continue
		}
		asked = append(asked, c.Endpoint)
		if sha, _ := c.Body["sha"].(string); sha != pinAuditedHead {
			t.Errorf("%s was asked on %q, want the full vouched head %s", c.Endpoint, sha, pinAuditedHead)
		}
	}
	return asked
}

// TestDepUpdateGuardArmingPinIsEnforcedByTheForge asks what a head pin is
// for: a push landing between the run's last read and its gesture must not
// get the unaudited commit merged, enqueued or armed.
//
// The ARMING is no longer this node's: post_feedback's publish-review verdict
// asks it, and the server arms pinned to the audited head
// (pkg/forge/github/approvals.go ArmAutoMerge, expectedHeadOid) and refuses a
// verdict whose audited_sha is not the head (pkg/server/forge_verdict.go).
// What arm_automerge still decides is the gesture it asks of the run grant:
// every gesture carries the full head it vouched, and the gateway (which
// re-reads the head, and merges only under this grant's green verdict on
// that sha) and the forge (expectedHeadOid) refuse a moved one. Hence the
// question this suite answers, by consequence and not by spelling: which
// commit does the forge end up acting on?
//
// Mutations that redden it (bots/dep-update-guard/main.bot):
//
//   - gesture() sends `"sha": sha[:12]` instead of the full head -> the
//     control "the merge lands on it" (the server refuses an abbreviated
//     sha);
//   - merge_now swallows the gesture's refusal -> "node reports …, want
//     armed=false".
func TestDepUpdateGuardArmingPinIsEnforcedByTheForge(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	script := toolScript(t, "dep-update-guard/main.bot", "arm_automerge")

	// The controls: the pin costs nothing in the ordinary case. A witness
	// that cannot come out the other way is not a witness.
	t.Run("the audited head is still at the tip: the merge lands on it", func(t *testing.T) {
		f := newAMForge(t, pinScenarioPR("CLEAN"))
		res := pinRun(t, script, f, serverRefused("Pull request is in clean status"))
		if got := f.landed("mergePullRequest"); len(got) != 1 || got[0] != pinAuditedHead {
			t.Errorf("the forge merged %v, want the audited head %s once", got, pinAuditedHead)
		}
		if asked := pinnedGestures(t, f); strings.Join(asked, ",") != "merge-now" {
			t.Errorf("gestures asked = %v, want one merge-now", asked)
		}
		if res["armed"] != true {
			t.Errorf("node reports %v, want armed on a successful merge", res)
		}
	})
	t.Run("checks pending, the server armed on the publish: no gesture at all", func(t *testing.T) {
		f := newAMForge(t, pinScenarioPR("BLOCKED"))
		f.tip = pinPushedHead
		res := pinRun(t, script, f, amArm{true, "arming asked of the server, pinned to " + pinAuditedHead[:12]})
		if res["armed"] != true {
			t.Errorf("node reports %v, want armed", res)
		}
		if asked := pinnedGestures(t, f); len(asked) != 0 || f.names() != "" {
			t.Errorf("the node took gestures %v (forge mutations %q) on a pull request the server armed", asked, f.names())
		}
	})

	// A push lands after the bot's last read: the gesture it asks is pinned
	// to the audited head, the gateway re-reads the moved head and refuses,
	// and nothing lands on the pushed commit.
	for _, tc := range []struct {
		name, status, door, mutation string
		queue, optionalRed           bool
	}{
		{"CLEAN, a push lands before the merge", "CLEAN", "merge-now", "mergePullRequest", false, false},
		// The queue is the only door on a queue-protected base: a fallback
		// that enqueued the tip would land the unaudited commit through the
		// back door.
		{"queue-protected base, a push lands before the enqueue", "CLEAN", "merge-enqueue", "enqueuePullRequest", true, false},
		// UNSTABLE takes the direct-merge door with only non-required checks
		// red.
		{"UNSTABLE, a push lands before the merge", "UNSTABLE", "merge-now", "mergePullRequest", false, true},
	} {
		t.Run(tc.name+": nothing lands on the pushed commit", func(t *testing.T) {
			f := newAMForge(t, pinScenarioPR(tc.status))
			f.tip, f.queue = pinPushedHead, tc.queue
			if tc.optionalRed {
				// The required gate context passes; only a check the base
				// does not require is red.
				f.withRollup(pinAuditedHead,
					liveCheckRun(map[string]any{"__typename": "CheckRun", "name": "cloud-e2e", "status": "COMPLETED",
						"conclusion": "FAILURE", "isRequired": false}),
					map[string]any{"__typename": "StatusContext", "context": "vetty/deps", "state": "SUCCESS", "isRequired": true})
			}
			res := pinRun(t, script, f, serverRefused("Pull request is in "+strings.ToLower(tc.status)+" status"))
			if got := f.names(); got != "" {
				t.Errorf("the forge received %s on a head this run never audited (it audited %s)", got, pinAuditedHead)
			}
			if g := f.g.Gestures(); len(g) != 0 {
				t.Errorf("the gateway took gestures %v on the pushed head", g)
			}
			// Without the door being knocked on, an empty forge proves
			// nothing about a pin nobody sent.
			if asked := pinnedGestures(t, f); strings.Join(asked, ",") != tc.door {
				t.Errorf("gestures asked = %v, want %s alone", asked, tc.door)
			}
			if res["armed"] != false {
				t.Errorf("node reports %v, want armed=false: the server refused the only gesture it was sent", res)
			}
			// Fail-closed is half the property; the other half is that an
			// un-merged pull request is never a mystery.
			if reason, _ := res["reason"].(string); !strings.Contains(reason, "forge_merge_head_moved") {
				t.Errorf("reason %q does not carry the server's moved-head refusal", reason)
			}
		})
	}
}
