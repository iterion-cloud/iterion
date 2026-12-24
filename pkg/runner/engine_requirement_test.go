package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The production incident this file guards: a bot pushed as a platform
// override used builtins the runner's evaluator did not have. It COMPILED
// (a function call parses generically), then died at its first evaluation,
// and the auto-resume looped on a verdict that could never change.
//
// The runner now reads the bundle's declared engine floor before any node
// executes, and refuses: terminally for a launch with nothing behind it,
// resumable for a run with a checkpoint (floor_refusal_settlement_test.go).

// bundleRequiring writes a minimal bundle dir whose manifest carries the
// given `requires:` block (empty = none) and opens it.
func bundleRequiring(t *testing.T, requires string) *bundle.Bundle {
	t.Helper()
	dir := t.TempDir()
	manifest := "name: probe\nversion: 1.6.0\n"
	if requires != "" {
		manifest += "requires:\n  iterion: \"" + requires + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(dir, bundle.MainBotFile), []byte("workflow main:\n  entry: done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, bundle.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.OpenDir(dir)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	return b
}

// pinEngineBuild pins the build the guard compares against. `go test`
// binaries carry appinfo.Version = "dev", which is deliberately unorderable,
// so without this the guard would be permanently inconclusive under test.
func pinEngineBuild(t *testing.T, v string) {
	t.Helper()
	prev := engineBuild
	engineBuild = func() string { return v }
	t.Cleanup(func() { engineBuild = prev })
}

func requirementRun(t *testing.T, id string) store.RunStore {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(context.Background(), id, "main", nil); err != nil {
		t.Fatal(err)
	}
	return st
}

// A bundle whose manifest names an engine floor above this build is refused
// before any node executes, with the typed verdict on the run — TERMINAL for
// this launch, which has nothing to resume — not a generic execution failure
// a redelivery would replay.
func TestGuardEngineRequirement_RefusesABundleRequiringANewerEngine(t *testing.T) {
	pinEngineBuild(t, "v3.112.7+abc123def456")
	st := requirementRun(t, "run-req")
	ctx := context.Background()
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	msg := &queue.RunMessage{RunID: "run-req", WorkflowName: "main", BotID: "needy"}

	err := r.guardEngineRequirement(ctx, msg, bundleRequiring(t, ">= 3.112.14"))
	if !errors.Is(err, ErrBotRequiresNewerEngine) {
		t.Fatalf("guard err = %v, want ErrBotRequiresNewerEngine", err)
	}
	if !strings.Contains(err.Error(), ">= 3.112.14") || !strings.Contains(err.Error(), "3.112.7") {
		t.Fatalf("err = %q, want both the floor and the running build named", err)
	}

	run, _ := st.LoadRun(ctx, "run-req")
	if run.Status != store.RunStatusFailed {
		t.Fatalf("status = %q, want failed (NOT failed_resumable: a launch refused before its first node has no checkpoint to resume)", run.Status)
	}
	if run.FailureCode != store.FailureBotRequiresNewerEngine {
		t.Fatalf("failure code = %q, want BOT_REQUIRES_NEWER_ENGINE", run.FailureCode)
	}
	if !strings.Contains(run.Error, ">= 3.112.14") {
		t.Fatalf("final error = %q, want the floor it could not meet named", run.Error)
	}
	evs, _ := st.LoadEvents(ctx, "run-req")
	var found bool
	for _, ev := range evs {
		if ev.Type == store.EventRunFailed && ev.Data["code"] == string(store.FailureBotRequiresNewerEngine) {
			found = true
			if ev.Data["runner_version"] == nil || ev.Data["required"] != ">= 3.112.14" {
				t.Fatalf("run_failed must name the build and the requirement: %v", ev.Data)
			}
		}
	}
	if !found {
		t.Fatal("no run_failed {code: BOT_REQUIRES_NEWER_ENGINE}: the refusal is not readable from the run")
	}
}

// The negative case, without which the guard above proves nothing: a bundle
// whose requirement this build MEETS, and one that declares none, both reach
// the engine untouched. A guard that refuses everything is not a guard.
func TestGuardEngineRequirement_AdmitsWhatThisBuildCanRun(t *testing.T) {
	pinEngineBuild(t, "v3.112.14")
	for _, tc := range []struct{ name, requires string }{
		{"requirement met exactly", ">= 3.112.14"},
		{"requirement met with room", ">= 3.100.0"},
		{"no requirement at all", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := requirementRun(t, "run-ok")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-ok", WorkflowName: "main", BotID: "modest"}
			if err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, tc.requires)); err != nil {
				t.Fatalf("guard refused a bundle this build can run: %v", err)
			}
			run, _ := st.LoadRun(context.Background(), "run-ok")
			if run.Status == store.RunStatusFailed {
				t.Fatalf("run was failed although %s", tc.name)
			}
		})
	}
}

