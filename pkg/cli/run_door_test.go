package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	engine "github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The commands of pkg/cli that read a run through the read door (Exact P5e,
// #3952), asked about a legacy run whose deletion has begun: its marker stands
// beside its record, which a bare LoadRun still serves and the door refuses
// (store.ErrRunDeleted). Each test holds what its command prints, returns and
// leaves on disk for that run. The protocol-1 half is run_door_exact_test.go.

// doorAgentSource is a bot of one agent node.
const doorAgentSource = `prompt work_prompt:
  Work.

schema worked:
  ok: bool

agent work:
  model: "test-model"
  output: worked
  user: work_prompt

workflow door_probe:
  worktree: none
  sandbox: none
  entry: work
  work -> done
`

// doorHumanSource is a bot that asks one question and ends.
const doorHumanSource = `schema review:
  verdict: string

prompt ask:
  Review the seal.

compute draft:
  output: review
  expr:
    verdict: "'THE DRAFT'"

human gate:
  input: review
  output: review
  instructions: ask
  interaction: human

workflow door_pause:
  worktree: none
  sandbox: none
  entry: draft
  draft -> gate with {verdict: "{{outputs.draft.verdict}}"}
  gate -> done
`

// doorExecutor fails every call while failing is set, and answers otherwise.
type doorExecutor struct {
	failing bool
	calls   int
}

func (x *doorExecutor) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	x.calls++
	if x.failing {
		return nil, errors.New("the node's work broke")
	}
	return map[string]any{"ok": true}, nil
}

// doorRun is a run a test launched with RunRun into a store of its own.
type doorRun struct {
	opts RunOptions
	rs   *store.FilesystemRunStore
	x    *doorExecutor
	err  error
}

const doorRunID = "door-run"

// launchDoorRun runs source under doorRunID on an executor that fails if
// failing is set, for this launch alone.
func launchDoorRun(t *testing.T, source string, failing bool) *doorRun {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "door.bot")
	writeFile(t, path, source)
	rs, err := store.New(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	x := &doorExecutor{failing: failing}
	d := &doorRun{rs: rs, x: x, opts: RunOptions{File: path, RunID: doorRunID, StoreDir: rs.Root(), NoInteractive: true, Sandbox: "none", Executor: x}}
	d.err = RunRun(t.Context(), d.opts, &Printer{W: io.Discard, Format: OutputHuman})
	x.failing = false
	return d
}

// failedDoorRun is a run that failed once and can be resumed.
func failedDoorRun(t *testing.T) *doorRun {
	t.Helper()
	d := launchDoorRun(t, doorAgentSource, true)
	if r := observeStoreRun(t, d.rs.Root(), doorRunID); d.err == nil || r.Status != store.RunStatusFailedResumable {
		t.Fatalf("fixture: the run is %s (%v), want failed_resumable", r.Status, d.err)
	}
	return d
}

// pausedDoorRun is a run that waits for the answer to its question.
func pausedDoorRun(t *testing.T) *doorRun {
	t.Helper()
	d := launchDoorRun(t, doorHumanSource, false)
	if r := observeStoreRun(t, d.rs.Root(), doorRunID); d.err != nil || r.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("fixture: the run is %s (%v), want paused_waiting_human", r.Status, d.err)
	}
	return d
}

// engine builds the engine of d's bot, as a process that did not launch it
// does.
func (d *doorRun) engine(t *testing.T) *engine.Engine {
	t.Helper()
	wf, hash, path, _, _, cleanup, err := resolveWorkflow(d.opts, store.RunTrustDefault)
	if cleanup != nil {
		t.Cleanup(func() { _ = cleanup() })
	}
	if err != nil {
		t.Fatal(err)
	}
	return engine.New(wf, d.rs, d.x, engine.WithWorkflowHash(hash), engine.WithFilePath(path), engine.WithSandboxOverride("none"), engine.WithLogger(iterlog.Nop()))
}

func runDir(rs *store.FilesystemRunStore, id string) string {
	return filepath.Join(rs.Root(), store.FSRunsDir, id)
}

func runRecord(t *testing.T, rs *store.FilesystemRunStore, id string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(runDir(rs, id), store.FSRunDocument))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// restampStatus rewrites the status of run id on disk, as another process does.
func restampStatus(t *testing.T, rs *store.FilesystemRunStore, id string, from, to store.RunStatus) {
	t.Helper()
	raw := runRecord(t, rs, id)
	old := []byte(`"status": "` + string(from) + `"`)
	if !bytes.Contains(raw, old) {
		t.Fatalf("fixture: the record is not %s: %s", from, raw)
	}
	raw = bytes.Replace(raw, old, []byte(`"status": "`+string(to)+`"`), 1)
	if err := store.WriteFileAtomic(filepath.Join(runDir(rs, id), store.FSRunDocument), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// beginDeletion plants run id's deletion marker beside its record, and fails
// unless a bare LoadRun still serves the record there.
func beginDeletion(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(runDir(rs, id), store.FSRunDeletionMarker), []byte("2026-12-30T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := rs.LoadRun(context.Background(), id); err != nil || r.ID != id {
		t.Fatalf("fixture: a bare read of %s beside its marker = %v, %v; the witness needs the record", id, r, err)
	}
}

// requireDeletionRefusal fails unless err tells an operator that run id is
// being deleted, and says in the same breath what is not done or what to do,
// without the store's own wrapping.
func requireDeletionRefusal(t *testing.T, err error, id, says string) {
	t.Helper()
	if !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("error = %v, want store.ErrRunDeleted", err)
	}
	requireDeletionText(t, err.Error(), id, says)
}

func requireDeletionText(t *testing.T, text, id, says string) {
	t.Helper()
	if !strings.Contains(text, "run "+id+" is being deleted") || !strings.Contains(text, says) {
		t.Fatalf("the operator reads %q; want run %s being deleted and %q", text, id, says)
	}
	if strings.Contains(text, "store:") || strings.Contains(text, "not found") {
		t.Fatalf("the operator reads the store's wrapping: %q", text)
	}
	if strings.Contains(text, "runs prune") {
		t.Fatalf("SWEEP_ADVISED: a sweep deletes other runs, and may take the marker away from a live engine: %q", text)
	}
}

// storeCalls is a context that runs acts[i] at the start of the i-th access
// the function caller of this package makes to the store under it. An access
// is known by its line in caller; what a helper of caller does is not counted.
type storeCalls struct {
	context.Context
	caller string
	acts   []func()
	seen   []int
	acting bool
}

func (c *storeCalls) Value(key any) any { c.observe(); return c.Context.Value(key) }
func (c *storeCalls) Err() error        { c.observe(); return c.Context.Err() }

func (c *storeCalls) observe() {
	if c.acting {
		return
	}
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	inStore := false
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "/pkg/cli.") {
			if inStore && strings.HasSuffix(f.Function, "."+c.caller) && !slices.Contains(c.seen, f.Line) {
				c.seen = append(c.seen, f.Line)
				if i := len(c.seen) - 1; i < len(c.acts) && c.acts[i] != nil {
					c.acting = true
					c.acts[i]()
					c.acting = false
				}
			}
			return
		}
		inStore = strings.Contains(f.Function, "/pkg/store.")
		if !more {
			return
		}
	}
}

