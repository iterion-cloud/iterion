// Package runtime — the cloud sandbox requirement.
//
// A cloud run that executes without a container sandbox executes inside
// the runner pod: its agent's bash tool, its tool nodes' `command:` and
// `script:` recipes, its claude_code subprocess and its claw loop share
// the pod's trust domain — the platform's secrets, the pod's service
// account, every other run's workspace on that pod. The chart's
// `runner.sandbox.enabled=false` (ITERION_SANDBOX_OVERRIDE=none), a
// global or per-bot `sandbox: none`, and a `sandbox: auto` the host cannot
// honour all resolve to that. In cloud mode the engine refuses every such
// run, whatever its trust, at two points that read the same resolution:
//
//   - admission ([Engine.computeCloudAdmission]) — the durable, typed
//     refusal before attachments, workspace setup, sandbox start or the
//     first model call;
//   - sandbox start ([Engine.refuseCloudRunWithoutSandbox]) — what actually
//     started, checked before the first node or the host devbox install
//     runs, so a prediction that disagreed with the start never executes
//     on the pod.
//
// Local runs are unchanged. The operator's escape hatch is
// ITERION_SANDBOX_CLOUD_REQUIRED=off, read inherited-only (isolationenv):
// a project `.env` cannot lift it.
package runtime

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ErrCloudRunWithoutSandbox marks the refusal of a cloud run that would
// execute without a container sandbox. errors.Is finds it through the
// RuntimeError the refusal returns.
var ErrCloudRunWithoutSandbox = errors.New("cloud run without a container sandbox")

// cloudSandboxRemedy is the remedy every refusal and the runner's boot
// check name.
const cloudSandboxRemedy = "enable the sandbox in the deployment — the chart's runner.sandbox.enabled=true (or runnerPools[].sandbox.enabled=true for a pool), which provisions the kubernetes sandbox driver and lifts ITERION_SANDBOX_OVERRIDE=none — and leave ITERION_SANDBOX_DEFAULT unset or `auto`; a development stack with no sandbox driver sets " + CloudSandboxRequiredEnvVar + "=off on its runner"

// processCloudExecution is the process-level mode every engine built in
// this process starts from. The cloud runner sets it once at boot, before
// any engine exists, so every engine it builds — a claimed run, a resume,
// every sub-bot child — inherits it without each constructor having to
// remember an option.
var processCloudExecution atomic.Bool

// SetCloudExecution marks this process as a cloud executor (the runner,
// and the cloud server for any engine it would build). Call it once at
// boot, from the deployment's ITERION_MODE, before any engine is built.
func SetCloudExecution(on bool) { processCloudExecution.Store(on) }

// CloudExecution reports the process-level mode SetCloudExecution set.
func CloudExecution() bool { return processCloudExecution.Load() }

// WithCloudExecution overrides the process-level mode for one engine.
// Production engines take the process value; tests and embedders that
// drive cloud semantics in a shared process use this instead of the
// global.
func WithCloudExecution(on bool) EngineOption {
	return func(e *Engine) {
		e.cloudExecution = on
		e.cloudExecutionSet = true
	}
}

// isCloudExecution is the engine's mode: the option when one was given,
// else the process value read when the question is asked.
func (e *Engine) isCloudExecution() bool {
	if e.cloudExecutionSet {
		return e.cloudExecution
	}
	return processCloudExecution.Load()
}

// cloudSandboxRequirementLifted reads the operator's escape hatch. A value a
// project `.env` planted is ignored and said out loud.
func (e *Engine) cloudSandboxRequirementLifted(runID string) bool {
	off, planted := isolationHatchOff(CloudSandboxRequiredEnvVar)
	if planted && e.logger != nil {
		e.logger.Warn("runtime: %s (run %s)", plantedHatchWarning(CloudSandboxRequiredEnvVar), runID)
	}
	return off
}

// cloudSandboxReason names the tier that left the run without a sandbox.
func cloudSandboxReason(override, globalDefault string) string {
	switch {
	case override == string(sandbox.ModeNone):
		return "ITERION_SANDBOX_OVERRIDE=none is set on this runner (the chart renders it when runner.sandbox.enabled is false)"
	case globalDefault == string(sandbox.ModeNone):
		return "ITERION_SANDBOX_DEFAULT=none is set on this runner and the workflow declares no sandbox of its own"
	}
	return "the resolved sandbox is no container: the workflow's `sandbox: none`, no sandbox configuration, or a `sandbox: auto` no container driver on this runner can serve"
}

