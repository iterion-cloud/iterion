package main

import (
	"fmt"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imagepolicy"
)

// bootSandboxImagePolicy reads the sandbox image policy once at boot: a
// malformed ITERION_SANDBOX_IMAGE_ALLOW stops the process (an entry that can
// never match reads like a guard and is not one), and a cloud process with
// no allow-list says, once, that every image a writable source names will be
// refused. The unset cloud case does not stop the boot: a deployment whose
// runs start only from its own default image (ITERION_SANDBOX_DEFAULT_IMAGE,
// the built-in, the stock classes) is a legitimate shape the policy never
// judges.
func bootSandboxImagePolicy(logger *iterlog.Logger, who string, cloud bool) error {
	policy, err := imagepolicy.Load(cloud)
	if err != nil {
		return fmt.Errorf("%s: %w", who, err)
	}
	switch {
	case policy.Unset():
		logger.Warn("%s: %s unset — every sandbox image a writable source names (platform setting sandbox.default_image, a workflow's sandbox.image or build, a repository devcontainer) is refused; list the trusted repositories, or set it to * on purpose", who, imagepolicy.EnvAllow)
	case policy.Armed():
		logger.Info("%s: sandbox image policy: %s", who, policy.Describe())
	}
	return nil
}