// duringStoreCall returns a context under which act runs at the start of the
// n-th access (from 0) caller makes to the store.
func duringStoreCall(t *testing.T, caller string, n int, act func()) context.Context {
	t.Helper()
	ran := false
	acts := make([]func(), n+1)
	acts[n] = func() { ran = true; act() }
	c := &storeCalls{Context: t.Context(), caller: caller, acts: acts}
	t.Cleanup(func() {
		if !ran {
			t.Errorf("fixture: %s made %d access(es) to the store, and the witness acts at number %d", caller, len(c.seen), n)
		}
	})
	return c
}

// TestResumeRefusesARunWhoseDeletionBegan: `iterion resume` says that the run
// is being deleted and what to do, whichever of its reads meets the marker.
// Nothing runs, nothing is printed beside the refusal and the record keeps its
// bytes. Before the last read, the bot's file is gone: every step after the
// read under test fails on its own, so no later read answers in its place.
func TestResumeRefusesARunWhoseDeletionBegan(t *testing.T) {
	for _, tc := range []struct {
		name       string
		forceStale bool
		last       bool
		setup      func(*testing.T, *doorRun) context.Context
	}{
		{"before the command", false, false, func(t *testing.T, d *doorRun) context.Context {
			beginDeletion(t, d.rs, doorRunID)
			return t.Context()
		}},
		{"before the reload of a lost stale promotion", true, false, func(t *testing.T, d *doorRun) context.Context {
			restampStatus(t, d.rs, doorRunID, store.RunStatusFailedResumable, store.RunStatusRunning)
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(runDir(d.rs, doorRunID), "events.jsonl"), old, old); err != nil {
				t.Fatal(err)
			}
			ctx := duringStoreCall(t, "RunResumeWithFile", 2, func() { beginDeletion(t, d.rs, doorRunID) }).(*storeCalls)
			// Another process parks the run between its read and the
			// promotion, which finds nothing to promote.
			ctx.acts[1] = func() {
				restampStatus(t, d.rs, doorRunID, store.RunStatusRunning, store.RunStatusFailedResumable)
			}
			return ctx
		}},
		{"before the re-check under the run lock", false, true, func(t *testing.T, d *doorRun) context.Context {
			return duringStoreCall(t, "RunResumeWithFile", 2, func() { beginDeletion(t, d.rs, doorRunID) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := failedDoorRun(t)
			ctx := tc.setup(t, d)
			var before []byte
			if !tc.forceStale {
				before = runRecord(t, d.rs, doorRunID)
			}
			calls := d.x.calls
			file := d.opts.File
			if !tc.last {
				file = filepath.Join(t.TempDir(), "gone.bot")
			}
			var out bytes.Buffer
			err := RunResumeWithFile(ctx, file, ResumeOptions{RunID: doorRunID, StoreDir: d.rs.Root(), ForceStale: tc.forceStale, Sandbox: "none", Executor: d.x}, &Printer{W: &out, Format: OutputHuman})
			requireDeletionRefusal(t, err, doorRunID, "launch a new run")
			if d.x.calls != calls || out.Len() != 0 {
				t.Fatalf("the refused resume ran %d node(s) and printed %q", d.x.calls-calls, out.String())
			}
			if before != nil && !bytes.Equal(before, runRecord(t, d.rs, doorRunID)) {
				t.Fatal("the refused resume wrote the run's record")
			}
		})
	}
}

// TestRunRefusesTheIDOfARunWhoseDeletionBegan: `iterion run --run-id` on a run
// being deleted says so and names the way on, whichever of its reads meets the
// marker, and executes nothing. What follows the first reads fails on its own
// (spoil), so no later read answers in their place.
func TestRunRefusesTheIDOfARunWhoseDeletionBegan(t *testing.T) {
	for _, tc := range []struct {
		name       string
		background bool
		spoil      func(*RunOptions)
		ctx        func(*testing.T, func()) context.Context
	}{
		{"before the command", false, func(o *RunOptions) { o.File += ".gone" }, func(t *testing.T, begin func()) context.Context { begin(); return t.Context() }},
		{"before a managed runner loads its launch context", true, func(o *RunOptions) { o.Vars = map[string]string{"undeclared": "x"} }, func(t *testing.T, begin func()) context.Context {
			return duringStoreCall(t, "RunRun", 0, begin)
		}},
		{"before the launch claims the document", false, nil, func(t *testing.T, begin func()) context.Context {
			return duringStoreCall(t, "RunRun", 0, begin)
		}},
		{"before its executor is built", false, nil, func(t *testing.T, begin func()) context.Context {
			return duringStoreCall(t, "buildRunExecutor", 0, begin)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := failedDoorRun(t)
			before := runRecord(t, d.rs, doorRunID)
			calls := d.x.calls
			opts := d.opts
			opts.Background = tc.background
			if tc.spoil != nil {
				tc.spoil(&opts)
			}
			says := "launch without --run-id"
			if strings.Contains(tc.name, "executor") {
				says = "no executor is built"
			}
			var out bytes.Buffer
			err := RunRun(tc.ctx(t, func() { beginDeletion(t, d.rs, doorRunID) }), opts, &Printer{W: &out, Format: OutputHuman})
			requireDeletionRefusal(t, err, doorRunID, says)
			if d.x.calls != calls || out.Len() != 0 {
				t.Fatalf("the refused launch ran %d node(s) and printed %q", d.x.calls-calls, out.String())
			}
			if !bytes.Equal(before, runRecord(t, d.rs, doorRunID)) {
				t.Fatal("the refused launch wrote the run's record")
			}
		})
	}
}

// TestRunIsRefusedTheIDAnotherRunTook: a run born under the ID a fresh launch
// names, between the launch's read of it and its birth, keeps the ID: the
// launch answers its birth's own refusal, and executes nothing.
func TestRunIsRefusedTheIDAnotherRunTook(t *testing.T) {
	d := failedDoorRun(t)
	opts := d.opts
	opts.RunID = "taken"
	calls := d.x.calls
	ctx := duringStoreCall(t, "RunRun", 0, func() {
		if _, err := d.rs.CreateRun(context.Background(), "taken", "another", nil); err != nil {
			t.Fatal(err)
		}
	})
	err := RunRun(ctx, opts, &Printer{W: io.Discard, Format: OutputHuman})
	if !errors.Is(err, fs.ErrExist) || d.x.calls != calls {
		t.Fatalf("the launch ran %d node(s) and returned %v; want the refusal of its birth", d.x.calls-calls, err)
	}
	if r := observeStoreRun(t, d.rs.Root(), "taken"); r.WorkflowName != "another" || r.Status != store.RunStatusRunning {
		t.Fatalf("the run that took the ID reads %s, %s", r.WorkflowName, r.Status)
	}
}

// TestCommandsKeepTheirAnswerToAFinishedDeletion: once a deletion has finished
// nothing is left to finish; the commands answer as they do for any run they
// cannot load.
func TestCommandsKeepTheirAnswerToAFinishedDeletion(t *testing.T) {
	d := failedDoorRun(t)
	if err := d.rs.DeleteRun(t.Context(), doorRunID); err != nil {
		t.Fatal(err)
	}
	p := &Printer{W: io.Discard, Format: OutputHuman}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"resume": {RunResumeWithFile(t.Context(), d.opts.File, ResumeOptions{RunID: doorRunID, StoreDir: d.rs.Root()}, p), "cannot load run: "},
		"report": {RunReport(ReportOptions{RunID: doorRunID, StoreDir: d.rs.Root()}, p), "cannot load run: "},
		"answer": {RunAnswer(AnswerOptions{RunID: doorRunID, StoreDir: d.rs.Root(), InteractionID: "q1", Answer: "yes"}, p), "interaction q1 not found in run "},
		"run":    {RunRun(t.Context(), d.opts, p), "to settle its workspace trust: "},
	} {
		if !errors.Is(tc.err, store.ErrRunDeleted) || !strings.Contains(tc.err.Error(), tc.want) || strings.Contains(tc.err.Error(), "is being deleted") {
			t.Errorf("%s of a deleted run = %v, want %q and store.ErrRunDeleted", name, tc.err, tc.want)
		}
	}
}

