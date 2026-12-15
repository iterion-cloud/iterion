package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ErrBotRequiresNewerEngine marks a run whose bundle declares an engine floor
// (`requires.iterion`) this build is below. Deterministic for this pod AND for
// every other pod of the same image, so the delivery is acked, not naked: a
// redelivery reaches the same arithmetic, burns the delivery budget on it, and
// parks the run on the DLQ with the diagnosis overwritten by DLQ_PARKED.
//
// The shape it closes: a bot pushed as a platform override (or baked into a
// newer image than the runners run) used builtins the evaluator did not have.
// The workflow COMPILED — a function call parses generically — then failed at
// its first evaluation, seven pods in ten minutes.
var ErrBotRequiresNewerEngine = errors.New("the bot requires a newer iterion engine than this runner")

// AllowUnorderedBuildEnv is the one escape hatch from ErrEngineBuildUnorderable:
// set to a true boolean ("1", "true") on an explicit developer runner, it lets
// a floored bundle run on an unorderable build with a warning instead of a
// refusal. A process variable, operator-grade through envtrust's ITERION_RUNNER_
// prefix: neither a bot's stored variable nor a project dotenv file can set it.
const AllowUnorderedBuildEnv = "ITERION_RUNNER_ALLOW_UNORDERED_BUILD"

// unorderedBuildRemedy is what cures the refusal of a floored bundle on a
// build that carries no orderable version, wherever that refusal is read.
// Bumping the runner image is not in it: a newer image that is still a
// prerelease or a `dev` build is refused the same way.
const unorderedBuildRemedy = "run a released image (docs/cloud-deployment.md § pinning), or set " + AllowUnorderedBuildEnv + "=1 on an explicit dev runner"

// EngineBuildUnorderableError is the refusal of a bundle that declares an
// engine floor on a runner whose build carries no orderable version (a `dev`
// build, a prerelease such as 8.0.0-rc.1, a fork's naming scheme), so the
// floor cannot be held against it.
//
// A type, not a wrapped sentinel, because its text carries the remedy: every
// record that prints the error — a refused resume's run document and
// run_retry_skipped event, a subbot child's node failure, the delivery's log
// line — then names the way out without each site composing a remedy of its
// own, and none sends the operator to bump an image that changes nothing.
//
// Unwrap returns ErrBotRequiresNewerEngine: the cure is the same (a build the
// floor can be checked against), and so is the delivery decision — every pod
// of the image reaches the same verdict, so the message is acked on the same
// deterministic BOT_REQUIRES_NEWER_ENGINE code.
type EngineBuildUnorderableError struct{}

func (EngineBuildUnorderableError) Error() string {
	return ErrBotRequiresNewerEngine.Error() + ": its build carries no orderable version, so the floor cannot be checked — " + unorderedBuildRemedy
}

func (EngineBuildUnorderableError) Unwrap() error { return ErrBotRequiresNewerEngine }

// ErrEngineBuildUnorderable marks a run refused on a build that carries no
// orderable version. errors.Is tells that refusal apart from a build below the
// floor (ErrBotRequiresNewerEngine alone), whose cure is a newer image.
var ErrEngineBuildUnorderable error = EngineBuildUnorderableError{}

// engineBuild names the build a bundle's requirement is held against. A var so
// a test can pin it: `go test` binaries carry appinfo.Version = "dev", which is
// deliberately unorderable, so the guard would otherwise be refusing every
// floored bundle under test for a reason no assertion meant to exercise.
var engineBuild = appinfo.FullVersion

// allowUnorderedBuild reads AllowUnorderedBuildEnv. Unset or empty is false; a
// value that is not a boolean is an error the refusal reports, never a silent
// false an operator would read as the hatch being ignored.
func allowUnorderedBuild() (bool, error) {
	raw := strings.TrimSpace(os.Getenv(AllowUnorderedBuildEnv))
	if raw == "" {
		return false, nil
	}
	allowed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s=%q is not a boolean, so the escape hatch stays closed", AllowUnorderedBuildEnv, raw)
	}
	return allowed, nil
}

