package runview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// recordingHold is a ConflictHold that admits every resize and records,
// with each, the bytes the process had allocated so far.
type recordingHold struct {
	mu      sync.Mutex
	resizes []holdResize
}

type holdResize struct {
	n          int64
	totalAlloc uint64
}

func (h *recordingHold) Resize(_ context.Context, n int64) error {
	var m goruntime.MemStats
	goruntime.ReadMemStats(&m)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resizes = append(h.resizes, holdResize{n, m.TotalAlloc})
	return nil
}

func (h *recordingHold) snapshot() []holdResize {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.resizes)
}

// The agent's resolution of conflicted files of 2 MiB each, every byte one
// the JSON of the model request escapes to six (a control byte), under a
// 2 MiB prompt bound, holds in each phase what it keeps live there:
//   - until the model call, it allocates — freed or not — less than the
//     weight its route admits it for (MergeConflictsAgentWeight);
//   - while the model answers, what stays live (the heap after two
//     collections, the fake model blocked mid-call) is under the share it
//     resized to, and that share is not much more than it: on a first ask
//     and on a re-ask after a prose answer;
//   - the staging, then the listing it answers with, each allocate less
//     than the share it holds then.
func TestResolveWithAgent_EachPhaseHoldsWhatItKeepsLive(t *testing.T) {
	for _, c := range []struct {
		name, totalMB string
		names         []string
		proseFirst    bool
		left          int
	}{
		{"one file listed", "13", []string{"a.txt", "b.txt"}, false, 1},
		{"three files listed, one prompted", "40", []string{"a.txt", "b.txt", "c.txt"}, false, 2},
		{"a re-ask after a prose answer", "13", []string{"a.txt", "b.txt"}, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(runtime.EnvConflictMaxFileMB, "2")
			t.Setenv(runtime.EnvConflictMaxTotalMB, c.totalMB)
			t.Setenv(EnvConflictAgentPromptMB, "2")
			svc, runID := controlByteConflicts(t, c.names)
			model := blockingResolverModel(t, `{"files":[{"path":"a.txt","content":"resolved\n"}]}`, c.proseFirst)
			admitted, err := MergeConflictsAgentWeight()
			if err != nil {
				t.Fatal(err)
			}
			hold := &recordingHold{}
			var base goruntime.MemStats
			goruntime.GC()
			goruntime.GC()
			goruntime.ReadMemStats(&base)
			type outcome struct {
				res *MergeConflictsResponse
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				res, err := svc.resolveAllConflictsWithAgent(WithConflictHold(context.Background(), hold), runID, "openai/gpt-5.5")
				done <- outcome{res, err}
			}()
			select {
			case <-model.blocked:
			case o := <-done:
				t.Fatalf("the resolution ended before its model call: %v", o.err)
			}
			// Two collections: encoding/json pools its encoder's buffer,
			// which survives the first (the pool's victim cache) and is
			// freed by the second — garbage the call no longer holds.
			var during goruntime.MemStats
			goruntime.GC()
			goruntime.GC()
			goruntime.ReadMemStats(&during)
			close(model.release)
			o := <-done
			if o.err != nil {
				t.Fatalf("resolveAllConflictsWithAgent: %v", o.err)
			}
			var end goruntime.MemStats
			goruntime.ReadMemStats(&end)
			rs := hold.snapshot()
			if len(rs) != 3 {
				t.Fatalf("the resolution resized its share %d times (%+v), want three: the model call, the staging, its answer", len(rs), rs)
			}
			if n, want := model.requests(), 1+boolInt(c.proseFirst); n != want || len(o.res.Files) != c.left {
				t.Fatalf("%d model requests, %d conflicts left; want %d requests and %d left", n, len(o.res.Files), want, c.left)
			}
			live := int64(during.HeapAlloc) - int64(base.HeapAlloc)
			t.Logf("admitted %.1f MiB; listing+prompt allocated %.1f; model call share %.1f, live %.1f; staging share %.1f allocated %.1f; answer share %.1f allocated %.1f",
				mib(admitted), mib(int64(rs[0].totalAlloc-base.TotalAlloc)), mib(rs[0].n), mib(live),
				mib(rs[1].n), mib(int64(rs[2].totalAlloc-rs[1].totalAlloc)), mib(rs[2].n), mib(int64(end.TotalAlloc-rs[2].totalAlloc)))
			if got := int64(rs[0].totalAlloc - base.TotalAlloc); got > admitted {
				t.Errorf("the listing and the prompt allocated %d bytes, past the %d the route admits", got, admitted)
			}
			if live > rs[0].n {
				t.Errorf("%d bytes live while the model answers, past the %d-byte share the call holds", live, rs[0].n)
			}
			// The call holds what it keeps live, not the listing it was
			// admitted for: under twice its live bytes and the answer's
			// allowance.
			if limit := 2*live + 8<<20; rs[0].n > limit {
				t.Errorf("the model call holds a %d-byte share for %d bytes live, past %d", rs[0].n, live, limit)
			}
			if got := int64(rs[2].totalAlloc - rs[1].totalAlloc); got > rs[1].n {
				t.Errorf("the staging allocated %d bytes, past its %d-byte share", got, rs[1].n)
			}
			if got := int64(end.TotalAlloc - rs[2].totalAlloc); got > rs[2].n {
				t.Errorf("the answer's listing allocated %d bytes, past its %d-byte share", got, rs[2].n)
			}
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func mib(n int64) float64 { return float64(n) / (1 << 20) }

// controlByteConflicts conflicts names and writes each 2 MiB of control
// bytes under one conflict region.
func controlByteConflicts(t *testing.T, names []string) (*Service, string) {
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
	return svc, runID
}

// blockedModel is a fake model endpoint that holds its last answer until
// release is closed, after saying so on blocked.
type blockedModel struct {
	blocked  chan struct{}
	release  chan struct{}
	requests func() int
}

// blockingResolverModel answers args as the resolver tool's call, reading
// each request into nothing; with proseFirst its first answer is prose,
// which the model client asks again after. The answer that carries args
// waits for release.
func blockingResolverModel(t *testing.T, args string, proseFirst bool) *blockedModel {
	t.Helper()
	m := &blockedModel{blocked: make(chan struct{}), release: make(chan struct{})}
	var count atomic.Int64
	m.requests = func() int { return int(count.Load()) }
	frame := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Errorf("fake model: encode frame: %v", err)
		}
		return "data: " + string(raw) + "\n\n"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := count.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if proseFirst && n == 1 {
			out := frame(map[string]any{"id": "c0", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Here is how I would resolve it."}}}})
			out += frame(map[string]any{"id": "c0", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
			out += "data: [DONE]\n\n"
			_, _ = io.WriteString(w, out)
			return
		}
		close(m.blocked)
		<-m.release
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
	return m
}

// A conflicted run whose recorded pending message is over the bound a merge
// records is refused by every route that answers with it before anything
// else: the hand resolution stages nothing, the agent's resolution asks its
// model nothing — the refusal is the typed ErrPendingMergeOverBound.
func TestConflictRoutes_RefuseAnOverBoundPendingMergeFirst(t *testing.T) {
	t.Setenv(EnvConflictAgentPromptMB, "4") // the file fits the prompt: only the guard keeps the model unasked
	ctx := context.Background()
	svc, runID := controlByteConflicts(t, []string{"a.txt"})
	r, err := svc.store.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	r.PendingMergeMessage = strings.Repeat("m", maxPendingMergeMessageBytes+1)
	if err := svc.store.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	unmerged := func() string {
		t.Helper()
		out, err := exec.Command("git", "-C", r.RepoRoot, "ls-files", "-u").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	before := unmerged()
	if err := svc.ResolveMergeConflictFile(ctx, runID, "a.txt", "resolved\n"); !errors.Is(err, ErrPendingMergeOverBound) {
		t.Fatalf("ResolveMergeConflictFile = %v, want ErrPendingMergeOverBound", err)
	}
	if after := unmerged(); after != before {
		t.Fatalf("the refused resolution staged a.txt:\n%s", after)
	}
	model := blockingResolverModel(t, `{"files":[{"path":"a.txt","content":"resolved\n"}]}`, false)
	close(model.release)
	if _, err := svc.resolveAllConflictsWithAgent(ctx, runID, "openai/gpt-5.5"); !errors.Is(err, ErrPendingMergeOverBound) {
		t.Fatalf("resolveAllConflictsWithAgent = %v, want ErrPendingMergeOverBound", err)
	}
	if n := model.requests(); n != 0 {
		t.Fatalf("the refused resolution asked its model %d times", n)
	}
	if after := unmerged(); after != before {
		t.Fatalf("the refused agent resolution staged a.txt:\n%s", after)
	}
}

// The agent's model call ends at its bound (EnvConflictAgentTimeout): a
// model that never answers ends the resolution with an error naming the
// variable, and the resolution's share is not held past it.
func TestResolveWithAgent_EndsItsModelCallAtItsTimeout(t *testing.T) {
	t.Setenv(EnvConflictAgentTimeout, "300ms")
	t.Setenv(EnvConflictAgentPromptMB, "4")
	svc, runID := controlByteConflicts(t, []string{"a.txt"})
	model := blockingResolverModel(t, `{"files":[{"path":"a.txt","content":"resolved\n"}]}`, false)
	t.Cleanup(func() { close(model.release) })
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := svc.resolveAllConflictsWithAgent(context.Background(), runID, "openai/gpt-5.5")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), EnvConflictAgentTimeout) {
			t.Fatalf("resolveAllConflictsWithAgent = %v, want the timeout naming %s", err, EnvConflictAgentTimeout)
		}
		t.Logf("ended after %s", time.Since(start).Round(time.Millisecond))
	case <-time.After(20 * time.Second):
		t.Fatal("the model call outlived its 300ms bound by 20s")
	}
}

// A malformed agent timeout fails the resolution naming the variable.
func TestConflictAgentTimeout_MalformedNamesItsVariable(t *testing.T) {
	for _, v := range []string{"soon", "-1s"} {
		t.Setenv(EnvConflictAgentTimeout, v)
		if _, err := conflictAgentTimeout(); err == nil || !strings.Contains(err.Error(), EnvConflictAgentTimeout) {
			t.Fatalf("conflictAgentTimeout(%q) = %v, want an error naming %s", v, err, EnvConflictAgentTimeout)
		}
	}
	t.Setenv(EnvConflictAgentTimeout, "0")
	if d, err := conflictAgentTimeout(); d != 0 || err != nil {
		t.Fatalf("conflictAgentTimeout(0) = %s, %v; want no bound", d, err)
	}
}

// The agent's response names each file it left conflicted and why: the one
// past its prompt's bound, and the one it showed and the model answered
// with nothing.
func TestResolveWithAgent_NamesTheFilesItLeftConflicted(t *testing.T) {
	t.Setenv(runtime.EnvConflictMaxFileMB, "2")
	t.Setenv(runtime.EnvConflictMaxTotalMB, "40")
	t.Setenv(EnvConflictAgentPromptMB, "5")
	svc, runID := controlByteConflicts(t, []string{"a.txt", "b.txt", "c.txt"})
	model := blockingResolverModel(t, `{"files":[{"path":"a.txt","content":"resolved\n"}]}`, false)
	close(model.release)
	res, err := svc.resolveAllConflictsWithAgent(context.Background(), runID, "openai/gpt-5.5")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AgentSkipped) != 2 || res.AgentSkipped[0].Path != "b.txt" || res.AgentSkipped[0].Reason != agentNoResolution ||
		res.AgentSkipped[1].Path != "c.txt" || !strings.Contains(res.AgentSkipped[1].Reason, EnvConflictAgentPromptMB) {
		t.Fatalf("agent_skipped = %+v; want b.txt answered with nothing and c.txt past the prompt's bound", res.AgentSkipped)
	}
}