// TestReadersLeaveNoTraceOfAMissingRun: a launch refused at its compile leaves
// no store behind, and neither the report nor the resume of a run that does not
// exist, nor the clearing of a pointer to one, leaves a lock file.
func TestReadersLeaveNoTraceOfAMissingRun(t *testing.T) {
	t.Chdir(t.TempDir())
	p := &Printer{W: io.Discard, Format: OutputHuman}
	bot := filepath.Join(t.TempDir(), "broken.bot")
	writeFile(t, bot, "workflow broken:\n  entry: nowhere\n")
	state := filepath.Join(t.TempDir(), "state")
	if err := RunRun(t.Context(), RunOptions{File: bot, RunID: "nowhere", StoreDir: state}, p); err == nil {
		t.Fatal("fixture: the broken bot compiled")
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a launch refused at its compile left a store (%v)", err)
	}
	rs, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunReport(ReportOptions{RunID: "nowhere", StoreDir: state}, p); !errors.Is(err, store.ErrRunNotFound) || !strings.HasPrefix(err.Error(), "cannot load run: ") {
		t.Fatalf("report of a missing run = %v", err)
	}
	if err := RunResumeWithFile(t.Context(), "", ResumeOptions{RunID: "nowhere", StoreDir: state}, p); !errors.Is(err, store.ErrRunNotFound) || !strings.HasPrefix(err.Error(), "cannot load run: ") {
		t.Fatalf("resume of a missing run = %v", err)
	}
	if pointer, err := clearLastRun(t, rs, "nowhere"); pointer != "" || err != nil {
		t.Fatalf("the pointer to a missing run is %q (%v)", pointer, err)
	}
	if _, err := os.Stat(filepath.Join(state, ".run-write-locks", "nowhere")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a reader left a lock file for a run that does not exist (%v)", err)
	}
}

