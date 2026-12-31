package secrets

import (
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// GitPushMode is what a run may push to its bound repository through the
// runner's git gateway. The server decides it from the bot's manifest
// (`forge.push`), the launch lane's own facts and the run's trust, and seals
// it in the run bundle; nothing the run's vars say can widen it.
type GitPushMode string

const (
	// GitPushNone refuses every push. A bundle without an allowance reads as
	// this mode.
	GitPushNone GitPushMode = "none"
	// GitPushBranches lets the run create any branch but the default one and
	// the engine's own namespaces (iterion/state/*, iterion/run-*), and
	// fast-forward the branches it created itself.
	GitPushBranches GitPushMode = "branches"
	// GitPushPRHead lets the run fast-forward exactly Ref, the head branch of
	// the same-repository pull request the forge payload named.
	GitPushPRHead GitPushMode = "pr_head"
	// GitPushStateRef lets the run create and fast-forward exactly Ref, the
	// bot's own state branch refs/heads/iterion/state/<bot-slug>.
	GitPushStateRef GitPushMode = "state_ref"
)

// GitPushStateRefPrefix is the namespace of a bot's state branch.
const GitPushStateRefPrefix = "refs/heads/iterion/state/"

// gitPushRunRefPrefix is the engine's run-bank namespace: never a target of
// an exact-ref allowance.
const gitPushRunRefPrefix = "refs/heads/iterion/run-"

// ErrGitPushMalformed is the typed refusal of a git push allowance that is
// not one the server derives: an unknown mode, a ref a mode does not take, a
// ref outside its namespace or not a valid branch, a default branch that is
// not a branch name.
var ErrGitPushMalformed = errors.New("secrets: malformed git push allowance")

// GitPushAllowance is the sealed push allowance of a run (RunBundle.GitPush,
// Credentials.GitPush). The runner maps it onto its git gateway's policy.
type GitPushAllowance struct {
	Mode GitPushMode `json:"mode"`
	// Ref is the exact ref a pr_head or state_ref allowance names
	// (refs/heads/<branch>); empty for none and branches.
	Ref string `json:"ref,omitempty"`
	// DefaultBranch is the repository's default branch (a bare branch name,
	// no refs/heads/ prefix) as the launch lane knew it: the forge payload or
	// the connection. Empty when the lane did not know it; the gateway then
	// reads the forge's own HEAD advertisement, and refuses every branch push
	// when neither answers.
	DefaultBranch string `json:"default_branch,omitempty"`
}

// StateRefFor is the state branch of the bot slug: the one ref a state_ref
// allowance names. The slug is the bot id the run launched, never a launch
// var.
func StateRefFor(botSlug string) (string, error) {
	slug := strings.TrimSpace(botSlug)
	if slug == "" || strings.Contains(slug, "/") {
		return "", fmt.Errorf("%w: bot slug %q does not name one state branch", ErrGitPushMalformed, botSlug)
	}
	ref := GitPushStateRefPrefix + slug
	if err := git.ValidateBranchName(strings.TrimPrefix(ref, "refs/heads/")); err != nil {
		return "", fmt.Errorf("%w: bot slug %q: %v", ErrGitPushMalformed, botSlug, err)
	}
	return ref, nil
}

// Check refuses an allowance the server would never derive.
func (a GitPushAllowance) Check() error {
	if a.DefaultBranch != "" {
		if strings.HasPrefix(a.DefaultBranch, "refs/") {
			return fmt.Errorf("%w: default branch %q is a ref, not a branch name", ErrGitPushMalformed, a.DefaultBranch)
		}
		if err := git.ValidateBranchName(a.DefaultBranch); err != nil {
			return fmt.Errorf("%w: default branch: %v", ErrGitPushMalformed, err)
		}
	}
	switch a.Mode {
	case GitPushNone, GitPushBranches:
		if a.Ref != "" {
			return fmt.Errorf("%w: mode %s names no ref, and this one names %q", ErrGitPushMalformed, a.Mode, a.Ref)
		}
		return nil
	case GitPushPRHead, GitPushStateRef:
	default:
		return fmt.Errorf("%w: unknown mode %q (known: none, branches, pr_head, state_ref)", ErrGitPushMalformed, a.Mode)
	}
	branch, ok := strings.CutPrefix(a.Ref, "refs/heads/")
	if !ok {
		return fmt.Errorf("%w: mode %s names ref %q, not a refs/heads/ branch", ErrGitPushMalformed, a.Mode, a.Ref)
	}
	if err := git.ValidateBranchName(branch); err != nil {
		return fmt.Errorf("%w: mode %s: %v", ErrGitPushMalformed, a.Mode, err)
	}
	if a.DefaultBranch != "" && branch == a.DefaultBranch {
		return fmt.Errorf("%w: mode %s names the default branch %q", ErrGitPushMalformed, a.Mode, branch)
	}
	inState := strings.HasPrefix(a.Ref, GitPushStateRefPrefix)
	switch a.Mode {
	case GitPushStateRef:
		if !inState || strings.Contains(strings.TrimPrefix(a.Ref, GitPushStateRefPrefix), "/") {
			return fmt.Errorf("%w: mode state_ref names %q, not one %s<bot-slug> branch", ErrGitPushMalformed, a.Ref, GitPushStateRefPrefix)
		}
	case GitPushPRHead:
		if inState || strings.HasPrefix(a.Ref, gitPushRunRefPrefix) {
			return fmt.Errorf("%w: mode pr_head names %q, inside the engine's own namespace", ErrGitPushMalformed, a.Ref)
		}
	}
	return nil
}

// GitPushFromRun is the sealed allowance of a run's stored one; nil for a
// run that stores none.
func GitPushFromRun(r *store.RunGitPush) *GitPushAllowance {
	if r == nil {
		return nil
	}
	return &GitPushAllowance{Mode: GitPushMode(r.Mode), Ref: r.Ref, DefaultBranch: r.DefaultBranch}
}

// checkGitPush refuses a malformed allowance, and an allowance that travels
// without the clone credential it governs.
func (b RunBundle) checkGitPush() error {
	if b.GitPush == nil {
		return nil
	}
	if err := b.GitPush.Check(); err != nil {
		return err
	}
	if b.GitPush.Mode != GitPushNone && b.CloneCredential == nil {
		return fmt.Errorf("%w: mode %s travels without the clone credential it governs", ErrGitPushMalformed, b.GitPush.Mode)
	}
	return nil
}

// PushAllowance is the run's push allowance as the runner maps it onto its
// git gateway: the sealed one, or none when the bundle sealed none.
func (c Credentials) PushAllowance() GitPushAllowance {
	if c.GitPush == nil {
		return GitPushAllowance{Mode: GitPushNone}
	}
	return *c.GitPush
}

// Within reports whether a pushes no more than parent: a run that pushes
// nothing is within every allowance, any other one only within the very same
// allowance (mode, ref and default branch). An empty mode reads as none.
// A shared-sandbox child is judged with it: it pushes through its parent's
// gateway, so an allowance the parent's does not contain is one nothing would
// enforce.
func (a GitPushAllowance) Within(parent GitPushAllowance) bool {
	if a.Mode == "" {
		a.Mode = GitPushNone
	}
	if parent.Mode == "" {
		parent.Mode = GitPushNone
	}
	if a.Mode == GitPushNone {
		return true
	}
	return a == parent
}
