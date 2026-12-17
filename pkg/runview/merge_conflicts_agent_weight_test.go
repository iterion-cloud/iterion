package runview

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// The agent's resolution of conflicted files of 2 MiB each, every byte one
// the JSON of the model request escapes to six (a control byte, which every
// JSON encoder writes \u00XX), under a 2 MiB prompt bound, allocates less
// than the weight its route admits it for (MergeConflictsAgentWeight) —
// what it allocates, freed or not (MemStats.TotalAlloc), bounds what it
// holds at once. One case lists one file, so the model request is most of
// the weight; the other lists three, of which the prompt shows the first
// only.
func TestResolveWithAgent_HoldsWithinItsWeight(t *testing.T) {
	for _, c := range []struct {
		name, totalMB string
		names         []string
		left          int
	}{
		{"one file listed", "13", []string{"a.txt", "b.txt"}, 1},
		{"three files listed, one prompted", "40", []string{"a.txt", "b.txt", "c.txt"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runtime.EnvConflictMaxFileMB, "2")
			t.Setenv(runtime.EnvConflictMaxTotalMB, c.totalMB)
			t.Setenv(EnvConflictAgentPromptMB, "2")
			alloc, weight, requests, left := agentResolutionAllocation(t, c.names)
			n, sizes := requests()
			if left != c.left || n != 1 || sizes < 10<<20 || sizes > 14<<20 {
				t.Fatalf("%d conflicts left, %d model requests (%d bytes); want a.txt resolved by one request carrying its escaped content alone", left, n, sizes)
			}
			t.Logf("model request %d bytes; allocated %d (%.1f MiB); weight %d (%.1f MiB)", sizes, alloc, float64(alloc)/(1<<20), weight, float64(weight)/(1<<20))
			if alloc > uint64(weight) {
				t.Fatalf("the resolution allocated %d bytes, past the %d its route admits", alloc, weight)
			}
		})
	}
}

// agentResolutionAllocation conflicts names, writes each 2 MiB of control
// bytes under one conflict region, and returns what the agent's resolution
// of them allocated, the weight its route admits, the fake model's request
// counter and the conflicts it left.
func agentResolutionAllocation(t *testing.T, names []string) (uint64, int64, func() (int, int64), int) {
	t.Helper()
	ctx := context.Background()
	svc, st, runID := conflictableRun(t, names...)
	if _, err := svc.PerformMergeCtx(ctx, runID, MergeRequest{}); err == nil {
		t.Fatal("the fixture merged without a conflict")
	}
	r, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	head := "<<<<<<< HEAD\nMAIN\n=======\nINCOMING\n>>>>>>> feature\n"
	line := strings.Repeat("\x01", 1023) + "\n"
	body := head + strings.Repeat(line, (2<<20-512-len(head))/len(line))
	for _, n := range names {
		if err := os.WriteFile(r.RepoRoot+"/"+n, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	requests := discardingResolverModel(t, `{"files":[{"path":"a.txt","content":"resolved\n"}]}`)
	weight, err := MergeConflictsAgentWeight()
	if err != nil {
		t.Fatal(err)
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	res, err := svc.resolveAllConflictsWithAgent(ctx, runID, "openai/gpt-5.5")
	goruntime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("resolveAllConflictsWithAgent: %v", err)
	}
	return after.TotalAlloc - before.TotalAlloc, weight, requests, len(res.Files)
}

// discardingResolverModel is fakeResolverModel reading each request into
// nothing: what the test process allocates is the resolver's, not the
// fake's. It answers args as the resolver tool's call and counts the
// requests and their bytes.
func discardingResolverModel(t *testing.T, args string) func() (int, int64) {
	t.Helper()
	var count atomic.Int64
	var size atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		count.Add(1)
		size.Add(n)
		frame := func(v any) string {
			raw, err := json.Marshal(v)
			if err != nil {
				t.Errorf("fake model: encode frame: %v", err)
			}
			return "data: " + string(raw) + "\n\n"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		out := frame(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_1", "type": "function",
				"function": map[string]any{"name": "merge_conflict_resolution", "arguments": args},
			}},
		}}}})
		out += frame(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}})
		out += frame(map[string]any{"id": "c1", "choices": []any{}, "usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10}})
		out += "data: [DONE]\n\n"
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "test-key")
	return func() (int, int64) { return int(count.Load()), size.Load() }
}