// seedAsyncQuestion writes a non-blocking question q1 to run id under ctx.
func seedAsyncQuestion(t *testing.T, ctx context.Context, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	if err := rs.WriteInteraction(ctx, &store.Interaction{ID: "q1", RunID: id, NodeID: "work", Kind: store.InteractionKindAsync, RequestedAt: time.Now().UTC(), Questions: map[string]any{"question": "Ship it?"}}); err != nil {
		t.Fatal(err)
	}
}

// TestAnswerRefusesARunWhoseDeletionBegan: `iterion runs answer` records no
// answer and queues no message on a run being deleted.
func TestAnswerRefusesARunWhoseDeletionBegan(t *testing.T) {
	d := failedDoorRun(t)
	seedAsyncQuestion(t, t.Context(), d.rs, doorRunID)
	question := filepath.Join(runDir(d.rs, doorRunID), "interactions", "q1.json")
	before, err := os.ReadFile(question)
	if err != nil {
		t.Fatal(err)
	}
	beginDeletion(t, d.rs, doorRunID)
	var out bytes.Buffer
	err = RunAnswer(AnswerOptions{StoreDir: d.rs.Root(), RunID: doorRunID, InteractionID: "q1", Answer: "yes"}, &Printer{W: &out, Format: OutputHuman})
	requireDeletionRefusal(t, err, doorRunID, "the answer is not recorded")
	after, rerr := os.ReadFile(question)
	if rerr != nil || !bytes.Equal(before, after) || out.Len() != 0 {
		t.Fatalf("the refused answer printed %q and left the question %s (%v)", out.String(), after, rerr)
	}
}

// TestAnswerNamesTheQuestionOfAMissingRun: a run that does not exist answers as
// a question that does not, with the command that lists them.
func TestAnswerNamesTheQuestionOfAMissingRun(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = RunAnswer(AnswerOptions{StoreDir: rs.Root(), RunID: "nowhere", InteractionID: "q1", Answer: "yes"}, &Printer{W: io.Discard, Format: OutputHuman})
	if err == nil || !strings.Contains(err.Error(), "interaction q1 not found in run nowhere: ") || !strings.Contains(err.Error(), "`iterion runs questions nowhere`") {
		t.Fatalf("RunAnswer on a missing run = %v", err)
	}
}

