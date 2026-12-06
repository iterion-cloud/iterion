package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

const subbotFlooredParent = `schema vout:
  validated: bool
  echoed: string

subbot run_ticket:
  source: "../floored-child/main.bot"
  with { ticket: "T-1" }
  output: vout

workflow parent:
  entry: run_ticket
  run_ticket -> done when validated
  run_ticket -> fail
`

// flooredSubbotFixture is a parent beside a child bundle of its OWN — the
// shape the runner's guard did not reach, a `child.bot` sibling sharing the
// parent's bundle having been guarded at the parent's launch — whose manifest
// declares the given `requires.iterion` floor (empty = none).
func flooredSubbotFixture(t *testing.T, requires string) (dir, parentDir string) {
	t.Helper()
	dir = t.TempDir()
	parentDir = filepath.Join(dir, "parent")
	childDir := filepath.Join(dir, "floored-child")
	writeSubbotFixture(t, parentDir, "main.bot", subbotFlooredParent)
	writeSubbotFixture(t, childDir, "main.bot", subbotTestChild)
	manifest := "name: floored-child\nversion: 1.0.0\n"
	if requires != "" {
		manifest += "requires:\n  iterion: \"" + requires + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(childDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, parentDir
}

// childRuns loads every run of the store but the parent's.
func childRuns(t *testing.T, st store.RunStore, ctx context.Context, parentRunID string) []*store.Run {
	t.Helper()
	ids, err := st.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var runs []*store.Run
	for _, id := range ids {
		if id == parentRunID {
			continue
		}
		run, err := st.LoadRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, run)
	}
	return runs
}

// A subbot child that opens a bundle of its own meets the runner's engine gate
// where it is opened, as the parent's own bundle did at launch: on a build
// that carries no orderable version a floored child is refused — the refusal
// naming the child, its floor, the build and the escape hatch — unless the
// hatch is set, and a child declaring no floor runs. A refused child is never
// recorded as a run, and the parent's document is left to its engine.
func TestSubbotRunner_GuardsTheChildsOwnBundle(t *testing.T) {
	for _, tc := range []struct {
		name, build, hatch, requires string
		refused, unorderable         bool
	}{
		{"a floored child on a dev build is refused", "dev", "", ">= 3.112.14", true, true},
		{"a floored child on a prerelease build is refused", "v8.0.0-rc.1+abc123def456", "", ">= 3.112.14", true, true},
		{"a floored child on a build below the floor is refused", "v3.112.7", "", ">= 3.112.14", true, false},
		{"the escape hatch lets a floored child run", "dev", "1", ">= 3.112.14", false, false},
		{"a child declaring no floor runs on a dev build", "dev", "", "", false, false},
		{"a floor the build meets runs", "v3.112.14", "", ">= 3.112.14", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinEngineBuild(t, tc.build)
			t.Setenv(AllowUnorderedBuildEnv, tc.hatch)
			r, st := subbotTestRunner(t)
			dir, parentDir := flooredSubbotFixture(t, tc.requires)
			ctx := store.WithIdentity(context.Background(), "t1", "u1")
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
			storetest.SeedParentRun(t, r.cfg.Store, msg.RunID)

			out, err := r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())(boundLegacySubbotFixture(t, ctx, msg.RunID), runtime.SubbotRequest{
				Source: "../floored-child/main.bot", ParentRunID: msg.RunID, NodeID: "run_ticket", ReattachKey: "run_ticket",
			})

			children := childRuns(t, st, ctx, msg.RunID)
			parent, lerr := st.LoadRun(ctx, msg.RunID)
			if lerr != nil {
				t.Fatal(lerr)
			}
			if !tc.refused {
				if err != nil {
					t.Fatalf("the child did not run: %v", err)
				}
				if v, _ := out["validated"].(bool); !v {
					t.Fatalf("child output = %v, want validated=true", out)
				}
				if len(children) != 1 || children[0].ParentRunID != msg.RunID || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run linked to the parent, got %s", runsShape(children))
				}
				return
			}
			if !errors.Is(err, ErrBotRequiresNewerEngine) || errors.Is(err, ErrEngineBuildUnorderable) != tc.unorderable {
				t.Fatalf("subbot runner err = %v, want the engine-floor refusal of the child's bundle (unorderable: %v)", err, tc.unorderable)
			}
			// The engine records a node failure under its RuntimeError's code:
			// anything but this one lands on the parent as EXECUTION_FAILED.
			if code := runtime.ClassifyError(err); code != runtime.ErrCodeBotRequiresNewerEngine {
				t.Fatalf("the refusal classifies as %s, want BOT_REQUIRES_NEWER_ENGINE", code)
			}
			text := err.Error()
			for _, want := range []string{"floored-child", ">= 3.112.14", tc.build} {
				if !strings.Contains(text, want) {
					t.Fatalf("refusal = %q, want it to name %q", text, want)
				}
			}
			if namesHatch := strings.Contains(text, AllowUnorderedBuildEnv); namesHatch != tc.unorderable {
				t.Fatalf("refusal = %q: names the escape hatch %v, want %v", text, namesHatch, tc.unorderable)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %s behind: the refusal comes before any child run is recorded", runsShape(children))
			}
			// The child has no run to carry a verdict, and the parent's is
			// its engine's to settle: the guard writes on neither.
			if parent.Status != store.RunStatusRunning || parent.Error != "" || parent.FailureCode != "" {
				t.Fatalf("the child's refusal wrote on the parent: %s %q %q", parent.Status, parent.FailureCode, parent.Error)
			}
		})
	}
}