// A cloud runner whose build carries no orderable version — a prerelease
// image, a `dev` build — cannot hold a declared floor against itself. Passing
// would silently disable every `requires.iterion` on that fleet, so the run is
// refused with the same terminal verdict and acked delivery as a build below
// the floor, and the refusal names the build and the floor.
func TestGuardEngineRequirement_RefusesAFlooredBundleOnAnUnorderableBuild(t *testing.T) {
	for _, build := range []string{"8.0.0-rc.1", "v8.0.0-rc.1+abc123def456", "dev", "vdev+docker-compose"} {
		t.Run(build, func(t *testing.T) {
			pinEngineBuild(t, build)
			t.Setenv(AllowUnorderedBuildEnv, "")
			st := requirementRun(t, "run-unordered")
			ctx := context.Background()
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-unordered", WorkflowName: "main", BotID: "needy"}

			err := r.guardEngineRequirement(ctx, msg, bundleRequiring(t, ">= 3.112.14"))
			if !errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("guard err = %v, want ErrEngineBuildUnorderable: an unorderable build ran a floored bundle unchecked", err)
			}
			if !errors.Is(err, ErrBotRequiresNewerEngine) {
				t.Fatalf("guard err = %v does not wrap ErrBotRequiresNewerEngine: the delivery would not be acked as the deterministic refusal it is", err)
			}
			if got := classifyExecResult(err, "r1"); got.action != actionAck || got.finalStatus != "bot_requires_newer_engine" {
				t.Fatalf("classified as %s/%v, want bot_requires_newer_engine/ack", got.finalStatus, got.action)
			}
			if !strings.Contains(err.Error(), ">= 3.112.14") || !strings.Contains(err.Error(), build) {
				t.Fatalf("err = %q, want both the floor and the running build named", err)
			}

			run, _ := st.LoadRun(ctx, "run-unordered")
			if run.Status != store.RunStatusFailed || run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("run = %s/%s, want failed/BOT_REQUIRES_NEWER_ENGINE", run.Status, run.FailureCode)
			}
			// The run_failed hint is checked before run.Error, which embeds that
			// hint: a hint missing the escape hatch fails on the hint itself.
			evs, _ := st.LoadEvents(ctx, "run-unordered")
			var found bool
			for _, ev := range evs {
				if ev.Type == store.EventRunFailed && ev.Data["code"] == string(store.FailureBotRequiresNewerEngine) {
					found = true
					if ev.Data["runner_version"] != build || ev.Data["required"] != ">= 3.112.14" || ev.Data["build_orderable"] != false {
						t.Fatalf("run_failed must name the build, the requirement and that the build is unorderable: %v", ev.Data)
					}
					if hint, _ := ev.Data["hint"].(string); !strings.Contains(hint, AllowUnorderedBuildEnv) {
						t.Fatalf("run_failed hint = %q, want the escape hatch named", hint)
					}
				}
			}
			if !found {
				t.Fatal("no run_failed {code: BOT_REQUIRES_NEWER_ENGINE}: the refusal is not readable from the run")
			}
			if !strings.Contains(run.Error, AllowUnorderedBuildEnv) {
				t.Fatalf("final error = %q, want the escape hatch named for an operator on a dev runner", run.Error)
			}
		})
	}
}

// An unorderable build only matters when there is a floor to hold: a bundle
// that declares none, and a run with no bundle, still run on a prerelease or
// dev runner.
func TestGuardEngineRequirement_UnorderableBuildRunsWhatDeclaresNoFloor(t *testing.T) {
	for _, build := range []string{"8.0.0-rc.1", "dev"} {
		t.Run(build, func(t *testing.T) {
			pinEngineBuild(t, build)
			t.Setenv(AllowUnorderedBuildEnv, "")
			st := requirementRun(t, "run-nofloor")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-nofloor", WorkflowName: "main", BotID: "modest"}
			if err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, "")); err != nil {
				t.Fatalf("guard refused a bundle declaring no floor: %v", err)
			}
			if err := r.guardEngineRequirement(context.Background(), msg, nil); err != nil {
				t.Fatalf("guard refused a run with no bundle: %v", err)
			}
			run, _ := st.LoadRun(context.Background(), "run-nofloor")
			if run.Status == store.RunStatusFailed {
				t.Fatal("run was failed although its bundle declares no floor")
			}
		})
	}
}

// The escape hatch: an explicit developer runner sets AllowUnorderedBuildEnv,
// and a floored bundle then proceeds — with a warning naming the unchecked
// floor and the variable that let it through, never in silence.
func TestGuardEngineRequirement_EscapeHatchLetsAnUnorderableBuildProceedWithAWarning(t *testing.T) {
	for _, value := range []string{"1", "true"} {
		t.Run(value, func(t *testing.T) {
			pinEngineBuild(t, "dev")
			t.Setenv(AllowUnorderedBuildEnv, value)
			var logged strings.Builder
			st := requirementRun(t, "run-dev")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelWarn, &logged)}}
			msg := &queue.RunMessage{RunID: "run-dev", WorkflowName: "main", BotID: "needy"}
			if err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, ">= 3.112.14")); err != nil {
				t.Fatalf("the escape hatch is set and the run was refused: %v", err)
			}
			run, _ := st.LoadRun(context.Background(), "run-dev")
			if run.Status == store.RunStatusFailed {
				t.Fatal("the escape hatch is set and the run was failed")
			}
			if !strings.Contains(logged.String(), "3.112.14") || !strings.Contains(logged.String(), AllowUnorderedBuildEnv) {
				t.Fatalf("the unchecked requirement left no trace naming the floor and the hatch: %q", logged.String())
			}
		})
	}
}

