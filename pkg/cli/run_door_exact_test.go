//go:build iterion_exact

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	engine "github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The commands of pkg/cli that read a run through the read door (Exact P5e,
// #3952), asked about a run born Exact × Incarnation, which a bare LoadRun
// refuses (store.ErrRunDataBindingRequired) and whose streams and writes the
// store refuses unbound: put back on a bare read, or with the binding dropped
// before its next access, the command fails here. What each decides for a run
// being deleted is in run_door_test.go. The tests hold the process-wide
// exact-births grant (exactEverywhere): none calls t.Parallel.

// requireExactDoorRun fails unless d's run is Exact and a bare read refuses it.
func requireExactDoorRun(t *testing.T, d *doorRun) *doorRun {
	t.Helper()
	requireExactBirth(t, observeStoreRun(t, d.rs.Root(), doorRunID))
	if _, err := d.rs.LoadRun(t.Context(), doorRunID); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare LoadRun of the Exact run = %v, want ErrRunDataBindingRequired", err)
	}
	return d
}

func exactFailedDoorRun(t *testing.T) *doorRun {
	t.Helper()
	exactEverywhere(t)
	return requireExactDoorRun(t, failedDoorRun(t))
}

func exactPausedDoorRun(t *testing.T) *doorRun {
	t.Helper()
	exactEverywhere(t)
	return requireExactDoorRun(t, pausedDoorRun(t))
}

func requireDoorRunFinished(t *testing.T, d *doorRun) {
	t.Helper()
	if r := observeStoreRun(t, d.rs.Root(), doorRunID); r.Status != store.RunStatusFinished {
		t.Fatalf("the Exact run is %s, want finished", r.Status)
	}
}

// TestResumeReadsAnExactRun: `iterion resume` resumes an Exact run to its end,
// one it promotes from a stale running first included.
func TestResumeReadsAnExactRun(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "failed", true: "stale running"}[stale], func(t *testing.T) {
			d := exactFailedDoorRun(t)
			if stale {
				restampStatus(t, d.rs, doorRunID, store.RunStatusFailedResumable, store.RunStatusRunning)
			}
			err := RunResumeWithFile(t.Context(), d.opts.File, ResumeOptions{RunID: doorRunID, StoreDir: d.rs.Root(), ForceStale: stale, Sandbox: "none", Executor: d.x}, &Printer{W: io.Discard, Format: OutputHuman})
			if err != nil {
				t.Fatalf("resume of an Exact run: %v", err)
			}
			requireDoorRunFinished(t, d)
		})
	}
}