// cloudSandboxRefusal is the typed error both checks return.
func cloudSandboxRefusal(runID, reason string) *RuntimeError {
	msg := fmt.Sprintf("cloud run %s refused: it would execute without a container sandbox, inside the runner pod's trust domain (the platform's secrets, its service account, other runs' workspaces) — %s", runID, reason)
	return &RuntimeError{
		Code:    store.FailureLaunchFailed,
		Message: msg,
		Hint:    cloudSandboxRemedy,
		Cause:   fmt.Errorf("%w: %s", ErrCloudRunWithoutSandbox, reason),
	}
}

// computeCloudAdmission refuses, in cloud mode, a run that resolves no
// container sandbox — every trust, every driver, every child. It asks the
// ONE question the engine's own start will ask (RunWillBeSandboxed: spec
// resolution, then driver selection; the noop driver answers false).
// admitRun persists the verdict through the same CAS loop as the context
// checks.
func (e *Engine) computeCloudAdmission(runID string, run *store.Run) (store.AdmissionDecision, error) {
	if !e.isCloudExecution() {
		return store.AdmissionDecision{}, nil
	}
	if RunWillBeSandboxed(e.workflow, e.sandboxOverride, e.sandboxDefault, admissionRepoRoot(run, e.workDir), e.sandboxDrivers) {
		return e.computeCloudMountAdmission(runID, run)
	}
	if e.cloudSandboxRequirementLifted(runID) {
		if e.logger != nil {
			e.logger.Warn("runtime: run %s executes WITHOUT a container sandbox, inside the runner pod — %s=off lifts the cloud sandbox requirement on this runner", runID, CloudSandboxRequiredEnvVar)
		}
		return store.AdmissionDecision{}, nil
	}
	refusal := cloudSandboxRefusal(runID, cloudSandboxReason(e.sandboxOverride, e.sandboxDefault))
	return store.AdmissionDecision{
		Decision:  "denied",
		Phase:     "pre_model",
		Code:      "cloud_without_sandbox",
		Reason:    refusal.Message,
		CheckedAt: time.Now().UTC(),
	}, refusal
}

// refuseCloudRunWithoutSandbox is the use-time twin of the admission check:
// it judges what startSandbox actually started. No sandbox, or the noop
// driver (a sandbox that is not one), is refused in cloud mode before any
// node — or the host devbox install that an unsandboxed run gets — runs.
func (e *Engine) refuseCloudRunWithoutSandbox(runID string, active *activeSandbox) error {
	if !e.isCloudExecution() {
		return nil
	}
	if active != nil && active.run != nil && active.run.Driver() != "noop" {
		return nil
	}
	if e.cloudSandboxRequirementLifted(runID) {
		return nil
	}
	return cloudSandboxRefusal(runID, cloudSandboxReason(e.sandboxOverride, e.sandboxDefault))
}

// CheckCloudSandboxCapable is the cloud runner's boot check: a runner whose
// configuration would refuse EVERY run refuses to start instead, naming the
// remedy, so the deployment fails at rollout rather than run by run. Two
// configurations do: the CLI-strength override `none`, which neutralizes
// every workflow's sandbox; and no container driver (the factory resolves
// only noop for an active spec — the kubernetes driver is not usable from
// this pod). ITERION_SANDBOX_DEFAULT=none is not one of them — a bot that
// declares its own `sandbox:` still runs — and is reported through warn.
// drivers is the engine's WithSandboxDrivers seam (nil = shipped registry).
func CheckCloudSandboxCapable(override, globalDefault string, drivers map[string]sandbox.DriverConstructor, warn func(format string, args ...any)) error {
	off, planted := isolationHatchOff(CloudSandboxRequiredEnvVar)
	if planted && warn != nil {
		warn("%s", plantedHatchWarning(CloudSandboxRequiredEnvVar))
	}
	if off {
		if warn != nil {
			warn("%s=off: this cloud runner executes runs that resolve no container sandbox inside its own pod, with the platform's secrets in reach — a development setting, never a production one", CloudSandboxRequiredEnvVar)
		}
		return nil
	}
	if override == string(sandbox.ModeNone) {
		return fmt.Errorf("cloud runner refuses to start: ITERION_SANDBOX_OVERRIDE=none would execute every run inside the runner pod, so every run would be refused (%w) — %s", ErrCloudRunWithoutSandbox, cloudSandboxRemedy)
	}
	if _, err := selectSandboxDriver(&sandbox.Spec{Mode: sandbox.ModeAuto}, nil, drivers); err != nil {
		return fmt.Errorf("cloud runner refuses to start: no container sandbox driver is usable from this pod, so every run would be refused (%w): %v — %s", ErrCloudRunWithoutSandbox, err, cloudSandboxRemedy)
	}
	if globalDefault == string(sandbox.ModeNone) && warn != nil {
		warn("ITERION_SANDBOX_DEFAULT=none on a cloud runner: every run whose workflow declares no `sandbox:` of its own will be refused (%v) — %s", ErrCloudRunWithoutSandbox, cloudSandboxRemedy)
	}
	return nil
}
