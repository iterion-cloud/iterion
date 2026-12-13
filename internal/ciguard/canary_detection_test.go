package ciguard

import (
	"bytes"
	"regexp"
	"sort"
	"strconv"
	"testing"
)

// How late the runner canary can page, held to the ceiling its files claim.
//
// Why this is worth a guard (#2377): a required job sat 70 minutes `queued`
// on `arc-runners` with no runner while its siblings ran. The pool had
// capacity; the Actions service was holding the job on a phantom runner, and
// every pull request waiting on that check waited with it. The canary is what
// tells an operator in time to set `CI_SELF_HOSTED` to `off`, and the time it
// takes is arithmetic over three committed numbers that two files restate in
// prose. Prose does not type-check: the guard below recomputes the sum.
const (
	mergePolicyPath = "../../docs/merge-policy.md"
	workflowDir     = "../../.github/workflows"
)

var (
	// The three numbers that decide how late the canary can page.
	canaryStallLine     = regexp.MustCompile(`(?m)^STALL_SECONDS=([0-9]+)\s*$`)
	canaryCronLine      = regexp.MustCompile(`(?m)^\s*- cron: "([0-9,]+) \* \* \* \*"\s*$`)
	canaryHeadStartLine = regexp.MustCompile(`(?m)^\s*sleep ([0-9]+)\s*$`)
	canaryClaimedCeil   = regexp.MustCompile(`Worst-case detection is therefore ~([0-9]+)-([0-9]+)\s*\n?#?\s*minutes`)
	// `**30 + 25 + 5 = 60 minutes**`, the arithmetic docs/merge-policy.md
	// spells out for a reader who will never run this test.
	policyArithmetic = regexp.MustCompile(`\*\*([0-9]+) \+ ([0-9]+) \+ ([0-9]+) = ([0-9]+) minutes\*\*`)
)

func canaryStallThresholdSeconds(t *testing.T) int {
	t.Helper()
	m := canaryStallLine.FindSubmatch(mustRead(t, canaryVerdictScript))
	if m == nil {
		t.Fatalf("%s has no `STALL_SECONDS=<n>` line — the threshold moved; keep this guard in step", canaryVerdictScript)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil || n <= 0 {
		t.Fatalf("%s declares STALL_SECONDS=%q", canaryVerdictScript, m[1])
	}
	return n
}

// TestTheCanarysWorstCaseDetectionIsTheOneItClaims recomputes, from the three
// committed numbers that decide it, how late the canary can page — and holds
// both prose ceilings to that sum.
//
// The numbers: the longest gap between two probes (its cron), the stall
// threshold (the verdict script), and the head start the watchdog gives the
// period it judges (its `sleep`). Dispatch can therefore stop being
// trustworthy that many minutes before anyone is paged. Both
// .github/workflows/arc-canary.yml and docs/merge-policy.md state that sum to
// a reader; neither can be re-derived by one, so moving a cron mark without
// moving the prose leaves two files claiming a detection time the schedule no
// longer gives — and #2377 turns on exactly this arithmetic.
//
// Mutations seen red, each on its own assertion: the cron reduced to `"7 * * *
// *"` (hourly: the claimed ceiling no longer matches); the `sleep 300` head
// start deleted; the claimed `~60-65 minutes` rewritten to `~55-60 minutes`.
func TestTheCanarysWorstCaseDetectionIsTheOneItClaims(t *testing.T) {
	canary := mustRead(t, canaryWorkflowPath)
	gap := longestGapBetweenProbes(t, canary)
	stall := canaryStallThresholdSeconds(t)
	if stall%60 != 0 {
		t.Fatalf("STALL_SECONDS=%d is not a whole number of minutes — the ceilings below are written in minutes", stall)
	}
	head := canaryHeadStartLine.FindSubmatch(canary)
	if head == nil {
		t.Fatalf("%s has no `sleep <n>` in the watchdog — the head start it gives the period it judges is part of the detection ceiling; keep this guard in step", canaryWorkflowPath)
	}
	headSeconds, err := strconv.Atoi(string(head[1]))
	if err != nil || headSeconds%60 != 0 {
		t.Fatalf("%s: the watchdog sleeps %q seconds, not a whole number of minutes", canaryWorkflowPath, head[1])
	}
	ceiling := gap + stall/60 + headSeconds/60

	claimed := canaryClaimedCeil.FindSubmatch(canary)
	if claimed == nil {
		t.Fatalf("%s no longer states `Worst-case detection is therefore ~<low>-<high> minutes` — that sentence is the claim this guard checks", canaryWorkflowPath)
	}
	low, high := atoi(t, claimed[1]), atoi(t, claimed[2])
	if low != ceiling {
		t.Errorf("%s claims worst-case detection ~%d-%d minutes, and its own numbers give %d (%d min between probes + %d min threshold + %d min of watchdog head start): move the sentence with the schedule", canaryWorkflowPath, low, high, ceiling, gap, stall/60, headSeconds/60)
	}
	if high < low {
		t.Errorf("%s claims a range ~%d-%d minutes, which is empty — the upper bound covers the watchdog's own dispatch latency and cannot be below the arithmetic", canaryWorkflowPath, low, high)
	}

	policy := mustRead(t, mergePolicyPath)
	spelled := policyArithmetic.FindSubmatch(policy)
	if spelled == nil {
		t.Fatalf("%s no longer spells the detection arithmetic as `**<gap> + <threshold> + <head start> = <sum> minutes**` — that is where a reader of the merge policy learns how late the page can be", mergePolicyPath)
	}
	for i, want := range []int{gap, stall / 60, headSeconds / 60, ceiling} {
		if got := atoi(t, spelled[i+1]); got != want {
			t.Errorf("%s spells `%s`, term %d is %d and the committed files give %d", mergePolicyPath, spelled[0], i+1, got, want)
		}
	}
	t.Logf("worst-case detection %d min (gap %d + threshold %d + head start %d)", ceiling, gap, stall/60, headSeconds/60)
}

// longestGapBetweenProbes reads the canary's cron minute marks and returns the
// longest wait between two probes, in minutes — the gap that decides how long
// a stall can hide before a probe meets it.
func longestGapBetweenProbes(t *testing.T, canary []byte) int {
	t.Helper()
	// Exactly one schedule: a second `- cron:` line would add probes this
	// arithmetic never sees, and reading the first alone would overstate the
	// gap — a ceiling computed from half the schedule is not a ceiling.
	all := canaryCronLine.FindAllSubmatch(canary, -1)
	if len(all) != 1 {
		t.Fatalf("%s carries %d hourly `- cron: \"<minutes> * * * *\"` schedule(s), this guard reads exactly one — keep it in step with the file", canaryWorkflowPath, len(all))
	}
	m := all[0]
	var marks []int
	for _, field := range bytes.Split(m[1], []byte(",")) {
		marks = append(marks, atoi(t, field))
	}
	// The gap below walks the marks in order; cron does not require them to be
	// written that way.
	sort.Ints(marks)
	worst := 0
	for i, mark := range marks {
		next := 60 + marks[0]
		if i+1 < len(marks) {
			next = marks[i+1]
		}
		if gap := next - mark; gap > worst {
			worst = gap
		}
	}
	if worst <= 0 {
		t.Fatalf("%s: cron %q gives a non-positive probe interval", canaryWorkflowPath, m[1])
	}
	return worst
}

func atoi(t *testing.T, raw []byte) int {
	t.Helper()
	n, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	if err != nil {
		t.Fatalf("%q is not a number: %v", raw, err)
	}
	return n
}