// TestAutoResumeReadsAnExactRun: from a context that carries no binding, the
// loop re-drives an Exact run to its end and records the attempt on it.
func TestAutoResumeReadsAnExactRun(t *testing.T) {
	d := exactFailedDoorRun(t)
	err := autoResumeLoop(t.Context(), d.engine(t), d.rs, doorRunID, autoResumeConfig{MaxAttempts: 1, Retry: retrypolicy.Policy{MaxWait: "1ms"}}, &engine.RuntimeError{Code: engine.ErrCodeRateLimited, Message: "spent"}, iterlog.Nop())
	if err != nil {
		t.Fatalf("auto-resume of an Exact run: %v", err)
	}
	requireDoorRunFinished(t, d)
	bound, _, err := store.ObserveRun(t.Context(), d.rs, doorRunID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := d.rs.LoadEvents(bound, doorRunID)
	if err != nil || !slices.ContainsFunc(events, func(e *store.Event) bool { return e.Type == store.EventRunAutoResumed }) {
		t.Fatalf("the timeline of the Exact run holds no auto-resume (%v)", err)
	}
}

// TestInteractiveAnswerReadsAnExactRun: from a context that carries no
// binding, the operator at a terminal answers an Exact run's question and the
// run ends.
func TestInteractiveAnswerReadsAnExactRun(t *testing.T) {
	d := exactPausedDoorRun(t)
	eng := d.engine(t)
	stderr := answerOnTerminal(t, "yes")
	if err := runInteractiveResumeLoop(t.Context(), eng, d.rs, doorRunID, false, engine.ErrRunPaused); err != nil {
		t.Fatalf("interactive answer of an Exact run: %v\n%s", err, stderr())
	}
	requireDoorRunFinished(t, d)
}

// TestPausedOutcomeReadsAnExactRun: the outcome of an Exact run's pause holds
// its node and its question.
func TestPausedOutcomeReadsAnExactRun(t *testing.T) {
	d := exactPausedDoorRun(t)
	var out bytes.Buffer
	if err := reportRunOutcome(&Printer{W: &out, Format: OutputJSON}, d.rs, doorRunID, d.rs.Root(), "", engine.ErrRunPaused, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Node      string         `json:"node_id"`
		Questions map[string]any `json:"questions"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Node != "gate" || got.Questions["verdict"] != "THE DRAFT" {
		t.Fatalf("the pause of an Exact run is reported as %s", out.String())
	}
}

// TestAnswerReadsAnExactRun: `iterion runs answer` records the answer on an
// Exact run's question and queues it for the node that asked.
func TestAnswerReadsAnExactRun(t *testing.T) {
	d := exactFailedDoorRun(t)
	bound, _, err := store.ObserveRun(t.Context(), d.rs, doorRunID)
	if err != nil {
		t.Fatal(err)
	}
	seedAsyncQuestion(t, bound, d.rs, doorRunID)
	if err := RunAnswer(AnswerOptions{StoreDir: d.rs.Root(), RunID: doorRunID, InteractionID: "q1", Answer: "yes"}, &Printer{W: io.Discard, Format: OutputHuman}); err != nil {
		t.Fatalf("answer to an Exact run: %v", err)
	}
	in, err := d.rs.LoadInteraction(bound, doorRunID, "q1")
	if err != nil || in.AnsweredAt == nil {
		t.Fatalf("the question reads %+v (%v), want it answered", in, err)
	}
	queued, err := d.rs.LoadPendingQueuedMessages(bound, doorRunID)
	if err != nil || len(queued) != 1 || queued[0].NodeID != "work" || queued[0].InteractionID != "q1" {
		t.Fatalf("the inbox of the Exact run holds %+v (%v), want the answer", queued, err)
	}
	events, err := d.rs.LoadEvents(bound, doorRunID)
	if err != nil || !slices.ContainsFunc(events, func(e *store.Event) bool { return e.Type == store.EventInteractionAnswered }) {
		t.Fatalf("the timeline of the Exact run holds no answer (%v)", err)
	}
}

// TestAnExactRunTakesAnswersThatAreNotUTF8: `iterion resume --answer` and
// `iterion runs answer` are given the bytes their terminal sends. An Exact run
// holds the text a legacy record reads back, and refuses neither command.
func TestAnExactRunTakesAnswersThatAreNotUTF8(t *testing.T) {
	const typed, held = "d\xe9j\xe0 vu", "d\ufffdj\ufffd vu"
	quiet := &Printer{W: io.Discard, Format: OutputHuman}
	for _, c := range []struct {
		name, question, key string
		run                 func(*testing.T) *doorRun
		answer              func(*doorRun) error
	}{
		{"a gate", "", "verdict", exactPausedDoorRun, func(d *doorRun) error {
			return RunResumeWithFile(t.Context(), d.opts.File, ResumeOptions{RunID: doorRunID, StoreDir: d.rs.Root(), Answers: map[string]string{"verdict": typed}, Sandbox: "none", Executor: d.x}, quiet)
		}},
		{"an async question", "q1", delegate.AskUserQuestionKey, exactFailedDoorRun, func(d *doorRun) error {
			return RunAnswer(AnswerOptions{StoreDir: d.rs.Root(), RunID: doorRunID, InteractionID: "q1", Answer: typed}, quiet)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := c.run(t)
			bound, r, err := store.ObserveRun(t.Context(), d.rs, doorRunID)
			if err != nil {
				t.Fatal(err)
			}
			if c.question == "" {
				c.question = r.Checkpoint.InteractionID
			} else {
				seedAsyncQuestion(t, bound, d.rs, doorRunID)
			}
			if err := c.answer(d); err != nil {
				t.Fatalf("the answer is refused: %v", err)
			}
			in, err := d.rs.LoadInteraction(bound, doorRunID, c.question)
			if err != nil || in.Answers[c.key] != held {
				t.Errorf("the question holds the answers %q (%v), want %q", in.Answers, err, held)
			}
		})
	}
}

// TestReportReadsAnExactRun: `iterion report` renders an Exact run's failure
// and its artifacts.
func TestReportReadsAnExactRun(t *testing.T) {
	d := exactFailedDoorRun(t)
	bound, _, err := store.ObserveRun(t.Context(), d.rs, doorRunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.rs.WriteArtifact(bound, &store.Artifact{RunID: doorRunID, NodeID: "work", Version: 0, Data: map[string]any{"summary": "THE SEALED ARTIFACT"}, WrittenAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "report.md")
	if err := RunReport(ReportOptions{RunID: doorRunID, StoreDir: d.rs.Root(), Output: path}, &Printer{W: io.Discard, Format: OutputHuman}); err != nil {
		t.Fatalf("report of an Exact run: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{doorRunID, "the node's work broke", "Run Started", "THE SEALED ARTIFACT"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("the report of an Exact run lacks %q:\n%s", want, raw)
		}
	}
}

// TestClearLastRunReadsAnExactRun: the pointer to an Exact run that is still
// running is kept.
func TestClearLastRunReadsAnExactRun(t *testing.T) {
	d := exactFailedDoorRun(t)
	restampStatus(t, d.rs, doorRunID, store.RunStatusFailedResumable, store.RunStatusRunning)
	pointer, err := clearLastRun(t, d.rs, doorRunID)
	if pointer != doorRunID || err == nil || !strings.Contains(err.Error(), "is still running") {
		t.Fatalf("the pointer to a running Exact run is %q (%v), want it kept", pointer, err)
	}
}

// TestRunTrustReadsAnExactRun: the trust an Exact run records lowers the launch
// that names it, and the launch goes on under its binding.
func TestRunTrustReadsAnExactRun(t *testing.T) {
	d := exactFailedDoorRun(t)
	bound, r, err := store.ObserveRun(t.Context(), d.rs, doorRunID)
	if err != nil {
		t.Fatal(err)
	}
	r.Trust = store.RunTrustFork
	if err := d.rs.SaveRun(bound, r); err != nil {
		t.Fatal(err)
	}
	ctx, trust, exists, err := cliRunTrust(t.Context(), store.Open(d.rs.Root()), doorRunID)
	if err != nil || !exists || trust != store.RunTrustFork {
		t.Fatalf("cliRunTrust of an Exact fork run = %q, exists %v, %v", trust, exists, err)
	}
	if b, ok := store.RunDataBindingFrom(ctx); !ok || b.Header().BirthID != r.BirthID {
		t.Fatalf("the launch goes on under the binding %+v (%v), want the run's own", b.Header(), ok)
	}
}

// exactDocumentForARunner is a managed runner's launch of run bg, and the Exact
// document its launcher left for it: the one this launch births, set back on
// disk as it was born.
func exactDocumentForARunner(t *testing.T) (opts RunOptions, state, record string) {
	t.Helper()
	exactEverywhere(t)
	opts, state = backgroundBirthLaunch(t)
	record = filepath.Join(state, store.FSRunsDir, "bg", store.FSRunDocument)
	var born []byte
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithLaunchPersistenceGuard(ctx, func(c context.Context, write func(context.Context) error) error {
		err := write(c)
		if err == nil {
			born, err = os.ReadFile(record)
			cancel()
		}
		return err
	})
	if err := RunRun(ctx, opts, &Printer{W: io.Discard, Format: OutputJSON}); !errors.Is(err, engine.ErrRunCancelled) || born == nil {
		t.Fatalf("fixture: the launch cancelled at its birth returned %v", err)
	}
	if err := store.WriteFileAtomic(record, born, 0o600); err != nil {
		t.Fatal(err)
	}
	r := observeStoreRun(t, state, "bg")
	requireExactBirth(t, r)
	if !r.Status.CanStartExecution() {
		t.Fatalf("fixture: the document set back is %s", r.Status)
	}
	return opts, state, record
}

// TestManagedRunnerClaimsAnExactRun: a managed runner handed the ID of an Exact
// document executes that document, and births no other run.
func TestManagedRunnerClaimsAnExactRun(t *testing.T) {
	opts, state, _ := exactDocumentForARunner(t)
	birth := observeStoreRun(t, state, "bg").BirthID
	cliBirthRun(t, opts)
	if got := observeStoreRun(t, state, "bg"); got.Status != store.RunStatusFinished || got.BirthID != birth {
		t.Fatalf("the claimed run reads %s, birth %s; want birth %s finished", got.Status, got.BirthID, birth)
	}
}

// TestManagedRunnerRefusesASuccessorOfTheRunItRead: another run born under the
// ID between two reads of the launch is refused by the second, and never
// executed in the place of the first.
func TestManagedRunnerRefusesASuccessorOfTheRunItRead(t *testing.T) {
	for n, before := range []string{"before the launch context", "before the claim"} {
		t.Run(before, func(t *testing.T) {
			opts, state, record := exactDocumentForARunner(t)
			birth := observeStoreRun(t, state, "bg").BirthID
			var successor []byte
			ctx := duringStoreCall(t, "RunRun", n, func() {
				raw, err := os.ReadFile(record)
				if err != nil {
					t.Fatal(err)
				}
				successor = bytes.ReplaceAll(raw, []byte(birth), []byte(strings.Repeat("0", len(birth))))
				if err := store.WriteFileAtomic(record, successor, 0o600); err != nil {
					t.Fatal(err)
				}
			})
			opts.Executor = &contextLaunchCloser{}
			if err := RunRun(ctx, opts, &Printer{W: io.Discard, Format: OutputJSON}); !errors.Is(err, store.ErrRunDataIdentityChanged) {
				t.Fatalf("the launch returned %v, want ErrRunDataIdentityChanged", err)
			}
			if after, err := os.ReadFile(record); err != nil || !bytes.Equal(after, successor) {
				t.Fatalf("the successor was written in the place of the run that was read (%v)", err)
			}
		})
	}
}

// TestExecutorIsBuiltForAnExactRunBoundByItsFormatAlone: the executor of an
// Exact run is built, under the run's binding, from a context that states its
// value format alone.
func TestExecutorIsBuiltForAnExactRunBoundByItsFormatAlone(t *testing.T) {
	d := exactFailedDoorRun(t)
	ctx, err := store.WithRunValueFormat(t.Context(), store.RunValueFormat{RunID: doorRunID, Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	opts := d.opts
	opts.Executor = nil
	wf, _, _, _, _, cleanup, err := resolveWorkflow(opts, store.RunTrustDefault)
	if cleanup != nil {
		defer func() { _ = cleanup() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	exec, err := buildRunExecutor(ctx, opts, tiersMatchTheEngine, wf, d.rs, lineage{runID: doorRunID}, d.rs.Root(), iterlog.Nop(), "", nil, "door", nil)
	if err != nil {
		t.Fatalf("the executor of an Exact run: %v", err)
	}
	if c, ok := exec.(io.Closer); ok {
		_ = c.Close()
	}
}

// TestPruneReadsAnExactRun: `iterion runs prune` scans an Exact run past the
// horizon and deletes it under its binding.
func TestPruneReadsAnExactRun(t *testing.T) {
	d := exactFailedDoorRun(t)
	f := &pruneTestFixture{dir: d.rs.Root(), store: d.rs, now: time.Now().Add(48 * time.Hour)}
	res := pruneJSON(t, f, PruneOptions{Statuses: []string{"failed_resumable"}})
	if len(res.Unreadable) != 0 || !slices.Equal(prunedIDs(res), []string{doorRunID}) {
		t.Fatalf("pruned %v, unreadable %v; want the Exact run pruned", prunedIDs(res), res.Unreadable)
	}
	if _, _, err := store.ObserveRun(t.Context(), d.rs, doorRunID); !store.RunAbsent(err) {
		t.Fatalf("the pruned Exact run reads %v, want it gone", err)
	}
}
