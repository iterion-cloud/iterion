package model

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The descriptor test observes the whole process. The three delivery
// tests also run serially so other crossings cannot compete with their
// timed gap between the first envelope and the buffered answer.

// The grace is what keeps an answer the runner ALREADY WROTE alive while the
// launcher is still inside a slow envelope handler: a pipe's buffered bytes
// die with its read end, so a close that runs AT the Wait — the naive bound
// of the parked read, measured losing the answer 3 runs out of 3 — drops
// whatever still sits in the PIPE behind a handler that outlasts the
// runner's exit. The crossing closes the read end one clawPipeDrainGrace
// AFTER the Wait instead. The handler here runs past clawRunnerWaitDelay, so
// the at-Wait close lands first; it is well inside the grace, so the real
// close does not. Two subtleties keep the shape honest: the answer is an
// EVENT envelope — fire-and-forget, no reply — because the runner here is a
// shell, and a shell starts a background job with /dev/null for its stdin
// (POSIX), so once the runner has exited no descendant of it holds the
// pipe's read end and the launcher's reply fails with the broken pipe that
// is the truth about that crossing, whatever the owned pipes do; and the
// runner writes the
// answer a beat AFTER the envelope the handler is busy with, so the answer
// sits in the pipe and not in the reader's own scan buffer, where no close
// could reach it. The runner's descendant holds the pipe, so the shape is a
// held-pipe crossing end to end.
func TestSandboxDispatch_TheGraceKeepsABufferedAnswerAlivePastASlowHandler(t *testing.T) {
	dir := t.TempDir()
	// Past the at-Wait close (clawRunnerWaitDelay after the runner's exit),
	// inside the grace that follows it. Derived from the constant, so
	// shortening the bound does not make this vacuous.
	slower := clawRunnerWaitDelay + time.Second

	eventEnv, err := delegate.NewEventEnvelope(string(store.EventLLMRequest), map[string]any{"model": "openai/gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	saysPath := runnerEnvelopeFile(t, dir, eventEnv, resultEnvelope(t, map[string]any{"verdict": "ok"}))

	var logs strings.Builder
	slow := false
	b := NewClawBackend(NewRegistry(), EventHooks{
		OnLLMRequest: func(string, LLMRequestInfo) {
			time.Sleep(slower)
			slow = true
		},
	}, RetryPolicy{}, WithClawLogger(iterlog.New(iterlog.LevelInfo, &logs)))
	// Line 1 goes out at once (the handler picks it up); line 2 — the answer
	// — goes out 200 ms later, while the handler is mid-sleep, and stays in
	// the pipe until the handler returns.
	run := newPipeHoldingSandbox(t, dir,
		awaitTaskEnvelope+`head -n 1 "$3"`+"\nsleep 0.2\n"+`tail -n 1 "$3"`+"\nexit 0", saysPath)
	res, err := b.executeViaSandboxRunner(context.Background(), delegate.Task{
		NodeID: "n", Iteration: 1, Model: "openai/gpt-5", WorkDir: dir, Sandbox: run,
	})
	if err != nil {
		t.Fatalf("the answer buffered behind the slow handler was lost: %v", err)
	}
	if !slow {
		t.Fatal("the slow handler never ran — this witness no longer drives the shape it guards")
	}
	if res.Output["verdict"] != "ok" {
		t.Fatalf("output = %v, want the runner's answer", res.Output)
	}
}

// A bound cuts, and this one can cut an answer the runner had ALREADY
// written: a handler that outlasts clawPipeDrainGrace past the Wait loses
// whatever the pipe still buffers behind it, and the worst case is a runner
// that exits CLEANLY — no descendant delaying the Wait, so the whole budget
// is the grace itself. The loss is the trade the grace buys, and the failure
// it produces owes the truth about itself: the drain bound named as what
// ended the read (not an internal pipe bug), the closed-pipe cause and the
// runner's stderr readable through it, and a transient classification — the
// runner exited 0, and the run recovers by re-running the node. A cancelled
// crossing is the counter-shape the naming must never swallow: there the
// run's context is done, the cut keeps the plain multiplexer error and stays
// terminal (the sibling cancel witnesses hold that), and the closed-pipe
// prose alone — no reaper behind it — classifies as nothing.
func TestSandboxDispatch_AnswerDroppedPastTheGraceIsNamedAndRetried(t *testing.T) {
	dir := t.TempDir()
	// A full grace plus slack, past a runner that exits cleanly. Derived
	// from the constant, so shortening the bound does not make this
	// vacuous — and lengthening it does not hide the loss either: the
	// handler is timed from the envelope the launcher reads first.
	slower := clawPipeDrainGrace + time.Second

	eventEnv, err := delegate.NewEventEnvelope(string(store.EventLLMRequest), map[string]any{"model": "openai/gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	saysPath := runnerEnvelopeFile(t, dir, eventEnv, resultEnvelope(t, map[string]any{"verdict": "ok"}))

	slow := false
	b := NewClawBackend(NewRegistry(), EventHooks{
		OnLLMRequest: func(string, LLMRequestInfo) {
			time.Sleep(slower)
			slow = true
		},
	}, RetryPolicy{})
	// A scripted runner, not the pipe-holding one: nothing delays the
	// Wait, so the cut lands a bare grace after the runner's exit — the
	// smallest budget the bound ever gets, and the shape the witness must
	// hold.
	run := &scriptedSandbox{
		script: awaitTaskEnvelope + `head -n 1 "$1"` + "\nsleep 0.2\n" + `tail -n 1 "$1"` + "\nexit 0",
		args:   []string{saysPath},
	}
	_, err = b.executeViaSandboxRunner(context.Background(), delegate.Task{
		NodeID: "n", Iteration: 1, Model: "openai/gpt-5", WorkDir: dir, Sandbox: run,
	})
	if !slow {
		t.Fatal("the slow handler never ran — this witness no longer drives the shape it guards")
	}
	if err == nil {
		t.Fatal("the dispatch succeeded past the grace — the drain bound no longer cuts, and this witness no longer drives the trade")
	}
	// The loss is real: the runner WROTE the answer the dispatch failed.
	saysBack, saysErr := os.ReadFile(saysPath)
	if saysErr != nil {
		t.Fatal(saysErr)
	}
	if !strings.Contains(string(saysBack), `"verdict":"ok"`) {
		t.Fatalf("the shape is wrong — the runner never wrote the answer this witness guards: %s", saysBack)
	}
	// The mechanism, not an internal pipe bug.
	if !strings.Contains(err.Error(), "drain bound") || !strings.Contains(err.Error(), clawPipeDrainGrace.String()) {
		t.Fatalf("the dropped answer failed without naming the drain bound: %v", err)
	}
	// The operation named is the one that hit the close: this shape's cut is
	// the multiplexer's read of stdout (the reply-write shape has its own
	// witness).
	if !strings.Contains(err.Error(), "the multiplexer's read ended") {
		t.Fatalf("the read cut is not named as a read: %v", err)
	}
	// The cause and the container's account stay readable through it.
	if !strings.Contains(err.Error(), "file already closed") || !strings.Contains(err.Error(), "(stderr: ") {
		t.Fatalf("the cut's cause or the runner's stderr is not readable through the error: %v", err)
	}
	// Transient: the runner exited 0, and re-running the node recovers what
	// the run a delivered answer cannot.
	if !isDelegateRetryable(err) {
		t.Fatalf("the dropped answer is terminal — the run cannot recover what the runner had finished: %v", err)
	}
	// The retry keys on the cut, not on the prose: the same closed-pipe
	// text without the reaper behind it classifies as nothing, as before.
	if isDelegateRetryable(errors.New("claw backend: multiplexer: read |0: file already closed (stderr: )")) {
		t.Fatal("the plain closed-pipe text became retryable — the classifier is matching prose, not the cut")
	}
	// The cause stays reachable for callers that match on it.
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("the closed-pipe cause is not reachable through errors.Is: %v", err)
	}
}

// The drain bound can cut the multiplexer's REPLY-write, not only its read:
// after a tool_call or ask_user handler the loop writes the reply BEFORE it
// reads the next envelope, so a handler that outlasts the grace lands its
// reply on the reaper-closed stdin end — and the buffered result dies with
// the closed read end behind it. The typed cut names the operation that hit
// the close; the classification is the same transient the read shape gets,
// because the answer was lost either way and a re-run recovers it.
func TestSandboxDispatch_AReplyWritePastTheGraceIsNamedAsAWrite(t *testing.T) {
	dir := t.TempDir()
	callEnv, err := delegate.NewToolCallEnvelope("t1", "mcp.probe.slow", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	saysPath := runnerEnvelopeFile(t, dir, callEnv, resultEnvelope(t, map[string]any{"verdict": "ok"}))

	// A full grace plus slack, timed from the envelope the launcher reads
	// first; derived from the constant, so retuning the bound does not make
	// this vacuous.
	slower := clawPipeDrainGrace + time.Second
	toolRan := false
	slowTool := delegate.ToolDef{
		Name: "mcp.probe.slow",
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			time.Sleep(slower)
			toolRan = true
			return "done", nil
		},
	}
	b := newTestClawBackend()
	run := &scriptedSandbox{
		script: awaitTaskEnvelope + `head -n 1 "$1"` + "\nsleep 0.2\n" + `tail -n 1 "$1"` + "\nexit 0",
		args:   []string{saysPath},
	}
	_, err = b.executeViaSandboxRunner(context.Background(), delegate.Task{
		NodeID: "n", Iteration: 1, Model: "openai/gpt-5", WorkDir: dir, Sandbox: run,
		ToolDefs: []delegate.ToolDef{slowTool},
	})
	if !toolRan {
		t.Fatal("the slow tool never ran — this witness no longer drives the shape it guards")
	}
	if err == nil {
		t.Fatal("the dispatch succeeded past the grace — the drain bound no longer cuts, and this witness no longer drives the trade")
	}
	// The same transient the read shape gets: the runner exited 0 and its
	// answer was lost either way.
	if !isDelegateRetryable(err) {
		t.Fatalf("the reply-write cut is terminal — a re-run recovers what the runner had finished: %v", err)
	}
	var cut *errDrainBoundCut
	if !errors.As(err, &cut) {
		t.Fatalf("the reply-write failure lost the typed cut: %v", err)
	}
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("the closed-stdin cause is not reachable through errors.Is: %v", err)
	}
	// The operation named is the one that hit the close: the reply is a
	// write, and a fixed "read" would misdirect the operator to the runner's
	// stdout where nothing was ever read past the handler.
	if !strings.Contains(err.Error(), "the multiplexer's write ended") {
		t.Fatalf("the reply-write cut is not named as a write: %v", err)
	}
	if strings.Contains(err.Error(), "the multiplexer's read ended") {
		t.Fatalf("the write cut is named as a read — the operation is asserted, not derived from the cause: %v", err)
	}
}

// Ownership starts BEFORE the pipes exist: both driver refusals run with no
// pipe created, so a refused driver leaves nothing behind, and the only
// error path that can run once the stdin pair exists (the stdout os.Pipe
// failure) releases the pair it would strand. The collector is off so the
// finalizers cannot pay for ends a refused dispatch leaves behind, and the
// final delta is sign-aware: a strand can only ADD descriptors, so only a
// positive delta convicts — a negative one is a foreign close (the
// finalizer goroutine drains its queue of descriptors an earlier test left
// un-finalized even with the collector off), and the count pair is
// re-placed, not believed.
func TestSandboxDispatch_TheStdoutRefusalLeavesNoPipeBehind(t *testing.T) {
	dir := t.TempDir()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	const attempts = 200
	for try := 0; ; try++ {
		refsBefore := countSelfFDs(t)
		for i := 0; i < attempts; i++ {
			b := newTestClawBackend()
			_, err := b.executeViaSandboxRunner(context.Background(), delegate.Task{
				NodeID: "n", Iteration: 1, Model: "openai/gpt-5", WorkDir: dir,
				Sandbox: stdoutSettingSandbox{scriptedSandbox: &scriptedSandbox{script: awaitTaskEnvelope + "exit 0"}},
			})
			if err == nil || !strings.Contains(err.Error(), "already sets Stdout") {
				t.Fatalf("attempt %d: expected the Stdout refusal, got %v", i, err)
			}
		}
		if got := countSelfFDs(t) - refsBefore; got > 0 {
			t.Fatalf("a refused driver left %d fds behind over %d refusals — the refusal ran with pipes already owned", got, attempts)
		} else if got < 0 {
			if try >= 4 {
				t.Fatalf("the descriptor table kept shrinking across 5 count pairs (last delta: %d)", got)
			}
			continue
		}
		return
	}
}

// countSelfFDs counts this process's open descriptors and makes the set
// dense: every number up to the highest open one that is free is filled (the
// listing's own directory handle excluded, and the hole its close leaves
// covered), so a caller can place an RLIMIT_NOFILE whose next free numbers
// are exactly the ones the next opens will take.
func countSelfFDs(t *testing.T) int {
	t.Helper()
	listFDs := func() map[int]bool {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("no /proc/self/fd: %v", err)
		}
		open := map[int]bool{}
		for _, e := range entries {
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			if target, err := filepath.EvalSymlinks("/proc/self/fd/" + e.Name()); err == nil && target == "/proc/self/fd" {
				continue // the listing's own directory handle
			}
			n, _ := strconv.Atoi(e.Name())
			open[n] = true
		}
		return open
	}
	open := listFDs()
	highest := 0
	for n := range open {
		if n > highest {
			highest = n
		}
	}
	var fillers []*os.File
	t.Cleanup(func() {
		for _, f := range fillers {
			_ = f.Close()
		}
	})
	for n := 0; n <= highest; n++ {
		if open[n] {
			continue
		}
		f, err := os.Open("/dev/null")
		if err != nil {
			t.Fatalf("fill the descriptor hole at %d: %v", n, err)
		}
		fillers = append(fillers, f)
	}
	// The listing's handle closed after the first read and the fills took
	// the holes, so the set is now dense 0..highest — prove it, or the
	// rlimit a caller places on top of this count sits on a guess.
	for n, isOpen := range listFDs() {
		if n <= highest && !isOpen {
			t.Fatalf("the descriptor set is not dense after filling: %d is free", n)
		}
	}
	return highest + 1
}
