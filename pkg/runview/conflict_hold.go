package runview

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// ConflictHold is a conflict request's share of the server's ceiling on
// conflict listings, resized between the phases of an agent's resolution so
// that each phase holds what it keeps live, never the whole resolution's
// worst at once: the listing and prompt it builds, then the model call,
// then the staging and the listing it answers with.
type ConflictHold interface {
	// Resize makes the share n bytes. Shrinking gives back at once and
	// never fails; growing takes the difference or fails with an error the
	// HTTP layer answers (past the ceiling, past the organization's share).
	Resize(ctx context.Context, n int64) error
}

type conflictHoldKey struct{}

// WithConflictHold carries h to the agent's resolution run under ctx.
func WithConflictHold(ctx context.Context, h ConflictHold) context.Context {
	return context.WithValue(ctx, conflictHoldKey{}, h)
}

// noConflictHold is the hold of a resolution no ceiling admits (a caller
// that is not the HTTP route, a test): every resize succeeds.
type noConflictHold struct{}

func (noConflictHold) Resize(context.Context, int64) error { return nil }

// conflictHoldFrom is the hold ctx carries, or one that admits everything.
func conflictHoldFrom(ctx context.Context) ConflictHold {
	if h, ok := ctx.Value(conflictHoldKey{}).(ConflictHold); ok && h != nil {
		return h
	}
	return noConflictHold{}
}

// conflictAgentLiveFactor bounds what the model call keeps live, in
// multiples of its prompt's length: the prompt, the shown contents and the
// request the model client encodes from them (a control byte escapes to
// six), held until the answer arrives — 8 to 9.2 times a prompt of control
// bytes, on a first ask and on a re-ask after a prose answer
// (TestResolveWithAgent_EachPhaseHoldsWhatItKeepsLive). encoding/json pools
// its encoder's buffer, another copy of the request per encoding, which
// survives one collection and is freed by the next: garbage the collector
// reclaims under the process's memory limit, not memory the call holds.
const conflictAgentLiveFactor = 10

// conflictAgentCallFixed is what the model call keeps live whatever its
// prompt: the client, its connection and the answer's frames.
const conflictAgentCallFixed = 1 << 20

// agentAnswerAllowance is what the model's answer keeps live, from its
// streamed arguments to the decoded files the staging reads: twice the
// prompt's bound, an answer rewriting every file it was shown being about
// the prompt's size.
func agentAnswerAllowance(promptMax int64) int64 {
	return runtime.AllocSize(2 * promptMax)
}

// agentModelCallWeight is what the agent's resolution holds while its model
// answers a prompt of promptLen bytes: what the call keeps live, the
// answer, and the shown files' contents it stages against afterwards.
func agentModelCallWeight(promptLen, shownBytes, promptMax int64) int64 {
	return satAdd(satAdd(satMul(conflictAgentLiveFactor, runtime.AllocSize(promptLen)), conflictAgentCallFixed),
		satAdd(agentAnswerAllowance(promptMax), runtime.AllocSize(shownBytes)))
}

// agentStageWeights are what the agent's resolution holds once its model
// has answered: stage, the conflicts it reads again and stages against (one
// listing's hold) with the shown contents and the answer; then answer, the
// listing it answers with and its response, its skipped files included.
// The resolution holds the larger of the two through the staging, the first
// being garbage when the second is built, then answer alone.
func agentStageWeights(shownBytes, promptMax, skippedJSON int64) (stage, answer int64, err error) {
	b, err := runtime.ConflictListingBounds()
	if err != nil {
		return 0, 0, err
	}
	stage = satAdd(b.Hold, satAdd(runtime.AllocSize(shownBytes), agentAnswerAllowance(promptMax)))
	answer, err = MergeConflictsWeight(1)
	if err != nil {
		return 0, 0, err
	}
	return stage, satAdd(answer, runtime.AllocSize(skippedJSON)), nil
}

// EnvConflictAgentTimeout bounds, as a Go duration, the model call of an
// agent's resolution — every attempt the model client makes, re-asks
// included. 0 removes the bound.
const EnvConflictAgentTimeout = "ITERION_MERGE_CONFLICT_AGENT_TIMEOUT"

// defaultConflictAgentTimeout lets a model stream its 32000 output tokens
// at a slow provider's pace, and frees the resolution's share of the
// listings' ceiling after it.
const defaultConflictAgentTimeout = 3 * time.Minute

// conflictAgentTimeout reads EnvConflictAgentTimeout as the process
// inherited it; a value that is no non-negative Go duration is an error
// naming the variable.
func conflictAgentTimeout() (time.Duration, error) {
	raw := strings.TrimSpace(envtrust.Inherited(EnvConflictAgentTimeout))
	if raw == "" {
		return defaultConflictAgentTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s=%q: want a Go duration, 0 for no bound", EnvConflictAgentTimeout, raw)
	}
	return d, nil
}