// The hatch closes on anything but a true boolean: "0" and "false" keep the
// refusal, and a value that is not a boolean is reported in the refusal
// rather than read as a silent no.
func TestGuardEngineRequirement_EscapeHatchStaysClosedOnAnythingButTrue(t *testing.T) {
	for _, value := range []string{"0", "false", "yes"} {
		t.Run(value, func(t *testing.T) {
			pinEngineBuild(t, "dev")
			t.Setenv(AllowUnorderedBuildEnv, value)
			st := requirementRun(t, "run-closed")
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
			msg := &queue.RunMessage{RunID: "run-closed", WorkflowName: "main", BotID: "needy"}
			err := r.guardEngineRequirement(context.Background(), msg, bundleRequiring(t, ">= 3.112.14"))
			if !errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("%s=%q: guard err = %v, want ErrEngineBuildUnorderable", AllowUnorderedBuildEnv, value, err)
			}
			if value == "yes" && !strings.Contains(err.Error(), "is not a boolean") {
				t.Fatalf("err = %q, want the malformed hatch value reported", err)
			}
		})
	}
}

// The hatch is a process variable on the runner pod: operator-grade, so a
// bot's stored variable and a project dotenv file can never open it.
func TestAllowUnorderedBuildEnvIsOperatorGrade(t *testing.T) {
	if !envtrust.InfraGradeName(AllowUnorderedBuildEnv) {
		t.Fatalf("%s is not operator-grade in internal/envtrust: a stored bot variable could lift the engine-floor refusal", AllowUnorderedBuildEnv)
	}
	if !envtrust.OperatorGradeRefused(AllowUnorderedBuildEnv) {
		t.Fatalf("%s is not refused to a project dotenv file: a repository could lift the engine-floor refusal", AllowUnorderedBuildEnv)
	}
}

// A refused RESUME on an unorderable build is not a terminal failure: the
// guard leaves it queued for the release, which puts the run back where it
// came from with the unorderable cause in its error (and, back to
// failed_resumable, the BOT_REQUIRES_NEWER_ENGINE code), as it does for a
// build below the floor.
func TestGuardEngineRequirement_UnorderableBuildReleasesARefusedResume(t *testing.T) {
	for _, from := range []store.RunStatus{store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman} {
		t.Run(string(from), func(t *testing.T) {
			pinEngineBuild(t, "v8.0.0-rc.1+abc123def456")
			t.Setenv(AllowUnorderedBuildEnv, "")
			ctx := store.WithIdentity(context.Background(), "team-1", "u1")
			st, msg := queuedResume(t, from, from)
			msg.BotID = "needy"
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}

			err := r.guardEngineRequirement(ctx, msg, bundleRequiring(t, ">= 3.112.14"))
			if !errors.Is(err, ErrEngineBuildUnorderable) {
				t.Fatalf("guard err = %v, want ErrEngineBuildUnorderable", err)
			}
			if run, _ := st.LoadRun(ctx, msg.RunID); run.Status != store.RunStatusQueued {
				t.Fatalf("the guard moved a resume to %s before the release", run.Status)
			}
			if n := runFailedEvents(t, st, msg.RunID); n != 0 {
				t.Fatalf("the guard announced %d failure(s) for a resume left to the release", n)
			}
			if got := r.releaseRefusedResume(context.Background(), msg, err, iterlog.Nop()); got != from {
				t.Fatalf("released to %q, want %q", got, from)
			}
			run, _ := st.LoadRun(ctx, msg.RunID)
			if !strings.Contains(run.Error, "no orderable version") {
				t.Fatalf("released run error = %q, want the unorderable build named", run.Error)
			}
			if from == store.RunStatusFailedResumable && run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("released failure code = %q, want BOT_REQUIRES_NEWER_ENGINE", run.FailureCode)
			}
			r.recordDeliveryEnd(context.Background(), msg, err, classifyExecResult(err, msg.RunID).finalStatus, from)
			evs, _ := st.LoadEvents(ctx, msg.RunID)
			var skipped bool
			for _, ev := range evs {
				skipped = skipped || (ev.Type == store.EventRunRetrySkipped && ev.Data["code"] == string(store.FailureBotRequiresNewerEngine) && ev.Data["status"] == string(from))
			}
			if !skipped {
				t.Fatalf("no run_retry_skipped {code: BOT_REQUIRES_NEWER_ENGINE, status: %s} on the released resume: %v", from, evs)
			}
		})
	}
}

// A nil bundle (a loose .bot, an unresolvable bot id) has no manifest and no
// requirement — the guard must not invent one.
func TestGuardEngineRequirement_NoBundleIsNoRequirement(t *testing.T) {
	pinEngineBuild(t, "v3.112.7")
	st := requirementRun(t, "run-none")
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	if err := r.guardEngineRequirement(context.Background(), &queue.RunMessage{RunID: "run-none"}, nil); err != nil {
		t.Fatalf("guard err = %v on a run with no bundle", err)
	}
}