// engineRequirementRefusal is the guard's decision on ONE bundle: nil when
// this build may execute it, else the typed error — ErrBotRequiresNewerEngine
// below the floor, ErrEngineBuildUnorderable when the build carries no
// orderable version and AllowUnorderedBuildEnv is closed. It writes nothing
// and names only the run and bot it is handed, so a run's own bundle and a
// subbot child's take the same decision; guardEngineRequirement records the
// verdict of the former.
//
// Three outcomes:
//   - met, or nothing declared → nil, silently;
//   - BELOW the floor → the typed refusal, so it can be raised before any
//     node executes and the operator reads the arithmetic instead of an
//     expression error three nodes in;
//   - UNDECIDABLE (this build carries no orderable version) → refused the
//     same way with ErrEngineBuildUnorderable. A cloud fleet runs released
//     images, and passing here would silently disable every floor on a
//     prerelease or dev image. An explicit developer runner opts out with
//     AllowUnorderedBuildEnv, and then proceeds with a warning. The local lane
//     (pkg/runtime) keeps the warning without a hatch: a developer's own
//     binary is not a fleet.
func (r *Runner) engineRequirementRefusal(runID, botID, build string, b *bundle.Bundle) error {
	if b == nil || b.Manifest == nil {
		return nil
	}
	verdict, reason := bundle.CheckManifestEngine(b.Manifest, build)
	switch verdict {
	case bundle.EngineOK:
		return nil
	case bundle.EngineUnknown:
		allowed, hatchErr := allowUnorderedBuild()
		if allowed {
			r.cfg.Logger.Warn("runner: run %s: bot %q: %s — the run proceeds unchecked because %s is set", runID, botID, reason, AllowUnorderedBuildEnv)
			return nil
		}
		err := fmt.Errorf("%w: bot %q: %s", ErrEngineBuildUnorderable, botID, reason)
		if hatchErr != nil {
			err = fmt.Errorf("%w (%v)", err, hatchErr)
		}
		return err
	}
	return fmt.Errorf("%w: bot %q: %s", ErrBotRequiresNewerEngine, botID, reason)
}

// guardEngineRequirement holds a run's OWN bundle — stored (a `bot_bundle`
// ref rebuilt from the DB) or baked (the runner image's own catalog) — to the
// decision above and, when this build is below its floor or cannot be ordered
// against it, writes the verdict on the run (failBotRequiresNewerEngine) and
// returns the typed error. A subbot child's own bundle takes the same decision
// where the child is opened (subbotRunnerUnder), which has no run of its own
// to write on.
func (r *Runner) guardEngineRequirement(ctx context.Context, msg *queue.RunMessage, b *bundle.Bundle) error {
	build := engineBuild()
	err := r.engineRequirementRefusal(msg.RunID, msg.BotID, build, b)
	if err != nil {
		r.failBotRequiresNewerEngine(ctx, msg, b.Manifest, build, err)
	}
	return err
}

