package gitgateway

import (
	"fmt"
	"slices"
	"strings"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// Mode is what a run may push through its gateway. The server decides it from
// the run's lane and its bot's manifest, and seals it in the run's bundle; the
// gateway only enforces it.
type Mode string

const (
	// ModeNone allows no push: the receive-pack service is refused whole.
	ModeNone Mode = "none"
	// ModeBranches allows creating any branch except the default branch and
	// the namespaces iterion itself writes, and fast-forwarding a branch the
	// run itself created.
	ModeBranches Mode = "branches"
	// ModePRHead allows fast-forwarding exactly one existing branch, the
	// head of the pull request the run serves.
	ModePRHead Mode = "pr_head"
	// ModeStateRef allows creating and fast-forwarding exactly one branch
	// under refs/heads/iterion/state/, the bot's state ref.
	ModeStateRef Mode = "state_ref"
)

const (
	branchPrefix   = "refs/heads/"
	stateRefPrefix = branchPrefix + "iterion/state/"
	bankRefPrefix  = branchPrefix + "iterion/run-"
)

// Allowance is a run's sealed push allowance: a Mode, and for the modes that
// name one, the exact ref (`refs/heads/...`).
type Allowance struct {
	Mode Mode
	Ref  string
}

// validate refuses an allowance the gateway could not enforce as written: an
// unknown mode, an exact-ref mode without a well-formed branch ref, or a ref
// on a mode that takes none.
func (a Allowance) validate() error {
	switch a.Mode {
	case ModeNone, ModeBranches:
		if a.Ref != "" {
			return fmt.Errorf("gitgateway: allowance %q takes no ref, got %q", a.Mode, a.Ref)
		}
	case ModePRHead:
		if err := checkBranchRef(a.Ref); err != nil {
			return fmt.Errorf("gitgateway: allowance %q: %w", a.Mode, err)
		}
	case ModeStateRef:
		if err := checkBranchRef(a.Ref); err != nil {
			return fmt.Errorf("gitgateway: allowance %q: %w", a.Mode, err)
		}
		if !strings.HasPrefix(a.Ref, stateRefPrefix) {
			return fmt.Errorf("gitgateway: allowance %q names %q, outside %s", a.Mode, a.Ref, stateRefPrefix)
		}
	default:
		return fmt.Errorf("gitgateway: unknown push allowance mode %q (want %s, %s, %s or %s)", a.Mode, ModeNone, ModeBranches, ModePRHead, ModeStateRef)
	}
	return nil
}

// checkBranchRef accepts `refs/heads/<name>` where name passes git's
// check-ref-format for a branch.
func checkBranchRef(ref string) error {
	name, ok := strings.CutPrefix(ref, branchPrefix)
	if !ok {
		return fmt.Errorf("%q is not a branch (refs/heads/...)", ref)
	}
	if err := gitlib.ValidateBranchName(name); err != nil {
		return err
	}
	return nil
}

// forgeView is what the gateway knows of the forge when it judges a push.
type forgeView struct {
	// defaults are the full refs of the default branch: the sealed one and
	// every one the forge's HEAD pointed at since the gateway started. Empty
	// means the default branch is unknown.
	defaults []string
	// empty reports that the forge advertised no ref at all.
	empty bool
}

// judge returns why c is refused under allowance a, or "" when the policy
// lets it through (an update still owes the fast-forward proof). created
// holds the refs this run created through its gateway, the forge having
// confirmed each creation: in ModeBranches they are the only existing
// branches the run may update.
func judge(a Allowance, forge forgeView, created map[string]bool, c Command) string {
	if a.Mode == ModeNone {
		return "this run may not push"
	}
	if c.IsDelete() {
		return "deleting a ref is refused"
	}
	if err := checkBranchRef(c.Ref); err != nil {
		return fmt.Sprintf("only branches (refs/heads/<name>) may be pushed: %v", err)
	}
	// Every mode refuses to push while the default branch is unknown: an
	// exact-ref allowance could otherwise name the default branch itself.
	if len(forge.defaults) == 0 {
		return "the repository's default branch is unknown, so no branch may be pushed"
	}
	isDefault := slices.Contains(forge.defaults, c.Ref)
	switch a.Mode {
	case ModeBranches:
		if isDefault {
			// A fresh repository is bootstrapped by creating its default
			// branch: allowed only while the forge holds no ref at all, and
			// only as a creation, whose old value the forge checks.
			if forge.empty && c.IsCreate() {
				return ""
			}
			return "the default branch is never pushed"
		}
		if strings.HasPrefix(c.Ref, stateRefPrefix) || strings.HasPrefix(c.Ref, bankRefPrefix) {
			return fmt.Sprintf("%s is in a namespace iterion reserves (%s*, %s*)", c.Ref, stateRefPrefix, bankRefPrefix)
		}
		// An existing branch belongs to someone: another pull request's
		// head, a deploy branch. The run updates only the branches it
		// created; a lane that amends an existing pull request holds a
		// pr_head allowance instead.
		if !c.IsCreate() && !created[c.Ref] {
			return fmt.Sprintf("this run may update only a branch it created, and it did not create %s", c.Ref)
		}
		return ""
	case ModePRHead:
		if c.Ref != a.Ref {
			return fmt.Sprintf("this run may only update %s", a.Ref)
		}
		if isDefault {
			return "the default branch is never pushed"
		}
		if c.IsCreate() {
			return fmt.Sprintf("this run may update %s, not create it", a.Ref)
		}
		return ""
	case ModeStateRef:
		if c.Ref != a.Ref {
			return fmt.Sprintf("this run may only push %s", a.Ref)
		}
		if isDefault {
			return "the default branch is never pushed"
		}
		return ""
	}
	return fmt.Sprintf("unknown push allowance mode %q", a.Mode)
}
