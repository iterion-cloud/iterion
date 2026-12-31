package bots

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// offsetCase is one rollup read the way GitHub pages it (#3829): the
// cursor is an offset ("o<n>"), a page is 100 contexts, cut from the list as
// it stands at THAT request. The case names the successive states of the
// list, request k being served from States[min(k, len-1)], so a list
// re-sorted between two page requests is reproduced exactly. totalCount is
// the state's length unless Total is set.
type offsetCase struct {
	States [][]map[string]any
	Total  int
}

// serve is the case as a stub GitHub rollup read.
func (c offsetCase) serve() rollupServe {
	return func(t *testing.T, request int, after any) map[string]any {
		state := c.States[min(request, len(c.States)-1)]
		offset := 0
		if after != nil {
			cur, _ := after.(string)
			n, err := strconv.Atoi(strings.TrimPrefix(cur, "o"))
			if !strings.HasPrefix(cur, "o") || err != nil || n < 0 {
				t.Errorf("the rollup read sent the cursor %v, which the stub never handed out", after)
				return map[string]any{"errors": []any{map[string]any{"message": "unknown cursor"}}}
			}
			offset = n
		}
		more := offset+100 < len(state)
		total := c.Total
		if total == 0 {
			total = len(state)
		}
		return rollupEnvelope(rollupOid, total, more, fmt.Sprintf("o%d", offset+100), state[min(offset, len(state)):min(offset+100, len(state))])
	}
}

// rollupOffsetVerdicts reads each case through the run-grant gateway — the
// server's provider paging it, then node's check_rollup judging the answer
// — and returns each verdict and the requests GitHub received for it.
func rollupOffsetVerdicts(t *testing.T, node string, cases []offsetCase) []rollupResult {
	t.Helper()
	serves := make([]rollupServe, len(cases))
	for i, c := range cases {
		serves[i] = c.serve()
	}
	got, _ := rollupGrantVerdicts(t, node, serves)
	return got
}

// snapshotRollup is a rollup of n contexts: green optional checks, each its
// own run, `revi/review` as a passing required StatusContext at index
// status, and `test` — required and FAILING — at index failing.
func snapshotRollup(n, status, failing int) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		switch i {
		case status:
			out = append(out, map[string]any{"__typename": "StatusContext", "context": "revi/review", "state": "SUCCESS", "isRequired": true})
		case failing:
			out = append(out, checkRunAt(map[string]any{"name": "test", "status": "COMPLETED", "conclusion": "FAILURE", "isRequired": true},
				at{actionsApp, "2026-11-26T18:47:02Z", 124125697108, "2026-11-26T18:47:05Z", 140112069999}))
		default:
			out = append(out, greenCheck(i))
		}
	}
	return out
}

func greenCheck(i int) map[string]any {
	return checkRunAt(map[string]any{"name": fmt.Sprintf("check-%03d", i), "status": "COMPLETED", "conclusion": "SUCCESS", "isRequired": false},
		at{actionsApp, "2026-11-26T18:47:02Z", 124125697108, "2026-11-26T18:47:05Z", 140112060000 + int64(i)})
}

func without(nodes []map[string]any, i int) []map[string]any {
	return slices.Delete(slices.Clone(nodes), i, i+1)
}

func inserted(nodes []map[string]any, i int, n map[string]any) []map[string]any {
	return slices.Insert(slices.Clone(nodes), i, n)
}

// TestDepUpdateGuardRollupPagedReadIsASnapshot: GitHub pages the rollup by
// offset into a list it re-sorts on every request, so between two page
// requests a context can slide across the boundary and be skipped — here the
// failing required `test`. The pages are walked by the server's provider
// (pkg/forge/github PullCheckRollup, through the gate-history endpoint) and
// judged by the bot's block. Each case below skips it in a way only one of
// the rules catches, so each rule is seen to matter on its own:
//
//   - a context removed and another added between the pages: the count holds
//     and nothing repeats, only a second pass differs (mutation, run_reads.go
//     PullCheckRollup: read once);
//   - a list that oscillates, so the second pass reproduces the skew, while
//     `revi/review` sits on both pages (mutation, main.bot's block: let a
//     StatusContext repeat);
//   - a context removed while the list oscillates: the pages state different
//     totals (mutation, run_reads.go readCheckRollup: drop the per-page
//     totalCount check);
//   - a last page shorter than the stated total (mutation, run_reads.go
//     readCheckRollup: drop the length check — the bot's own count check is
//     TestDepUpdateGuardRollupReadsTheServersAnswer's).
//
// The controls read a stable two-page rollup whole, and a one-page rollup
// with a single request, never re-read.
func TestDepUpdateGuardRollupPagedReadIsASnapshot(t *testing.T) {
	const failing = `[["test"], [], ["revi/review"]]`
	a := snapshotRollup(120, 99, 100) // revi/review last on page 1, test first on page 2
	// A context leaves page 1 and one arrives on page 2: test slides onto
	// page 1 after it was read, and nothing repeats.
	moved := inserted(without(a, 10), 110, greenCheck(500))
	// test re-sorted onto page 1, which pushes revi/review onto page 2.
	resorted := inserted(without(a, 100), 50, a[100])
	cases := []struct {
		name     string
		read     offsetCase
		want     string
		requests int
	}{
		{"a stable two-page rollup is read whole, twice", offsetCase{States: [][]map[string]any{a}}, failing, 4},
		{"a one-page rollup is read once", offsetCase{States: [][]map[string]any{snapshotRollup(50, 0, 1)}}, failing, 1},
		{"a context removed and one added between the pages", offsetCase{States: [][]map[string]any{a, moved}}, "null", 4},
		{"an oscillating re-sort that repeats a status", offsetCase{States: [][]map[string]any{a, resorted, a, resorted}}, "null", 4},
		{"a context removed while the list oscillates", offsetCase{States: [][]map[string]any{a, without(a, 0), a, without(a, 0)}}, "null", 2},
		{"a last page shorter than the stated total", offsetCase{States: [][]map[string]any{a}, Total: 121}, "null", 2},
	}
	reads := make([]offsetCase, len(cases))
	for i, c := range cases {
		reads[i] = c.read
	}
	for _, node := range rollupNodes {
		got := rollupOffsetVerdicts(t, node, reads)
		for i, c := range cases {
			if got[i].Verdict != c.want || got[i].Requests != c.requests {
				t.Errorf("%s: %s reads %s in %d request(s), want %s in %d", node, c.name, got[i].Verdict, got[i].Requests, c.want, c.requests)
			}
		}
	}
}