// failBotRequiresNewerEngine records the refusal on the run, in the status
// floorRefusalStatus settles it on, with the typed code and a final
// continuation, plus a run_failed event carrying the pair an operator needs to
// act — what the bot asked for, and what this pod is — and the remedy the
// cause calls for. An unorderable build (ErrEngineBuildUnorderable) names its
// own cure in its text, a released image or the dev escape hatch, so its hint
// adds only what that text leaves out: that bumping the image changes nothing.
// A build below the floor names none, so its hint does: a newer image or a
// relaxed requirement.
//
// The settlement reads the run as it stands when the refusal is written: the
// checkpoint it carries is the evidence that it executed, whatever shape the
// delivery has. A resume still queued is left to releaseRefusedResume, which
// puts it back to the status it was resumed from: the recorder skips a queued
// run then (LeaveQueued), and the release writes no run_failed.
func (r *Runner) failBotRequiresNewerEngine(ctx context.Context, msg *queue.RunMessage, m *bundle.Manifest, build string, cause error) {
	required := ""
	if m.Requires != nil {
		required = m.Requires.Iterion
	}
	orderable := !errors.Is(cause, ErrEngineBuildUnorderable)
	run := r.floorRefusedRun(ctx, msg.RunID)
	settled := floorRefusalStatus(msg, run)
	r.recordPreEngineRefusal(ctx, msg, cause, preEngineVerdict{
		Phase: "engine_requirement", Code: store.FailureBotRequiresNewerEngine, Disposition: store.PreEngineFinalVerdict, FinalStatus: settled, RunnerVersion: build,
		Hint:    floorRefusalHint(settled, orderable, run != nil && run.Checkpoint != nil),
		Details: map[string]any{"bot": msg.BotID, "required": required, "build_orderable": orderable},
	})
}

// floorRefusedRun reads the run a floor refusal settles, under the binding its
// delivery picked up. A read that fails returns nil, logged: the settlement
// then cannot see whether the run executed.
func (r *Runner) floorRefusedRun(ctx context.Context, runID string) *store.Run {
	if r.cfg.Store == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), parkStoreOpTimeout)
	defer cancel()
	run, err := readRun(rctx, r.cfg.Store, runID)
	if err != nil || run == nil {
		r.cfg.Logger.Warn("runner: run %s: engine-floor refusal could not read the run it settles (%v) — settling it failed_resumable, the status that loses no checkpoint", runID, err)
		return nil
	}
	return run
}

// floorRefusalStatus is the one settlement of an engine-floor refusal: the
// status it leaves a run in once nothing else moves it. A run that executed
// keeps resumable: failed_resumable, whatever state the delivery meets it in.
// It executed when its delivery resumes it — a resume, or a launch the
// admission converted (dispositionForStatus: a checkpoint on a queued run, a
// failed_resumable park, an orphan adopted from running) — or when it carries
// a checkpoint a launch was not converted on (a running orphan whose
// adoption's write failed). A run that could not be read (nil) settles
// failed_resumable too — that status loses no checkpoint, and the resume of a
// run without one restarts from its entry — unless it is a resume still
// queued, which is released back to the status it was resumed from
// (releaseRefusedResume). The cure (a deploy, a bot edit, the escape hatch) is
// then followed by a resume, never a re-launch that would re-run every node.
// Its code, BOT_REQUIRES_NEWER_ENGINE, is one the shared classification calls
// deterministic (pkg/retrypolicy), and its continuation is final: a redelivery
// of the same message is dropped on it (queue.Admit) and no automation
// resumes it onto the fleet that refused it. Only a launch the admission did
// not convert, whose run carries no checkpoint, ends terminal failed.
func floorRefusalStatus(msg *queue.RunMessage, run *store.Run) store.RunStatus {
	if msg.Resume != nil || run == nil || run.Checkpoint != nil {
		return store.RunStatusFailedResumable
	}
	return store.RunStatusFailed
}

// floorRefusalHint is the remedy a floor refusal names: the cure its cause
// calls for, then the resume of a run left resumable or the re-launch of a
// terminal one. That the checkpoint is kept is said only of a run read with
// one.
func floorRefusalHint(settled store.RunStatus, orderable, checkpointed bool) string {
	next, why := "RE-LAUNCH", ": nothing executed, so there is nothing to resume"
	if settled == store.RunStatusFailedResumable {
		next, why = "resume", ""
		if checkpointed {
			why = ": the checkpoint is kept"
		}
	}
	if orderable {
		return "the bundle declares requires.iterion above this runner's build; bump the runner image (docs/cloud-deployment.md § pinning), or relax the bot's requirement — then " + next + why
	}
	return "bumping the runner image changes nothing while this build carries no orderable version — " + next + " the run on a released image, or with " + AllowUnorderedBuildEnv + "=1 set on the dev runner" + why
}