// TestPodEngine_SettlesARefusedChildOnTheParent: driven through the parent's
// engine, the child's refusal is the parent's subbot node failure, recorded
// under BOT_REQUIRES_NEWER_ENGINE with the child's floor, this build and the
// way out in the parent's error — the delivery is acked, never redelivered,
// and its log line names the hatch. No terminal verdict is written under the
// engine: one written there is overwritten by this settlement. With the hatch
// set, the parent reaches done through its child.
func TestPodEngine_SettlesARefusedChildOnTheParent(t *testing.T) {
	for _, tc := range []struct {
		name, hatch string
		refused     bool
	}{
		{"a floored child on a dev build fails its parent, acked", "", true},
		{"the escape hatch lets the parent reach done through its child", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinEngineBuild(t, "dev")
			t.Setenv(AllowUnorderedBuildEnv, tc.hatch)
			r, st := subbotTestRunner(t)
			dir, parentDir := flooredSubbotFixture(t, ">= 3.112.14")
			parentPath := filepath.Join(parentDir, "main.bot")
			wf, hash, err := runview.CompileWorkflowWithHash(parentPath, "", store.RunTrustDefault)
			if err != nil {
				t.Fatalf("compile parent: %v", err)
			}
			ctx := store.WithIdentity(context.Background(), "t1", "u1")
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent", WorkflowHash: hash}
			exec, usage, err := r.buildExecutor(preparedRunnerFixture(t, ctx, r, msg.RunID), msg, wf, dir, iterlog.Nop(), nil, nil)
			if err != nil {
				t.Fatalf("buildExecutor: %v", err)
			}
			defer closeExecutor(exec)
			eng := runtime.New(wf, st, exec,
				runtime.WithLogger(iterlog.Nop()), runtime.WithWorkflowHash(hash), runtime.WithWorkDir(dir),
				runtime.WithSandboxOverride("none"), runtime.WithEventObserver(usage.observe),
				runtime.WithSubbotRunner(r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())))
			runErr := eng.Run(ctx, msg.RunID, nil)

			run, err := st.LoadRun(ctx, msg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			children := childRuns(t, st, ctx, msg.RunID)
			if !tc.refused {
				if runErr != nil || run.Status != store.RunStatusFinished {
					t.Fatalf("parent = %s (%v), want finished: the hatch is set and the child declares the same floor", run.Status, runErr)
				}
				if len(children) != 1 || children[0].Status != store.RunStatusFinished {
					t.Fatalf("want one finished child run, got %s", runsShape(children))
				}
				return
			}
			if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("parent = %s/%s, want failed_resumable/BOT_REQUIRES_NEWER_ENGINE", run.Status, run.FailureCode)
			}
			for _, want := range []string{"floored-child", ">= 3.112.14", AllowUnorderedBuildEnv} {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("parent error = %q, want it to name %q", run.Error, want)
				}
			}
			if strings.Contains(run.Error, "bump the runner image") || strings.Contains(run.Error, "upgrade the engine") {
				t.Fatalf("parent error = %q: names a newer image as the remedy of a build that cannot be ordered against the floor", run.Error)
			}
			if n := runFailedEvents(t, st, msg.RunID); n != 1 {
				t.Fatalf("the parent's timeline holds %d run_failed events, want the engine's one", n)
			}
			if len(children) != 0 {
				t.Fatalf("a refused child left %s behind", runsShape(children))
			}
			outcome := classifyExecResult(runErr, msg.RunID)
			if outcome.action != actionAck || outcome.finalStatus != "bot_requires_newer_engine" || outcome.op != "ack-bot-requires-newer-engine" {
				t.Fatalf("classified as %s/%s/%v, want bot_requires_newer_engine/ack-bot-requires-newer-engine/ack: a redelivery would reach the same child, the same build and the same verdict", outcome.finalStatus, outcome.op, outcome.action)
			}
			var logged strings.Builder
			logAt(iterlog.New(iterlog.LevelError, &logged), outcome.level, outcome.logFmt, outcome.logArgs...)
			if line := logged.String(); !strings.Contains(line, AllowUnorderedBuildEnv) || strings.Contains(line, "bump the runner image") {
				t.Fatalf("delivery log line = %q, want the escape hatch named and no image to bump", line)
			}
		})
	}
}

func runsShape(runs []*store.Run) string {
	parts := make([]string, 0, len(runs))
	for _, run := range runs {
		parts = append(parts, fmt.Sprintf("%s (parent %s, %s/%s)", run.ID, run.ParentRunID, run.Status, run.FailureCode))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