// The WIRING, without which every test above certifies a helper nobody calls:
// executeRun, handed a message whose stored bundle names a newer engine,
// refuses before the engine runs and returns the typed error.
func TestExecuteRun_GuardsTheEngineRequirement(t *testing.T) {
	pinEngineBuild(t, "v3.112.7+abc123def456")
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.CreateRun(ctx, "run-wire", "main", nil); err != nil {
		t.Fatal(err)
	}
	snap := &bundle.Snapshot{Root: "needy", Files: map[string]bundle.SnapshotFile{
		"needy/" + botsource.MainBotFile: {Content: []byte("workflow main:\n  entry: done\n")},
		"needy/manifest.yaml":            {Content: []byte("name: needy\nversion: 1.6.0\nrequires:\n  iterion: \">= 3.112.14\"\n")},
	}}
	snapBody, snapDigest, err := snap.Encode()
	if err != nil {
		t.Fatalf("encode snapshot: %v", err)
	}
	const src = "workflow main:\n  entry: a\n  a -> done\nagent a:\n  backend: \"claw\"\n  model: \"openai/gpt-5.4-mini\"\n  system: sys\nprompt sys:\n  hi\n"
	pr := parsertest.Parse("main.bot", src)
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	msg := &queue.RunMessage{
		RunID: "run-wire", WorkflowName: "main", BotID: "needy", IRCompiled: body,
		BotBundle: &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: 1, Snapshot: snapBody, SnapshotDigest: snapDigest},
	}
	execErr := r.executeRun(ctx, msg, nil, nil)
	if !errors.Is(execErr, ErrBotRequiresNewerEngine) {
		t.Fatalf("executeRun err = %v, want ErrBotRequiresNewerEngine — the guard is not on the path a run takes", execErr)
	}
	run, _ := st.LoadRun(ctx, "run-wire")
	if run.Status != store.RunStatusFailed || run.FailureCode != store.FailureBotRequiresNewerEngine {
		t.Fatalf("run = %s/%s, want failed/BOT_REQUIRES_NEWER_ENGINE written before the return", run.Status, run.FailureCode)
	}
}

// The delivery decision: acked, never naked. A redelivery reaches the same
// image and the same arithmetic — that loop is the incident.
func TestClassifyExecResult_BotRequiresNewerEngineIsAcked(t *testing.T) {
	got := classifyExecResult(errors.New("runner: "+ErrBotRequiresNewerEngine.Error()), "r1")
	if got.action == actionAck && got.finalStatus == "bot_requires_newer_engine" {
		t.Fatal("classifyExecResult matched on the error TEXT — it must match the sentinel, or a reworded message silently re-opens the redelivery loop")
	}
	wrapped := errors.New("wrapped")
	got = classifyExecResult(errors.Join(ErrBotRequiresNewerEngine, wrapped), "r1")
	if got.action != actionAck || got.finalStatus != "bot_requires_newer_engine" {
		t.Fatalf("classified as %s/%v, want bot_requires_newer_engine/ack", got.finalStatus, got.action)
	}
}

// The refusal's own text, without which every site's branch proves nothing:
// printed anywhere — a run document, an event, a log line — it names the
// build that cannot be ordered and the escape hatch, and never an image to
// bump. It stays in the ErrBotRequiresNewerEngine family (Unwrap), so the
// delivery is acked as the deterministic refusal it is; a build below the
// floor, whose cure IS a newer image, is never read as unorderable.
func TestErrEngineBuildUnorderable_CarriesTheHatchAndStaysInTheAckFamily(t *testing.T) {
	text := ErrEngineBuildUnorderable.Error()
	if !strings.Contains(text, "no orderable version") || !strings.Contains(text, AllowUnorderedBuildEnv) {
		t.Fatalf("ErrEngineBuildUnorderable = %q, want the unorderable build and the escape hatch named", text)
	}
	if strings.Contains(text, "bump") {
		t.Fatalf("ErrEngineBuildUnorderable = %q, sends the operator to bump an image: a newer prerelease or dev build is refused the same way", text)
	}
	if !errors.Is(ErrEngineBuildUnorderable, ErrBotRequiresNewerEngine) {
		t.Fatal("ErrEngineBuildUnorderable does not wrap ErrBotRequiresNewerEngine: the delivery would not be acked as the deterministic refusal it is")
	}
	if errors.Is(ErrBotRequiresNewerEngine, ErrEngineBuildUnorderable) {
		t.Fatal("a build below the floor reads as unorderable: the sites branching on the hatch would name a remedy that is not that refusal's cure")
	}
	// The sites branch on a WRAPPED refusal: the guard's error, the engine's
	// node failure, each adds its own layer around the type.
	wrapped := fmt.Errorf("runner: bot %q: %w", "needy", ErrEngineBuildUnorderable)
	if !errors.Is(wrapped, ErrEngineBuildUnorderable) || !errors.Is(wrapped, ErrBotRequiresNewerEngine) {
		t.Fatalf("a wrapped refusal no longer reads as both: unorderable=%v newer-engine=%v", errors.Is(wrapped, ErrEngineBuildUnorderable), errors.Is(wrapped, ErrBotRequiresNewerEngine))
	}
	if !strings.Contains(wrapped.Error(), AllowUnorderedBuildEnv) {
		t.Fatalf("a wrapped refusal = %q lost the hatch: the text must travel with the error, not be composed per site", wrapped.Error())
	}
	if got := classifyExecResult(wrapped, "r1"); got.action != actionAck || got.finalStatus != "bot_requires_newer_engine" || got.op != "ack-bot-requires-newer-engine" {
		t.Fatalf("classified as %s/%s/%v, want bot_requires_newer_engine/ack-bot-requires-newer-engine/ack", got.finalStatus, got.op, got.action)
	}
}