// TestAnswerToARunWithoutARecord: the questions of a run directory that holds
// no record are still judged. A blocking one is refused as a user's error that
// names `iterion resume`; an answer to an async one is recorded, and the
// command says that nothing delivers it.
func TestAnswerToARunWithoutARecord(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedAsyncQuestion(t, t.Context(), rs, "bare")
	if err := rs.WriteInteraction(t.Context(), &store.Interaction{ID: "gate", RunID: "bare", NodeID: "gate", RequestedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	answer := func(id string) error {
		return RunAnswer(AnswerOptions{StoreDir: rs.Root(), RunID: "bare", InteractionID: id, Answer: "yes"}, &Printer{W: io.Discard, Format: OutputHuman})
	}
	if err := answer("gate"); !errors.Is(err, ErrUserInput) || !strings.Contains(err.Error(), "resume --answer") {
		t.Fatalf("an answer to a blocking question = %v, want the user's error naming iterion resume", err)
	}
	if err := answer("q1"); !errors.Is(err, store.ErrRunNotFound) || !strings.HasPrefix(err.Error(), "answer recorded but run reload failed: ") {
		t.Fatalf("an answer to a run without a record = %v", err)
	}
	if in, err := rs.LoadInteraction(t.Context(), "bare", "q1"); err != nil || in.AnsweredAt == nil {
		t.Fatalf("the question reads %+v (%v), want it answered", in, err)
	}
}

// TestReportRefusesARunWhoseDeletionBegan: `iterion report` writes no report of
// a run being deleted, neither beside its record nor where --output says.
func TestReportRefusesARunWhoseDeletionBegan(t *testing.T) {
	d := failedDoorRun(t)
	beginDeletion(t, d.rs, doorRunID)
	elsewhere := filepath.Join(t.TempDir(), "report.md")
	for _, tc := range []struct {
		format OutputFormat
		output string
	}{{OutputHuman, ""}, {OutputHuman, elsewhere}, {OutputJSON, ""}} {
		var out bytes.Buffer
		err := RunReport(ReportOptions{RunID: doorRunID, StoreDir: d.rs.Root(), Output: tc.output}, &Printer{W: &out, Format: tc.format})
		requireDeletionRefusal(t, err, doorRunID, "no report is made")
		if out.Len() != 0 {
			t.Fatalf("the refused report printed %q", out.String())
		}
	}
	for _, path := range []string{elsewhere, filepath.Join(runDir(d.rs, doorRunID), "report.md")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused report wrote %s (%v)", path, err)
		}
	}
}

// clearLastRun files an issue whose last run is run id of rs, runs `iterion
// issue update --clear-last-run` on it, and returns its error and the pointer
// the board holds then.
func clearLastRun(t *testing.T, rs *store.FilesystemRunStore, id string) (string, error) {
	t.Helper()
	common := IssueCommonOptions{StoreDir: rs.Root()}
	board, _, err := openNativeStore(common)
	if err != nil {
		t.Fatal(err)
	}
	iss, err := board.Create(native.Issue{Title: "door", State: native.StateReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := board.SetLastRun(iss.ID, id, ""); err != nil {
		t.Fatal(err)
	}
	uerr := RunIssueUpdate(&Printer{W: io.Discard, Format: OutputHuman}, IssueUpdateOptions{IssueCommonOptions: common, IDOrPrefix: iss.ID, ClearLastRun: true})
	reopened, _, err := openNativeStore(common)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.LastRunID, uerr
}

// TestClearLastRunOfARunWhoseDeletionBegan: the pointer to a run being deleted
// is cleared once no engine can work on the run, a pause included. It is kept,
// and the operator told why, while the record reads as live or as nothing known,
// or while the run lock is held. A record that does not parse at all holds
// nothing, as without a deletion.
func TestClearLastRunOfARunWhoseDeletionBegan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		as    store.RunStatus
		after func(*testing.T, *store.FilesystemRunStore)
		kept  bool
	}{
		{name: "failed_resumable", as: store.RunStatusFailedResumable},
		{name: "cancelled", as: store.RunStatusCancelled},
		{name: "paused on a question", as: store.RunStatusPausedWaitingHuman},
		{name: "paused by its operator", as: store.RunStatusPausedOperator},
		{name: "running", as: store.RunStatusRunning, kept: true},
		{name: "queued", as: store.RunStatusQueued, kept: true},
		{name: "a status of another build", as: "hibernating", kept: true},
		{name: "a status that is no word", as: store.RunStatusCancelled, kept: true, after: func(t *testing.T, rs *store.FilesystemRunStore) {
			raw := bytes.Replace(runRecord(t, rs, "last"), []byte(`"status": "cancelled"`), []byte(`"status": 7`), 1)
			if err := os.WriteFile(filepath.Join(runDir(rs, "last"), store.FSRunDocument), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a record cut short", as: store.RunStatusRunning, after: func(t *testing.T, rs *store.FilesystemRunStore) {
			raw := runRecord(t, rs, "last")
			if err := os.WriteFile(filepath.Join(runDir(rs, "last"), store.FSRunDocument), raw[:len(raw)/2], 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "ended, its lock file free", as: store.RunStatusFailedResumable, after: func(t *testing.T, rs *store.FilesystemRunStore) {
			lock, err := rs.LockRun(t.Context(), "last")
			if err != nil {
				t.Fatal(err)
			}
			_ = lock.Unlock()
		}},
		{name: "ended, its lock held", as: store.RunStatusFailedResumable, kept: true, after: func(t *testing.T, rs *store.FilesystemRunStore) {
			lock, err := rs.LockRun(t.Context(), "last")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lock.Unlock() })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs, err := store.New(filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rs.CreateRun(t.Context(), "last", "wf", nil); err != nil {
				t.Fatal(err)
			}
			if tc.as != store.RunStatusRunning {
				restampStatus(t, rs, "last", store.RunStatusRunning, tc.as)
			}
			beginDeletion(t, rs, "last")
			if tc.after != nil {
				tc.after(t, rs)
			}
			_, lerr := os.Stat(filepath.Join(runDir(rs, "last"), ".lock"))
			pointer, err := clearLastRun(t, rs, "last")
			if !tc.kept {
				if err != nil || pointer != "" {
					t.Fatalf("the pointer is %q (%v), want it cleared: no engine can work on the run", pointer, err)
				}
				if _, aerr := os.Stat(filepath.Join(runDir(rs, "last"), ".lock")); errors.Is(lerr, os.ErrNotExist) && !errors.Is(aerr, os.ErrNotExist) {
					t.Fatalf("the probe left a lock file beside the tombstone (%v)", aerr)
				}
				return
			}
			if pointer != "last" {
				t.Fatalf("the pointer is %q (%v): the next dispatch starts a second run beside a possible engine", pointer, err)
			}
			if err == nil || !strings.Contains(err.Error(), "is being deleted, but an engine may still work on it") || !strings.Contains(err.Error(), "iterion runs prune") {
				t.Fatalf("the operator reads %v; want why the pointer is kept and the way out", err)
			}
		})
	}
}

// TestAutoResumeEndsOnARunWhoseDeletionBegan: the loop does not wait, nor
// re-drive the run: it returns the failure the run had, and says why in the
// log.
func TestAutoResumeEndsOnARunWhoseDeletionBegan(t *testing.T) {
	d := failedDoorRun(t)
	eng := d.engine(t)
	beginDeletion(t, d.rs, doorRunID)
	failure := &engine.RuntimeError{Code: engine.ErrCodeRateLimited, Message: "the failure of the run"}
	calls := d.x.calls
	var log bytes.Buffer
	got := autoResumeLoop(t.Context(), eng, d.rs, doorRunID, autoResumeConfig{MaxAttempts: 2, Retry: retrypolicy.Policy{MaxWait: "1ms"}}, failure, iterlog.New(iterlog.LevelInfo, &log))
	if got != error(failure) || d.x.calls != calls {
		t.Fatalf("the loop returned %v after %d node(s), want the run's own failure and none", got, d.x.calls-calls)
	}
	requireDeletionText(t, log.String(), doorRunID, "it is not resumed")
	if strings.Contains(log.String(), "waiting") {
		t.Fatalf("the loop waited to resume a run being deleted: %s", log.String())
	}
}

// answerOnTerminal makes stdin a terminal on which the operator types line,
// and returns what is printed on stderr.
func answerOnTerminal(t *testing.T, line string) (stderr func() string) {
	t.Helper()
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal here: %v", err)
	}
	errFile, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	stdin, oldErr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = tty, errFile
	t.Cleanup(func() {
		os.Stdin, os.Stderr = stdin, oldErr
		_, _, _ = errFile.Close(), tty.Close(), master.Close()
	})
	if _, err := master.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
	return func() string {
		raw, err := os.ReadFile(errFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
}

// TestInteractiveAnswerRefusesARunWhoseDeletionBegan: the operator at a
// terminal is told that the question can no longer be answered, and is not
// prompted for it.
func TestInteractiveAnswerRefusesARunWhoseDeletionBegan(t *testing.T) {
	d := pausedDoorRun(t)
	eng := d.engine(t)
	beginDeletion(t, d.rs, doorRunID)
	stderr := answerOnTerminal(t, "yes")
	err := runInteractiveResumeLoop(t.Context(), eng, d.rs, doorRunID, false, engine.ErrRunPaused)
	requireDeletionRefusal(t, err, doorRunID, "launch a new run")
	if got := stderr(); strings.Contains(got, "Human input required") {
		t.Fatalf("the operator is prompted for an answer no run can take: %s", got)
	}
}

// TestPausedOutcomeOfARunWhoseDeletionBegan: a pause whose run is being deleted
// is reported with the reason nobody can answer it, never with its question or
// the command to resume it. The exit stays the pause's.
func TestPausedOutcomeOfARunWhoseDeletionBegan(t *testing.T) {
	d := pausedDoorRun(t)
	reports := map[string]func(*Printer) error{
		"run": func(p *Printer) error {
			return reportRunOutcome(p, d.rs, doorRunID, d.rs.Root(), d.opts.File, engine.ErrRunPaused, map[string]any{"run_id": doorRunID})
		},
		"resume": func(p *Printer) error {
			return reportResumeOutcome(p, d.rs, doorRunID, engine.ErrRunPaused, map[string]any{"run_id": doorRunID})
		},
	}
	show := func(name string, format OutputFormat) string {
		t.Helper()
		var out bytes.Buffer
		if err := reports[name](&Printer{W: &out, Format: format}); err != nil {
			t.Fatalf("%s: a pause is reported as the error %v", name, err)
		}
		return out.String()
	}
	for name := range reports {
		if human := show(name, OutputHuman); !strings.Contains(human, "THE DRAFT") || name == "run" && !strings.Contains(human, "iterion resume") || strings.Contains(human, "Error:") {
			t.Fatalf("fixture: %s reports a live pause as %q", name, human)
		}
	}
	beginDeletion(t, d.rs, doorRunID)
	for name := range reports {
		human := show(name, OutputHuman)
		requireDeletionText(t, human, doorRunID, "launch a new run")
		if !strings.Contains(human, "PAUSED") || strings.Contains(human, "THE DRAFT") || strings.Contains(human, "iterion resume") {
			t.Fatalf("%s reports the pause of a run being deleted as %q", name, human)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(show(name, OutputJSON)), &got); err != nil {
			t.Fatal(err)
		}
		reason, _ := got["error"].(string)
		requireDeletionText(t, reason, doorRunID, "launch a new run")
		if _, asks := got["interaction_id"]; asks || got["questions"] != nil || got["status"] != "paused_waiting_human" {
			t.Fatalf("%s --json reports the pause of a run being deleted as %v", name, got)
		}
	}
}

// TestSubbotOfARunWhoseDeletionBeganIsNotLaunched: a sub-bot node of a run
// being deleted births no child, which would outlive its parent.
func TestSubbotOfARunWhoseDeletionBeganIsNotLaunched(t *testing.T) {
	st, run, dir := reviewParentAdapter(t)
	rs := st.(*store.FilesystemRunStore)
	parent, err := rs.CreateRun(t.Context(), "parent", "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	beginDeletion(t, rs, parent.ID)
	_, err = run(boundLegacySubbotFixture(t, t.Context(), parent.ID), engine.SubbotRequest{Source: "child.bot", ParentRunID: parent.ID, NodeID: "child", ReattachKey: "child", WorkDir: dir})
	requireDeletionRefusal(t, err, parent.ID, "its sub-bot child.bot is not launched")
	entries, err := os.ReadDir(filepath.Join(rs.Root(), store.FSRunsDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the store holds %v (%v), want the parent alone", entries, err)
	}
}

// lastParentRead fails, with err, the last read of run parent a sub-bot launch
// makes before the child's birth: the third, after its trust and its recorded
// child.
type lastParentRead struct {
	store.RunStore
	reads int
	err   error
}

func (s *lastParentRead) Unwrap() store.RunStore { return s.RunStore }

func (s *lastParentRead) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if id == "parent" {
		if s.reads++; s.reads == 3 {
			return nil, s.err
		}
	}
	return s.RunStore.LoadRun(ctx, id)
}

// TestSubbotLaunchOnAParentItCannotReadAgain: a parent whose record is gone at
// that read launches its child without its execution context; any other failure
// is returned, and no child is born.
func TestSubbotLaunchOnAParentItCannotReadAgain(t *testing.T) {
	unreadable := errors.New("the disk does not answer")
	for _, err := range []error{store.ErrRunNotFound, unreadable} {
		t.Run(err.Error(), func(t *testing.T) {
			st, _, dir := reviewParentAdapter(t)
			if _, err := st.CreateRun(t.Context(), "parent", "parent", nil); err != nil {
				t.Fatal(err)
			}
			run := subbotRunnerForCLI(filepath.Join(dir, "parent.bot"), st.Root(), &lastParentRead{RunStore: st, err: err}, iterlog.Nop(), RunOptions{Sandbox: "none"})
			_, got := run(boundLegacySubbotFixture(t, t.Context(), "parent"), engine.SubbotRequest{Source: "child.bot", ParentRunID: "parent", NodeID: "child", ReattachKey: "child", WorkDir: dir})
			ids, lerr := st.ListRuns(t.Context())
			if lerr != nil {
				t.Fatal(lerr)
			}
			if errors.Is(err, unreadable) {
				if !errors.Is(got, unreadable) || !strings.Contains(got.Error(), `load parent "parent" execution context: `) || len(ids) != 1 {
					t.Fatalf("the launch returned %v beside runs %v, want the read's failure and no child", got, ids)
				}
				return
			}
			if got != nil || len(ids) != 2 {
				t.Fatalf("the launch returned %v beside runs %v, want the child finished", got, ids)
			}
		})
	}
}

// pruneJSON runs `iterion runs prune --json` over f and decodes its result.
func pruneJSON(t *testing.T, f *pruneTestFixture, opts PruneOptions) PruneResult {
	t.Helper()
	opts.StoreDir, opts.OlderThan = f.dir, 24*time.Hour
	if opts.Now == nil {
		opts.Now = func() time.Time { return f.now }
	}
	var out bytes.Buffer
	if err := RunPrune(opts, &Printer{W: &out, Format: OutputJSON}); err != nil {
		t.Fatalf("RunPrune: %v", err)
	}
	var res PruneResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v\n%s", err, out.String())
	}
	return res
}

func prunedIDs(res PruneResult) []string {
	ids := make([]string, 0, len(res.Pruned))
	for _, r := range res.Pruned {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestPruneLeavesARunDeletedSinceItsListing: a run another command deletes
// between the listing and its read is no directory for the operator to inspect
// by hand, and is neither scanned nor pruned by this sweep.
func TestPruneLeavesARunDeletedSinceItsListing(t *testing.T) {
	for name, deletes := range map[string]func(*testing.T, *pruneTestFixture){
		"begun":    func(t *testing.T, f *pruneTestFixture) { beginDeletion(t, f.store, "b") },
		"finished": func(t *testing.T, f *pruneTestFixture) { mustDelete(t, f.store, "b") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPruneFixture(t)
			f.seedRun(t, "a", store.RunStatusFinished, 48*time.Hour)
			f.seedRun(t, "b", store.RunStatusFinished, 48*time.Hour)
			// The sweep asks the time once it has read a, before it reads b.
			done := false
			res := pruneJSON(t, f, PruneOptions{Now: func() time.Time {
				if !done {
					done = true
					deletes(t, f)
				}
				return f.now
			}})
			if len(res.Unreadable) != 0 || res.Scanned != 1 || !slices.Equal(prunedIDs(res), []string{"a"}) {
				t.Fatalf("scanned %d, pruned %v, unreadable %v; want a alone", res.Scanned, prunedIDs(res), res.Unreadable)
			}
		})
	}
}

func mustDelete(t *testing.T, rs *store.FilesystemRunStore, id string) {
	t.Helper()
	if err := rs.DeleteRun(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

// TestPruneLeavesARunDeletedSinceItsScan: a run another command deletes between
// the scan and its delete is not counted by this sweep, which goes on to the
// next one. While that deletion has not finished, the sweep takes nothing of
// the run away: a resumed engine may hold it.
func TestPruneLeavesARunDeletedSinceItsScan(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deletes func(*testing.T, *pruneTestFixture)
		stands  bool
	}{
		{"begun", func(t *testing.T, f *pruneTestFixture) { beginDeletion(t, f.store, "a") }, true},
		{"begun on a resumed run", func(t *testing.T, f *pruneTestFixture) {
			restampStatus(t, f.store, "a", store.RunStatusFailedResumable, store.RunStatusRunning)
			beginDeletion(t, f.store, "a")
		}, true},
		{"finished", func(t *testing.T, f *pruneTestFixture) { mustDelete(t, f.store, "a") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPruneFixture(t)
			f.seedRun(t, "a", store.RunStatusFailedResumable, 72*time.Hour)
			f.seedRun(t, "b", store.RunStatusFailedResumable, 48*time.Hour)
			res := pruneJSON(t, f, PruneOptions{Statuses: []string{"failed_resumable"}, beforeDelete: func(id string) {
				if id == "a" {
					tc.deletes(t, f)
				}
			}})
			if !slices.Equal(prunedIDs(res), []string{"b"}) || res.PrunedCount != 1 || res.SkippedCount != 1 || len(res.Refused) != 0 {
				t.Fatalf("pruned %v (count %d), skipped %d, refused %v; want b alone", prunedIDs(res), res.PrunedCount, res.SkippedCount, res.Refused)
			}
			if tc.stands {
				runRecord(t, f.store, "a")
			}
		})
	}
}

// TestTheWayOutOfAHeldTicketFinishesTheDeletionAlone runs the command that the
// refused --clear-last-run prints, as it prints it and from another directory:
// the deletion is finished and said to be, an ended run of the same age is
// kept, and the ticket is free.
func TestTheWayOutOfAHeldTicketFinishesTheDeletionAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	rs, err := store.New("my store")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.Abs("my store")
	if err != nil {
		t.Fatal(err)
	}
	f := &pruneTestFixture{dir: dir, store: rs, now: time.Now().UTC()}
	f.seedRun(t, "bystander", store.RunStatusFinished, 72*time.Hour)
	f.seedRun(t, "last", store.RunStatusRunning, 72*time.Hour)
	beginDeletion(t, rs, "last")
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(runDir(rs, "last"), store.FSRunDeletionMarker), old, old); err != nil {
		t.Fatal(err)
	}
	_, refusal := clearLastRun(t, rs, "last")
	warning, printed, _ := strings.Cut(fmt.Sprint(refusal), "`iterion runs prune ")
	if !strings.Contains(warning, "once no process executes a run that was deleted, or is being") {
		t.Errorf("UNWARNED: the command takes away what stops an engine: %v", refusal)
	}
	printed, _, _ = strings.Cut(printed, "`")
	options, at, ok := strings.Cut(printed, " --store-dir ")
	if !ok || at != shellQuote(dir) {
		t.Fatalf("WRONG_STORE: the refusal prints %q, want a command on %s: %v", printed, dir, refusal)
	}
	opts, flags := PruneOptions{StoreDir: dir}, flag.NewFlagSet("prune", flag.ContinueOnError)
	flags.DurationVar(&opts.OlderThan, "older-than", 720*time.Hour, "")
	flags.IntVar(&opts.KeepLast, "keep-last", 0, "")
	if err := flags.Parse(strings.Fields(options)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	rs, err = store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	if err := RunPrune(opts, &Printer{W: &said, Format: OutputHuman}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runDir(rs, "last")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DELETION_UNFINISHED by %q (%v)", printed, err)
	}
	if !strings.Contains(said.String(), "the markers of 1 deletion(s)") {
		t.Errorf("NOT_SAID: the sweep prints %q", said.String())
	}
	if _, err := rs.LoadRun(t.Context(), "bystander"); err != nil {
		t.Errorf("BYSTANDER_DELETED by %q: %v", printed, err)
	}
	if pointer, err := clearLastRun(t, rs, "last"); err != nil || pointer != "" {
		t.Errorf("TICKET_HELD by %q (%v)", pointer, err)
	}
}

// TestPruneFinishesADeletionPastTheHorizon: a deletion that stopped is finished
// by the sweep once its marker is older than --older-than, counted once, as a
// tombstone; a younger one is left as it is.
func TestPruneFinishesADeletionPastTheHorizon(t *testing.T) {
	f := newPruneFixture(t)
	f.seedRun(t, "a", store.RunStatusFinished, 72*time.Hour)
	beginDeletion(t, f.store, "a")
	if res := pruneJSON(t, f, PruneOptions{}); res.Scanned != 0 || res.PrunedCount != 0 || res.TombstonesReaped != 0 {
		t.Fatalf("a deletion just begun: scanned %d, pruned %d, reaped %d; want it left", res.Scanned, res.PrunedCount, res.TombstonesReaped)
	}
	runRecord(t, f.store, "a")
	old := f.now.Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(runDir(f.store, "a"), store.FSRunDeletionMarker), old, old); err != nil {
		t.Fatal(err)
	}
	if res := pruneJSON(t, f, PruneOptions{}); res.Scanned != 0 || res.PrunedCount != 0 || res.TombstonesReaped != 1 {
		t.Fatalf("a deletion past the horizon: scanned %d, pruned %d, reaped %d; want it finished and counted once", res.Scanned, res.PrunedCount, res.TombstonesReaped)
	}
	if _, err := os.Stat(runDir(f.store, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sweep left the run's directory (%v)", err)
	}
}

// TestPruneLeavesARunDeletedSinceItsReread: another command's delete finishes
// between the sweep's fresh read and its own delete, which waits for it on the
// scratch lock both take. The run is that command's to count, and the sweep
// goes on.
func TestPruneLeavesARunDeletedSinceItsReread(t *testing.T) {
	f := newPruneFixture(t)
	f.seedRun(t, "a", store.RunStatusFinished, 72*time.Hour)
	f.seedRun(t, "b", store.RunStatusFinished, 48*time.Hour)
	reread := filepath.Join(f.dir, ".run-write-locks", "a")
	other := make(chan error, 1)
	res := pruneJSON(t, f, PruneOptions{beforeDelete: func(id string) {
		if id != "a" {
			return
		}
		var held []store.RunLock
		for i := range 64 {
			l, err := store.AcquireFileLock(filepath.Join(f.dir, ".codemode-scratch-locks", fmt.Sprintf("%02x.lock", i)), "scratch")
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, l)
		}
		// The fresh read opens this lock file again.
		if err := os.Remove(reread); err != nil {
			t.Fatal(err)
		}
		go func() {
			defer func() {
				for _, l := range held {
					_ = l.Unlock()
				}
			}()
			for start := time.Now(); ; time.Sleep(time.Millisecond) {
				if _, err := os.Stat(reread); err == nil {
					break
				}
				if time.Since(start) > 30*time.Second {
					other <- errors.New("fixture: the sweep never read the run again")
					return
				}
			}
			time.Sleep(200 * time.Millisecond)
			other <- errors.Join(
				os.WriteFile(filepath.Join(runDir(f.store, "a"), store.FSRunDeletionMarker), nil, 0o600),
				os.Remove(filepath.Join(runDir(f.store, "a"), store.FSRunDocument)))
		}()
	}})
	if err := <-other; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prunedIDs(res), []string{"b"}) || len(res.Refused) != 0 {
		t.Fatalf("pruned %v, refused %v; want b alone", prunedIDs(res), res.Refused)
	}
}

// TestPruneRefusesARunBornAgainSinceItsScan: the age and the status the scan
// judged are not those of another run born under the ID since. The sweep keeps
// that run and reports it.
func TestPruneRefusesARunBornAgainSinceItsScan(t *testing.T) {
	f := newPruneFixture(t)
	f.seedRun(t, "a", store.RunStatusFinished, 72*time.Hour)
	f.seedRun(t, "b", store.RunStatusFinished, 48*time.Hour)
	res := pruneJSON(t, f, PruneOptions{beforeDelete: func(id string) {
		if id != "a" {
			return
		}
		mustDelete(t, f.store, "a")
		if n, err := f.store.PruneDeletionMarkers(t.Context(), time.Now().Add(time.Hour)); err != nil || n != 1 {
			t.Fatalf("fixture: reaped %d (%v)", n, err)
		}
		f.seedRun(t, "a", store.RunStatusFinished, 0)
	}})
	if !slices.Equal(prunedIDs(res), []string{"b"}) || !slices.Equal(res.Refused, []string{"a"}) {
		t.Fatalf("pruned %v, refused %v; want b pruned and the successor of a refused", prunedIDs(res), res.Refused)
	}
	runRecord(t, f.store, "a")
}
