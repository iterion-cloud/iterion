package server

import (
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// gitPushLane names the launch surface a run's push allowance is decided
// for. Every surface that crosses launchRunWith states one; the chokepoint
// refuses a repo-targeted launch that states none.
type gitPushLane string

const (
	// gitPushLaneWebhook is the inbound forge webhook tail: the one lane
	// whose facts can carry a same-repository pull request head, read from
	// the verified payload.
	gitPushLaneWebhook gitPushLane = "webhook"
	// gitPushLaneBoard is the board dispatcher: a card's bot_args are
	// member-writable, so nothing on it names a pull request head.
	gitPushLaneBoard gitPushLane = "board"
	// gitPushLaneTrigger is the trigger spine's direct launcher: connector
	// pairs, forge-bound subscriptions and custom emits.
	gitPushLaneTrigger gitPushLane = "trigger"
	// gitPushLaneSchedule is a cloud schedule's tick.
	gitPushLaneSchedule gitPushLane = "schedule"
	// gitPushLaneManual is POST /api/runs, including a shard child that
	// names its parent_run_id.
	gitPushLaneManual gitPushLane = "manual"
	// gitPushLanePipeline is the pipeline board's admission and relaunch.
	gitPushLanePipeline gitPushLane = "pipeline"
	// gitPushLaneEditorial is the editorial assistant: it targets no
	// repository.
	gitPushLaneEditorial gitPushLane = "editorial"
)

// gitPushFacts is what a launch lane knows, server-side, that the run's push
// allowance reads. Lanes state it through launchOrigin.pushing (and the
// webhook tail through withPullRequestHead); nothing here is read from a
// launch var.
type gitPushFacts struct {
	lane gitPushLane
	// manifest is the manifest of the bundle the launch serves — the lane's
	// own resolution (launchBot.Manifest), never a second lookup. Nil
	// declares nothing: the run pushes nothing.
	manifest *bundle.Manifest
	// prHead is the head branch of the same-repository pull request the
	// verified forge payload names; empty on every other lane.
	prHead string
	// defaultBranch is the repository's default branch, when the lane knows
	// it.
	defaultBranch string
}

// errGitPushUndecided refuses a repo-targeted launch whose lane stated no
// push facts, or whose spec arrived with an allowance the chokepoint did not
// decide.
var errGitPushUndecided = errors.New("launch: the run's git push allowance is decided by the launch chokepoint alone")

// gitPushAllowance decides what a run may push to its repository: the
// manifest's forge.push, narrowed by the run's trust (an untrusted run
// pushes nothing), the lane's facts (pr_head only where the verified forge
// payload names a same-repository pull request head; a branches bot launched
// there pushes onto that head alone) and the bot slug
// (state_ref is that bot's own state branch, never a launch var's).
// It also records whether the run's host-side clone credential may write the
// repository (RepositoryWrite): a trusted run of a bot whose manifest
// declares repository write. The run service adds the served workflow's
// half once it has compiled it (runview settleWorkflowRepositoryWrite: a
// workflow declaring `worktree: auto`). An untrusted run's commits are never
// written to the repository by its runner either.
func gitPushAllowance(lane gitPushLane, m *bundle.Manifest, botSlug string, facts gitPushFacts, trust store.RunTrust) (*store.RunGitPush, error) {
	gp := secrets.GitPushAllowance{Mode: secrets.GitPushNone, DefaultBranch: facts.defaultBranch}
	if trust.Trusted() && m != nil {
		switch mode := m.Forge.PushMode(); mode {
		case bundle.ForgePushNone:
		case bundle.ForgePushBranches:
			// On a pull-request lane whose head the verified forge payload
			// names (a same-repository head that is not the default
			// branch), the run updates that head and nothing else: the
			// gateway lets a branches run update only the branches it
			// created, and a writer launched on a pull request — an amend,
			// a re-run on its own pull request — pushes onto the head it
			// was launched on. Every other lane keeps branches.
			gp.Mode = secrets.GitPushBranches
			if head := strings.TrimSpace(facts.prHead); head != "" && head != facts.defaultBranch {
				gp.Mode, gp.Ref = secrets.GitPushPRHead, "refs/heads/"+head
			}
		case bundle.ForgePushStateRef:
			ref, err := secrets.StateRefFor(botSlug)
			if err != nil {
				return nil, fmt.Errorf("launch: bot %q declares forge.push %s: %w", botSlug, mode, err)
			}
			gp.Mode, gp.Ref = secrets.GitPushStateRef, ref
		case bundle.ForgePushPRHead:
			// Only a verified same-repository pull request head names a ref
			// the bot may push to; every other lane, and a head that is the
			// default branch, names none.
			if head := strings.TrimSpace(facts.prHead); head != "" && head != facts.defaultBranch {
				gp.Mode, gp.Ref = secrets.GitPushPRHead, "refs/heads/"+head
			}
		default:
			return nil, fmt.Errorf("launch: bot %q declares forge.push %q, which this server does not map (lane %s)", botSlug, mode, lane)
		}
	}
	if err := gp.Check(); err != nil {
		return nil, fmt.Errorf("launch: bot %q on lane %s: %w", botSlug, lane, err)
	}
	return &store.RunGitPush{
		Mode: string(gp.Mode), Ref: gp.Ref, DefaultBranch: gp.DefaultBranch,
		RepositoryWrite: trust.Trusted() && manifestWritesRepository(m),
	}, nil
}

// manifestWritesRepository reports whether the served manifest declares
// forge.token_scopes.repository at write or admin: the bot writes to its
// repository (its runner banks the run's commits there, or it pushes).
func manifestWritesRepository(m *bundle.Manifest) bool {
	return m != nil && m.Forge.WritesRepository()
}

// decideGitPush is the launch chokepoint's push decision (launchRunWith): it
// stamps spec.GitPush from the lane's stated facts and the trust the run is
// published under, and refuses a spec that already carries one or a
// repo-targeted launch whose lane stated nothing.
func decideGitPush(spec *runview.LaunchSpec, from launchOrigin) error {
	if spec.GitPush != nil {
		return fmt.Errorf("%w: the launch arrived carrying one", errGitPushUndecided)
	}
	if strings.TrimSpace(spec.RepoURL) == "" {
		return nil
	}
	facts := from.push
	if facts.lane == "" {
		return fmt.Errorf("%w: the launch of bot %q on %s names no lane", errGitPushUndecided, spec.BotID, spec.RepoURL)
	}
	// The trust the run is published under: runview holds a launch to its
	// admission (CheckLaunchAdmitted), so a source-inherited fork trust is
	// already on Admitted here.
	trust := spec.Trust
	if spec.Admitted != nil {
		trust = trust.Lowest(spec.Admitted.Trust)
	}
	gp, err := gitPushAllowance(facts.lane, facts.manifest, spec.BotID, facts, trust)
	if err != nil {
		return err
	}
	spec.GitPush = gp
	return nil
}

// pushing states the lane and the served manifest a launch's push allowance
// is decided from.
func (o launchOrigin) pushing(lane gitPushLane, m *bundle.Manifest) launchOrigin {
	o.push.lane = lane
	o.push.manifest = m
	return o
}

// withPullRequestHead states the same-repository pull request head and the
// default branch the verified forge payload names (the webhook tail only).
func (o launchOrigin) withPullRequestHead(head, defaultBranch string) launchOrigin {
	o.push.prHead = strings.TrimSpace(head)
	o.push.defaultBranch = strings.TrimSpace(defaultBranch)
	return o
}
