package runtime

import (
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imagepolicy"
)

// imageOrigin names who chose the image (or the build) a sandbox starts
// from. The policy judges the writable sources and leaves the deployment's
// own choices (the operator's env default, the built-in, a stock class the
// binary resolves) to the deployment.
type imageOrigin int

const (
	imageFromNone imageOrigin = iota
	// imageFromDefault is the `sandbox: auto` fallback image: a writable
	// source when a launch-time override named it (the platform setting the
	// cloud publisher pins on the run, --sandbox-default-image, the run
	// record a resume replays), the deployment's own otherwise.
	imageFromDefault
	imageFromWorkflow
	imageFromDevcontainer
	imageFromClass
)

// workflowBuildOrigin is the origin of a `build:` the workflow's own block
// carries into spec.
func workflowBuildOrigin(spec sandbox.Spec) imageOrigin {
	if spec.Build != nil {
		return imageFromWorkflow
	}
	return imageFromNone
}

// admitSandboxImagePolicy refuses a sandbox whose image a writable source
// chose and the operator's image policy does not admit
// (pkg/sandbox/imagepolicy): not pinned by digest, outside
// ITERION_SANDBOX_IMAGE_ALLOW, an unset allow-list in cloud mode, or a
// `build:`. launchDefaultImage is the run's launch-time default-image
// override ("" when the deployment's own default applies).
func admitSandboxImagePolicy(res resolvedSpec, launchDefaultImage string) error {
	spec := res.spec
	if spec == nil || !spec.Mode.IsActive() {
		return nil
	}
	policy, err := imagepolicy.Load(sandbox.DetectHost() == sandbox.HostCloud)
	if err != nil {
		return &RuntimeError{
			Code:    ErrCodeSandboxImageRefused,
			Message: fmt.Sprintf("sandbox: the image policy cannot be read, so no sandbox starts: %v", err),
			Hint:    "fix " + imagepolicy.EnvAllow + " in the runner's environment (repository prefixes, or `*` alone)",
			Cause:   err,
		}
	}
	if !policy.Armed() {
		return nil
	}
	var refusal error
	if field := buildField(res.buildFrom); field != "" && spec.Build != nil {
		refusal = policy.CheckBuild(field)
	}
	if field := imageField(res.imageFrom, launchDefaultImage); refusal == nil && field != "" && strings.TrimSpace(spec.Image) != "" {
		refusal = policy.Check(field, spec.Image)
	}
	if refusal == nil {
		return nil
	}
	var r *imagepolicy.Refusal
	hint := "the operator's " + policy.Describe()
	if errors.As(refusal, &r) {
		hint = r.Remedy + " (" + policy.Describe() + ")"
	}
	return &RuntimeError{
		Code:    ErrCodeSandboxImageRefused,
		Message: "run refused before its sandbox started: " + refusal.Error(),
		Hint:    hint,
		Cause:   refusal,
	}
}

// imageField names the writable source that chose the image, "" when the
// deployment chose it.
func imageField(origin imageOrigin, launchDefaultImage string) string {
	switch origin {
	case imageFromDefault:
		if strings.TrimSpace(launchDefaultImage) != "" {
			return "the run's sandbox default image (platform setting sandbox.default_image, --sandbox-default-image, or the launch record a resume replays)"
		}
	case imageFromWorkflow:
		return "the workflow's sandbox.image"
	case imageFromDevcontainer:
		return "the repository's .devcontainer/devcontainer.json image"
	}
	return ""
}

// buildField names the source of a `build:`.
func buildField(origin imageOrigin) string {
	switch origin {
	case imageFromWorkflow:
		return "the workflow's sandbox.build"
	case imageFromDevcontainer:
		return "the repository's .devcontainer/devcontainer.json build"
	}
	return ""
}