// floorRefusedResumeDelivery is a cloud resume of a run whose stored bundle
// declares an engine floor this build cannot run, published after the
// publisher's queued flip and driven through executeRun: the guard refuses it
// before the engine claims the run.
func floorRefusedResumeDelivery(t *testing.T, build string, from store.RunStatus) (store.RunStore, *queue.RunMessage, *Runner, error) {
	t.Helper()
	pinEngineBuild(t, build)
	t.Setenv(AllowUnorderedBuildEnv, "")
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	st, msg := queuedResume(t, from, from)
	snap := &bundle.Snapshot{Root: "needy", Files: map[string]bundle.SnapshotFile{
		"needy/" + botsource.MainBotFile: {Content: []byte("workflow main:\n  entry: done\n")},
		"needy/manifest.yaml":            {Content: []byte("name: needy\nversion: 1.6.0\nrequires:\n  iterion: \">= 3.112.14\"\n")},
	}}
	snapBody, snapDigest, err := snap.Encode()
	if err != nil {
		t.Fatalf("encode snapshot: %v", err)
	}
	body, err := ast.MarshalFile(parsertest.Parse("main.bot", "workflow main:\n  entry: done\n").File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
	msg.WorkflowName, msg.BotID, msg.IRCompiled = "main", "needy", body
	msg.BotBundle = &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: 1, Snapshot: snapBody, SnapshotDigest: snapDigest}
	return st, msg, r, r.executeRun(ctx, msg, nil, nil)
}

// A resume refused on an unorderable build names the way out where the
// operator reads it. A refusal before the claim writes no run_failed: the run
// goes back where it came from, so its error and the run_retry_skipped event
// are the whole record, and the delivery's log line is what the fleet's logs
// hold. Each names the escape hatch, none sends the operator to bump an image
// that changes nothing. A resume refused BELOW the floor is the control: its
// cure is a newer image, and its hint and log line keep saying so.
func TestGuardEngineRequirement_ARefusedResumeNamesTheRemedyItsBuildCallsFor(t *testing.T) {
	for _, from := range []store.RunStatus{store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman} {
		for _, tc := range []struct {
			name, build string
			unorderable bool
		}{
			{"an unorderable build", "v8.0.0-rc.1+abc123def456", true},
			{"a build below the floor", "v3.112.7+abc123def456", false},
		} {
			t.Run(string(from)+" from "+tc.name, func(t *testing.T) {
				st, msg, r, execErr := floorRefusedResumeDelivery(t, tc.build, from)
				if !errors.Is(execErr, ErrBotRequiresNewerEngine) || errors.Is(execErr, ErrEngineBuildUnorderable) != tc.unorderable {
					t.Fatalf("executeRun err = %v, want the engine-floor refusal (unorderable: %v)", execErr, tc.unorderable)
				}
				// processOne's tail, in its order: the classification and its
				// log line, the release, the record of the delivery's end.
				outcome := classifyExecResult(execErr, msg.RunID)
				var logged strings.Builder
				logAt(iterlog.New(iterlog.LevelError, &logged), outcome.level, outcome.logFmt, outcome.logArgs...)
				released := r.releaseRefusedResume(context.Background(), msg, execErr, iterlog.Nop())
				if released != from {
					t.Fatalf("released to %q, want %q", released, from)
				}
				r.recordDeliveryEnd(context.Background(), msg, execErr, outcome.finalStatus, released)

				ctx := store.WithIdentity(context.Background(), "team-1", "u1")
				run, err := st.LoadRun(ctx, msg.RunID)
				if err != nil {
					t.Fatal(err)
				}
				skipped := lastEventOf(t, st, msg.RunID, store.EventRunRetrySkipped)
				if skipped == nil {
					t.Fatal("no run_retry_skipped on the released resume")
				}
				hint, _ := skipped.Data["hint"].(string)
				cause, _ := skipped.Data["error"].(string)
				line := logged.String()
				if line == "" {
					t.Fatal("the delivery logged no line: the ack of a refused resume is said out loud, with its remedy")
				}
				printed := map[string]string{
					"the run's error":         run.Error,
					"run_retry_skipped error": cause,
					"run_retry_skipped hint":  hint,
					"the delivery's log line": line,
				}
				// Everywhere the refusal is printed, the escape hatch is
				// named on an unorderable build, and on no other.
				for where, text := range printed {
					if namesHatch := strings.Contains(text, AllowUnorderedBuildEnv); namesHatch != tc.unorderable {
						t.Fatalf("%s = %q: names the escape hatch %v, want %v", where, text, namesHatch, tc.unorderable)
					}
				}
				if !strings.Contains(hint, string(from)) {
					t.Fatalf("run_retry_skipped hint = %q, want it to say where the run waits (%s)", hint, from)
				}
				// The same ack whatever the build: only the remedy differs.
				if outcome.action != actionAck || outcome.finalStatus != "bot_requires_newer_engine" || outcome.op != "ack-bot-requires-newer-engine" {
					t.Fatalf("classified as %s/%s/%v, want bot_requires_newer_engine/ack-bot-requires-newer-engine/ack", outcome.finalStatus, outcome.op, outcome.action)
				}
				if tc.unorderable {
					// A newer image is the cure of a build BELOW the floor.
					// Here it changes nothing, and no record may send the
					// operator there (saying so is not sending them there).
					for where, text := range printed {
						if strings.Contains(text, "bump the runner image") || strings.Contains(text, "upgrade the engine") {
							t.Fatalf("%s = %q: names a newer image as the remedy of a build that cannot be ordered against the floor", where, text)
						}
					}
					if strings.Contains(line, "is below") || strings.Contains(line, "— failed") {
						t.Fatalf("the log line = %q describes a build below the floor and a failed run: this build cannot be ordered, and a refused resume is released, not failed", line)
					}
					return
				}
				// The control: below the floor, a newer image IS the cure,
				// and the two remedies the runner composes say so.
				if !strings.Contains(hint, "bump the runner image") || !strings.Contains(line, "bump the runner image") {
					t.Fatalf("below the floor, hint = %q and log line = %q lost the newer-image cure", hint, line)
				}
				// A refused resume is released back, not failed: the line
				// keeps no word of a refused launch and names the resume.
				if strings.Contains(line, "— failed") || !strings.Contains(line, "resume") {
					t.Fatalf("below the floor, log line = %q describes a failed run: a refused resume is released to %s, and the cure ends with the resume", line, from)
				}
			})
		}
	}
}

