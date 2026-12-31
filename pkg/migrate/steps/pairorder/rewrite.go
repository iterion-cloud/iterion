package pairorder

import (
	"fmt"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/llmroute"
)

// rule is one pair the step rewrites: the codex spelling of a slot and the
// claw pair that spends the same slot.
type rule struct {
	from, to string
}

// rules are the rewrites, in the order a report states them. Each keeps
// its credential slot: only the harness half changes.
var rules = []rule{
	{from: llmroute.Pair(llmroute.HarnessCodex, llmroute.CredChatGPTForfait), to: llmroute.Pair(llmroute.HarnessClaw, llmroute.CredChatGPTForfait)},
	{from: llmroute.Pair(llmroute.HarnessCodex, "openai_key"), to: llmroute.Pair(llmroute.HarnessClaw, "openai_key")},
}

// gatewayPair is the gateway slot's pair, the one harness that spends a
// gateway key (llmroute.DefaultPairOrder closes on it).
var gatewayPair = llmroute.Pair(llmroute.HarnessClaw, llmroute.ProviderOpenAICompatible+"_key")

// ruleText names the rewrites, for a report and a fingerprint.
func ruleText() string {
	parts := make([]string, len(rules))
	for i, r := range rules {
		parts[i] = r.from + " → " + r.to
	}
	return strings.Join(parts, ", ")
}

// rewrite returns the pair order the step writes for order and whether it
// differs: each codex pair of a rule becomes its claw pair, then every pair
// after its first position is dropped, so a claw pair the list already
// named keeps the earlier of its two places. A list that names no codex
// pair of a rule is returned as it is, whatever else it holds: the step
// rewrites codex pairs, and the deduplication is part of that rewrite.
func rewrite(order []string) ([]string, bool) {
	if !slices.ContainsFunc(order, func(p string) bool { return ruleFor(p) != nil }) {
		return order, false
	}
	out := make([]string, 0, len(order))
	seen := make(map[string]bool, len(order))
	for _, p := range order {
		if r := ruleFor(p); r != nil {
			p = r.to
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, true
}

// ruleFor is the rule that rewrites pair p, nil when none does.
func ruleFor(p string) *rule {
	for i := range rules {
		if rules[i].from == p {
			return &rules[i]
		}
	}
	return nil
}

// slots is the set of credential slots order names; an entry that is not
// harness+credential is kept whole, so it stays in the set as written.
func slots(order []string) map[string]bool {
	out := make(map[string]bool, len(order))
	for _, p := range order {
		if _, c, err := llmroute.ParsePair(p); err == nil {
			out[c] = true
			continue
		}
		out[p] = true
	}
	return out
}

// checkSlots refuses a rewrite whose set of credential slots is not the
// one it rewrote: a rule changes the harness half alone, and the
// deduplication drops a pair whose slot another position still names.
func checkSlots(before, after []string) error {
	b, a := slots(before), slots(after)
	if len(b) == len(a) {
		same := true
		for s := range b {
			if !a[s] {
				same = false
				break
			}
		}
		if same {
			return nil
		}
	}
	return fmt.Errorf("pairorder: the rewrite of %v gives %v, whose credential slots differ: nothing of it is written", before, after)
}

// codexLeft are the pairs of order that name the codex harness and that no
// rule rewrites: they are reported and left as they are.
func codexLeft(order []string) []string {
	var out []string
	for _, p := range order {
		if h, _, err := llmroute.ParsePair(p); err == nil && h == llmroute.HarnessCodex && ruleFor(p) == nil {
			out = append(out, p)
		}
	}
	return out
}

// rewritten are the pairs of order a rule rewrites.
func rewritten(order []string) []string {
	var out []string
	for _, p := range order {
		if ruleFor(p) != nil {
			out = append(out, p)
		}
	}
	return out
}
