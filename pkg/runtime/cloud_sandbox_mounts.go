package runtime

import (
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// computeCloudMountAdmission refuses, in cloud mode, a sandboxed run whose
// resolved spec mounts a secret, pvc or configmap the operator has not
// listed (kubernetes.CloudMountSourcesEnvVar) — the workflow's
// `sandbox: mounts:` and the repository devcontainer's `mounts` alike, as
// the resolution chain merged them. It asks the policy the kubernetes
// driver enforces when it renders the pod (kubernetes.MountPolicy): the
// driver's refusal is the guarantee, this one is the typed refusal before
// attachments, workspace setup or the sandbox start.
//
// The spec is resolved under the run's own trust, as the start resolves
// it: an untrusted run's devcontainer never reaches its pod, so its mounts
// are not judged here either. A spec the chain cannot resolve is not this
// check's to report: the sandbox start surfaces that error itself.
func (e *Engine) computeCloudMountAdmission(runID string, run *store.Run) (store.AdmissionDecision, error) {
	res, err := resolveSandboxSpecWithFallback(e.workflow, admissionRepoRoot(run, e.workDir), e.sandboxOverride, e.sandboxDefault, resolveDefaultSandboxImage(""), "", run.Trust)
	spec := res.spec
	if err != nil || spec == nil || !spec.Mode.IsActive() || len(spec.Mounts) == 0 {
		return store.AdmissionDecision{}, nil
	}
	policy, err := kubernetes.LoadMountPolicy(true)
	if err == nil {
		err = policy.Check(spec.Mounts)
	}
	if err == nil {
		return store.AdmissionDecision{}, nil
	}
	if policy.Planted() && e.logger != nil {
		e.logger.Warn("runtime: %s (run %s)", plantedHatchWarning(kubernetes.CloudMountSourcesEnvVar), runID)
	}
	refusal := cloudMountRefusal(runID, err)
	return store.AdmissionDecision{
		Decision:  "denied",
		Phase:     "pre_model",
		Code:      "cloud_mount_refused",
		Reason:    refusal.Message,
		CheckedAt: time.Now().UTC(),
	}, refusal
}

// cloudMountRefusal is the typed error of a refused mount, or of an
// allowlist that cannot be read.
func cloudMountRefusal(runID string, cause error) *RuntimeError {
	hint := "fix " + kubernetes.CloudMountSourcesEnvVar + " in the runner's environment (type:source pairs separated by commas, spaces, tabs or newlines, type one of secret, pvc, configmap)"
	var r *kubernetes.MountRefusal
	if errors.As(cause, &r) {
		hint = r.Remedy()
	}
	return &RuntimeError{
		Code:    store.FailureLaunchFailed,
		Message: fmt.Sprintf("cloud run %s refused before its sandbox started: %v", runID, cause),
		Hint:    hint,
		Cause:   cause,
	}
}