// newerEngineTransportIR is a transport AST whose agent declares a session
// mode this build does not know: the program a server ahead of the runner
// publishes for a bot written for its newer engine. It does not load here
// (ErrIRUnloadable), which the helper asserts so the witness is never vacuous.
func newerEngineTransportIR(t *testing.T) []byte {
	t.Helper()
	const src = "workflow main:\n  entry: a\n  a -> done\nagent a:\n  backend: \"claw\"\n  model: \"openai/gpt-5.4-mini\"\n  system: sys\nprompt sys:\n  hi\n"
	body, err := ast.MarshalFile(parsertest.Parse("main.bot", src).File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode AST: %v", err)
	}
	agents, _ := doc["agents"].([]any)
	if len(agents) != 1 {
		t.Fatalf("precondition: the AST holds agents %v, want one", doc["agents"])
	}
	agents[0].(map[string]any)["session"] = "relay"
	newer, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode AST: %v", err)
	}
	if _, err := loadWorkflow(context.Background(), &queue.RunMessage{RunID: "probe", IRCompiled: newer}, nil, iterlog.Nop()); !errors.Is(err, ErrIRUnloadable) {
		t.Fatalf("precondition: the newer program loads on this build (err = %v), so its load error cannot hide the floor", err)
	}
	return newer
}

