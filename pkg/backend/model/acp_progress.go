package model

import (
	"context"
	"sync/atomic"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

// acpToolProgress carries one ACP node execution's tool turns across its
// attempts and records whether a tool body actually ran.
//
// ACP drives each model decision in an isolated process while the host
// executes the tools it asks for. A retry starting again from the task's
// carried conversation (ResumeConversation or ContinueConversation) would
// execute a completed tool a second time. messages is the last complete
// conversation a loop of this invocation reached after a tool round, so an
// in-process retry continues from it instead of from the carried base.
//
// effect is set when a tool body actually runs — a call refused by
// validation, a hook or the permission gate never reaches it. stopped is
// set when an effect occurred and no later attempt can replay its
// conversation: every automatic retry then stops without changing the
// error's classification.
type acpToolProgress struct {
	messages []api.Message
	effect   atomic.Bool
	stopped  atomic.Bool
}

type acpProgressKey struct{}

type acpEffectKey struct{}

// markHostToolEffect records that a tool body executed on the launcher side
// of a sandbox crossing (a forwarded call, or an approval the launcher ran).
func markHostToolEffect(ctx context.Context) {
	if p, _ := ctx.Value(acpEffectKey{}).(*acpToolProgress); p != nil {
		p.effect.Store(true)
	}
}

// acpProgressStopped reports whether the attempt chain ctx belongs to has
// an effect that no further attempt could replay.
func acpProgressStopped(ctx context.Context) bool {
	p, _ := ctx.Value(acpProgressKey{}).(*acpToolProgress)
	return p != nil && p.stopped.Load()
}

// acpProgressEffected reports whether an attempt of this element already
// ran a tool body.
func acpProgressEffected(p *acpToolProgress) bool {
	return p != nil && p.effect.Load()
}

// budgetProgressStopped is acpProgressStopped for the attempt running under
// ctx's own tool-step budget.
func budgetProgressStopped(ctx context.Context) bool {
	if budget := toolStepBudgetFrom(ctx); budget != nil && budget.progress != nil {
		return budget.progress.stopped.Load()
	}
	return false
}

// markToolEffect records that the tool body for this execution is about to
// run.
func markToolEffect(ctx context.Context) {
	if budget := toolStepBudgetFrom(ctx); budget != nil && budget.progress != nil {
		budget.progress.effect.Store(true)
	}
}

// remember keeps the result's conversation when the loop completed tool
// turns, so a retry starts from it. When an effect occurred and the
// conversation cannot be replayed, retries stop.
func (p *acpToolProgress) remember(result *TextResult) {
	if result != nil && len(result.Messages) > 0 && validateToolPairs(result.Messages) == nil {
		p.messages = append([]api.Message(nil), result.Messages...)
		result.operator.keptInProgress()
		return
	}
	if p.effect.Load() {
		p.stopped.Store(true)
	}
}

// toolLoopMessages returns the conversation a generation starts from: this
// invocation's latest complete history once a loop of it completed a tool
// round, else the history applySessionMessagesForTask picks (the task's
// carried conversation, or the run's stored session). Either is completed with
// the operator turns it does not hold.
func toolLoopMessages(ctx context.Context, task delegate.Task, opts GenerationOptions) GenerationOptions {
	if len(opts.Tools) > 0 {
		if budget := toolStepBudgetFrom(ctx); budget != nil && budget.progress != nil && len(budget.progress.messages) > 0 {
			opts.Messages = append([]api.Message(nil), budget.progress.messages...)
			// The attempt that made this history had the prompt screened, and
			// its last user text can be the operator's.
			opts.SkipUserPromptSubmit = true
			return opts.operatorTurns.missing(opts, opts.operatorTurns.inProgress())
		}
	}
	return applySessionMessagesForTask(ctx, task, opts)
}
