package runner

import "os"

// cloneAllowPrivate reports whether the on-prem escape hatch for internal
// forges is set. Shared by validateRepoTarget's pre-check and the clone-guard
// proxy's connect-time dial (gitproxy.Start) so the two layers can never
// disagree.
func cloneAllowPrivate() bool {
	return os.Getenv("ITERION_RUNNER_CLONE_ALLOW_PRIVATE") == "1"
}