// A floored bot written for a newer engine publishes a program this build
// cannot load. Its floor is judged on its bundle's manifest BEFORE the
// program loads, so executeRun refuses it BOT_REQUIRES_NEWER_ENGINE, naming
// the floor and this build — and the escape hatch on a build that cannot be
// ordered — never IR_UNLOADABLE, whose hint sends the operator to align a
// fleet for a bot that is correct. Once the floor is out of the way (a build
// that meets it, or the hatch set), the load error is the cause again.
func TestExecuteRun_JudgesTheFloorBeforeLoadingTheProgram(t *testing.T) {
	for _, tc := range []struct {
		name, build, hatch        string
		floorRefused, unorderable bool
	}{
		{"a build below the floor refuses the run on its floor", "v3.112.7+abc123def456", "", true, false},
		{"a build that cannot be ordered refuses the run on its floor, the hatch named", "dev", "", true, true},
		{"a build meeting the floor refuses the run on its unloadable program", "v3.112.14", "", false, false},
		{"under the escape hatch the run is refused on its unloadable program", "dev", "1", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinEngineBuild(t, tc.build)
			t.Setenv(AllowUnorderedBuildEnv, tc.hatch)
			st := requirementRun(t, "run-newer")
			ctx := context.Background()
			snap := &bundle.Snapshot{Root: "needy", Files: map[string]bundle.SnapshotFile{
				"needy/" + botsource.MainBotFile: {Content: []byte("workflow main:\n  entry: done\n")},
				"needy/manifest.yaml":            {Content: []byte("name: needy\nversion: 1.6.0\nrequires:\n  iterion: \">= 3.112.14\"\n")},
			}}
			snapBody, snapDigest, err := snap.Encode()
			if err != nil {
				t.Fatalf("encode snapshot: %v", err)
			}
			r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
			msg := &queue.RunMessage{
				RunID: "run-newer", WorkflowName: "main", BotID: "needy", IRCompiled: newerEngineTransportIR(t),
				BotBundle: &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: 1, Snapshot: snapBody, SnapshotDigest: snapDigest},
			}
			execErr := r.executeRun(ctx, msg, nil, nil)
			run, err := st.LoadRun(ctx, "run-newer")
			if err != nil {
				t.Fatal(err)
			}
			if !tc.floorRefused {
				if !errors.Is(execErr, ErrIRUnloadable) || errors.Is(execErr, ErrBotRequiresNewerEngine) {
					t.Fatalf("executeRun err = %v, want ErrIRUnloadable alone: the floor is out of the way", execErr)
				}
				if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
					t.Fatalf("run = %s/%s (%q), want failed_resumable/IR_UNLOADABLE", run.Status, run.FailureCode, run.Error)
				}
				return
			}
			if !errors.Is(execErr, ErrBotRequiresNewerEngine) || errors.Is(execErr, ErrIRUnloadable) {
				t.Fatalf("executeRun err = %v, want ErrBotRequiresNewerEngine and no load error: the floor is judged before the program loads", execErr)
			}
			if errors.Is(execErr, ErrEngineBuildUnorderable) != tc.unorderable {
				t.Fatalf("executeRun err = %v: unorderable %v, want %v", execErr, !tc.unorderable, tc.unorderable)
			}
			if run.Status != store.RunStatusFailed || run.FailureCode != store.FailureBotRequiresNewerEngine {
				t.Fatalf("run = %s/%s (%q), want failed/BOT_REQUIRES_NEWER_ENGINE", run.Status, run.FailureCode, run.Error)
			}
			for _, want := range []string{">= 3.112.14", tc.build} {
				if !strings.Contains(run.Error, want) {
					t.Fatalf("run error = %q, want it to name %q", run.Error, want)
				}
			}
			if namesHatch := strings.Contains(run.Error, AllowUnorderedBuildEnv); namesHatch != tc.unorderable {
				t.Fatalf("run error = %q: names the escape hatch %v, want %v on build %q", run.Error, namesHatch, tc.unorderable, tc.build)
			}
		})
	}
}

// loadableTransportIR is a transport AST this build loads: the program a
// server in step with the runner publishes.
func loadableTransportIR(t *testing.T) []byte {
	t.Helper()
	const src = "workflow main:\n  entry: a\n  a -> done\nagent a:\n  backend: \"claw\"\n  model: \"openai/gpt-5.4-mini\"\n  system: sys\nprompt sys:\n  hi\n"
	body, err := ast.MarshalFile(parsertest.Parse("main.bot", src).File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	if _, err := loadWorkflow(context.Background(), &queue.RunMessage{RunID: "probe", IRCompiled: body}, nil, iterlog.Nop()); err != nil {
		t.Fatalf("precondition: the program does not load on this build: %v", err)
	}
	return body
}

func undecodableBotManifests() []struct{ name, body string } {
	const floor = "name: needy\nversion: 1.6.0\nrequires:\n  iterion: \">= 3.112.14\"\n"
	return []struct{ name, body string }{
		{"an unknown top-level key", floor + "future_key: x\n"},
		{"an unknown repo mode", floor + "repo:\n  mode: future\n"},
		{"an unknown forge event", floor + "forge:\n  events: [issue_closed_future]\n"},
		{"a schema version this build does not read", floor + "schema_version: 99\n"},
		{"an unknown requires key", floor + "  sandbox: \">= 2\"\n"},
	}
}

// A transient read of the frozen snapshot can still succeed on redelivery.
func TestMaterializeBotBundle_SnapshotReadFailureStaysRetryable(t *testing.T) {
	st := requirementRun(t, "run-fetch")
	blobs := &fakeIRBlobs{err: context.DeadlineExceeded}
	r := &Runner{cfg: Config{Store: &snapshotBlobStore{RunStore: st, fakeIRBlobs: blobs}}}
	ref := &queue.BotBundleRef{SnapshotRef: &queue.IRRef{StorageKey: "ir/frozen.json", Backend: queue.IRBackendS3}}
	_, _, err := r.materializeBotBundle(t.Context(), ref)
	if !errors.Is(err, blobs.err) || errors.Is(err, ErrIRUnloadable) || !isNakAction(classifyExecResult(err, "run-fetch").action) {
		t.Fatalf("snapshot fetch error = %v, want the retryable read failure", err)
	}
}

// On a refused resume, the timeline names the unreadable manifest and
// the run keeps its pending question.
func TestUndecodableManifestResumeKeepsItsDiagnosis(t *testing.T) {
	st, msg := queuedResume(t, store.RunStatusPausedWaitingHuman, store.RunStatusPausedWaitingHuman)
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
	ctx := store.WithIdentity(t.Context(), msg.TenantID, msg.OwnerID)
	snap := &bundle.Snapshot{Root: "kit", Files: map[string]bundle.SnapshotFile{
		"kit/main.bot":     {Content: []byte("workflow main:\n  entry: done\n")},
		"kit/manifest.yml": {Content: []byte("name: kit\nschema_version: 99\n")},
	}}
	body, digest, err := snap.Encode()
	if err != nil {
		t.Fatal(err)
	}
	msg.BotBundle = &queue.BotBundleRef{TenantID: msg.TenantID, Slug: "kit", Version: 1, Snapshot: body, SnapshotDigest: digest}
	msg.IRCompiled = loadableTransportIR(t)
	err = r.executeRun(ctx, msg, nil, nil)
	out := classifyExecResult(err, msg.RunID)
	if !errors.Is(err, ErrIRUnloadable) || out.action != actionAck {
		t.Fatalf("resume refused with %v (%s), want an acked manifest error", err, out.op)
	}
	released := r.releaseRefusedResume(ctx, msg, err, r.cfg.Logger)
	r.recordDeliveryEnd(ctx, msg, err, out.finalStatus, released)
	run, err := st.LoadRun(ctx, msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if released != store.RunStatusPausedWaitingHuman || run.Status != released || run.Checkpoint == nil || run.Checkpoint.InteractionID == "" {
		t.Fatalf("lost the pending question: released=%q, status=%q", released, run.Status)
	}
	ev := lastEventOf(t, st, msg.RunID, store.EventRunRetrySkipped)
	if ev == nil {
		t.Fatal("no run_retry_skipped after the refused resume")
	}
	if hint, _ := ev.Data["hint"].(string); !strings.Contains(hint, "manifest") || strings.Contains(hint, "the IR") {
		t.Fatalf("resume hint %q, want the manifest diagnosis", hint)
	}
}

// An undecodable frozen manifest has no readable floor. Its refusal is
// deterministic, as is an unloadable program's. When both fail the program
// keeps its own diagnosis, including the workflow_ir phase.
func TestExecuteRun_AnUndecodableManifestLeavesAnUnloadableProgramItsVerdict(t *testing.T) {
	for _, manifest := range undecodableBotManifests() {
		for _, program := range []struct {
			name       string
			unloadable bool
		}{
			{"with a program this build cannot load", true},
			{"with a program this build loads", false},
		} {
			t.Run(manifest.name+" "+program.name, func(t *testing.T) {
				pinEngineBuild(t, "v3.112.7")
				t.Setenv(AllowUnorderedBuildEnv, "")
				st := requirementRun(t, "run-skew")
				ctx := context.Background()
				snap := &bundle.Snapshot{Root: "needy", Files: map[string]bundle.SnapshotFile{
					"needy/" + botsource.MainBotFile: {Content: []byte("workflow main:\n  entry: done\n")},
					"needy/manifest.yaml":            {Content: []byte(manifest.body)},
				}}
				snapBody, snapDigest, err := snap.Encode()
				if err != nil {
					t.Fatalf("encode snapshot: %v", err)
				}
				ir := loadableTransportIR(t)
				if program.unloadable {
					ir = newerEngineTransportIR(t)
				}
				r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
				msg := &queue.RunMessage{
					RunID: "run-skew", WorkflowName: "main", BotID: "needy", IRCompiled: ir,
					BotBundle: &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: 1, Snapshot: snapBody, SnapshotDigest: snapDigest},
				}
				execErr := r.executeRun(ctx, msg, nil, nil)
				if errors.Is(execErr, ErrBotRequiresNewerEngine) {
					t.Fatalf("executeRun err = %v: the floor was read from a manifest this build cannot decode", execErr)
				}
				run, err := st.LoadRun(ctx, "run-skew")
				if err != nil {
					t.Fatal(err)
				}
				out := classifyExecResult(execErr, msg.RunID)
				if !errors.Is(execErr, ErrIRUnloadable) || out.action != actionAck || out.finalStatus != "ir_unloadable" {
					t.Fatalf("executeRun err = %v (%s/%s), want ErrIRUnloadable, acked as ir_unloadable", execErr, out.op, out.finalStatus)
				}
				if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
					t.Fatalf("run = %s/%s (%q), want failed_resumable/IR_UNLOADABLE", run.Status, run.FailureCode, run.Error)
				}
				phase := "bundle"
				if program.unloadable {
					phase = "workflow_ir"
				} else if !strings.Contains(run.Error, "bot bundle") || !strings.Contains(run.Error, "manifest") ||
					strings.Contains(run.Error, "the IR does not load") {
					t.Fatalf("want the manifest diagnosis on the saved run with readable IR, got %q", run.Error)
				}
				if run.PreEngineRefusal == nil || run.PreEngineRefusal.Phase != phase {
					t.Fatalf("pre-engine refusal = %+v, want phase %s", run.PreEngineRefusal, phase)
				}
			})
		}
	}
}
